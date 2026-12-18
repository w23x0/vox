package desktop

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
)

func mustJSONBytes(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return b
}

func makePluginZip(t *testing.T, id, name string, settings []map[string]any, extra map[string][]byte) ([]byte, string) {
	t.Helper()
	manifest := map[string]any{
		"version": 1,
		"id":      id,
		"name":    name,
		"views":   []map[string]any{{"id": "main", "name": "页", "accepts": []string{"text"}}},
	}
	if settings != nil {
		manifest["settings"] = settings
	}
	files := map[string][]byte{"plugin.json": mustJSONBytes(manifest)}
	for k, v := range extra {
		files[k] = v
	}
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, name := range sortedKeys(files) {
		w, err := zw.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write(files[name]); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(buf.Bytes())
	return buf.Bytes(), hex.EncodeToString(sum[:])
}

type ghFixture struct {
	tag          string
	assetName    string
	zip          []byte
	sha          string
	digest       bool
	checksumBody string
	checksumName string
	extraAssets  []string
	commit       string
}

type fakeGitHub struct {
	mu       sync.Mutex
	releases []ghFixture
	requests []string
	srv      *httptest.Server
}

func newFakeGitHub(t *testing.T, releases []ghFixture) *fakeGitHub {
	f := &fakeGitHub{releases: releases}
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		f.requests = append(f.requests, r.Method+" "+r.URL.Path)
		f.mu.Unlock()
		switch {
		case r.URL.Path == "/repos/owner/repo/releases" || strings.HasSuffix(r.URL.Path, "/releases"):
			list := []map[string]any{}
			for _, rel := range f.releases {
				list = append(list, f.releaseJSON(rel))
			}
			json.NewEncoder(w).Encode(list)
		case strings.Contains(r.URL.Path, "/releases/tags/"):
			tag := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
			for _, rel := range f.releases {
				if rel.tag == tag {
					json.NewEncoder(w).Encode(f.releaseJSON(rel))
					return
				}
			}
			http.NotFound(w, r)
		case strings.HasSuffix(r.URL.Path, "/releases/latest"):
			if len(f.releases) == 0 {
				http.NotFound(w, r)
				return
			}
			json.NewEncoder(w).Encode(f.releaseJSON(f.releases[0]))
		case strings.HasPrefix(r.URL.Path, "/repos/") && strings.Contains(r.URL.Path, "/commits/"):
			json.NewEncoder(w).Encode(map[string]string{"sha": "0123456789abcdef0123456789abcdef01234567"})
		case strings.HasPrefix(r.URL.Path, "/download/"):
			tag := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/download/"), ".zip")
			for _, rel := range f.releases {
				if rel.tag == tag {
					w.Write(rel.zip)
					return
				}
			}
			http.NotFound(w, r)
		case strings.HasPrefix(r.URL.Path, "/checksum/"):
			for _, rel := range f.releases {
				if strings.HasSuffix(r.URL.Path, "/"+rel.checksumName) {
					w.Write([]byte(rel.checksumBody))
					return
				}
			}
			http.NotFound(w, r)
		default:
			http.NotFound(w, r)
		}
	})
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeGitHub) releaseJSON(rel ghFixture) map[string]any {
	assets := []map[string]any{}
	add := func(name string, data []byte, digest string) {
		url := f.srv.URL + "/download/" + rel.tag + ".zip"
		if strings.Contains(name, "SUM") || strings.Contains(name, "checksum") {
			url = f.srv.URL + "/checksum/" + rel.tag + "/" + name
			data = []byte(rel.checksumBody)
		}
		assets = append(assets, map[string]any{
			"name": name, "size": len(data), "browser_download_url": url, "digest": digest,
		})
	}
	for _, n := range rel.extraAssets {
		add(n, []byte("wrong"), "")
	}
	digest := ""
	if rel.digest {
		digest = "sha256:" + rel.sha
	}
	add(rel.assetName, rel.zip, digest)
	if rel.checksumName != "" {
		add(rel.checksumName, nil, "")
	}
	return map[string]any{
		"tag_name": rel.tag, "name": rel.tag, "body": "notes " + rel.tag,
		"draft": false, "prerelease": false, "published_at": "2026-12-18T00:00:00Z",
		"assets": assets,
	}
}

