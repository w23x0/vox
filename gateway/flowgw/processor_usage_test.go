package flowgw_test

import (
	"context"
	"errors"
	"reflect"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/gateway/flowgw"
	"github.com/w23x0/Vox/node"
	"github.com/w23x0/Vox/routing"
	"github.com/w23x0/Vox/stream"
)

// 首帧后有预览和实际用量。模型名额已占满，后来的需求只能共享。
type usageProcessor struct {
	calls   atomic.Int32
	revoked atomic.Bool
	usage   contract.Usage
	final   error
	wait    <-chan struct{}
}

func (p *usageProcessor) Inspect(flowgw.Permit, stream.TokenID) (routing.Timing, bool, error) {
	if p.revoked.Load() {
		return routing.Timing{}, false, node.ErrNoRoute
	}
	return routing.Timing{}, p.calls.Load() != 0, nil
}

func (p *usageProcessor) ServeFlow(ctx context.Context, sc *node.ServerConn, _ flowgw.Permit, put func(context.Context, contract.Frame) error) (*contract.Usage, error) {
	p.calls.Add(1)
	if err := sc.Welcome(ctx, node.Welcome{}); err != nil {
		return nil, err
	}
	tc := sc.Talk()
	m, err := tc.Recv(ctx)
	if err != nil || m.Frame == nil {
		return nil, node.ErrBadRequest
	}
	preview := contract.Frame{Kind: contract.KindText, Codec: contract.CodecCaption, Data: []byte(`{"role":"target","id":"1","text":"Hi"}`)}
	if err := put(ctx, preview); err != nil {
		return &p.usage, err
	}
	// 第二帧超额，或输入结束时模型返回结果。撤权时 Recv 只返回 ctx.Err()。
	m, err = tc.Recv(ctx)
	if err == nil {
		if m.End {
			err = p.final
		} else {
			err = node.ErrLimit
		}
	}
	if p.wait != nil {
		<-p.wait
	}
	return &p.usage, err
}

// 直接读节点消息，避免 Link.Recv 把 Done 中意外附带的 usage 隐去。
func (f *setup) rawFlow(c stream.Conn, who *stream.Identity, token *stream.Token) *node.TalkConn {
	f.t.Helper()
	call, err := node.Open(f.ctx, c, opts(who, token), node.Request{Op: node.OpFlow})
	f.must(err)
	f.t.Cleanup(func() { call.Close() })
	return call.Talk()
}

func (f *setup) flowDone(tc *node.TalkConn, want error, usage *contract.Usage) {
	f.t.Helper()
	m, err := tc.Recv(f.ctx)
	f.must(err)
	if !m.Done || !reflect.DeepEqual(m.Usage, usage) {
		f.t.Fatalf("want Done with usage %+v, got %+v", usage, m)
	}
	if !errors.Is(m.Err, want) && !reflect.DeepEqual(m.Err, want) {
		f.t.Fatalf("want %v, got %v", want, m.Err)
	}
	if extra, err := tc.Recv(f.ctx); !errors.Is(err, stream.ErrConnClosed) {
		f.t.Fatalf("after Done: %+v, %v", extra, err)
	}
}

type meteredFlow struct {
	*setup
	processor *usageProcessor
	output    flowgw.Topic
	supply    flowgw.Supply
	pub, sub  *stream.Token
	up, down  *node.TalkConn
	writer    *pausedWriter
	id        string
}

