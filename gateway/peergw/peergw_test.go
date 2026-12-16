package peergw

// 这些测试只用 echo / 测试 driver 和本机回环（stream.Pipe、本机 WebSocket），证明的是协议和数据边界的逻辑自洽；
// 没有跨真机、没有调真模型。

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/w23x0/Vox/contract"
	_ "github.com/w23x0/Vox/drivers/echo"
	"github.com/w23x0/Vox/engine"
	"github.com/w23x0/Vox/gateway/nodegw"
	"github.com/w23x0/Vox/node"
	"github.com/w23x0/Vox/queue"
	"github.com/w23x0/Vox/stream"
	"github.com/w23x0/Vox/stream/streamws"
)

// ledger 记下一个节点上开过的会话和用量，用来确认谁调了模型、账记在谁那里。
type ledger struct {
	engine.NopHooks
	mu    sync.Mutex
	ended []engine.SessionInfo
	usage contract.Usage
	live  atomic.Int32
}

func (l *ledger) SessionStart(engine.SessionInfo) { l.live.Add(1) }
func (l *ledger) SessionEnd(i engine.SessionInfo, st engine.Stats, _ error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.ended = append(l.ended, i)
	l.usage = l.usage.Add(st.Usage)
	l.live.Add(-1)
}

func (l *ledger) snapshot() ([]engine.SessionInfo, contract.Usage) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]engine.SessionInfo(nil), l.ended...), l.usage
}

type pair struct {
	tenA, tenB *engine.Tenant
	logA, logB ledger
	idA, idB   *stream.Identity
	token      string // A 签给 B 的 talk 凭证
	srv        *nodegw.Server
	got        chan *Talk
}

// modelConfig 是两边都配的模型。A 也有，才能证明 A 有条件代调时也不代调。
const modelConfig = `{"upstream":"p/live","ready":true,"usage":{"input_tokens":7},"audio":{"codec":"pcm16","rate":16000,"channels":1}}`

func newPair(t *testing.T) *pair {
	t.Helper()
	p := &pair{got: make(chan *Talk, 4)}
	var err error
	for _, x := range []**stream.Identity{&p.idA, &p.idB} {
		if *x, err = stream.NewIdentity(); err != nil {
			t.Fatal(err)
		}
	}
	tok, err := stream.Issue(p.idA, stream.NodeAddr(p.idA.PublicKey()), stream.Caveats{
		Rights: stream.RightTalk, NotAfter: time.Now().Add(time.Hour), Holder: p.idB.PublicKey(),
	})
	if err != nil {
		t.Fatal(err)
	}
	p.token = tok.String()
	for _, x := range []struct {
		ten **engine.Tenant
		log *ledger
	}{{&p.tenA, &p.logA}, {&p.tenB, &p.logB}} {
		e := engine.New(x.log)
		t.Cleanup(func() { e.Shutdown(context.Background()) })
		if *x.ten, err = e.AddTenant(engine.TenantConfig{ID: "t", Profiles: map[string]engine.Profile{
			"live": {Driver: "echo", Config: json.RawMessage(modelConfig)},
			"lang": {Driver: "peergw-params"},
		}}); err != nil {
			t.Fatal(err)
		}
	}
	viewer := &Viewer{Target: "zh", OnTalk: func(tk *Talk) { p.got <- tk }}
	p.srv = &nodegw.Server{Tenant: p.tenA, Identity: p.idA, Talk: viewer.Serve}
	return p
}

// viewerCalledNoModel 确认 A 没有调过模型：只有转发字幕的会话，没有上游、没有用量。
func (p *pair) viewerCalledNoModel(t *testing.T) {
	t.Helper()
	ended, usage := p.logA.snapshot()
	for _, i := range ended {
		if i.Driver != "peer-relay" || i.Upstream != "" {
			t.Errorf("终点开了调模型的会话：%+v", i)
		}
	}
	if usage != (contract.Usage{}) {
		t.Errorf("终点记了用量：%+v", usage)
	}
	if st := p.tenA.UpstreamLatency("p/live"); st.Samples != 0 {
		t.Errorf("终点连过上游：%+v", st)
	}
}

