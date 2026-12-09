package pluginapi

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/w23x0/Vox/app/captionbus"
	"github.com/w23x0/Vox/app/pairing"
	"github.com/w23x0/Vox/engine"
	"github.com/w23x0/Vox/gateway/entry"
)

// fakePairing 记下插件要了什么能力（真正的配对逻辑在 app/pairing 测）。
type fakePairing struct {
	mu    sync.Mutex
	holds int
	calls []string
}

func (f *fakePairing) log(s string) { f.mu.Lock(); f.calls = append(f.calls, s); f.mu.Unlock() }
func (f *fakePairing) Status() pairing.Status {
	f.mu.Lock()
	defer f.mu.Unlock()
	return pairing.Status{Open: f.holds > 0, Code: "vox-pair1:x", Friends: []pairing.FriendStatus{}}
}
func (f *fakePairing) Hold() func() {
	f.mu.Lock()
	f.holds++
	f.mu.Unlock()
	return func() { f.mu.Lock(); f.holds--; f.mu.Unlock() }
}
func (f *fakePairing) Add(code, name string) (pairing.Friend, error) {
	f.log("add " + code + " " + name)
	return pairing.Friend{}, nil
}
func (f *fakePairing) Remove(id string) error { f.log("remove " + id); return nil }
func (f *fakePairing) Update(id string, p pairing.Patch) error {
	f.log("update " + id)
	if p.AllowToken == nil || !*p.AllowToken || p.Name != nil {
		f.log("bad patch")
	}
	return nil
}
func (f *fakePairing) Configure(c pairing.Config) error { f.log("config " + c.Public); return nil }
func (f *fakePairing) StartTalk(id string) error        { f.log("talk " + id); return nil }
func (f *fakePairing) StopTalk(id string) error         { f.log("stop " + id); return nil }

func TestPairingEndpoints(t *testing.T) {
	fp := &fakePairing{}
	h, err := entry.New(entry.Config{Engine: engine.New(nil), DefaultTenant: "local", Token: tok,
		Extra: Routes(Config{Bus: captionbus.New(), Inputs: &Inputs{}, Pairing: fp})})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(h)
	defer srv.Close()
	f := &fixture{srv: srv}
	call := func(method, path, body string) (int, string) {
		req, _ := http.NewRequest(method, srv.URL+path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+tok)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	if code, body := call("GET", "/v1/plugin/pairing", ""); code != 200 || !strings.Contains(body, `"code":"vox-pair1:x"`) {
		t.Fatalf("status %d %s", code, body)
	}
	// 连着 hold 期间入口开着，断开就放手。
	c := f.dial(t, "/v1/plugin/pairing/hold")
	waitFor(t, func() bool { return fp.Status().Open })
	c.CloseNow()
	waitFor(t, func() bool { return !fp.Status().Open })

	for _, x := range []struct{ method, path, body string }{
		{"POST", "/v1/plugin/pairing/friends", `{"code":"vox-pair1:abc","name":"小王"}`},
		{"PATCH", "/v1/plugin/pairing/friends/ID1", `{"allow_token":true}`},
		{"PUT", "/v1/plugin/pairing/config", `{"port":9000,"public":"1.2.3.4:9000","rendezvous":""}`},
		{"POST", "/v1/plugin/pairing/friends/ID1/talk", ``},
		{"DELETE", "/v1/plugin/pairing/friends/ID1/talk", ``},
		{"DELETE", "/v1/plugin/pairing/friends/ID1", ``},
	} {
		if code, body := call(x.method, x.path, x.body); code != 200 {
			t.Fatalf("%s %s: %d %s", x.method, x.path, code, body)
		}
	}
	want := "add vox-pair1:abc 小王|update ID1|config 1.2.3.4:9000|talk ID1|stop ID1|remove ID1"
	if got := strings.Join(fp.calls, "|"); got != want {
		t.Fatalf("calls %s", got)
	}
	// 不认识的字段报错，不悄悄忽略。
	if code, _ := call("POST", "/v1/plugin/pairing/friends", `{"code":"x","token":"y"}`); code != 400 {
		t.Fatalf("unknown field: %d", code)
	}
	// 要本机令牌。
	resp, _ := http.Get(srv.URL + "/v1/plugin/pairing")
	if resp.StatusCode != 401 {
		t.Fatalf("no token: %d", resp.StatusCode)
	}
}

func waitFor(t *testing.T, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatal("timeout")
		}
		time.Sleep(10 * time.Millisecond)
	}
}
