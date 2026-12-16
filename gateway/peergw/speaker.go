package peergw

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/engine"
	"github.com/w23x0/Vox/node"
	"github.com/w23x0/Vox/queue"
	"github.com/w23x0/Vox/stream"
)

// SpeakOptions 是起点这一侧的配置。
type SpeakOptions struct {
	// Identity 是本机的机器身份；Token 是终点签给本机的 talk 凭证（vt1.…，地址是对方的节点地址）。
	Identity *stream.Identity
	Token    string
	// Tenant / Profile：本机自己调的模型。不是 Relay 时必填。
	Tenant  *engine.Tenant
	Profile string
	// Source 是本机说的语种；空 = 让模型自动识别。
	Source string
	// Relay：本机已经在调模型（比如流水线还开着本机要用结果的输出），这次 talk 只把那边的字幕转过去，
	// 不另开会话，不看 Tenant / Profile / Source。Send 只转文字帧，别的帧丢掉；
	// 字幕的语种是本机那个会话的，不按对方要的语种。
	Relay bool
}

// Speaker 是起点这一侧的一次 talk。
type Speaker struct {
	// Viewer 是终点的机器 ID（握手时对方已证明自己就是凭证里那个节点）。
	Viewer string
	// AudioIn 是本机模型要的音频格式；nil = 模型没声明，或是 Relay。
	AudioIn *contract.AudioFormat

	io   context.Context // 收发用：不随 ctx 取消（WebSocket 在 ctx 取消时直接关连接）
	tc   *node.TalkConn
	sess *engine.Session // 本机的会话；nil = Relay
	out  chan contract.Frame

	relayDone chan struct{} // Relay：本机说完时关闭
	endOnce   sync.Once

	stopCtx func() bool
	mu      sync.Mutex
	usage   *contract.Usage
	err     error
}

// Speak 在 conn 上连终点，准备好本机的模型（Relay 时不用），然后返回。ctx 是整次 talk 的生命周期。
//
// 返回之后：Send 送输入，原样交给本机模型，语音不交给对端；Relay 时送的是已有的字幕帧，直接转给对方。
// End 声明说完了。Frames 是本机会话的全部输出（Relay 时没有内容），必须读到它关闭；
// 之后 Result 给出结束原因和用量。失败时 conn 已关闭。
func Speak(ctx context.Context, conn stream.Conn, o SpeakOptions) (*Speaker, error) {
	if !o.Relay {
		var err error
		switch {
		case o.Profile == "":
			err = ErrNoModel
		case o.Tenant == nil:
			err = errors.New("peergw: 没有租户")
		default:
			if _, ok := o.Tenant.Profile(o.Profile); !ok {
				err = fmt.Errorf("%w：%q", engine.ErrUnknownProfile, o.Profile)
			}
		}
		if err != nil {
			conn.Close()
			return nil, err
		}
	}
	params, _ := json.Marshal(hello{Model: true})
	call, err := node.Open(ctx, conn, node.DialOptions{Identity: o.Identity, Token: o.Token}, node.Request{Op: node.OpTalk, Params: params})
	if err != nil {
		return nil, err
	}
	tok, _ := stream.ParseToken(o.Token) // node.Open 已经解析过
	s := &Speaker{
		Viewer: stream.EncodeID(tok.Addr().Owner), io: context.WithoutCancel(ctx),
		tc: call.Talk(), out: make(chan contract.Frame, 64),
	}
	s.stopCtx = context.AfterFunc(ctx, func() { s.tc.Close() })
	var of offer
	err = strict(call.Welcome.Talk, &of)
	if err == nil {
		reason := "本机调用"
		if o.Relay {
			reason = "转发已有结果"
		}
		err = s.tc.SendJSON(s.io, start{T: typeStart, Decision: decision{Route: routeSelf, Reason: reason}})
	}
	if err == nil {
		if o.Relay {
			s.relay()
		} else {
			err = s.call(ctx, o, of.Target)
		}
	}
	if err != nil {
		s.finish(err, nil)
		return nil, err
	}
	return s, nil
}

// finish 告诉对方结束的原因和用量，然后断开。
func (s *Speaker) finish(err error, u *contract.Usage) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	_ = s.tc.SendDone(ctx, err, u)
	cancel()
	s.stopCtx()
	s.tc.Close()
}

