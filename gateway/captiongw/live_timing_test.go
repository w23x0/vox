package captiongw_test

import (
	"errors"
	"io"
	"testing"
	"time"

	"github.com/w23x0/Vox/engine"
	"github.com/w23x0/Vox/gateway/captiongw"
	"github.com/w23x0/Vox/gateway/flowgw"
	"github.com/w23x0/Vox/node"
	"github.com/w23x0/Vox/routing"
	"github.com/w23x0/Vox/stream"
)

func (f *fixture) liveTranslator(ten *engine.Tenant) (*captiongw.Translator, <-chan captiongw.TranslationUsage) {
	f.t.Helper()
	usages := make(chan captiongw.TranslationUsage, 8)
	server := new(captiongw.Server)
	tr, err := captiongw.NewTranslator(server, ten, servicePolicy(), func(u captiongw.TranslationUsage) { usages <- u })
	if err != nil {
		f.t.Fatal(err)
	}
	f.srv.Translate = tr.Serve
	f.srv.Caption = server.Receive
	return tr, usages
}

func (f *fixture) livePermit() flowgw.Permit {
	return flowgw.Permit{
		Topic:   flowgw.Topic{Source: routing.Source{Session: f.route.Session, Origin: f.route.From, Track: "speech"}, Info: routing.Info{Kind: routing.Captions, Language: f.route.Language}},
		Process: &flowgw.Transform{Input: routing.Info{Kind: routing.Voice}, Model: "live", Payment: routing.Service},
	}
}

func TestLiveTranslationTiming(t *testing.T) {
	for _, mode := range []string{"normal", "reject"} {
		t.Run(mode, func(t *testing.T) {
			f := setup(t)
			tr, usages := f.liveTranslator(fakeTenant(t, mode))
			p := f.livePermit()
			inspect := func() routing.Timing {
				t.Helper()
				got, limited, err := tr.Inspect(p, stream.TokenID{})
				if err != nil || limited {
					t.Fatal(got, limited, err)
				}
				return got
			}
			o, opt := f.translation(routing.Service)
			b := f.open(f.b, f.issue(f.route, f.b))
			a := f.start(o, opt)
			if inspect() != (routing.Timing{}) {
				t.Fatal("握手不应算成首条译文")
			}
			if err := a.Send(f.ctx, []byte{1, 2}); err != nil {
				t.Fatal(err)
			}
			if c, err := b.Recv(f.ctx); err != nil || c.Final {
				t.Fatal(c, err)
			}
			// 接收和服务端写完成在不同协程，等写方结束这一次交付。
			end := time.Now().Add(time.Second)
			live := inspect()
			for !live.First.Known() && time.Now().Before(end) {
				time.Sleep(time.Millisecond)
				live = inspect()
			}
			if live.First.Basis != routing.Measured || live.Final.Known() || len(usages) != 0 {
				t.Fatal("未能取得本次预览耗时，或会话提前结算", live)
			}
			checkLiveChoice(t, f, live)
			if err := a.End(f.ctx); err != nil {
				t.Fatal(err)
			}
			if mode == "normal" {
				if c, err := b.Recv(f.ctx); err != nil || !c.Final {
					t.Fatal(c, err)
				}
				f.expectEnd(b, io.EOF)
			} else {
				f.expectEnd(b, node.ErrOffline)
			}
			if _, err := a.Wait(f.ctx); (err == nil) != (mode == "normal") {
				t.Fatal(err)
			}
			u := <-usages
			got := inspect()
			if !got.Valid() || got.First != live.First || got.Final.Known() != (mode == "normal") || got != u.Elapsed {
				t.Fatal("会话结束时应保留已交付样本", live, got, u)
			}
		})
	}
}

func TestReplaceAfterWelcome(t *testing.T) {
	f := setup(t)
	ten := fakeTenant(t, "normal")
	tr, usages := f.liveTranslator(ten)
	o, opt := f.translation(routing.Service)
	b := f.open(f.b, f.issue(f.route, f.b))
	a := f.start(o, opt)
	if err := ten.Replace(map[string]engine.Profile{"live": {Driver: "captiongw-test", Config: []byte(`"reject"`)}}); err != nil {
		t.Fatal(err)
	}
	if err := a.Send(f.ctx, []byte{1, 2}); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Wait(f.ctx); !errors.Is(err, node.ErrNoRoute) {
		t.Fatal("不应启动替换后的同名模型", err)
	}
	f.expectEnd(b, node.ErrOffline)
	a.Close()
	b.Close()
	f.drained()
	if len(ten.Sessions()) != 0 || len(usages) != 0 {
		t.Fatal("调用或结算了未批准的模型")
	}
	if got, _, err := tr.Inspect(f.livePermit(), stream.TokenID{}); !errors.Is(err, node.ErrNoRoute) || got != (routing.Timing{}) {
		t.Fatal("失效配置仍在参与协商", got, err)
	}
	newTr, _ := f.liveTranslator(ten)
	if got, limited, err := newTr.Inspect(f.livePermit(), stream.TokenID{}); err != nil || limited || got != (routing.Timing{}) {
		t.Fatal("新配置应独立参与协商", got, limited, err)
	}
}

// 服务端的实际分段和上下行各算一次，候选失去额度时不能凭耗时获选。
func checkLiveChoice(t *testing.T, f *fixture, live routing.Timing) {
	t.Helper()
	offer := f.supply("speech").Offer
	offer.Channels = []captiongw.Channel{{ID: "upload", Peer: f.srv.Identity.ID(), Kind: routing.Voice, Delay: known(25)}}
	need := f.need()
	need.Channels[0].Delay = known(30)
	need.Inputs = []routing.Input{f.received(offer.Input.Source, 20)}
	need.Models = []captiongw.Local{local(int(live.First.Duration/time.Millisecond) + 50)}
	proposal := captiongw.Proposal{
		Pair:  captiongw.Pair{Session: f.route.Session, From: f.route.From, To: f.route.To},
		Offer: offer, Need: need,
		Service: captiongw.Service{ID: f.srv.Identity.ID(), Receiving: true, Access: make(map[string]captiongw.Access)},
	}
	choose := func(elapsed routing.Timing, limited bool) routing.Assessment {
		t.Helper()
		proposal.Service.Access["upload"] = captiongw.Access{Profile: "live", Payment: routing.Service, Elapsed: elapsed, AtLimit: limited}
		d, err := proposal.Decision()
		if err != nil || d.Index < 0 {
			t.Fatal(err, d)
		}
		return d.Paths[d.Index]
	}
	if before := choose(routing.Timing{}, false); before.Input.ID != "received" {
		t.Fatal("缺少处理耗时却以零参与比较", before)
	}
	path := choose(live, false)
	if path.Input.ID != "speech" || path.Timing.First.Basis != routing.Estimated ||
		path.Timing.First.Duration != live.First.Duration+55*time.Millisecond || path.Timing.Final.Known() {
		t.Fatal("上行、首条实测、下行的相加结果不符", path)
	}
	if limited := choose(live, true); limited.Input.ID != "received" {
		t.Fatal("耗时绕过了额度检查", limited)
	}
}
