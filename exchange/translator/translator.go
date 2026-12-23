// Package translator 让服务替成员把原声翻成字幕，实现 exchange.Processor。
// 只用部署者列出的模型，不选备用模型，不重试。译文只交给收的人，用量只告诉说话的人。
package translator

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/engine"
	"github.com/w23x0/Vox/exchange"
	"github.com/w23x0/Vox/internal/timing"
	"github.com/w23x0/Vox/node"
	"github.com/w23x0/Vox/queue"
	"github.com/w23x0/Vox/routing"
	"github.com/w23x0/Vox/stream"
)

// Policy 限定能用哪些模型、用多少。服务方付费只允许直连模型，用户付费只允许厂商能限制
// 用途的短令牌。次数和时长按设备算，从它第一次使用起每 24 小时一轮，只记在内存里。
type Policy struct {
	Service           []string                              `json:"service"`
	Delegated         map[string]contract.TranslationTarget `json:"delegated"`
	MaxConcurrent     int                                   `json:"max_concurrent"`
	MaxSessionSeconds int                                   `json:"max_session_seconds"`
	MaxCalls          int                                   `json:"max_calls_per_device"`
	MaxAudioSeconds   int                                   `json:"max_audio_seconds_per_device"`
}

const period = 24 * time.Hour

// Usage 不含凭证、身份和正文。Reported 只表示厂商是否回报，不能由缺失推断免费。
type Usage struct {
	Model        string
	Payment      routing.Payment
	AudioSeconds float64
	Usage        contract.Usage
	Reported     bool
	Elapsed      routing.Timing // 从首帧原声到可读译文的实测耗时
}

type Translator struct {
	tenant    *engine.Tenant
	policy    Policy
	models    map[modelKey]model
	report    func(Usage)
	mu        sync.Mutex
	active    int
	used      map[string]*budget
	latencies timing.Cache[timingKey]
}

type modelKey struct {
	name    string
	payment routing.Payment
}

type model struct {
	binding engine.ProfileBinding
	driver  string
	spec    contract.Spec
	target  *contract.TranslationTarget
}

type budget struct {
	since time.Time
	calls int
	audio time.Duration
}

type timingKey struct {
	modelKey
	language string
}

func compatible(s contract.Spec) bool {
	a := s.AudioIn
	return slices.Contains(s.Modes, contract.Duplex) && a != nil && a.Codec == contract.CodecPCM16 && a.Channels == 1 &&
		a.Rate >= 8000 && a.Rate <= 192000 && s.LiveTranslate != nil && s.LiveTranslate.CanSource("")
}

// New 在接入之前检查配置。tenant 要单独给它用，免得厂商错误进了对外网关的日志。
// report 可空，可能被并发调用。
func New(tenant *engine.Tenant, p Policy, report func(Usage)) (*Translator, error) {
	if tenant == nil || p.MaxConcurrent <= 0 || p.MaxCalls <= 0 || p.MaxSessionSeconds <= 0 || p.MaxAudioSeconds <= 0 ||
		max(p.MaxSessionSeconds, p.MaxAudioSeconds) > int(period/time.Second) {
		return nil, errors.New("代译需要独立租户，以及有效的并发、单次时长（不超过一天）、次数和音频上限")
	}
	t := &Translator{tenant: tenant, policy: p, report: report, models: make(map[modelKey]model), used: make(map[string]*budget)}
	for _, name := range p.Service {
		binding, ok := tenant.BindProfile(name)
		info := binding.Info()
		if !ok || info.Spec == nil || !compatible(*info.Spec) {
			return nil, fmt.Errorf("服务方代译需要单个支持实时翻译的模型 %q", name)
		}
		t.models[modelKey{name, routing.Service}] = model{binding: binding, driver: info.Driver, spec: *info.Spec}
	}
	for name, target := range p.Delegated {
		d, err := target.Delegator()
		if err != nil {
			return nil, fmt.Errorf("模型 %q 不支持受限用户授权", name)
		}
		spec, err := d.TranslationSpec(target)
		if err != nil || !compatible(spec) {
			return nil, fmt.Errorf("代译模型 %q 的授权范围无效", name)
		}
		t.models[modelKey{name, routing.Delegated}] = model{driver: target.Driver, spec: spec, target: &target}
	}
	if len(t.models) == 0 {
		return nil, errors.New("没有获准代译的模型")
	}
	return t, nil
}

