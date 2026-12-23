package translator_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/engine"
	"github.com/w23x0/Vox/exchange"
	"github.com/w23x0/Vox/exchange/translator"
	"github.com/w23x0/Vox/gateway/nodegw"
	"github.com/w23x0/Vox/routing"
	"github.com/w23x0/Vox/stream"
	"github.com/w23x0/Vox/stream/streamws"
)

// 一个会话，a 说话，b 要英文字幕，服务替 a 翻译。
type room struct {
	t       *testing.T
	ctx     context.Context
	hub     *exchange.Server
	node    *nodegw.Server
	url     string
	payment routing.Payment
	usage   chan translator.Usage
	mu      sync.Mutex
	sent    []byte // a 发到线上的全部内容
	last    string // 最近要的那份的编号
}

func newRoom(t *testing.T) *room {
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	t.Cleanup(cancel)
	id, err := stream.NewIdentity()
	if err != nil {
		t.Fatal(err)
	}
	f := &room{t: t, ctx: ctx, payment: routing.Service, usage: make(chan translator.Usage, 16)}
	f.hub = &exchange.Server{Identity: id, Allow: func(exchange.Ask) (exchange.Access, bool) {
		return exchange.Access{Process: &exchange.Process{Input: routing.Info{Kind: routing.Voice}, Model: "live", Payment: f.payment}}, true
	}}
	f.node = &nodegw.Server{Identity: id, Session: f.hub.ServeSession, Flow: f.hub.ServeFlow}
	web := httptest.NewServer(nodegw.Handler(f.node))
	t.Cleanup(web.Close)
	f.url = "ws" + strings.TrimPrefix(web.URL, "http")
	return f
}

func policy() translator.Policy {
	return translator.Policy{Service: []string{"live"}, MaxConcurrent: 2, MaxSessionSeconds: 30, MaxCalls: 1, MaxAudioSeconds: 1}
}

func (f *room) serve(ten *engine.Tenant, p translator.Policy) {
	f.t.Helper()
	tr, err := translator.New(ten, p, func(u translator.Usage) { f.usage <- u })
	if err != nil {
		f.t.Fatal(err)
	}
	f.hub.Processor = tr
}

type wire struct {
	stream.Conn
	f *room
}

func (w wire) Send(ctx context.Context, b []byte) error {
	w.f.mu.Lock()
	w.f.sent = append(w.f.sent, b...)
	w.f.mu.Unlock()
	return w.Conn.Send(ctx, b)
}

func (f *room) join(name string, own engine.ProfileBinding) *exchange.Session {
	f.t.Helper()
	id, err := stream.NewIdentity()
	if err != nil {
		f.t.Fatal(err)
	}
	tok, err := exchange.Ticket{Session: "s", Name: name}.Issue(f.hub.Identity, id.ID(), time.Now().Add(time.Hour))
	if err != nil {
		f.t.Fatal(err)
	}
	s, err := exchange.Join(f.ctx, exchange.Options{Identity: id, Token: tok, Delegate: own, Dial: func(ctx context.Context) (stream.Conn, error) {
		c, err := streamws.Dial(ctx, f.url)
		if err != nil || name != "a" {
			return c, err
		}
		return wire{c, f}, nil
	}})
	if err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(s.Close)
	return s
}

func (f *room) next(s *exchange.Session, kind exchange.Kind) exchange.Event {
	f.t.Helper()
	for {
		e, err := s.Recv(f.ctx)
		if err == nil && (e.Kind == exchange.Present || e.Kind == exchange.Left) {
			continue
		}
		if err != nil || e.Kind != kind {
			f.t.Fatalf("等 %s，得到 %s（%s）%v", kind, e.Kind, e.Reason, err)
		}
		return e
	}
}

func (f *room) want(a, b *exchange.Session) string {
	f.t.Helper()
	id, err := b.Want(f.ctx, exchange.Want{From: a.ID(), Track: "mic", Info: routing.Info{Kind: routing.Captions, Language: "en"}})
	if err != nil {
		f.t.Fatal(err)
	}
	f.last = id
	return id
}