func startMeteredFlow(t *testing.T, p *usageProcessor) *meteredFlow {
	t.Helper()
	f := newSetup(t)
	p.usage = contract.Usage{Requests: 1, InputAudioSeconds: 0.25, OutputTokens: 7}
	f.broker.Processor = p
	topic := f.topic(routing.Info{Kind: routing.Captions, Language: "en"})
	voice := routing.Info{Kind: routing.Voice}
	pub := f.issue(flowgw.Permit{Topic: topic, Channel: "up", Audience: []string{f.b.ID(), f.c.ID()},
		Process: &flowgw.Transform{Input: voice, Model: "live", Payment: routing.Service}}, f.a)
	offer := f.offer(flowgw.Topic{Source: topic.Source, Info: voice}, pub)
	sub := f.issue(flowgw.Permit{Topic: topic, Channel: "down"}, f.b)
	client, writer := f.slowConn()
	down := f.rawFlow(client, f.b, sub)
	e := f.agree(f.a, f.b, f.request(topic, f.b), offer)
	up := f.rawFlow(f.dial(), f.a, pub)
	f.must(up.SendFrame(f.ctx, contract.Frame{Kind: contract.KindAudio, Codec: contract.CodecPCM16, Data: []byte{1, 2}}))
	if m, err := down.Recv(f.ctx); err != nil || m.Frame == nil || m.Frame.Codec != contract.CodecCaption {
		t.Fatalf("preview: %+v, %v", m, err)
	}
	return &meteredFlow{setup: f, processor: p, output: topic, supply: offer, pub: pub, sub: sub, up: up, down: down, writer: writer, id: e.ID}
}

func (f *meteredFlow) share() (*node.TalkConn, string) {
	f.t.Helper()
	token := f.issue(flowgw.Permit{Topic: f.output, Channel: "down"}, f.c)
	c := f.rawFlow(f.dial(), f.c, token)
	other := f.agree(f.a, f.c, f.request(f.output, f.c), f.supply)
	if !other.Shared || f.processor.calls.Load() != 1 {
		f.t.Fatal("expected a single shared call")
	}
	return c, other.ID
}

func TestSharedProcessorFailureUsage(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
	}{
		{"limit", node.ErrLimit},
		{"model", &contract.UpstreamError{Class: contract.UpstreamRateLimit, Status: 429, Message: "代译服务中断"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				f := startMeteredFlow(t, &usageProcessor{final: tc.err})
				c, other := f.share()
				// 同一对成员、同名通道上的另一项需求仍应能正常结束。
				text := f.topic(routing.Info{Kind: routing.Text})
				pub := f.publisher(text, f.b)
				down, _ := f.reader(text, f.b)
				independent := f.agree(f.a, f.b, f.request(text, f.b), f.offer(text, pub))
				up := f.open(f.a, pub)

				resume := f.writer.pause(t)
				start := time.Now()
				if tc.err == node.ErrLimit {
					f.must(f.up.SendFrame(f.ctx, contract.Frame{Kind: contract.KindAudio, Codec: contract.CodecPCM16, Data: []byte{3, 4}}))
				} else {
					f.must(f.up.SendEnd(f.ctx))
				}
				f.flowDone(f.up, tc.err, &f.processor.usage)
				f.flowDone(c, node.ErrOffline, nil)
				if time.Since(start) != 0 {
					t.Fatal("blocked on the slow listener")
				}
				resume()
				f.flowDone(f.down, node.ErrOffline, nil)
				ids := map[string]bool{f.id: true, other: true}
				for range 2 {
					e := f.next(f.a, flowgw.Ended)
					if !ids[e.ID] || e.Reason != "offline" {
						t.Fatal(e)
					}
					delete(ids, e.ID)
				}
				for who, id := range map[*stream.Identity]string{f.b: f.id, f.c: other} {
					if e := f.next(who, flowgw.Ended); e.ID != id || e.Reason != "offline" {
						t.Fatal(e)
					}
				}
				f.must(up.Send(f.ctx, contract.Text("still live")))
				f.must(up.End(f.ctx))
				f.check(down, contract.Text("still live"))
				f.end(down)
				f.end(up)
				f.ended(f.b, independent.ID, "finished")
			})
		})
	}
}

