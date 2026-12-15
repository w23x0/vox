package captiongw_test

import (
	"context"
	"errors"
	"net"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/pion/webrtc/v4"

	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/gateway/captiongw"
	"github.com/w23x0/Vox/gateway/nodegw"
	"github.com/w23x0/Vox/gateway/peergw"
	"github.com/w23x0/Vox/node"
	"github.com/w23x0/Vox/routing"
	"github.com/w23x0/Vox/stream"
	"github.com/w23x0/Vox/stream/streamrtc"
)

func (f *fixture) signal(id *stream.Identity) string {
	f.t.Helper()
	s := f.srv.Identity
	tok, err := stream.Issue(s, stream.NodeAddr(s.PublicKey()), stream.Caveats{Holder: id.PublicKey(), Rights: stream.RightSignal, NotAfter: time.Now().Add(time.Hour)})
	if err != nil {
		f.t.Fatal(err)
	}
	return tok.String()
}

func existing(source routing.Source) <-chan captiongw.Snapshot {
	ch := make(chan captiongw.Snapshot, 2)
	for _, final := range []bool{false, true} {
		ch <- captiongw.Snapshot{Source: source, Language: "en", Caption: contract.Caption{Role: contract.CaptionTarget, ID: "prior", Text: "ok", Final: final}}
	}
	close(ch)
	return ch
}

// 服务器只协商和牵线。A 发往 B 本机的独立节点入口，B 的收端走本机内存管道。
// WebRTC 仅用回环候选，不接公网 STUN 或 TURN。
func TestAssistedDirectAndFailedDirect(t *testing.T) {
	f := setup(t)
	f.planning(false, nil, servicePolicy())
	rv := node.NewRendezvous(node.AcceptOptions{Identity: f.srv.Identity, Revoked: f.rev.Revoked})
	signal := httptest.NewServer(nodegw.SignalHandler(rv))
	defer signal.Close()
	url := "ws" + strings.TrimPrefix(signal.URL, "http") + nodegw.SignalPath
	cfg := streamrtc.Config{Settings: func(s *webrtc.SettingEngine) {
		s.SetIncludeLoopbackCandidate(true)
		s.SetIPFilter(func(ip net.IP) bool { return ip.IsLoopback() })
	}}
	aSignal, bSignal := f.signal(f.a), f.signal(f.b)
	// 牵线凭证只能用来协助连通，既不能作为 plan 也不能作为数据权限。
	tok, _ := stream.ParseToken(aSignal)
	if _, err := f.raw(f.a, tok, node.Request{Op: node.OpCaption}); !errors.Is(err, stream.ErrForbidden) {
		t.Fatal(err)
	}
	if _, err := f.raw(f.a, tok, node.Request{Op: node.OpPlan}); !errors.Is(err, stream.ErrForbidden) {
		t.Fatal(err)
	}
	// B 尚未上线，直连不通。只有协商服务时无法代发字幕。
	if _, err := peergw.DialRendezvous(f.ctx, url, aSignal, f.a, f.b.ID(), cfg); !errors.Is(err, node.ErrOffline) {
		t.Fatalf("not online: %v", err)
	}
	need := f.need()
	need.Channels = append(need.Channels, captiongw.Channel{ID: "rtc", Peer: f.a.ID(), Kind: routing.Captions})
	supply := f.supply("track1")
	supply.Offer.Input.Info = routing.Info{Kind: routing.Captions, Language: "en"}
	_, aerr, berr := f.negotiate(need, supply, nil)
	if !errors.Is(aerr, routing.ErrNoRoute) || !errors.Is(berr, routing.ErrNoRoute) {
		t.Fatalf("unexpected relay A %v B %v", aerr, berr)
	}
	f.drained()

	// 建立 B 自己的接收入口，直连凭证由 B 签，与牵线服务无关。
	dst := &nodegw.Server{Identity: f.b, Caption: new(captiongw.Server).Serve}
	regctx, stop := context.WithCancel(f.ctx)
	defer stop()
	ready := make(chan bool, 1)
	ended := make(chan error, 1)
	go func() {
		ended <- dst.Register(regctx, nodegw.RegisterOptions{URL: url, Token: bSignal, RTC: cfg, OnState: func(up bool, err error) {
			select {
			case ready <- up:
			default:
			}
		}})
	}()
	select {
	case up := <-ready:
		if !up {
			t.Fatal("registration failed")
		}
	case <-f.ctx.Done():
		t.Fatal("registration timeout")
	}
	local, server := stream.Pipe()
	go func() { _ = dst.Serve(f.ctx, server) }()
	issue := func(id *stream.Identity) node.DialOptions {
		tok, err := f.route.Issue(f.b, id.ID(), time.Now().Add(time.Hour))
		if err != nil {
			t.Fatal(err)
		}
		return node.DialOptions{Identity: id, Token: tok.String()}
	}
	b, err := captiongw.Open(f.ctx, local, issue(f.b))
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	c, err := peergw.DialRendezvous(f.ctx, url, aSignal, f.a, f.b.ID(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	a, err := captiongw.Open(f.ctx, c, issue(f.a))
	if err != nil {
		t.Fatal(err)
	}
	defer a.Close()
	supply.Offer.Channels = []captiongw.Channel{{ID: "rtc", Peer: f.b.ID(), Kind: routing.Captions}}
	p := f.agree(need, supply, "track1", "rtc")
	source := p.a.Proposal().Demand().Source
	out := p.run(t, captiongw.Execution{Links: map[string]*captiongw.Link{"rtc": a}, Existing: map[string]<-chan captiongw.Snapshot{"track1": existing(source)}}, captiongw.Execution{Links: map[string]*captiongw.Link{"rtc": b}})
	checkCaptions(t, out, source)
	if out[0].Caption.ID != "prior" {
		t.Fatal("retranslated existing result")
	}
	p.close()
	stop()
	select {
	case <-ended:
	case <-f.ctx.Done():
		t.Fatal("registration leaked")
	}
	f.drained()
}