func newRemoteCore(t *testing.T, api string, client *http.Client) *Core {
	t.Helper()
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	dir := t.TempDir()
	c, err := New(Options{
		Shell: "test", Exec: []string{"/x/vox"},
		ConfigDir: filepath.Join(dir, "config"), AutostartDir: filepath.Join(dir, "autostart"),
		GitHubAPI: api, HTTPClient: client,
		Recorder: &fakeRecorder{}, Output: (&fakeTools{}).output(true), Notify: func(string, string) {},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	return c
}

func callJSON(t *testing.T, c *Core, method string, params any, out any) error {
	t.Helper()
	raw, _ := json.Marshal(params)
	v, err := c.Call(method, raw)
	if err != nil {
		return err
	}
	if out != nil {
		b, _ := json.Marshal(v)
		if err := json.Unmarshal(b, out); err != nil {
			t.Fatal(err)
		}
	}
	return nil
}

func TestParseGitHubRepo(t *testing.T) {
	for _, in := range []string{"owner/repo", "https://github.com/owner/repo", "https://github.com/owner/repo.git", "git@github.com:owner/repo.git", "github.com/owner/repo/"} {
		if got, err := parseGitHubRepo(in); err != nil || got != "owner/repo" {
			t.Errorf("parseGitHubRepo(%q)=%q,%v", in, got, err)
		}
	}
	for _, in := range []string{"", "owner", "https://gitlab.com/owner/repo", "owner/repo/tree/x", "owner/repo?x=1/"} {
		if got, err := parseGitHubRepo(in); err == nil {
			t.Errorf("parseGitHubRepo(%q) 应拒绝，实际 %q", in, got)
		}
	}
}

func TestPluginReleaseInstallAndUpdate(t *testing.T) {
	zip1, sha1 := makePluginZip(t, "test.remote", "远程插件", []map[string]any{
		{"id": "greeting", "label": "问候", "default": "hi"},
	}, nil)
	zip2, sha2 := makePluginZip(t, "test.remote", "远程插件", []map[string]any{
		{"id": "greeting", "label": "问候", "default": "hi"},
		{"id": "extra", "label": "新选项", "default": "new"},
	}, nil)
	otherOS := "darwin"
	otherArch := "arm64"
	if runtime.GOOS == "darwin" {
		otherOS = "linux"
	}
	if runtime.GOARCH == "arm64" {
		otherArch = "amd64"
	}
	gh := newFakeGitHub(t, []ghFixture{
		{tag: "v1.3.0", assetName: fmt.Sprintf("test-%s-%s.zip", runtime.GOOS, runtime.GOARCH), zip: zip2, sha: sha2, digest: true,
			extraAssets: []string{fmt.Sprintf("test-%s-%s.zip", otherOS, otherArch)}},
		{tag: "v1.2.0", assetName: fmt.Sprintf("test-%s-%s.zip", runtime.GOOS, runtime.GOARCH), zip: zip1, sha: sha1, digest: true},
	})
	c := newRemoteCore(t, gh.srv.URL, gh.srv.Client())

	var releases []PluginRelease
	if err := callJSON(t, c, "pluginReleases", map[string]string{"repo": "owner/repo"}, &releases); err != nil {
		t.Fatal(err)
	}
	if len(releases) != 2 || releases[0].Tag != "v1.3.0" || len(releases[0].Assets) == 0 {
		t.Fatalf("发布列表不对：%+v", releases)
	}

	if err := callJSON(t, c, "installPluginRelease", map[string]string{"repo": "https://github.com/owner/repo", "tag": "v1.2.0"}, nil); err != nil {
		t.Fatal(err)
	}
	ws, _ := c.Call("workspace", nil)
	wsb, _ := json.Marshal(ws)
	if !strings.Contains(string(wsb), `"tag":"v1.2.0"`) || !strings.Contains(string(wsb), `"repo":"owner/repo"`) || !strings.Contains(string(wsb), `"sha256":"`+sha1+`"`) {
		t.Fatalf("安装来源没有记录：%s", wsb)
	}
	// 用户设置和能力授权在更新后保留。
	if err := callJSON(t, c, "configurePlugin", map[string]any{"id": "test.remote", "settings": map[string]string{"greeting": "hello"}}, nil); err != nil {
		t.Fatal(err)
	}
	if err := callJSON(t, c, "setPluginCapabilities", map[string]any{"id": "test.remote", "capabilities": []string{}}, nil); err != nil {
		t.Fatal(err)
	}
	if err := callJSON(t, c, "installPluginRelease", map[string]string{"repo": "owner/repo", "tag": "v1.3.0"}, nil); err != nil {
		t.Fatal(err)
	}
	var w Workspace
	callJSON(t, c, "workspace", nil, &w)
	p := getPlugin(w, "test.remote")
	if p.Source == nil || p.Source.Tag != "v1.3.0" || p.Source.Asset != fmt.Sprintf("test-%s-%s.zip", runtime.GOOS, runtime.GOARCH) ||
		p.Source.SHA256 != sha2 || p.Source.Commit == "" {
		t.Fatalf("更新后的来源不对：%+v", p.Source)
	}
	if p.Settings["greeting"] != "hello" || p.Settings["extra"] != "new" {
		t.Fatalf("更新后设置没保留或没补默认值：%+v", p.Settings)
	}
	// 没有走 git clone 或默认分支。
	gh.mu.Lock()
	for _, req := range gh.requests {
		if strings.Contains(req, "/git/") || strings.Contains(req, "clone") || strings.Contains(req, "/zipball") || strings.Contains(req, "/tarball") {
			t.Fatalf("不应 clone 仓库或下载默认分支：%v", req)
		}
	}
	gh.mu.Unlock()

	// 校验和文件也能用，且摘要不对必须拒绝。
	zip3, sha3 := makePluginZip(t, "test.other", "校验插件", nil, nil)
	gh.mu.Lock()
	gh.releases = append(gh.releases, ghFixture{tag: "v2.0.0", assetName: fmt.Sprintf("other-%s-%s.zip", runtime.GOOS, runtime.GOARCH), zip: zip3, sha: sha3,
		checksumName: "SHA256SUMS", checksumBody: sha3 + "  " + fmt.Sprintf("other-%s-%s.zip", runtime.GOOS, runtime.GOARCH) + "\n"})
	gh.releases = append(gh.releases, ghFixture{tag: "v2.1.0", assetName: fmt.Sprintf("bad-%s-%s.zip", runtime.GOOS, runtime.GOARCH), zip: zip3, sha: strings.Repeat("0", 64), digest: true})
	gh.releases = append(gh.releases, ghFixture{tag: "v2.2.0", assetName: fmt.Sprintf("bad-%s-%s.zip", runtime.GOOS, runtime.GOARCH), zip: zip3, sha: "", digest: false})
	gh.mu.Unlock()
	if err := callJSON(t, c, "installPluginRelease", map[string]string{"repo": "owner/repo", "tag": "v2.0.0"}, nil); err != nil {
		t.Fatalf("用 SHA256SUMS 安装失败：%v", err)
	}
	if err := callJSON(t, c, "installPluginRelease", map[string]string{"repo": "owner/repo", "tag": "v2.1.0"}, nil); err == nil || !strings.Contains(err.Error(), "sha256") {
		t.Fatalf("摘要不符应拒绝：%v", err)
	}
	if err := callJSON(t, c, "installPluginRelease", map[string]string{"repo": "owner/repo", "tag": "v2.2.0"}, nil); err == nil || !strings.Contains(err.Error(), "校验") {
		t.Fatalf("缺少摘要应拒绝：%v", err)
	}
	// 平台不匹配的发布拒绝安装。
	onlyWrong := newFakeGitHub(t, []ghFixture{{tag: "v3.0.0", assetName: fmt.Sprintf("x-%s-%s.zip", otherOS, otherArch), zip: zip1, sha: sha1, digest: true}})
	c2 := newRemoteCore(t, onlyWrong.srv.URL, onlyWrong.srv.Client())
	if err := callJSON(t, c2, "installPluginRelease", map[string]string{"repo": "owner/repo"}, nil); err == nil || !strings.Contains(err.Error(), "没有带") {
		t.Fatalf("平台不匹配应拒绝：%v", err)
	}
	// 无标记本地目录安装仍是单独入口。
	dir := t.TempDir()
	os.WriteFile(filepath.Join(dir, "plugin.json"), mustJSONBytes(map[string]any{
		"version": 1, "id": "test.local", "name": "本地",
		"views": []map[string]any{{"id": "v", "name": "页", "accepts": []string{"text"}}},
	}), 0o600)
	if err := callJSON(t, c2, "installPlugin", map[string]string{"path": dir}, nil); err != nil {
		t.Fatal(err)
	}
}