func (f *room) pair(own engine.ProfileBinding) (a, b *exchange.Session) {
	f.t.Helper()
	a, b = f.join("a", own), f.join("b", engine.ProfileBinding{})
	if err := a.Have(f.ctx, exchange.Have{Track: "mic", Info: []routing.Info{{Kind: routing.Captions}}}); err != nil {
		f.t.Fatal(err)
	}
	for {
		e, err := b.Recv(f.ctx)
		if err != nil {
			f.t.Fatal(err)
		}
		if len(e.Peers) == 1 && len(e.Peers[0].Have) == 1 {
			return a, b
		}
	}
}

func (f *room) start(a, b *exchange.Session) (*exchange.Out, *exchange.In) {
	f.t.Helper()
	id := f.want(a, b)
	w := f.next(a, exchange.Wanted)
	if w.Process == nil || w.Process.Payment != f.payment {
		f.t.Fatalf("说话的人看不到谁付费 %+v", w)
	}
	if err := a.Give(id, exchange.Source{Rate: w.Rate}); err != nil {
		f.t.Fatal(err)
	}
	return f.next(a, exchange.Started).Out, f.next(b, exchange.Started).In
}

func voice(data ...byte) contract.Frame {
	return contract.Frame{Kind: contract.KindAudio, Codec: contract.CodecPCM16, Data: data}
}

func (f *room) read(in *exchange.In) contract.Caption {
	f.t.Helper()
	fr, err := in.Recv(f.ctx)
	var c contract.Caption
	if err != nil || json.Unmarshal(fr.Data, &c) != nil {
		f.t.Fatal(fr, err)
	}
	return c
}

func (f *room) say(out *exchange.Out, data ...byte) {
	f.t.Helper()
	if err := out.Send(f.ctx, voice(data...)); err != nil {
		f.t.Fatal(err)
	}
}

// 服务方付费：只调一次模型，译文只给收的人，原文不外传；次数用完后不再接。
func TestServicePays(t *testing.T) {
	f := newRoom(t)
	ten, calls := dashTranslation(t, f)
	f.serve(ten, policy())
	a, b := f.pair(engine.ProfileBinding{})
	out, in := f.start(a, b)
	f.say(out, 1, 2, 3, 4)
	ending := make(chan error, 1)
	go func() { _, err := out.End(f.ctx); ending <- err }()
	for i, text := range []string{"See", "See you."} {
		if got, want := f.read(in), (contract.Caption{Role: contract.CaptionTarget, ID: "t1", Ref: "s1", Text: text, Final: i == 1}); got != want {
			t.Fatalf("%+v", got)
		}
	}
	if _, err := in.Recv(f.ctx); err != io.EOF {
		t.Fatal(err)
	}
	if err := <-ending; err != nil {
		t.Fatal(err)
	}
	if u := <-f.usage; calls.Load() != 1 || u.Payment != routing.Service || u.Model != "live" || u.AudioSeconds != 2.0/16000 || u.Reported || !u.Elapsed.Final.Known() {
		t.Fatal(calls.Load(), u)
	}
	f.next(a, exchange.Ended)
	f.next(b, exchange.Ended)
	if len(ten.Sessions()) != 0 {
		t.Fatal("模型会话有遗留")
	}
	f.want(a, b)
	if e := f.next(b, exchange.Ended); e.Reason != exchange.Limited {
		t.Fatal(e.Reason)
	}
}

