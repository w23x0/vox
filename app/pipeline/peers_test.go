package pipeline

import (
	"context"
	"errors"
	"testing"

	"github.com/w23x0/Vox/gateway/peergw"
)

// 只给配对的节点用、本机又没有模型：直接报错，不去连对方请他代调。本机已有结果时只要求转发。
func TestPeersNeverDelegate(t *testing.T) {
	reqs := make(chan TalkRequest, 1)
	start := func(cfg Config, profile string) *Pipeline {
		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)
		cfg.Kind = Speak
		return &Pipeline{cfg: cfg, ctx: ctx, profile: profile, peers: map[string]*peerOut{}, allPeersDown: make(chan string, 1),
			cb: Callbacks{TalkTo: func(_ context.Context, r TalkRequest) (PeerTalk, error) {
				reqs <- r
				return PeerTalk{}, peergw.ErrNoModel // 不再重试的错误，一次就停
			}}}
	}
	if err := start(Config{}, "").AddPeer("b"); !errors.Is(err, peergw.ErrNoModel) || len(reqs) != 0 {
		t.Fatalf("没有模型: %v，连了 %d 次", err, len(reqs))
	}
	for _, c := range []struct {
		cfg   Config
		relay bool
	}{{Config{Captions: true}, true}, {Config{}, false}} {
		p := start(c.cfg, "live")
		if err := p.AddPeer("b"); err != nil {
			t.Fatal(err)
		}
		if r := <-reqs; r.Relay != c.relay || r.Profile != "live" {
			t.Fatalf("%+v", r)
		}
		p.stopPeers()
	}
}