// watch 等对方停止接收或断开，返回原因。终点不该发别的，收到就是旧版的代调消息，按协议错误结束。
// over 关闭表示本机已经说完，之后的断开和对方的回应都不算错。
func (s *Speaker) watch(over <-chan struct{}) error {
	m, err := s.tc.Recv(s.io)
	select {
	case <-over:
		return nil
	default:
	}
	switch {
	case err != nil:
		return fmt.Errorf("%w：%v", node.ErrClosed, err)
	case m.Done:
		return errOr(m.Err, errors.New("peergw: 对方停止了接收"))
	}
	return fmt.Errorf("%w：终点只收字幕，不该发来别的消息", ErrProtocol)
}

// call：本机开会话，输出给 Frames，其中的文字再发给对方。
func (s *Speaker) call(ctx context.Context, o SpeakOptions, target string) error {
	sess, err := o.Tenant.Open(ctx, engine.OpenOptions{
		Profile: o.Profile, Mode: contract.Duplex, Params: callParams(target, o.Source), Caller: "peer/" + s.Viewer,
	})
	if err != nil {
		return err
	}
	s.sess = sess
	if spec, ok := sess.Spec(); ok {
		s.AudioIn = spec.AudioIn
	}
	audio := sess.Subscribe(queue.Realtime, 50, contract.KindAudio).C()
	reliable := sess.Subscribe(queue.Reliable, 512, contract.KindText, contract.KindImage, contract.KindControl)
	other := reliable.C()
	sess.Start()
	go func() {
		if err := s.watch(sess.Done()); err != nil {
			s.setErr(err)
			sess.Cancel()
		}
	}()
	go func() {
		defer close(s.out)
		for audio != nil || other != nil {
			var f contract.Frame
			var ok bool
			select {
			case f, ok = <-audio:
				if !ok {
					audio = nil
					continue
				}
			case f, ok = <-other:
				if !ok {
					other = nil
					if err := reliable.Err(); err != nil {
						s.setErr(err)
						sess.Cancel()
					}
					continue
				}
				if f.Kind == contract.KindText {
					if err := s.tc.SendFrame(s.io, f); err != nil {
						s.setErr(fmt.Errorf("发送字幕失败: %w", err))
						sess.Cancel()
					}
				}
			}
			s.out <- f
		}
		<-sess.Done()
		if u, ok := sess.Usage(); ok {
			s.mu.Lock()
			s.usage = &u
			s.mu.Unlock()
		}
		s.setErr(sess.Err())
		u, err := s.Result()
		s.finish(err, u)
	}()
	return nil
}

// relay：不开会话，Send 进来的文字帧原样发给对方；对方结束或断开时 Frames 关闭。
func (s *Speaker) relay() {
	s.relayDone = make(chan struct{})
	go func() {
		defer close(s.out)
		if err := s.watch(s.relayDone); err != nil {
			s.setErr(err)
			s.finish(err, nil)
		}
		s.stopCtx()
	}()
}

// setErr 记下第一个结束原因。
func (s *Speaker) setErr(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err == nil {
		s.err = err
	}
}

// Send 送一帧输入给本机模型；Relay 时把本机已有的字幕帧转给对方。
func (s *Speaker) Send(ctx context.Context, f contract.Frame) error {
	if s.sess != nil {
		return s.sess.Send(ctx, f)
	}
	if f.Kind != contract.KindText {
		return nil
	}
	return s.tc.SendFrame(ctx, f)
}

// End 声明说完了。
func (s *Speaker) End(ctx context.Context) error {
	if s.sess != nil {
		s.sess.CloseInput()
		return nil
	}
	var err error
	s.endOnce.Do(func() {
		close(s.relayDone)
		err = s.tc.SendDone(ctx, nil, nil)
		s.tc.Close()
	})
	return err
}

// Frames 是本机会话的输出，talk 结束时关闭。
func (s *Speaker) Frames() <-chan contract.Frame { return s.out }

// Result 返回结束原因和本机模型的用量（Relay 没有用量）。Frames 关闭后才有意义。
func (s *Speaker) Result() (*contract.Usage, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.usage, s.err
}

// Close 立即结束。
func (s *Speaker) Close() {
	if s.sess != nil {
		s.sess.Cancel()
	}
	s.tc.Close()
}

// callParams 是调本机模型的参数：译成终点要的语种，源语种按 SpeakOptions.Source。
func callParams(target, source string) json.RawMessage {
	m := map[string]string{}
	if target != "" {
		m["target_language"] = target
	}
	if source != "" {
		m["source_language"] = source
	}
	if len(m) == 0 {
		return nil
	}
	b, _ := json.Marshal(m)
	return b
}
