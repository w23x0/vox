package pluginhost

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// 用 sh 脚本当插件：只验证外壳这边的清单、安装、启停和状态，不涉及真插件。

func writePlugin(t *testing.T, dir, id, script string) string {
	t.Helper()
	p := filepath.Join(dir, id)
	if err := os.MkdirAll(p, 0o755); err != nil {
		t.Fatal(err)
	}
	manifest := `{"id":"` + id + `","name":"测试 ` + id + `","version":"1.0","exec":"run.sh","settings":[
		{"key":"host","label":"地址","type":"string","default":"127.0.0.1"},
		{"key":"port","label":"端口","type":"number","default":9000},
		{"key":"on","label":"开","type":"bool"}]}`
	os.WriteFile(filepath.Join(p, ManifestFile), []byte(manifest), 0o644)
	os.WriteFile(filepath.Join(p, "run.sh"), []byte("#!/bin/sh\n"+script), 0o755)
	return p
}

func TestManifestValidation(t *testing.T) {
	dir := t.TempDir()
	p := writePlugin(t, dir, "ok", "true\n")
	m, err := ReadManifest(p)
	if err != nil {
		t.Fatal(err)
	}
	v := m.Values(map[string]any{"port": float64(9001), "host": 5, "gone": "x"})
	if v["port"] != float64(9001) || v["host"] != "127.0.0.1" || v["on"] != false || len(v) != 3 {
		t.Fatalf("values %v", v)
	}
	if err := m.CheckValues(map[string]any{"port": "9000"}); err == nil {
		t.Fatal("string accepted for number")
	}
	if err := m.CheckValues(map[string]any{"nope": true}); err == nil {
		t.Fatal("unknown key accepted")
	}

	bad := map[string]string{
		"bad id":        `{"id":"Bad_ID","name":"x","exec":"run.sh"}`,
		"unknown field": `{"id":"x","name":"x","exec":"run.sh","autostart":true}`,
		"escape exec":   `{"id":"x","name":"x","exec":"../run.sh"}`,
		"missing exec":  `{"id":"x","name":"x","exec":"nope"}`,
		"bad default":   `{"id":"x","name":"x","exec":"run.sh","settings":[{"key":"a","label":"a","type":"number","default":"1"}]}`,
		"bad type":      `{"id":"x","name":"x","exec":"run.sh","settings":[{"key":"a","label":"a","type":"color"}]}`,
		"page no slash": `{"id":"x","name":"x","exec":"run.sh","page":"index.html"}`,
		"page host":     `{"id":"x","name":"x","exec":"run.sh","page":"//evil.example/"}`,
	}
	for name, body := range bad {
		os.WriteFile(filepath.Join(p, ManifestFile), []byte(body), 0o644)
		if _, err := ReadManifest(p); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestScanUserOverridesBundled(t *testing.T) {
	bundled, user := t.TempDir(), t.TempDir()
	writePlugin(t, bundled, "vrchat", "true\n")
	writePlugin(t, bundled, "other", "true\n")
	writePlugin(t, user, "vrchat", "true\n")
	os.MkdirAll(filepath.Join(user, "broken"), 0o755)
	h := New(Options{Bundled: bundled, User: user})
	ps, probs := h.Scan()
	if len(ps) != 2 || ps[0].ID != "other" || !ps[0].Bundled || ps[1].ID != "vrchat" || ps[1].Bundled {
		t.Fatalf("plugins %+v", ps)
	}
	if len(probs) != 1 || !strings.HasSuffix(probs[0].Dir, "broken") {
		t.Fatalf("problems %+v", probs)
	}
	if err := h.Remove("other"); err == nil {
		t.Fatal("removed a bundled plugin")
	}
	if err := h.Remove("vrchat"); err != nil {
		t.Fatal(err)
	}
	if p, _ := h.Find("vrchat"); !p.Bundled {
		t.Fatal("bundled one should show again after removing the user copy")
	}
}

func waitState(t *testing.T, h *Host, id, want string) State {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		st := h.State(id)
		if st.State == want {
			return st
		}
		if time.Now().After(deadline) {
			t.Fatalf("state %+v, want %s", st, want)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestStartStopCrash(t *testing.T) {
	dir := t.TempDir()
	writePlugin(t, dir, "ok", `echo "settings=$VOX_PLUGIN_SETTINGS url=$VOX_URL id=$VOX_PLUGIN_ID"
trap 'echo bye; exit 0' INT
while true; do sleep 0.05; done
`)
	writePlugin(t, dir, "bad", "echo boom >&2\nexit 3\n")
	changes := make(chan struct{}, 100)
	h := New(Options{Bundled: dir, Env: func() []string { return []string{"VOX_URL=http://127.0.0.1:1"} }, OnChange: func() { changes <- struct{}{} }})

	p, _ := h.Find("ok")
	if err := h.Start(p, p.Values(map[string]any{"on": true})); err != nil {
		t.Fatal(err)
	}
	if h.State("ok").State != StateRunning {
		t.Fatal("not running")
	}
	deadline := time.Now().Add(5 * time.Second)
	for len(h.State("ok").Logs) == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	logs := h.State("ok").Logs
	if len(logs) == 0 || !strings.Contains(logs[0], `"on":true`) || !strings.Contains(logs[0], `"port":9000`) || !strings.Contains(logs[0], "url=http://127.0.0.1:1 id=ok") {
		t.Fatalf("logs %q", logs)
	}
	h.Stop("ok") // 先发 SIGINT，脚本自己收尾退出
	if st := h.State("ok"); st.State != StateStopped || st.Detail != "" {
		t.Fatalf("after stop %+v", st)
	}

	b, _ := h.Find("bad")
	if err := h.Start(b, nil); err != nil {
		t.Fatal(err)
	}
	st := waitState(t, h, "bad", StateCrashed)
	if !strings.Contains(st.Detail, "退出码 3") {
		t.Fatalf("crash %+v", st)
	}
	if len(changes) == 0 {
		t.Fatal("no change notifications")
	}
	h.StopAll()
}

// 清单里有 page：启动时给插件一个本机地址和 key，插件在跑时状态里带设置页地址（key 在 # 后面），停了就没有。
func TestPluginPage(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "pg")
	os.MkdirAll(p, 0o755)
	os.WriteFile(filepath.Join(p, ManifestFile), []byte(`{"id":"pg","name":"页","exec":"run.sh","page":"/ui/"}`), 0o644)
	os.WriteFile(filepath.Join(p, "run.sh"), []byte("#!/bin/sh\necho \"addr=$VOX_PLUGIN_PAGE_ADDR key=$VOX_PLUGIN_PAGE_KEY\"\ntrap 'exit 0' INT\nwhile true; do sleep 0.05; done\n"), 0o755)
	h := New(Options{Bundled: dir})
	pl, err := h.Find("pg")
	if err != nil {
		t.Fatal(err)
	}
	if err := h.Start(pl, nil); err != nil {
		t.Fatal(err)
	}
	defer h.StopAll()
	deadline := time.Now().Add(5 * time.Second)
	for len(h.State("pg").Logs) == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	st := h.State("pg")
	var addr, key string
	if len(st.Logs) == 0 {
		t.Fatal("no output")
	}
	for _, f := range strings.Fields(st.Logs[0]) {
		if v, ok := strings.CutPrefix(f, "addr="); ok {
			addr = v
		}
		if v, ok := strings.CutPrefix(f, "key="); ok {
			key = v
		}
	}
	if !strings.HasPrefix(addr, "127.0.0.1:") || len(key) != 32 || st.Page != "http://"+addr+"/ui/#key="+key {
		t.Fatalf("addr %q key %q page %q", addr, key, st.Page)
	}
	h.Stop("pg")
	if h.State("pg").Page != "" {
		t.Fatal("page shown after stop")
	}
}

func tgz(t *testing.T, files map[string]string) []byte {
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	tw.WriteHeader(&tar.Header{Name: "./", Typeflag: tar.TypeDir, Mode: 0o755})
	for name, body := range files {
		mode := int64(0o644)
		if strings.HasSuffix(name, ".sh") {
			mode = 0o755
		}
		tw.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: mode, Size: int64(len(body))})
		tw.Write([]byte(body))
	}
	tw.Close()
	gz.Close()
	return buf.Bytes()
}

func zipped(t *testing.T, files map[string]string) []byte {
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, body := range files {
		h := &zip.FileHeader{Name: name, Method: zip.Deflate}
		h.SetMode(0o644)
		if strings.HasSuffix(name, ".sh") {
			h.SetMode(0o755)
		}
		w, _ := zw.CreateHeader(h)
		w.Write([]byte(body))
	}
	zw.Close()
	return buf.Bytes()
}

func TestInstall(t *testing.T) {
	src := writePlugin(t, t.TempDir(), "folder", "true\n")
	user := t.TempDir()
	h := New(Options{User: user})
	if _, err := h.InstallDir(src); err != nil {
		t.Fatal(err)
	}
	// 再装一次 = 升级，原地替换。
	os.WriteFile(filepath.Join(src, "extra.txt"), []byte("v2"), 0o644)
	if _, err := h.InstallDir(src); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(user, "folder", "extra.txt")); string(b) != "v2" {
		t.Fatal("upgrade did not replace files")
	}

	manifest := `{"id":"net","name":"网上的","version":"2","exec":"run.sh"}`
	archives := map[string][]byte{
		"/net.tar.gz":  tgz(t, map[string]string{"plugin.json": manifest, "run.sh": "#!/bin/sh\n"}),
		"/net.zip":     zipped(t, map[string]string{"net-2/plugin.json": manifest, "net-2/run.sh": "#!/bin/sh\n"}),
		"/evil.tar.gz": tgz(t, map[string]string{"../evil.sh": "#!/bin/sh\n"}),
		"/plain.txt":   []byte("hello"),
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if b, ok := archives[r.URL.Path]; ok {
			w.Write(b)
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()
	ctx := context.Background()
	for _, p := range []string{"/net.tar.gz", "/net.zip"} {
		got, err := h.InstallURL(ctx, srv.URL+p)
		if err != nil || got.ID != "net" {
			t.Fatalf("%s: %+v %v", p, got, err)
		}
		if _, err := ReadManifest(filepath.Join(user, "net")); err != nil {
			t.Fatalf("%s: installed plugin unreadable: %v", p, err)
		}
	}
	for _, p := range []string{"/evil.tar.gz", "/plain.txt", "/missing"} {
		if _, err := h.InstallURL(ctx, srv.URL+p); err == nil {
			t.Errorf("%s: accepted", p)
		}
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(user), "evil.sh")); err == nil {
		t.Fatal("path traversal wrote outside the plugin dir")
	}
	if _, err := h.InstallURL(ctx, "file:///etc/passwd"); err == nil {
		t.Fatal("file:// accepted")
	}
	ents, _ := os.ReadDir(user)
	for _, e := range ents {
		if strings.HasPrefix(e.Name(), ".") {
			t.Fatalf("temp dir left behind: %s", e.Name())
		}
	}
}