func TestProcessorUsageOnRevoke(t *testing.T) {
	for _, stage := range []string{"receiving", "writing-done"} {
		for _, side := range []string{"up", "down"} {
			t.Run(stage+"/"+side, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					f := startMeteredFlow(t, new(usageProcessor))
					resume := f.writer.pause(t)
					if stage == "writing-done" {
						f.must(f.up.SendEnd(f.ctx))
						synctest.Wait()
					}
					token, wantUp, wantDown := f.pub, stream.ErrRevoked, node.ErrOffline
					if side == "down" {
						token, wantUp, wantDown = f.sub, node.ErrOffline, stream.ErrRevoked
					}
					f.rev.Revoke(token.IDs()[0], token.NotAfter())
					if n := f.srv.Recheck(); n != 1 {
						t.Fatal(n)
					}
					synctest.Wait()
					resume()
					f.flowDone(f.up, wantUp, &f.processor.usage)
					f.flowDone(f.down, wantDown, nil)
					f.ended(f.b, f.id, "offline")
				})
			})
		}
	}
}

func TestSharedProcessorUsageAfterOneDownlinkCloses(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := startMeteredFlow(t, new(usageProcessor))
		c, other := f.share()
		f.must(c.Close())
		f.ended(f.c, other, "offline")
		f.must(f.up.SendEnd(f.ctx))
		f.flowDone(f.down, nil, nil)
		f.flowDone(f.up, nil, &f.processor.usage)
		f.ended(f.b, f.id, "finished")
	})
}

func TestProcessorRevokeBeforeFinalUsage(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		wait, finish := context.WithCancel(t.Context())
		defer finish()
		f := startMeteredFlow(t, &usageProcessor{wait: wait.Done()})
		f.rev.Revoke(f.pub.IDs()[0], f.pub.NotAfter())
		if n := f.srv.Recheck(); n != 1 {
			t.Fatal(n)
		}
		// 撤权立即停止下行和协商，只有发布者需要等处理器交回最终用量。
		f.flowDone(f.down, node.ErrOffline, nil)
		f.ended(f.b, f.id, "offline")
		finish()
		f.flowDone(f.up, stream.ErrRevoked, &f.processor.usage)
	})
}

func TestSharedProcessorLimitSurvivesControlDisconnect(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		wait, finish := context.WithCancel(t.Context())
		defer finish()
		f := startMeteredFlow(t, &usageProcessor{wait: wait.Done()})
		c, other := f.share()
		f.must(f.member(f.b).Close())
		f.flowDone(f.down, node.ErrOffline, nil)
		if e := f.next(f.a, flowgw.Ended); e.ID != f.id || e.Reason != "offline" {
			t.Fatal(e)
		}
		// C 仍在，第二帧用尽额度。等待用量时最后一个需求也撤回。
		f.must(f.up.SendFrame(f.ctx, contract.Frame{Kind: contract.KindAudio, Codec: contract.CodecPCM16, Data: []byte{3, 4}}))
		synctest.Wait()
		f.must(f.member(f.c).Cancel(f.ctx, other))
		f.ended(f.c, other, "cancelled")
		f.flowDone(c, node.ErrOffline, nil)
		synctest.Wait()
		finish()
		f.flowDone(f.up, node.ErrLimit, &f.processor.usage)
	})
}

func TestSharedProcessorRecheckedAtActivation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := startMeteredFlow(t, &usageProcessor{})
		token := f.issue(flowgw.Permit{Topic: f.output, Channel: "down"}, f.c)
		c := f.rawFlow(f.dial(), f.c, token)
		id := f.propose(f.a, f.c, f.request(f.output, f.c), f.supply)
		// 提案后处理配置失效。旧成员有权继续，不应把新接收者接进旧调用。
		f.processor.revoked.Store(true)
		f.must(f.member(f.a).Accept(f.ctx, id))
		f.must(f.member(f.c).Accept(f.ctx, id))
		for _, who := range []*stream.Identity{f.a, f.c} {
			if e := f.next(who, flowgw.Ended); e.ID != id || e.Reason != "unavailable" {
				t.Fatal(e)
			}
		}
		f.flowDone(c, node.ErrOffline, nil)
		f.must(f.up.SendEnd(f.ctx))
		f.flowDone(f.down, nil, nil)
		f.flowDone(f.up, nil, &f.processor.usage)
	})
}