func keyOf(j exchange.Job) modelKey { return modelKey{j.Process.Model, j.Process.Payment} }

func (t *Translator) model(j exchange.Job) (model, error) {
	m, ok := t.models[keyOf(j)]
	if !ok || j.Process.Input != (routing.Info{Kind: routing.Voice}) || j.Output.Kind != routing.Captions || j.Output.Language == "" ||
		j.Process.Payment == routing.Service && !m.binding.Valid() || !m.spec.LiveTranslate.CanTarget(j.Output.Language, true) {
		return model{}, node.ErrNoRoute
	}
	return m, nil
}

// spent 取这台设备本轮的用量。调用时持有 t.mu。
func (t *Translator) spent(device string) *budget {
	b := t.used[device]
	if b == nil || time.Since(b.since) >= period {
		return &budget{since: time.Now()}
	}
	return b
}

func (t *Translator) limited(b *budget) bool {
	return t.active >= t.policy.MaxConcurrent || b.calls >= t.policy.MaxCalls || b.audio >= t.allowance()
}

func (t *Translator) allowance() time.Duration {
	return time.Duration(t.policy.MaxAudioSeconds) * time.Second
}

// Inspect 只查模型和限额，不预扣。
func (t *Translator) Inspect(j exchange.Job) (int, routing.Timing, error) {
	m, err := t.model(j)
	if err != nil {
		return 0, routing.Timing{}, err
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.limited(t.spent(j.From)) {
		err = node.ErrLimit
	}
	return m.spec.AudioIn.Rate, t.latencies[timingKey{keyOf(j), j.Output.Language}].Current(), err
}

// acquire 从握手前占一个并发名额，次数从真的开始调用时算。
func (t *Translator) acquire(device string) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.limited(t.spent(device)) {
		return node.ErrLimit
	}
	for id, b := range t.used {
		if time.Since(b.since) >= period {
			delete(t.used, id)
		}
	}
	t.active++
	return nil
}

func (t *Translator) release() {
	t.mu.Lock()
	t.active--
	t.mu.Unlock()
}

func (t *Translator) charge(device string, calls int, audio time.Duration) error {
	t.mu.Lock()
	defer t.mu.Unlock()
	b := t.spent(device)
	if b.calls+calls > t.policy.MaxCalls || b.audio+audio > t.allowance() {
		return node.ErrLimit
	}
	b.calls += calls
	b.audio += audio
	t.used[device] = b
	return nil
}

// Serve 处理一次上传。整次至多调用一次模型，收到合法的第一帧才开始。
func (t *Translator) Serve(ctx context.Context, sc *node.ServerConn, j exchange.Job, put func(context.Context, contract.Frame) error) (*contract.Usage, error) {
	m, err := t.model(j)
	if err == nil {
		err = t.acquire(j.From)
	}
	if err != nil {
		sc.Reject(err)
		return nil, err
	}
	defer t.release()
	ctx, timeout := context.WithTimeoutCause(ctx, time.Duration(t.policy.MaxSessionSeconds)*time.Second, node.ErrLimit)
	defer timeout()
	ctx, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	reply, _ := json.Marshal(exchange.UploadOffer{Audio: *m.spec.AudioIn, Target: m.target})
	wait, cancel := context.WithTimeout(ctx, 5*time.Second)
	err = sc.Welcome(wait, node.Welcome{Talk: reply})
	cancel()
	if err != nil {
		return nil, err
	}
	c := call{owner: t, job: j, model: m, src: sc.Talk(), put: put}
	return c.run(ctx, stop)
}

type call struct {
	owner *Translator
	job   exchange.Job
	model model
	src   *node.TalkConn
	put   func(context.Context, contract.Frame) error
	audio time.Duration
}