// 用户付费：厂商签的一次性令牌才上线，长期密钥和配置不出本机。
func TestUserPays(t *testing.T) {
	f := newRoom(t)
	f.payment = routing.Delegated
	target, owner, calls, grants := geminiVendor(t, f)
	p := policy()
	p.Service, p.Delegated = nil, map[string]contract.TranslationTarget{"live": target}
	f.serve(testTenant(t, nil), p)
	own, _ := owner.BindProfile("mine")
	a, b := f.pair(own)
	out, in := f.start(a, b)
	f.say(out, 1, 2, 3, 4)
	type result struct {
		u   *contract.Usage
		err error
	}
	ending := make(chan result, 1)
	go func() { u, err := out.End(f.ctx); ending <- result{u, err} }()
	first, second := f.read(in), f.read(in)
	if first.Text != "Hi" || first.Final || !second.Final || first.ID != second.ID {
		t.Fatal(first, second)
	}
	if _, err := in.Recv(f.ctx); err != io.EOF {
		t.Fatal(err)
	}
	r := <-ending
	if r.err != nil || r.u == nil || r.u.InputTokens != 7 || r.u.OutputTokens != 2 {
		t.Fatalf("%+v %v", r.u, r.err)
	}
	if u := <-f.usage; !u.Reported || u.Usage != *r.u || u.Payment != routing.Delegated || calls.Load() != 1 || grants.Load() != 1 {
		t.Fatal(u, calls.Load(), grants.Load())
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, s := range []string{"fake-private", "api_key", "api_version"} {
		if bytes.Contains(f.sent, []byte(s)) {
			t.Fatalf("%s 上了线", s)
		}
	}
	if bytes.Count(f.sent, []byte("auth_tokens/short")) != 1 {
		t.Fatal("令牌应该只发一次")
	}
}

// 用户的令牌被厂商拒绝时，不会改花服务方的钱，也不把厂商的原话传出去。
func TestDeniedGrantNeverChargesService(t *testing.T) {
	f := newRoom(t)
	f.payment = routing.Delegated
	ten, serviceCalls := dashTranslation(t, f)
	var userCalls atomic.Int32
	vendor := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1beta/auth_tokens" {
			fmt.Fprint(w, `{"name":"auth_tokens/private-test","uses":1}`)
			return
		}
		userCalls.Add(1)
		w.WriteHeader(http.StatusForbidden)
		fmt.Fprint(w, `{"error":{"code":403,"message":"auth_tokens/private-test private-body","status":"PERMISSION_DENIED"}}`)
	}))
	defer vendor.Close()
	target := contract.TranslationTarget{Driver: "gemini", Model: "gemini-4-live-translate", APIVersion: "v1beta", Endpoint: vendor.URL}
	cfg, _ := json.Marshal(map[string]string{"model": target.Model, "endpoint": vendor.URL, "api_key": "fake-private"})
	own, _ := testTenant(t, map[string]engine.Profile{"mine": {Driver: "gemini", Config: cfg}}).BindProfile("mine")
	p := policy()
	p.Delegated = map[string]contract.TranslationTarget{"live": target}
	f.serve(ten, p)
	a, b := f.pair(own)
	out, in := f.start(a, b)
	_ = out.Send(f.ctx, voice(1, 2, 3, 4))
	if _, err := out.End(f.ctx); err == nil || strings.Contains(err.Error(), "private") || strings.Contains(err.Error(), "auth_tokens/") {
		t.Fatalf("%v", err)
	}
	if e := f.next(b, exchange.Ended); e.Reason != exchange.Failed {
		t.Fatal(e.Reason)
	}
	if _, err := in.Recv(f.ctx); err == nil || err == io.EOF {
		t.Fatal(err)
	}
	if u := <-f.usage; u.Payment != routing.Delegated || userCalls.Load() != 1 || serviceCalls.Load() != 0 {
		t.Fatal("重试了，或换了付费方", u)
	}
}