func testCtx(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	t.Cleanup(cancel)
	return ctx
}

// speak 用 stream.Pipe 连上 A 的节点入口（nodegw.Server.Serve → Viewer.Serve）。
func (p *pair) speak(t *testing.T, o SpeakOptions) (*Speaker, *Talk, <-chan error) {
	t.Helper()
	a, b := stream.Pipe()
	served := make(chan error, 1)
	go func() { served <- p.srv.Serve(context.Background(), a) }()
	o.Identity, o.Token = p.idB, p.token
	if !o.Relay {
		o.Tenant = p.tenB
	}
	s, err := Speak(testCtx(t), b, o)
	if err != nil {
		t.Fatal(err)
	}
	return s, recv(t, p.got), served
}

func recv[T any](t *testing.T, c <-chan T) T {
	t.Helper()
	select {
	case v := <-c:
		return v
	case <-time.After(5 * time.Second):
		t.Fatal("等不到")
		panic("unreachable")
	}
}

// waitText 从订阅里等到一条文字 want（跳过别的帧）。
func waitText(t *testing.T, c <-chan contract.Frame, want string) {
	t.Helper()
	timeout := time.After(5 * time.Second)
	for {
		select {
		case f, ok := <-c:
			if !ok {
				t.Fatalf("closed before %q", want)
			}
			if f.Kind == contract.KindText && string(f.Data) == want {
				return
			}
		case <-timeout:
			t.Fatalf("timeout waiting for %q", want)
		}
	}
}

func drain(t *testing.T, c <-chan contract.Frame) {
	t.Helper()
	timeout := time.After(5 * time.Second)
	for {
		select {
		case _, ok := <-c:
			if !ok {
				return
			}
		case <-timeout:
			t.Fatal("frames not closed")
		}
	}
}

func pcm(b byte) contract.Frame {
	return contract.Frame{Kind: contract.KindAudio, Codec: contract.CodecPCM16, Data: []byte{b, 0}}
}

// 起点调自己的模型：A 的订阅方收到字幕，用量只记在 B。
func TestSpeakerCallsOwnModel(t *testing.T) {
	p := newPair(t)
	s, tk, served := p.speak(t, SpeakOptions{Profile: "live", Source: "en"})
	if s.Viewer != p.idA.ID() || s.AudioIn == nil || s.AudioIn.Rate != 16000 {
		t.Fatalf("speaker %+v", s)
	}
	if tk.Caller != p.idB.ID() || tk.Session.Info().Profile != "peer/"+p.idB.ID() {
		t.Fatalf("talk %+v info %+v", tk, tk.Session.Info())
	}
	sub := tk.Session.Subscribe(queue.Reliable, 64)
	ctx := testCtx(t)
	for _, w := range []string{"hello", "world"} {
		if err := s.Send(ctx, contract.Text(w)); err != nil {
			t.Fatal(err)
		}
	}
	waitText(t, sub.C(), "hello")
	waitText(t, sub.C(), "world")
	waitText(t, s.Frames(), "hello") // 起点本机也看得到自己的输出
	if err := s.End(ctx); err != nil {
		t.Fatal(err)
	}
	drain(t, s.Frames())
	if u, err := s.Result(); err != nil || u == nil || u.InputTokens != 7 {
		t.Fatalf("result %+v %v", u, err)
	}
	if err := recv(t, served); err != nil {
		t.Fatalf("viewer: %v", err)
	}
	if err := tk.Session.Err(); err != nil {
		t.Fatalf("viewer session: %v", err)
	}
	if ended, u := p.logB.snapshot(); len(ended) != 1 || ended[0].Upstream != "p/live" || u.InputTokens != 7 {
		t.Fatalf("speaker ledger %+v %+v", ended, u)
	}
	p.viewerCalledNoModel(t)
}

