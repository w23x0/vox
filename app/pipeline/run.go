package pipeline

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/engine"
	"github.com/w23x0/Vox/hub"
	"github.com/w23x0/Vox/queue"
	"github.com/w23x0/Vox/routing"
)

const (
	maxRetries  = 5
	baseBackoff = 2 * time.Second
	stableAfter = 10 * time.Second
)

func errText(err error) string {
	if err == nil {
		return "会话被服务端结束"
	}
	return err.Error()
}

func (p *Pipeline) run(s *engine.Session) {
	defer p.close()
	err := p.runSessions(s)
	if p.ctx.Err() != nil {
		err = context.Cause(p.ctx)
	}
	p.err = err
	if err == nil || errors.Is(err, context.Canceled) {
		p.status(StateStopped, "")
	} else {
		p.status(StateError, err.Error())
	}
}

// 只有明确开启重连、且模型曾经就绪后意外断开才重试。输入和去向始终是原来那组。
func (p *Pipeline) runSessions(s *engine.Session) error {
	if s != nil {
		p.status(StateConnecting, "")
	}
	everReady, failures := false, 0
	for {
		start := time.Now()
		ready, disconnected, err := p.stream(s)
		everReady = everReady || ready
		if !disconnected || !p.reconnect || !everReady || p.ctx.Err() != nil {
			return err
		}
		if time.Since(start) >= stableAfter {
			failures = 0
		}
		failures++
		if failures > maxRetries {
			return err
		}
		p.status(StateReconnecting, errText(err))
		if failures > 1 {
			if err := p.backoff(baseBackoff << (failures - 1)); err != nil {
				return err
			}
		}
		prev := s.Info()
		s, err = p.open()
		if err != nil {
			return err
		}
		next := s.Info()
		if next.Tenant != prev.Tenant || next.Profile != prev.Profile || next.Driver != prev.Driver || next.Upstream != prev.Upstream || next.Via != prev.Via {
			discardSession(s)
			return errors.New("pipeline: model or channel changed during reconnect")
		}
	}
}

func (p *Pipeline) backoff(d time.Duration) error {
	wait := time.After(d)
	for {
		select {
		case <-p.ctx.Done():
			return context.Cause(p.ctx)
		case <-p.audioKick:
			p.checkAudio(false)
		case <-p.audioDeadline:
			return p.errAudioLost()
		case <-wait:
			return nil
		}
	}
}

// stream 消费直通输入或底座的订阅。收到 EOF 后仍读完所有输出，再报告结束。
func (p *Pipeline) stream(s *engine.Session) (ready, disconnected bool, err error) {
	audio := p.frames
	var other <-chan contract.Frame
	var sent <-chan error
	var sound, control *hub.Subscription
	inputClosed := false
	if s != nil {
		audio = nil
		// 先订阅后 Start。只要字幕时不订阅声音，未选的模型输出不交给任何去向。
		if p.want&routing.Voice != 0 {
			policy := queue.Reliable
			if p.realtime {
				policy = queue.Realtime
			}
			sound = s.Subscribe(policy, 256, contract.KindAudio)
			defer sound.Close()
			audio = sound.C()
		}
		kinds := []contract.Kind{contract.KindControl}
		if p.want&routing.Captions != 0 {
			kinds = append(kinds, contract.KindText)
		}
		control = s.Subscribe(queue.Reliable, 1024, kinds...)
		defer control.Close()
		other = control.C()
		s.Start()
		// 可靠输入会反压，必须与读输出并行。
		done := make(chan error, 1)
		sent = done
		go func() { done <- p.send(s) }()
		defer func() {
			s.Cancel()
			if sent != nil {
				<-sent
			}
			<-s.Done()
		}()
	}
	p.checkAudio(false)
	// 有些双向模型不握手，第一帧有效输出也说明会话已经就绪。
	markReady := func() {
		if !ready && p.audioErr == nil {
			p.status(StateRunning, "")
		}
		ready = true
	}
	if s == nil {
		markReady()
	}
	for audio != nil || other != nil {
		select {
		case <-p.ctx.Done():
			return ready, false, context.Cause(p.ctx)
		case <-p.audioKick:
			p.checkAudio(ready)
		case <-p.audioDeadline:
			return ready, false, p.errAudioLost()
		case why := <-p.allPeersDown:
			return ready, false, fmt.Errorf("对配对的节点说话都断了：%s", why)
		case sendErr := <-sent:
			sent = nil
			if sendErr == nil {
				inputClosed = true
				s.CloseInput()
			} else if s.Context().Err() == nil {
				return ready, false, sendErr
			}
		case f, ok := <-audio:
			if !ok {
				if sound != nil && sound.Err() != nil {
					return ready, false, sound.Err()
				}
				audio = nil
				continue
			}
			markReady()
			if err := p.deliver(f); err != nil {
				return ready, false, err
			}
		case f, ok := <-other:
			if !ok {
				if control.Err() != nil {
					return ready, false, control.Err()
				}
				other = nil
				continue
			}
			switch {
			case f.IsControl(contract.CtlReady):
				markReady()
			case f.Kind == contract.KindText:
				markReady()
				if err := p.deliver(f); err != nil {
					return ready, false, err
				}
			}
		}
	}
	if s == nil {
		return ready, false, nil
	}
	<-s.Done()
	if s.Err() != nil {
		return ready, !inputClosed, s.Err()
	}
	if !inputClosed {
		return ready, true, errors.New("会话被服务端结束")
	}
	return ready, false, nil
}

func (p *Pipeline) send(s *engine.Session) error {
	ctx := s.Context()
	// 程序暂停时给 VAD 留下静音。有限输入只发送原有数据。
	var tick <-chan time.Time
	var silence []byte
	if p.realtime {
		t := time.NewTicker(20 * time.Millisecond)
		defer t.Stop()
		tick, silence = t.C, make([]byte, p.inRate/50*2)
	}
	lastAudio := time.Now()
	for {
		var f contract.Frame
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-tick:
			if time.Since(lastAudio) <= 200*time.Millisecond {
				continue
			}
			f = contract.Frame{Kind: contract.KindAudio, Codec: contract.CodecPCM16, Data: silence}
		case pcm, ok := <-p.frames:
			if !ok {
				return nil
			}
			if !pcmFrame(pcm) {
				return errors.New("pipeline: expected pcm16 input")
			}
			f = pcm
			lastAudio = time.Now()
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err := s.Send(ctx, f); err != nil {
			return err
		}
	}
}