func (c *call) run(ctx context.Context, stop context.CancelCauseFunc) (*contract.Usage, error) {
	// End 之后继续监听，等上游定稿时用户也能断线取消。
	messages := make(chan node.TalkMsg)
	go func() {
		for {
			m, err := c.src.Recv(context.Background())
			if err != nil {
				stop(node.ErrClosed)
				return
			}
			select {
			case <-ctx.Done():
				return
			case messages <- m:
			}
		}
	}()
	var delegated contract.Model
	var expires time.Time
	if c.job.Process.Payment == routing.Delegated {
		var err error
		if delegated, expires, err = c.receiveGrant(ctx, messages); err != nil {
			return nil, err
		}
	}
	first, err := next(ctx, messages, 15*time.Second)
	if err != nil {
		return nil, err
	}
	if first.End {
		return nil, node.ErrOffline // 还没说话就不要了，没有产生调用
	}
	if err := c.valid(first); err != nil {
		return nil, err
	}
	if !expires.IsZero() && !time.Now().Before(expires) {
		return nil, stream.ErrExpired
	}
	if err := c.owner.charge(c.job.From, 1, 0); err != nil {
		return nil, err
	}
	started := time.Now()
	sess, err := c.open(ctx, delegated)
	if err != nil {
		return nil, node.ErrNoRoute
	}
	sub := sess.Subscribe(queue.Reliable, 64, contract.KindText)
	sess.Start()
	var clock routing.CaptionTiming
	outCtx, cancel := context.WithCancel(ctx)
	output, done := make(chan error, 1), make(chan struct{})
	go func() {
		defer close(done)
		defer sub.Close()
		output <- c.deliver(outCtx, sub.C(), started, &clock)
		if err := sub.Err(); err != nil {
			stop(node.ErrRemote)
		}
	}()
	err = c.feed(ctx, sess, first, messages, output)
	cause := context.Cause(ctx)
	cancel()
	sess.Cancel()
	<-sess.Done()
	<-done
	if cause != nil {
		err = cause
	}
	if (err == nil || err == node.ErrNoRoute) && sess.Err() != nil && !errors.Is(sess.Err(), context.Canceled) {
		err = modelError(sess.Err())
	}
	u, ok := sess.Usage()
	if c.owner.report != nil {
		c.owner.report(Usage{Model: c.job.Process.Model, Payment: c.job.Process.Payment, Elapsed: clock.Timing(), AudioSeconds: c.audio.Seconds(), Usage: u, Reported: ok})
	}
	if ok {
		return &u, err
	}
	return nil, err
}

// deliver 只交译文，不交原文。计时止于模型输出，交付成功后才供以后选路用。
func (c *call) deliver(ctx context.Context, frames <-chan contract.Frame, started time.Time, clock *routing.CaptionTiming) error {
	var sample *timing.Sample
	for f := range frames {
		if f.Codec != contract.CodecCaption {
			continue
		}
		var line contract.Caption
		d := json.NewDecoder(bytes.NewReader(f.Data))
		if d.Decode(&line) != nil || d.Decode(new(any)) != io.EOF || strings.TrimSpace(line.ID) == "" {
			return node.ErrBadRequest
		}
		if line.Role != contract.CaptionTarget {
			continue
		}
		if ctx.Err() != nil {
			return node.ErrOffline
		}
		at := time.Now()
		f.Data, _ = json.Marshal(line)
		if err := c.put(ctx, f); err != nil {
			return node.ErrOffline
		}
		if clock.Observe(line, at.Sub(started)) {
			c.owner.mu.Lock()
			sample = c.owner.latencies.Record(timingKey{keyOf(c.job), c.job.Output.Language}, sample, at, clock.Timing())
			c.owner.mu.Unlock()
		}
	}
	return nil
}

// 错误里可能带着上游响应正文、URL 和请求参数，只给对方能处理的分类。
func modelError(err error) error {
	var ue *contract.UpstreamError
	if errors.As(err, &ue) {
		return &contract.UpstreamError{Class: ue.Class, Status: ue.Status, Message: "翻译服务商拒绝或中断了本次调用"}
	}
	return fmt.Errorf("%w：代译服务中断", node.ErrNoRoute)
}