// Relay：本机已经在调模型，只把字幕转过去，不另开会话，只转文字帧。
func TestRelayOnlyForwardsText(t *testing.T) {
	p := newPair(t)
	s, tk, served := p.speak(t, SpeakOptions{Relay: true})
	sub := tk.Session.Subscribe(queue.Reliable, 64)
	ctx := testCtx(t)
	if err := s.Send(ctx, pcm(1)); err != nil {
		t.Fatal(err)
	}
	if err := s.Send(ctx, contract.Text("relayed")); err != nil {
		t.Fatal(err)
	}
	if f := recv(t, sub.C()); f.Kind != contract.KindText || string(f.Data) != "relayed" {
		t.Fatalf("first frame %+v", f)
	}
	if err := s.End(ctx); err != nil {
		t.Fatal(err)
	}
	drain(t, s.Frames())
	if u, err := s.Result(); err != nil || u != nil {
		t.Fatalf("result %+v %v", u, err)
	}
	if err := recv(t, served); err != nil {
		t.Fatalf("viewer: %v", err)
	}
	if ended, _ := p.logB.snapshot(); len(ended) != 0 || p.logB.live.Load() != 0 {
		t.Fatalf("relay should not open sessions: %+v", ended)
	}
	p.viewerCalledNoModel(t)
}

// 本机没有模型：在连对方之前就报错，不会去请对方代调。
func TestSpeakerWithoutModelNeverAsksPeer(t *testing.T) {
	p := newPair(t)
	for _, c := range []struct {
		o    SpeakOptions
		want error
	}{
		{SpeakOptions{Tenant: p.tenB}, ErrNoModel},
		{SpeakOptions{Tenant: p.tenB, Profile: "nope"}, engine.ErrUnknownProfile},
	} {
		c.o.Identity, c.o.Token = p.idB, p.token
		a, b := stream.Pipe()
		if _, err := Speak(testCtx(t), b, c.o); !errors.Is(err, c.want) {
			t.Fatalf("want %v, got %v", c.want, err)
		}
		if m, err := a.Recv(testCtx(t)); err == nil {
			t.Fatalf("对方收到了 %q", m)
		}
	}
}

// paramsModel 把调用参数原样报出来。
type paramsDriver struct{}

func init() { contract.Register("peergw-params", paramsDriver{}) }

func (paramsDriver) Open(json.RawMessage) (contract.Model, error) { return paramsDriver{}, nil }
func (paramsDriver) Run(ctx context.Context, c contract.Call) error {
	if err := c.Out.Put(ctx, contract.Text(string(c.Params))); err != nil {
		return err
	}
	for range c.In {
	}
	return nil
}

// fakeViewer 用节点协议手工扮演终点，好看清起点在线上到底发了什么、怎么应付旧版终点。
func (p *pair) fakeViewer(t *testing.T, offer string, o SpeakOptions) (*Speaker, error, *node.ServerConn) {
	t.Helper()
	a, b := stream.Pipe()
	ctx := testCtx(t)
	conns := make(chan *node.ServerConn, 1)
	go func() {
		sc, err := node.Accept(ctx, a, node.AcceptOptions{Identity: p.idA})
		if err == nil {
			err = sc.Welcome(ctx, node.Welcome{Talk: json.RawMessage(offer)})
		}
		if err != nil {
			t.Error(err)
		}
		conns <- sc
	}()
	o.Identity, o.Token, o.Tenant = p.idB, p.token, p.tenB
	s, err := Speak(ctx, b, o)
	return s, err, recv(t, conns)
}