// 不管谁离开、被撤权、超额、超时还是厂商拒绝，上游都要停，名额都要还。
func TestStops(t *testing.T) {
	for _, why := range []string{"sender-left", "receiver-left", "revoked", "limit", "timeout", "reject", "silent"} {
		t.Run(why, func(t *testing.T) {
			t.Parallel()
			f := newRoom(t)
			mode := "hold"
			if why == "reject" {
				mode = "reject"
			}
			ten := fakeTenant(t, mode)
			p := policy()
			p.MaxCalls = 9
			if why == "timeout" {
				p.MaxSessionSeconds = 1
			}
			var banned atomic.Bool
			f.hub.Allow = func(old func(exchange.Ask) (exchange.Access, bool)) func(exchange.Ask) (exchange.Access, bool) {
				return func(q exchange.Ask) (exchange.Access, bool) { x, _ := old(q); return x, !banned.Load() }
			}(f.hub.Allow)
			f.serve(ten, p)
			a, b := f.pair(engine.ProfileBinding{})
			out, in := f.start(a, b)
			reason := map[string]string{"sender-left": exchange.Offline, "revoked": exchange.Denied, "limit": exchange.Limited, "timeout": exchange.Limited, "reject": exchange.Failed}[why]
			if why == "silent" {
				// 一句话没说就不要了，不能算一次调用。
				if err := b.Drop(f.ctx, f.last); err != nil {
					t.Fatal(err)
				}
				<-out.Done()
				if len(f.usage) != 0 {
					t.Fatal("没说话也计了用量")
				}
				return
			}
			f.say(out, 1, 2)
			if c := f.read(in); c.Text != "Hi" || c.Final {
				t.Fatal(c)
			}
			switch why {
			case "sender-left":
				a.Close()
			case "receiver-left":
				b.Close()
			case "revoked":
				banned.Store(true)
				f.hub.Recheck()
			case "limit":
				f.say(out, make([]byte, 32000)...)
			case "reject":
				go out.End(f.ctx)
			}
			if reason != "" {
				if e := f.next(b, exchange.Ended); e.Reason != reason {
					t.Fatalf("想要 %s，得到 %s", reason, e.Reason)
				}
			}
			<-f.usage
			for len(ten.Sessions()) != 0 {
				if f.ctx.Err() != nil {
					t.Fatal("上游没有停")
				}
				time.Sleep(time.Millisecond)
			}
			if why == "reject" {
				<-out.Done()
				_, err := out.Result()
				var ue *contract.UpstreamError
				if !errors.As(err, &ue) || ue.Class != contract.UpstreamPermission || strings.Contains(err.Error(), "fake") {
					t.Fatal(err)
				}
			}
			// 名额已还，还能再来。
			job := exchange.Job{From: "x", Process: exchange.Process{Input: routing.Info{Kind: routing.Voice}, Model: "live", Payment: routing.Service}, Output: routing.Info{Kind: routing.Captions, Language: "en"}}
			for {
				if _, _, err := f.hub.Processor.Inspect(job); err == nil {
					break
				}
				if f.ctx.Err() != nil {
					t.Fatal("名额没有还")
				}
				time.Sleep(time.Millisecond)
			}
		})
	}
}

// 限额按设备累计，换连接、换会话凭证都绕不过去。
func TestAllowancePerDevice(t *testing.T) {
	f := newRoom(t)
	p := policy()
	p.MaxCalls = 2
	f.serve(fakeTenant(t, ""), p)
	a, b := f.pair(engine.ProfileBinding{})
	for range 2 {
		out, in := f.start(a, b)
		f.say(out, 1, 2)
		f.read(in)
		go out.End(f.ctx)
		f.read(in)
		if _, err := in.Recv(f.ctx); err != io.EOF {
			t.Fatal(err)
		}
		f.next(a, exchange.Ended)
		f.next(b, exchange.Ended)
	}
	f.want(a, b)
	if e := f.next(b, exchange.Ended); e.Reason != exchange.Limited {
		t.Fatal(e.Reason)
	}
}

func TestPolicy(t *testing.T) {
	ten := fakeTenant(t, "")
	for name, change := range map[string]func(*translator.Policy){
		"没有上限":  func(p *translator.Policy) { p.MaxCalls = 0 },
		"时长过大":  func(p *translator.Policy) { p.MaxSessionSeconds = 1 << 40 },
		"没有模型":  func(p *translator.Policy) { p.Service = nil },
		"模型不存在": func(p *translator.Policy) { p.Service = []string{"other"} },
		"不能限制用途": func(p *translator.Policy) {
			p.Delegated = map[string]contract.TranslationTarget{"x": {Driver: "dashscope"}}
		},
	} {
		p := policy()
		change(&p)
		if _, err := translator.New(ten, p, nil); err == nil {
			t.Error(name)
		}
	}
	tr, err := translator.New(ten, policy(), nil)
	if err != nil {
		t.Fatal(err)
	}
	job := exchange.Job{From: "x", Process: exchange.Process{Input: routing.Info{Kind: routing.Voice}, Model: "live", Payment: routing.Service}, Output: routing.Info{Kind: routing.Captions, Language: "en"}}
	if rate, _, err := tr.Inspect(job); err != nil || rate != 16000 {
		t.Fatal(rate, err)
	}
	for _, change := range []func(*exchange.Job){
		func(j *exchange.Job) { j.Output.Language = "fr" },
		func(j *exchange.Job) { j.Output.Kind = routing.Voice },
		func(j *exchange.Job) { j.Process.Model = "other" },
		func(j *exchange.Job) { j.Process.Payment = routing.Delegated },
	} {
		j := job
		change(&j)
		if _, _, err := tr.Inspect(j); err == nil {
			t.Fatalf("接受了 %+v", j)
		}
	}
}
