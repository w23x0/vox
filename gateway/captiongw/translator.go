package captiongw

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/engine"
	"github.com/w23x0/Vox/internal/timing"
	"github.com/w23x0/Vox/node"
	"github.com/w23x0/Vox/queue"
	"github.com/w23x0/Vox/routing"
	"github.com/w23x0/Vox/stream"
)

// Serve 接在 nodegw.Server.Translate。先查发声者凭证、部署策略、余额和接收者，
// 通过后才能上传原声。整个连接至多 Start 一次，不探测也不重试。
func (t *Translator) Serve(ctx context.Context, sc *node.ServerConn) error {
	c := sc.Caller()
	tr, err := translationFor(c.Grant, c.ID)
	if err != nil {
		sc.Reject(err)
		return err
	}
	model, err := t.model(tr)
	if err != nil {
		sc.Reject(err)
		return err
	}
	b, err := t.acquire(c.Grant, model.spec.AudioIn.Rate)
	if err != nil {
		sc.Reject(err)
		return err
	}
	dst, err := t.server.join(ctx, sc, tr.Route, true)
	if err != nil {
		t.release(b) // 先还名额再回复，对方立刻重试不会误报额度已满
		sc.Reject(err)
		return err
	}
	defer t.release(b)
	defer sc.Close()
	defer dst.stop(node.ErrOffline)
	ctx, timeout := context.WithTimeoutCause(ctx, time.Duration(t.policy.MaxSessionSeconds)*time.Second, node.ErrLimit)
	defer timeout()
	ctx, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	unlink := context.AfterFunc(dst.ctx, func() { stop(node.ErrOffline) })
	defer unlink()
	select {
	case <-dst.ready:
	case <-ctx.Done():
		err = context.Cause(ctx)
		sc.Reject(err)
		return err
	}
	reply, _ := json.Marshal(offer{Translation: tr, Audio: *model.spec.AudioIn, Target: model.target})
	wctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	err = sc.Welcome(wctx, node.Welcome{Talk: reply})
	cancel()
	if err != nil {
		return err
	}
	tc := sc.Talk()
	call := translationCall{owner: t, tr: tr, model: model, src: tc, receiving: dst.ctx, deliver: dst.send, budget: b}
	usage, err := call.run(ctx, stop)
	if err == nil {
		dst.stop(io.EOF)
	} else {
		dst.stop(node.ErrOffline)
	}
	end, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if e := tc.SendDone(end, err, usage); err == nil {
		err = e
	}
	return err
}

type translationCall struct {
	owner     *Translator
	tr        Translation
	model     modelConfig
	src       *node.TalkConn
	receiving context.Context
	deliver   func(context.Context, contract.Frame) error
	budget    *budget
}

func (c *translationCall) run(ctx context.Context, stop context.CancelCauseFunc) (*contract.Usage, error) {
	// Read 在关闭连接时解除阻塞。End 之后继续监听，等上游定稿时用户也能断线取消。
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
	if c.tr.Payment == routing.Delegated {
		var err error
		delegated, expires, err = c.receiveGrant(ctx, messages)
		if err != nil {
			return nil, err
		}
	}
	first, err := nextInput(ctx, messages, 15*time.Second)
	if err != nil {
		return nil, err
	}
	if err = c.validate(first); err != nil {
		return nil, err
	}
	if !expires.IsZero() && !time.Now().Before(expires) {
		return nil, stream.ErrExpired
	}
	if c.receiving.Err() != nil {
		return nil, node.ErrOffline
	}
	if err := context.Cause(ctx); err != nil {
		return nil, err
	}
	started := time.Now()
	sess, err := c.open(ctx, delegated)
	if err != nil {
		return nil, node.ErrNoRoute
	}
	sub := sess.Subscribe(queue.Reliable, 64, contract.KindText)
	// 一端反压送入的音频，另一端同时消费字幕。只有本协程写此凭证的用量。
	c.budget.calls++
	start := c.budget.samples
	sess.Start()
	var clock routing.CaptionTiming
	output := make(chan error, 1)
	outCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer sub.Close()
		var sample *timing.Sample
		for f := range sub.C() {
			if f.Codec != contract.CodecCaption {
				continue
			}
			cap, err := decodeCaption(f.Data)
			if err != nil {
				output <- node.ErrBadRequest
				return
			}
			if cap.Role == contract.CaptionSource {
				continue
			}
			if cap.Role != contract.CaptionTarget {
				output <- node.ErrBadRequest
				return
			}
			if outCtx.Err() != nil || c.receiving.Err() != nil {
				output <- node.ErrOffline
				return
			}
			// 计时止于模型输出，交付成功后才供下一次协商使用。
			at := time.Now()
			f.Data, _ = json.Marshal(cap)
			if err := c.deliver(outCtx, f); err != nil {
				output <- node.ErrOffline
				return
			}
			if clock.Observe(cap, at.Sub(started)) {
				sample = c.owner.observe(c.tr, sample, at, clock.Timing())
			}
		}
		if sub.Err() != nil {
			output <- node.ErrRemote
			return
		}
		output <- nil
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
		c.owner.report(TranslationUsage{
			Profile: c.tr.Profile, Payment: c.tr.Payment, Elapsed: clock.Timing(),
			AudioSeconds: float64(c.budget.samples-start) / float64(c.model.spec.AudioIn.Rate),
			Usage:        u, UsageReported: ok,
		})
	}
	if ok {
		return &u, err
	}
	return nil, err
}