// 线上只有 start、文字帧和 done：语音留在起点；旧版终点也认得这个 start。模型按对方要的语种译。
func TestOnlyCaptionsLeaveSpeaker(t *testing.T) {
	p := newPair(t)
	ctx := testCtx(t)
	s, err, sc := p.fakeViewer(t, `{"target_language":"zh"}`, SpeakOptions{Profile: "live"})
	if err != nil {
		t.Fatal(err)
	}
	if got := string(sc.Request().Params); got != `{"model":true}` {
		t.Fatalf("hello %s", got)
	}
	tc := sc.Talk()
	m, err := tc.Recv(ctx)
	if err != nil || string(m.JSON) != `{"t":"start","decision":{"route":"self","reason":"本机调用"}}` {
		t.Fatalf("start %s %v", m.JSON, err)
	}
	go func() {
		s.Send(ctx, pcm(1))
		s.Send(ctx, contract.Text("words"))
		s.End(ctx)
	}()
	var local int // 本机听得到自己的译音
	for f := range s.Frames() {
		if f.Kind == contract.KindAudio {
			local++
		}
	}
	if local != 1 {
		t.Fatalf("本机译音 %d 帧", local)
	}
	if m, err = tc.Recv(ctx); err != nil || m.Frame == nil || string(m.Frame.Data) != "words" {
		t.Fatalf("frame %+v %v", m, err)
	}
	if m, err = tc.Recv(ctx); err != nil || !m.Done || m.Err != nil || m.Usage != nil {
		t.Fatalf("done %+v %v", m, err)
	}
	if u, err := s.Result(); err != nil || u == nil {
		t.Fatalf("本机结果缺失 %v %v", u, err)
	}

	s, err, _ = p.fakeViewer(t, `{"target_language":"zh"}`, SpeakOptions{Profile: "lang", Source: "en"})
	if err != nil {
		t.Fatal(err)
	}
	waitText(t, s.Frames(), `{"source_language":"en","target_language":"zh"}`)
	s.Close()
	drain(t, s.Frames())
}

// 旧版终点想替起点调：提出代调、要令牌、要探测，一律拒绝，令牌不离开起点，本机的模型会话也停下。
func TestSpeakerRefusesDelegation(t *testing.T) {
	p := newPair(t)
	ctx := testCtx(t)
	for _, offer := range []string{`{"own":true}`, `{"target_language":"zh","token":true,"token_latency":5}`} {
		_, err, sc := p.fakeViewer(t, offer, SpeakOptions{Profile: "live"})
		if !errors.Is(err, ErrProtocol) {
			t.Fatalf("offer %s: %v", offer, err)
		}
		if m, err := sc.Talk().Recv(ctx); err != nil || !m.Done || !errors.Is(m.Err, node.ErrBadRequest) {
			t.Fatalf("offer %s: 对方收到 %+v %v", offer, m, err)
		}
	}
	for _, relay := range []bool{false, true} {
		s, err, sc := p.fakeViewer(t, `{}`, SpeakOptions{Profile: "live", Relay: relay})
		if err != nil {
			t.Fatal(err)
		}
		tc := sc.Talk()
		if m, err := tc.Recv(ctx); err != nil || m.JSON == nil {
			t.Fatalf("start %+v %v", m, err)
		}
		if err := tc.SendJSON(ctx, map[string]string{"t": "token_request"}); err != nil {
			t.Fatal(err)
		}
		drain(t, s.Frames())
		if _, err := s.Result(); !errors.Is(err, ErrProtocol) {
			t.Fatalf("relay=%v result %v", relay, err)
		}
		if m, err := tc.Recv(ctx); err != nil || !m.Done || !errors.Is(m.Err, node.ErrBadRequest) {
			t.Fatalf("relay=%v 对方收到 %+v %v", relay, m, err)
		}
	}
	if n := p.logB.live.Load(); n != 0 {
		t.Fatalf("还有 %d 个模型会话没停", n)
	}
}

