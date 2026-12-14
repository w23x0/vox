package transcribe

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/engine"
	"github.com/w23x0/Vox/hub"
	"github.com/w23x0/Vox/queue"
)

// 边说边出字：一次 Duplex 识别会话。只给声明了 Duplex 的识别模型用（Spec.Modes 里有 Duplex、Spec.Transcribe 非 nil），
// 比如百炼的 qwen3-asr-flash-realtime、…-streaming。
//
//	s, err := transcribe.Stream(ctx, tenant, profile, transcribe.StreamOptions{OnPartial: show})
//	s.Write(pcm) …     // 录音线程里随录随送，不阻塞
//	s.Close()          // 说完了
//	res, err := s.Wait(ctx)
//
// 预览和最终文字分开：OnPartial 给的是「到目前为止」的快照（定稿的句子 + 还会改的半句），只用来显示；
// Wait 返回的 Text 按每句第一次出现的先后只拼定稿。会话结束时还有预览没定稿就报错，避免粘贴草稿或缺句。
// 同一句的多次快照只算一次，所以不会重复。
//
// 会话的音频输入队列满了会丢旧帧（给实时语音用的）：这里攒满 100 ms 才送一帧，模型握手期间也能积压约 5 秒。
// 真丢了帧 Wait 返回 ErrDropped，调用方应当改用整段识别（录音自己留着）。
//
// 验证：只用本地假模型（stream_test.go）和本地假的百炼实时识别服务（app/desktop 的测试）测过，
// 没有连过真的实时识别服务。

// Partial 是一次预览快照。
type Partial struct {
	Text  string // 到目前为止的全部文字（定稿 + 半句）
	Final string // 其中已经定稿、不会再变的部分
}

// StreamOptions 是一次实时识别的参数。
type StreamOptions struct {
	Language string // 同 Options.Language
	// OnPartial 在文字有变化时调用（在读输出的协程里，按顺序；要立即返回）。可为 nil。
	OnPartial func(Partial)
}

// ErrDropped：录音帧在模型读到之前被丢了（模型跟不上），实时结果不完整。
var ErrDropped = errors.New("transcribe: audio frames were dropped before the model read them")

// ErrUnfinished 表示会话结束时至少一句仍是预览。调用方可用整段录音重新识别。
var ErrUnfinished = errors.New("transcribe: session ended with unfinished captions")

// ErrTurn 表示模型明确报告某句失败。单句错误未必带有可重试的分类，调用方不应自动重发录音。
var ErrTurn = errors.New("transcribe: model rejected a turn")

// Live 是一次进行中的实时识别。方法可以并发调用。
type Live struct {
	ctx       context.Context // Stream 的 ctx：结束了就不交结果
	cancelled atomic.Bool
	sess      *engine.Session
	rate      int
	chunk     int
	o         StreamOptions

	mu      sync.Mutex
	buf     []byte
	sent    int // 已送出的字节数（算时间戳）
	seq     uint64
	closed  bool
	sendErr error

	readDone chan struct{}
	// 下面这些只在读协程里写，readDone 关闭后才读。
	order   []string
	texts   map[string]string
	final   map[string]bool
	turnErr error
}

// CanStream 报告 profile 能不能边说边出字（声明了 Duplex 识别、收 16 位单声道 PCM）。
func CanStream(spec *contract.Spec) bool {
	return spec != nil && spec.Transcribe != nil && slices.Contains(spec.Modes, contract.Duplex) &&
		spec.AudioIn != nil && spec.AudioIn.Rate >= 10 && spec.AudioIn.Codec == contract.CodecPCM16 && spec.AudioIn.Channels == 1
}

// Stream 打开一次实时识别。ctx 是整个会话的生命周期（结束即取消会话、关上游连接）。
func Stream(ctx context.Context, t *engine.Tenant, profile string, o StreamOptions) (*Live, error) {
	info, ok := t.Profile(profile)
	if !ok {
		return nil, fmt.Errorf("transcribe: %w: %q", engine.ErrUnknownProfile, profile)
	}
	if !CanStream(info.Spec) {
		return nil, fmt.Errorf("%w: transcribe: profile %q cannot transcribe while recording (no duplex mono pcm16 recognition)", contract.ErrBadInput, profile)
	}
	lang := strings.TrimSpace(o.Language)
	if lang == "auto" {
		lang = ""
	}
	if !info.Spec.Transcribe.CanLanguage(lang) {
		return nil, fmt.Errorf("%w: transcribe: profile %q does not take language %q", contract.ErrBadInput, profile, lang)
	}
	var params json.RawMessage
	if lang != "" {
		params, _ = json.Marshal(map[string]string{"source_language": lang})
	}
	sess, err := t.Open(ctx, engine.OpenOptions{Profile: profile, Mode: contract.Duplex, Params: params, Caller: "transcribe"})
	if err != nil {
		return nil, fmt.Errorf("transcribe: %w", err)
	}
	sp, ok := sess.Spec()
	if !ok || !CanStream(&sp) {
		sess.Cancel()
		return nil, fmt.Errorf("%w: transcribe: the model picked for %q cannot stream mono pcm16", contract.ErrBadInput, profile)
	}
	rate := sp.AudioIn.Rate
	l := &Live{ctx: ctx, sess: sess, rate: rate, chunk: rate / 10 * 2, o: o, readDone: make(chan struct{}),
		texts: map[string]string{}, final: map[string]bool{}}
	sub := sess.Subscribe(queue.Reliable, 256, contract.KindText, contract.KindControl)
	sess.Start()
	go l.read(sub)
	return l, nil
}