// 错误里可能携带上游响应正文、URL 和请求参数。只给调用方可操作的分类。
func modelError(err error) error {
	var ue *contract.UpstreamError
	if errors.As(err, &ue) {
		return &contract.UpstreamError{Class: ue.Class, Status: ue.Status, Message: "翻译服务商拒绝或中断了本次调用"}
	}
	return fmt.Errorf("%w：代译服务中断", node.ErrNoRoute)
}

func nextInput(ctx context.Context, messages <-chan node.TalkMsg, timeout time.Duration) (node.TalkMsg, error) {
	select {
	case <-ctx.Done():
		return node.TalkMsg{}, context.Cause(ctx)
	case <-time.After(timeout):
		return node.TalkMsg{}, node.ErrLimit
	case m := <-messages:
		return m, nil
	}
}

func (c *translationCall) receiveGrant(ctx context.Context, messages <-chan node.TalkMsg) (contract.Model, time.Time, error) {
	m, err := nextInput(ctx, messages, 15*time.Second)
	if err != nil {
		return nil, time.Time{}, err
	}
	var g grantMessage
	if len(m.JSON) > 16384 || !strictJSON(m.JSON, &g) || !validExpiry(g.ExpiresAt) {
		return nil, time.Time{}, stream.ErrForbidden
	}
	target := *c.model.target
	d, err := target.Delegator()
	if err != nil {
		return nil, time.Time{}, stream.ErrForbidden
	}
	model, err := d.ImportTranslationToken(target, g.Token)
	if err != nil {
		return nil, time.Time{}, stream.ErrForbidden
	}
	wait, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err = c.src.SendJSON(wait, "ready"); err != nil {
		return nil, time.Time{}, node.ErrClosed
	}
	return model, g.ExpiresAt, nil
}

func (c *translationCall) validate(m node.TalkMsg) error {
	f := m.Frame
	rate := c.model.spec.AudioIn.Rate
	if f == nil || f.Kind != contract.KindAudio || f.Codec != contract.CodecPCM16 || !validPCM(f.Data, rate) {
		return node.ErrBadRequest
	}
	if int64(len(f.Data)/2) > int64(c.owner.policy.MaxAudioSeconds)*int64(rate)-c.budget.samples {
		return node.ErrLimit
	}
	return nil
}

func (c *translationCall) open(ctx context.Context, delegated contract.Model) (*engine.Session, error) {
	params := translationParams(c.tr.Language, c.model.spec.LiveTranslate)
	opt := engine.OpenOptions{Profile: c.tr.Profile, Caller: c.tr.From, Mode: contract.Duplex, Params: params, ReliableAudio: true}
	var s *engine.Session
	var err error
	if c.tr.Payment == routing.Delegated {
		s, err = c.owner.tenant.OpenModel(ctx, engine.AdHocModel{Name: c.tr.Profile, Driver: c.model.driver, Model: delegated}, opt)
	} else {
		s, err = c.model.binding.Open(ctx, opt)
	}
	if err != nil {
		return nil, node.ErrNoRoute
	}
	// 配置替换也不能把已获批的模型偷偷改成备用路线。
	info := s.Info()
	spec, ok := s.Spec()
	if !ok || !compatible(spec) || !spec.LiveTranslate.CanTarget(c.tr.Language, true) || info.Via != "" || info.Driver != c.model.driver || info.Upstream != c.model.spec.Upstream || *spec.AudioIn != *c.model.spec.AudioIn {
		s.Cancel()
		return nil, node.ErrNoRoute
	}
	return s, nil
}

func (c *translationCall) feed(ctx context.Context, s *engine.Session, first node.TalkMsg, messages <-chan node.TalkMsg, output <-chan error) error {
	ended := false
	send := func(f *contract.Frame) error {
		if c.receiving.Err() != nil {
			return node.ErrOffline
		}
		if cause := context.Cause(ctx); cause != nil {
			return cause
		}
		if err := s.Send(ctx, *f); err != nil {
			return node.ErrNoRoute
		}
		c.budget.samples += int64(len(f.Data) / 2)
		return nil
	}
	if err := send(first.Frame); err != nil {
		return err
	}
	for {
		select {
		case <-ctx.Done():
			return context.Cause(ctx)
		case err := <-output:
			if err != nil {
				return err
			}
			if !ended {
				return node.ErrNoRoute
			}
			return nil
		case m := <-messages:
			if ended {
				return node.ErrBadRequest
			}
			if m.End {
				ended = true
				s.CloseInput()
				continue
			}
			if err := c.validate(m); err != nil {
				return err
			}
			if err := send(m.Frame); err != nil {
				return err
			}
		}
	}
}