func next(ctx context.Context, messages <-chan node.TalkMsg, timeout time.Duration) (node.TalkMsg, error) {
	select {
	case <-ctx.Done():
		return node.TalkMsg{}, context.Cause(ctx)
	case <-time.After(timeout):
		return node.TalkMsg{}, node.ErrLimit
	case m := <-messages:
		return m, nil
	}
}

func (c *call) receiveGrant(ctx context.Context, messages <-chan node.TalkMsg) (contract.Model, time.Time, error) {
	deny := func() (contract.Model, time.Time, error) { return nil, time.Time{}, stream.ErrForbidden }
	m, err := next(ctx, messages, 15*time.Second)
	if err != nil {
		return nil, time.Time{}, err
	}
	g, err := exchange.ReadUploadGrant(m.JSON)
	if err != nil {
		return deny()
	}
	d, err := c.model.target.Delegator()
	if err != nil {
		return deny()
	}
	own, err := d.ImportTranslationToken(*c.model.target, g.Token)
	if err != nil {
		return deny()
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err = c.src.SendJSON(ctx, "ready"); err != nil {
		return nil, time.Time{}, node.ErrClosed
	}
	return own, g.ExpiresAt, nil
}

func (c *call) valid(m node.TalkMsg) error {
	f := m.Frame
	rate := c.model.spec.AudioIn.Rate
	if f == nil || f.Kind != contract.KindAudio || f.Codec != contract.CodecPCM16 || len(f.Data) == 0 || len(f.Data)%2 != 0 || len(f.Data) > 2*rate {
		return node.ErrBadRequest
	}
	return nil
}

func (c *call) open(ctx context.Context, delegated contract.Model) (*engine.Session, error) {
	params := map[string]string{"target_language": c.job.Output.Language}
	if c.model.spec.LiveTranslate.TextOnly {
		params["modality"] = "text"
	}
	raw, _ := json.Marshal(params)
	opt := engine.OpenOptions{Profile: c.job.Process.Model, Caller: c.job.From, Mode: contract.Duplex, Params: raw, ReliableAudio: true}
	var s *engine.Session
	var err error
	if delegated != nil {
		s, err = c.owner.tenant.OpenModel(ctx, engine.AdHocModel{Name: c.job.Process.Model, Driver: c.model.driver, Model: delegated}, opt)
	} else {
		s, err = c.model.binding.Open(ctx, opt)
	}
	if err != nil {
		return nil, err
	}
	// 配置替换也不能把说好的模型偷偷换成别的。
	info := s.Info()
	spec, ok := s.Spec()
	if !ok || !compatible(spec) || !spec.LiveTranslate.CanTarget(c.job.Output.Language, true) || info.Via != "" || info.Driver != c.model.driver ||
		info.Upstream != c.model.spec.Upstream || *spec.AudioIn != *c.model.spec.AudioIn {
		s.Cancel()
		return nil, node.ErrNoRoute
	}
	return s, nil
}

func (c *call) feed(ctx context.Context, s *engine.Session, first node.TalkMsg, messages <-chan node.TalkMsg, output <-chan error) error {
	send := func(m node.TalkMsg) error {
		if err := c.valid(m); err != nil {
			return err
		}
		d := time.Duration(len(m.Frame.Data)/2) * time.Second / time.Duration(c.model.spec.AudioIn.Rate)
		if err := c.owner.charge(c.job.From, 0, d); err != nil {
			return err
		}
		if err := s.Send(ctx, *m.Frame); err != nil {
			return node.ErrNoRoute
		}
		c.audio += d
		return nil
	}
	if err := send(first); err != nil {
		return err
	}
	ended := false
	for {
		select {
		case <-ctx.Done():
			return context.Cause(ctx)
		case err := <-output:
			if err == nil && !ended {
				err = node.ErrNoRoute
			}
			return err
		case m := <-messages:
			switch {
			case ended:
				return node.ErrBadRequest
			case m.End:
				ended = true
				s.CloseInput()
			default:
				if err := send(m); err != nil {
					return err
				}
			}
		}
	}
}