// 旧版起点请终点代调、交令牌、要探测、发语音：终点一律拒绝，不碰自己的模型。
func TestViewerRefusesDelegation(t *testing.T) {
	const ok, startOK = `{"model":true}`, `{"t":"start","decision":{"route":"self","reason":"旧版只转字幕"}}`
	audio := pcm(1)
	for _, c := range []struct {
		name, hello, msg string
		frame            *contract.Frame
		want             error
	}{
		{"没有模型", `{"model":false}`, "", nil, node.ErrDenied},
		{"能签令牌", `{"model":true,"driver":"echo","token":true}`, "", nil, node.ErrBadRequest},
		{"要文字回传", `{"model":true,"text":true}`, "", nil, node.ErrBadRequest},
		{"测往返", ok, `{"t":"ping","n":1}`, nil, node.ErrDenied},
		{"探测", ok, `{"t":"probe","key":"token","token":{"driver":"echo"}}`, nil, node.ErrDenied},
		{"终点调用令牌", ok, `{"t":"start","decision":{"route":"peer","key":"token","reason":""}}`, nil, node.ErrDenied},
		{"终点调用自己的额度", ok, `{"t":"start","decision":{"route":"peer","key":"own","reason":""}}`, nil, node.ErrDenied},
		{"没带走法", ok, `{"t":"start"}`, nil, node.ErrDenied},
		{"start 夹带", ok, `{"t":"start","decision":{"route":"self","key":"own","reason":""}}`, nil, node.ErrBadRequest},
		{"没有 start 就发帧", ok, "", &audio, node.ErrBadRequest},
		{"发语音", ok, startOK, &audio, node.ErrBadRequest},
		{"开始后交令牌", ok, startOK + `{"t":"token","token":{"driver":"echo"}}`, nil, node.ErrBadRequest},
	} {
		t.Run(c.name, func(t *testing.T) {
			p := newPair(t)
			a, b := stream.Pipe()
			served := make(chan error, 1)
			go func() { served <- p.srv.Serve(context.Background(), a) }()
			ctx := testCtx(t)
			call, err := node.Open(ctx, b, node.DialOptions{Identity: p.idB, Token: p.token}, node.Request{Op: node.OpTalk, Params: json.RawMessage(c.hello)})
			if err == nil {
				if got := string(call.Welcome.Talk); got != `{"target_language":"zh"}` {
					t.Fatalf("offer %s", got)
				}
				tc := call.Talk()
				for dec := json.NewDecoder(strings.NewReader(c.msg)); dec.More(); {
					var m json.RawMessage
					if err := dec.Decode(&m); err != nil {
						t.Fatal(err)
					}
					if err := tc.SendJSON(ctx, m); err != nil {
						t.Fatal(err)
					}
				}
				if c.frame != nil {
					if err := tc.SendFrame(ctx, *c.frame); err != nil {
						t.Fatal(err)
					}
				}
				var m node.TalkMsg
				if m, err = tc.Recv(ctx); err != nil || !m.Done {
					t.Fatalf("want done, got %+v %v", m, err)
				}
				err = m.Err
			}
			if !errors.Is(err, c.want) {
				t.Fatalf("want %v, got %v", c.want, err)
			}
			if recv(t, served) == nil {
				t.Fatal("viewer should fail too")
			}
			p.viewerCalledNoModel(t)
		})
	}
}

