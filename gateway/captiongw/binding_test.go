package captiongw_test

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"testing/synctest"

	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/engine"
	"github.com/w23x0/Vox/gateway/captiongw"
	"github.com/w23x0/Vox/node"
	"github.com/w23x0/Vox/routing"
	"github.com/w23x0/Vox/stream"
)

func TestLocalReplaceWhileWaitingForAudio(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ten := fakeTenant(t, "normal")
		frames := make(chan []byte, 1)
		v := captiongw.Voice{Source: routing.Source{Session: "s", Track: "voice", Origin: "a"}, Format: *testModel("").Spec().AudioIn, Frames: frames}
		result := make(chan error, 1)
		go func() {
			result <- captiongw.TranslateLocal(t.Context(), v, "en", captiongw.LocalModel{Tenant: ten, Profile: "live"}, func(context.Context, captiongw.Snapshot) error {
				t.Error("替换后的模型不应产生字幕")
				return nil
			})
		}()
		synctest.Wait()
		if err := ten.Replace(map[string]engine.Profile{"live": {Driver: "captiongw-test", Config: []byte(`"reject"`)}}); err != nil {
			t.Fatal(err)
		}
		frames <- []byte{1, 2}
		close(frames)
		if err := <-result; !errors.Is(err, node.ErrNoRoute) || len(ten.Sessions()) != 0 {
			t.Fatal(err)
		}
	})
}

type changeOnWelcome struct {
	stream.Conn
	change func() error
}

func (c *changeOnWelcome) Recv(ctx context.Context) ([]byte, error) {
	b, err := c.Conn.Recv(ctx)
	if err == nil && c.change != nil {
		err = c.change()
		c.change = nil
	}
	return b, err
}

func TestDelegatedReplaceDuringHandshake(t *testing.T) {
	f := setup(t)
	target, owner, calls, grants := geminiVendor(t, f)
	p := servicePolicy()
	p.Delegated = map[string]contract.TranslationTarget{"live": target}
	usages := f.translator(fakeTenant(t, "normal"), p, false)
	b := f.open(f.b, f.issue(f.route, f.b))
	o, opt := f.translation(routing.Delegated)
	opt.Tenant, opt.Profile = owner, "mine"
	wire := &changeOnWelcome{Conn: f.dial(), change: func() error {
		cfg, _ := json.Marshal(map[string]string{"model": target.Model, "endpoint": target.Endpoint, "api_key": "fake-private"})
		return owner.Replace(map[string]engine.Profile{"mine": {Driver: "gemini", Config: cfg}})
	}}
	if link, err := captiongw.OpenTranslation(f.ctx, wire, o, opt); !errors.Is(err, stream.ErrForbidden) {
		if link != nil {
			link.Close()
		}
		t.Fatal("旧授权不应跨过同名模型重建", err)
	}
	f.expectEnd(b, node.ErrOffline)
	b.Close()
	f.drained()
	if wire.change != nil || calls.Load() != 0 || grants.Load() != 0 || len(usages) != 0 {
		t.Fatal("重建后不得签发令牌、启动模型或改由服务方付费", calls.Load(), grants.Load())
	}
}