// Rate 是模型要的采样率（Write 的 PCM 必须是这个采样率）。
func (l *Live) Rate() int { return l.rate }

// Write 送一段 16 位单声道 PCM（采样率 Rate()）。不阻塞；会话已经结束时什么也不做（结束原因由 Wait 报）。
func (l *Live) Write(pcm []byte) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed || l.sendErr != nil {
		return
	}
	l.buf = append(l.buf, pcm...)
	for len(l.buf) >= l.chunk {
		l.send(l.buf[:l.chunk])
		l.buf = l.buf[l.chunk:]
	}
	if len(l.buf) == 0 {
		l.buf = nil
	}
}

// send 调用方持有 l.mu。音频帧的 Send 不阻塞（队列满了丢旧的，Wait 时核对）。
func (l *Live) send(b []byte) {
	l.seq++
	f := contract.Frame{Kind: contract.KindAudio, Seq: l.seq, TS: int64(l.sent/2) * 1_000_000 / int64(l.rate),
		Codec: contract.CodecPCM16, Data: append([]byte(nil), b...)}
	l.sent += len(b)
	if err := l.sess.Send(l.sess.Context(), f); err != nil {
		l.sendErr = err
	}
}

// Close 声明说完了：送出剩下不满一帧的录音，关掉输入，模型随后定稿最后一句。可以重复调用。
func (l *Live) Close() {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return
	}
	if len(l.buf) > 0 && l.sendErr == nil {
		l.send(l.buf)
	}
	l.buf, l.closed = nil, true
	l.sess.CloseInput()
}

// Cancel 放弃这次识别：取消会话、关上游连接。可以重复调用，也可以在 Wait 期间调用。之后 Wait 一定报错、不交结果。
//
// 不能只看会话的结束原因：会话取消时内核关掉模型的输入，模型可能把它当成「说完了」正常定稿返回。
func (l *Live) Cancel() {
	l.cancelled.Store(true)
	l.sess.Cancel()
}

// Wait 等会话结束（先 Close），返回定稿全文。ctx 结束时取消会话并返回 ctx 的错误。
func (l *Live) Wait(ctx context.Context) (Result, error) {
	select {
	case <-l.readDone:
	case <-ctx.Done():
		l.sess.Cancel()
		<-l.readDone
		return Result{}, ctx.Err()
	}
	<-l.sess.Done()
	l.mu.Lock()
	sendErr := l.sendErr
	l.mu.Unlock()
	switch {
	case ctx.Err() != nil:
		return Result{}, ctx.Err()
	case l.cancelled.Load():
		return Result{}, context.Canceled
	case l.ctx.Err() != nil:
		return Result{}, l.ctx.Err()
	case errors.Is(l.turnErr, ErrTurn):
		return Result{}, l.turnErr
	case l.sess.Err() != nil:
		return Result{}, fmt.Errorf("transcribe: %w", l.sess.Err())
	case l.sess.InputDropped() > 0:
		return Result{}, ErrDropped
	case sendErr != nil:
		return Result{}, sendErr
	case l.turnErr != nil:
		return Result{}, l.turnErr
	}
	var b strings.Builder
	for _, id := range l.order {
		if !l.final[id] {
			return Result{}, ErrUnfinished
		}
		b.WriteString(l.texts[id])
	}
	res := Result{Text: b.String()}
	res.Usage, res.UsageReported = l.sess.Usage()
	return res, nil
}

// read 读会话输出到结束：记下每句的最新快照，文字变了就报预览。
func (l *Live) read(sub *hub.Subscription) {
	defer close(l.readDone)
	last := Partial{}
	for f := range sub.C() {
		switch {
		case f.Kind == contract.KindText && f.Codec == contract.CodecCaption:
			var c contract.Caption
			if json.Unmarshal(f.Data, &c) != nil || c.Role != contract.CaptionSource || l.final[c.ID] {
				continue // 定稿之后同一句的快照不该再来，来了也不改
			}
			if _, seen := l.texts[c.ID]; !seen {
				l.order = append(l.order, c.ID)
			}
			l.texts[c.ID], l.final[c.ID] = c.Text, c.Final
			if p := l.partial(); p != last && l.o.OnPartial != nil {
				last = p
				l.o.OnPartial(p)
			}
		case f.Kind == contract.KindText && f.Codec == contract.CodecText:
			// Duplex 识别按约定只发字幕；发了纯文本说明 driver 不守约定，报出来，不悄悄拼进去。
			if l.turnErr == nil {
				l.turnErr = errors.New("transcribe: model sent plain text in a duplex recognition session")
			}
		case f.IsControl(contract.CtlTurnEnd):
			if te, _ := contract.ParseTurnEnd(f); (te.Reason == contract.TurnError || te.Reason == contract.TurnContentFilter) && !errors.Is(l.turnErr, ErrTurn) {
				l.turnErr = fmt.Errorf("%w: %s %s %s", ErrTurn, te.Reason, te.Code, te.Message)
			}
		}
	}
	if errors.Is(sub.Err(), hub.ErrSlowConsumer) && l.turnErr == nil {
		l.turnErr = errors.New("transcribe: model output overflowed")
	}
}

func (l *Live) partial() Partial {
	var all, fin strings.Builder
	prefix := true // 定稿部分只算开头连续定稿的句子：中间还有没定稿的句子时，后面的也可能还要接上它
	for _, id := range l.order {
		all.WriteString(l.texts[id])
		if prefix && l.final[id] {
			fin.WriteString(l.texts[id])
		} else {
			prefix = false
		}
	}
	return Partial{Text: all.String(), Final: fin.String()}
}