// 旧版只转字幕的起点仍能用。
func TestOldRelaySpeakerStillWorks(t *testing.T) {
	p := newPair(t)
	a, b := stream.Pipe()
	served := make(chan error, 1)
	go func() { served <- p.srv.Serve(context.Background(), a) }()
	ctx := testCtx(t)
	call, err := node.Open(ctx, b, node.DialOptions{Identity: p.idB, Token: p.token}, node.Request{Op: node.OpTalk, Params: json.RawMessage(`{"model":true}`)})
	if err != nil {
		t.Fatal(err)
	}
	tc := call.Talk()
	if err := tc.SendJSON(ctx, json.RawMessage(`{"t":"start","decision":{"route":"self","reason":"本机已经在调模型，只转发字幕"}}`)); err != nil {
		t.Fatal(err)
	}
	sub := recv(t, p.got).Session.Subscribe(queue.Reliable, 8)
	if err := tc.SendFrame(ctx, contract.Text("old")); err != nil {
		t.Fatal(err)
	}
	waitText(t, sub.C(), "old")
	if err := tc.SendDone(ctx, nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := recv(t, served); err != nil {
		t.Fatal(err)
	}
}

// 任何一边停下，另一边都跟着停，起点的模型会话不会留着继续计费。
func TestEitherSideStops(t *testing.T) {
	for _, relay := range []bool{false, true} {
		for _, viewerStops := range []bool{false, true} {
			p := newPair(t)
			s, tk, served := p.speak(t, SpeakOptions{Profile: "live", Relay: relay})
			if viewerStops {
				tk.Session.Cancel()
			} else {
				s.Close()
			}
			drain(t, s.Frames())
			if _, err := s.Result(); err == nil {
				t.Fatalf("relay=%v viewer=%v: 中途停下应有原因", relay, viewerStops)
			}
			if recv(t, served) == nil {
				t.Fatalf("relay=%v viewer=%v: 终点应知道是中途停的", relay, viewerStops)
			}
			recv(t, tk.Session.Done())
			if a, b := p.logA.live.Load(), p.logB.live.Load(); a != 0 || b != 0 {
				t.Fatalf("relay=%v viewer=%v: 还有会话没停 %d %d", relay, viewerStops, a, b)
			}
			p.viewerCalledNoModel(t)
		}
	}
}

// 走真的 WebSocket（本机回环）：节点入口把 talk 交给 Viewer，撤销后进行中的 talk 被断开并带上原因，
// 起点自己的模型会话也停下。
func TestOverWebSocketAndRevoke(t *testing.T) {
	for _, relay := range []bool{false, true} {
		p := newPair(t)
		var revoked atomic.Bool
		tok, _ := stream.ParseToken(p.token)
		p.srv.Revoked = func(id stream.TokenID) bool { return revoked.Load() && id == tok.IDs()[0] }
		hs := httptest.NewServer(nodegw.Handler(p.srv))
		defer hs.Close()
		ctx := testCtx(t)
		conn, err := streamws.Dial(ctx, "ws"+strings.TrimPrefix(hs.URL, "http")+nodegw.Path)
		if err != nil {
			t.Fatal(err)
		}
		s, err := Speak(ctx, conn, SpeakOptions{Identity: p.idB, Token: p.token, Tenant: p.tenB, Profile: "live", Relay: relay})
		if err != nil {
			t.Fatal(err)
		}
		tk := recv(t, p.got)
		sub := tk.Session.Subscribe(queue.Reliable, 64)
		s.Send(ctx, contract.Text("a"))
		waitText(t, sub.C(), "a")
		revoked.Store(true)
		if n := p.srv.Recheck(); n != 1 {
			t.Fatalf("recheck cut %d", n)
		}
		drain(t, s.Frames())
		if _, err := s.Result(); !errors.Is(err, stream.ErrRevoked) {
			t.Fatalf("relay=%v speaker result: %v", relay, err)
		}
		recv(t, tk.Session.Done())
		if err := tk.Session.Err(); !errors.Is(err, stream.ErrRevoked) {
			t.Fatalf("relay=%v viewer session: %v", relay, err)
		}
		if n := p.logB.live.Load(); n != 0 {
			t.Fatalf("relay=%v: 还有 %d 个模型会话没停", relay, n)
		}
	}
}

type failingLink struct {
	stream.Conn
	fail atomic.Bool
}

func (l *failingLink) Send(ctx context.Context, msg []byte) error {
	if l.fail.Load() {
		return stream.ErrTooLarge
	}
	return l.Conn.Send(ctx, msg)
}
func TestCaptionSendFailureReachesCaller(t *testing.T) {
	p := newPair(t)
	ctx := testCtx(t)
	a, b := stream.Pipe()
	go p.srv.Serve(ctx, a)
	link := &failingLink{Conn: b}
	sp, err := Speak(ctx, link, SpeakOptions{Identity: p.idB, Token: p.token, Tenant: p.tenB, Profile: "live"})
	if err != nil {
		t.Fatal(err)
	}
	defer sp.Close()
	recv(t, p.got)
	link.fail.Store(true)
	if err := sp.Send(ctx, contract.Text("late")); err != nil {
		t.Fatal(err)
	}
	drain(t, sp.Frames())
	if _, err := sp.Result(); !errors.Is(err, stream.ErrTooLarge) {
		t.Fatal(err)
	}
}
