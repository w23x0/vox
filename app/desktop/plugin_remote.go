package desktop

import (
	"archive/zip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/w23x0/Vox/app/plugin"
)

const defaultGitHubAPI = "https://api.github.com"

// 插件从任意 GitHub 仓库的 Release 安装，不 clone 默认分支：
//   - 发布包是 .zip，文件名按 -/_/. 分词后要同时带当前系统（GOOS 或常见别名）和架构（GOARCH 或别名）；
//   - 包内是 plugin.json、入口程序和页面文件等平铺文件，不能有子目录；
//   - 下载后核对 GitHub 提供的 sha256 digest，或同一次发布里的 SHA256SUMS / checksums.txt。
// 记录来源仓库、tag、提交和摘要，更新由用户再次选择 Release 触发，不自动追 HEAD。

type PluginRelease struct {
	Tag         string               `json:"tag"`
	Name        string               `json:"name,omitempty"`
	Prerelease  bool                 `json:"prerelease,omitempty"`
	PublishedAt time.Time            `json:"publishedAt,omitempty"`
	Body        string               `json:"body,omitempty"`
	Assets      []PluginReleaseAsset `json:"assets"`
}

type PluginReleaseAsset struct {
	Name string `json:"name"`
	Size int64  `json:"size"`
}

type ghRelease struct {
	TagName         string    `json:"tag_name"`
	Name            string    `json:"name"`
	Body            string    `json:"body"`
	Draft           bool      `json:"draft"`
	Prerelease      bool      `json:"prerelease"`
	PublishedAt     time.Time `json:"published_at"`
	TargetCommitish string    `json:"target_commitish"`
	Assets          []ghAsset `json:"assets"`
}

type ghAsset struct {
	Name               string `json:"name"`
	Size               int64  `json:"size"`
	BrowserDownloadURL string `json:"browser_download_url"`
	Digest             string `json:"digest"`
}

const (
	maxPluginPackage = 512 << 20
	maxPluginFile    = 256 << 20
	maxPluginFiles   = 64
)

func parseGitHubRepo(s string) (string, error) {
	raw := strings.TrimSpace(s)
	if raw == "" {
		return "", errors.New("请填写 GitHub 仓库，例如 owner/repo")
	}
	var path string
	switch {
	case strings.HasPrefix(raw, "git@github.com:"):
		path = strings.TrimPrefix(raw, "git@github.com:")
	case strings.Contains(raw, "://"):
		u, err := url.Parse(raw)
		if err != nil || (u.Host != "github.com" && u.Host != "www.github.com") {
			return "", errors.New("只支持 github.com 上的仓库")
		}
		path = strings.TrimPrefix(u.Path, "/")
	default:
		if strings.HasPrefix(raw, "github.com/") {
			path = strings.TrimPrefix(raw, "github.com/")
		} else {
			path = raw
		}
	}
	path = strings.TrimSuffix(strings.TrimSpace(path), "/")
	path = strings.TrimSuffix(path, ".git")
	parts := strings.Split(path, "/")
	if len(parts) != 2 {
		return "", errors.New("仓库格式应为 owner/repo 或 https://github.com/owner/repo")
	}
	for _, p := range parts {
		if p == "" || len(p) > 100 {
			return "", errors.New("仓库用户名或名称无效")
		}
		for _, r := range p {
			if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_' || r == '.') {
				return "", errors.New("仓库用户名或名称无效")
			}
		}
	}
	return parts[0] + "/" + parts[1], nil
}

func (h *pluginHost) ghEndpoint() string {
	base := strings.TrimRight(h.githubAPI, "/")
	if base == "" {
		base = defaultGitHubAPI
	}
	return base
}

func (h *pluginHost) ghClient() *http.Client {
	if h.httpClient != nil {
		return h.httpClient
	}
	return &http.Client{Timeout: 2 * time.Minute}
}

func githubErrorMessage(body []byte, status int) string {
	var msg struct {
		Message string `json:"message"`
	}
	_ = json.Unmarshal(body, &msg)
	if msg.Message != "" {
		if len([]rune(msg.Message)) > 240 {
			msg.Message = string([]rune(msg.Message)[:240]) + "…"
		}
		return fmt.Sprintf("GitHub 接口返回 %d：%s", status, msg.Message)
	}
	return fmt.Sprintf("GitHub 接口返回 HTTP %d", status)
}

func (h *pluginHost) ghGet(ctx context.Context, rawURL string, limit int64, out any) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", "Vox")
	resp, err := h.ghClient().Do(req)
	if err != nil {
		return nil, fmt.Errorf("连接 GitHub 失败：%w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode/100 != 2 {
		return nil, errors.New(githubErrorMessage(body, resp.StatusCode))
	}
	if int64(len(body)) > limit {
		return nil, errors.New("GitHub 返回内容过大")
	}
	if out != nil {
		if err := json.Unmarshal(body, out); err != nil {
			return nil, fmt.Errorf("GitHub 返回内容无法解析：%w", err)
		}
	}
	return body, nil
}

func (h *pluginHost) fetchReleases(ctx context.Context, repo string) ([]ghRelease, error) {
	var list []ghRelease
	u := h.ghEndpoint() + "/repos/" + repo + "/releases?per_page=30"
	if _, err := h.ghGet(ctx, u, 4<<20, &list); err != nil {
		return nil, err
	}
	out := make([]ghRelease, 0, len(list))
	for _, r := range list {
		if !r.Draft {
			out = append(out, r)
		}
	}
	return out, nil
}

func (h *pluginHost) releases(repo string) ([]PluginRelease, error) {
	canonical, err := parseGitHubRepo(repo)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(h.ctx, 2*time.Minute)
	defer cancel()
	list, err := h.fetchReleases(ctx, canonical)
	if err != nil {
		return nil, err
	}
	out := make([]PluginRelease, 0, len(list))
	for _, r := range list {
		rel := PluginRelease{Tag: r.TagName, Name: r.Name, Prerelease: r.Prerelease, PublishedAt: r.PublishedAt, Body: r.Body}
		for _, a := range r.Assets {
			rel.Assets = append(rel.Assets, PluginReleaseAsset{Name: a.Name, Size: a.Size})
		}
		out = append(out, rel)
	}
	return out, nil
}

func (h *pluginHost) fetchRelease(ctx context.Context, repo, tag string) (ghRelease, error) {
	var rel ghRelease
	var u string
	if strings.TrimSpace(tag) == "" {
		u = h.ghEndpoint() + "/repos/" + repo + "/releases/latest"
	} else {
		u = h.ghEndpoint() + "/repos/" + repo + "/releases/tags/" + url.PathEscape(tag)
	}
	if _, err := h.ghGet(ctx, u, 4<<20, &rel); err != nil {
		return rel, err
	}
	if rel.Draft || rel.TagName == "" {
		return rel, errors.New("没有可用的发布版本")
	}
	return rel, nil
}

func normalizeOS(s string) string {
	switch s {
	case "darwin":
		return "darwin"
	case "linux":
		return "linux"
	case "windows":
		return "windows"
	case "macos", "osx":
		return "darwin"
	case "win":
		return "windows"
	}
	return s
}

func normalizeArch(s string) string {
	switch s {
	case "amd64", "x86_64", "x64":
		return "amd64"
	case "arm64", "aarch64":
		return "arm64"
	case "386", "i386", "x86":
		return "386"
	case "arm", "armv7":
		return "arm"
	}
	return s
}

func assetTokens(name string) []string {
	name = strings.ToLower(strings.TrimSuffix(name, filepath.Ext(name)))
	return strings.FieldsFunc(name, func(r rune) bool { return r == '-' || r == '_' || r == '.' })
}

func selectReleaseAsset(assets []ghAsset) (ghAsset, error) {
	wantOS, wantArch := runtime.GOOS, runtime.GOARCH
	var matches []ghAsset
	var zips []string
	for _, a := range assets {
		if !strings.HasSuffix(strings.ToLower(a.Name), ".zip") {
			continue
		}
		zips = append(zips, a.Name)
		var osOK, archOK bool
		for _, t := range assetTokens(a.Name) {
			if normalizeOS(t) == wantOS {
				osOK = true
			}
			if normalizeArch(t) == wantArch {
				archOK = true
			}
		}
		if osOK && archOK {
			matches = append(matches, a)
		}
	}
	if len(matches) == 1 {
		return matches[0], nil
	}
	if len(matches) > 1 {
		names := make([]string, len(matches))
		for i, a := range matches {
			names[i] = a.Name
		}
		return ghAsset{}, fmt.Errorf("发布里有多个适配 %s-%s 的压缩包：%s", wantOS, wantArch, strings.Join(names, "、"))
	}
	if len(zips) == 0 {
		return ghAsset{}, errors.New("这个发布里没有 .zip 插件包")
	}
	return ghAsset{}, fmt.Errorf("发布里没有带 %s 和 %s 的 .zip 插件包（现有：%s）", wantOS, wantArch, strings.Join(zips, "、"))
}

func validChecksum(s string) bool {
	if len(s) != 64 {
		return false
	}
	_, err := hex.DecodeString(s)
	return err == nil
}

func parseChecksumFile(text, assetName string) string {
	for _, line := range strings.Split(text, "\n") {
		fields := strings.Fields(strings.TrimSpace(line))
		if len(fields) == 0 {
			continue
		}
		if len(fields) == 1 && validChecksum(fields[0]) {
			return strings.ToLower(fields[0])
		}
		if len(fields) >= 2 && validChecksum(fields[0]) {
			name := strings.TrimPrefix(fields[1], "*")
			if name == assetName {
				return strings.ToLower(fields[0])
			}
		}
	}
	return ""
}

func (h *pluginHost) expectedDigest(ctx context.Context, repo string, rel ghRelease, asset ghAsset) (string, error) {
	d := strings.TrimSpace(asset.Digest)
	if d != "" {
		low := strings.ToLower(d)
		if !strings.HasPrefix(low, "sha256:") {
			return "", fmt.Errorf("发布摘要格式不支持：%s", d)
		}
		sum := strings.TrimPrefix(low, "sha256:")
		if !validChecksum(sum) {
			return "", errors.New("发布包摘要无效")
		}
		return sum, nil
	}
	var candidates []ghAsset
	for _, a := range rel.Assets {
		if a.Name == asset.Name+".sha256" {
			candidates = append(candidates, a)
			continue
		}
		switch strings.ToLower(a.Name) {
		case "sha256sums", "sha256sums.txt", "checksums", "checksums.txt", "sha256.txt":
			candidates = append(candidates, a)
		}
	}
	for _, a := range candidates {
		if a.BrowserDownloadURL == "" {
			continue
		}
		body, err := h.ghGet(ctx, a.BrowserDownloadURL, 1<<20, nil)
		if err != nil {
			return "", fmt.Errorf("下载校验文件 %s 失败：%w", a.Name, err)
		}
		if sum := parseChecksumFile(string(body), asset.Name); sum != "" {
			return sum, nil
		}
	}
	return "", errors.New("发布包缺少可用的 sha256 摘要或 SHA256SUMS / checksums.txt 校验文件")
}

func (h *pluginHost) downloadAsset(ctx context.Context, asset ghAsset, expected string) (string, string, error) {
	if asset.BrowserDownloadURL == "" {
		return "", "", errors.New("发布附件没有下载地址")
	}
	if asset.Size <= 0 || asset.Size > maxPluginPackage {
		return "", "", errors.New("发布包大小不符合要求")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, asset.BrowserDownloadURL, nil)
	if err != nil {
		return "", "", err
	}
	req.Header.Set("User-Agent", "Vox")
	resp, err := h.ghClient().Do(req)
	if err != nil {
		return "", "", fmt.Errorf("下载插件包失败：%w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return "", "", errors.New(githubErrorMessage(body, resp.StatusCode))
	}
	f, err := os.CreateTemp("", "vox-plugin-*.zip")
	if err != nil {
		return "", "", err
	}
	name := f.Name()
	cleanup := func() {
		f.Close()
		os.Remove(name)
	}
	sum := sha256.New()
	n, err := io.Copy(io.MultiWriter(f, sum), io.LimitReader(resp.Body, asset.Size+1))
	if err != nil {
		cleanup()
		return "", "", fmt.Errorf("下载插件包失败：%w", err)
	}
	if cerr := f.Close(); cerr != nil {
		cleanup()
		return "", "", cerr
	}
	if n != asset.Size {
		cleanup()
		return "", "", fmt.Errorf("插件包大小与发布记录不符（收到 %d 字节，发布写的是 %d 字节）", n, asset.Size)
	}
	got := hex.EncodeToString(sum.Sum(nil))
	if expected != "" && !strings.EqualFold(got, expected) {
		cleanup()
		return "", "", errors.New("插件包的 sha256 摘要与发布记录不符")
	}
	return name, got, nil
}

func validBundleFile(name string) bool {
	if name == "" || len(name) > 80 || name != filepath.Base(name) || strings.ContainsAny(name, `/\`) {
		return false
	}
	for i, r := range name {
		ok := r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || i > 0 && (r == '.' || r == '_' || r == '-')
		if !ok {
			return false
		}
	}
	return true
}

func extractPluginZip(path string) (string, error) {
	zr, err := zip.OpenReader(path)
	if err != nil {
		return "", fmt.Errorf("插件包不是有效的 zip：%w", err)
	}
	defer zr.Close()
	if len(zr.File) == 0 || len(zr.File) > maxPluginFiles {
		return "", errors.New("插件包里的文件数量不符合要求")
	}
	dir, err := os.MkdirTemp("", "vox-plugin-*")
	if err != nil {
		return "", err
	}
	ok := false
	defer func() {
		if !ok {
			os.RemoveAll(dir)
		}
	}()
	seen := map[string]bool{}
	var total uint64
	for _, f := range zr.File {
		if !validBundleFile(f.Name) || f.FileInfo().IsDir() || f.Mode()&os.ModeSymlink != 0 || f.Mode()&os.ModeType != 0 {
			return "", fmt.Errorf("插件包必须是根目录下的平铺普通文件，发现 %q", f.Name)
		}
		low := strings.ToLower(f.Name)
		if seen[low] {
			return "", fmt.Errorf("插件包里有重复文件 %q", f.Name)
		}
		seen[low] = true
		if f.UncompressedSize64 == 0 || f.UncompressedSize64 > maxPluginFile {
			return "", fmt.Errorf("插件包里的 %s 大小不符合要求", f.Name)
		}
		total += f.UncompressedSize64
		if total > maxPluginPackage {
			return "", errors.New("插件包解压后过大")
		}
		rc, err := f.Open()
		if err != nil {
			return "", err
		}
		out, err := os.OpenFile(filepath.Join(dir, f.Name), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err != nil {
			rc.Close()
			return "", err
		}
		n, copyErr := io.Copy(out, io.LimitReader(rc, int64(f.UncompressedSize64)+1))
		closeErr := out.Close()
		rc.Close()
		if copyErr != nil {
			return "", copyErr
		}
		if closeErr != nil {
			return "", closeErr
		}
		if uint64(n) != f.UncompressedSize64 {
			return "", fmt.Errorf("插件包里的 %s 大小与压缩清单不符", f.Name)
		}
	}
	ok = true
	return dir, nil
}

func (h *pluginHost) resolveCommit(ctx context.Context, repo, tag string) string {
	var out struct {
		SHA string `json:"sha"`
	}
	u := h.ghEndpoint() + "/repos/" + repo + "/commits/" + url.PathEscape(tag)
	if _, err := h.ghGet(ctx, u, 1<<20, &out); err != nil {
		return ""
	}
	if len(out.SHA) >= 7 && len(out.SHA) <= 64 {
		for _, r := range out.SHA {
			if !(r >= '0' && r <= '9' || r >= 'a' && r <= 'f' || r >= 'A' && r <= 'F') {
				return ""
			}
		}
		return out.SHA
	}
	return ""
}

func (h *pluginHost) installRelease(repo, tag string) (string, error) {
	canonical, err := parseGitHubRepo(repo)
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(h.ctx, 5*time.Minute)
	defer cancel()
	rel, err := h.fetchRelease(ctx, canonical, tag)
	if err != nil {
		return "", err
	}
	asset, err := selectReleaseAsset(rel.Assets)
	if err != nil {
		return "", err
	}
	expected, err := h.expectedDigest(ctx, canonical, rel, asset)
	if err != nil {
		return "", err
	}
	zipPath, sum, err := h.downloadAsset(ctx, asset, expected)
	if err != nil {
		return "", err
	}
	defer os.Remove(zipPath)
	dir, err := extractPluginZip(zipPath)
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(dir)
	m, err := readPlugin(dir)
	if err != nil {
		return "", fmt.Errorf("发布包里的插件清单无效：%w", err)
	}
	source := &pluginSource{
		Repo: canonical, Tag: rel.TagName, Asset: asset.Name, SHA256: sum,
		InstalledAt: time.Now().UTC().Format(time.RFC3339),
	}
	if commit := h.resolveCommit(ctx, canonical, rel.TagName); commit != "" {
		source.Commit = commit
	}
	h.mu.Lock()
	_, exists := h.plugins[m.ID]
	h.mu.Unlock()
	if exists {
		return h.updateFromSource(dir, m, source)
	}
	return h.installWithSource(dir, source)
}

func (h *pluginHost) updateFromSource(dir string, m plugin.Manifest, source *pluginSource) (string, error) {
	if err := os.MkdirAll(h.dir(""), 0700); err != nil {
		return "", err
	}
	temp, err := h.stagePlugin(dir, m)
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(temp)
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed || h.problem != "" {
		return "", errors.New("当前无法安装插件")
	}
	p := h.plugins[m.ID]
	if p == nil {
		return "", fmt.Errorf("插件 %s 已经不在了", m.ID)
	}
	if p.config.Source == nil || p.config.Source.Repo != source.Repo {
		return "", fmt.Errorf("已经安装了 %s；只会更新从同一 GitHub 仓库安装的插件，其他来源请先移除", m.ID)
	}
	if p.manifest.Version != plugin.Version || m.Version != plugin.Version {
		return "", errors.New("插件协议版本不一致，请更新 Vox")
	}
	oldVals := p.config.Values
	vals := map[string]string{}
	for _, s := range m.Settings {
		v, ok := oldVals[s.ID]
		if !ok || !plugin.Label(v, 4096) || s.Kind == "language" && !plugin.Language(v) {
			v = s.Default
		}
		vals[s.ID] = v
	}
	oldManifest, oldConfig := p.manifest, p.config
	newConfig := pluginConfig{
		Enabled:      p.config.Enabled,
		Values:       vals,
		Capabilities: filterCapabilities(m, p.config.Capabilities),
		Source:       source,
	}
	h.stopLocked(p)
	dst := h.dir(m.ID)
	backup := dst + ".old-" + fmt.Sprint(time.Now().UnixNano())
	if err := os.Rename(dst, backup); err != nil && !errors.Is(err, os.ErrNotExist) {
		p.config = oldConfig
		h.startIfEnabledLocked(p)
		return "", err
	}
	if err := os.Rename(temp, dst); err != nil {
		if _, e := os.Stat(backup); e == nil {
			_ = os.Rename(backup, dst)
		}
		p.config = oldConfig
		h.startIfEnabledLocked(p)
		return "", err
	}
	p.manifest, p.config, p.problem = m, newConfig, ""
	if err := h.save(); err != nil {
		p.manifest, p.config = oldManifest, oldConfig
		os.RemoveAll(dst)
		if _, e := os.Stat(backup); e == nil {
			_ = os.Rename(backup, dst)
		}
		h.startIfEnabledLocked(p)
		return "", err
	}
	os.RemoveAll(backup)
	h.signal()
	if p.config.Enabled {
		if err := h.startLocked(p); err != nil {
			return "", err
		}
	}
	return m.ID, nil
}

func (h *pluginHost) startIfEnabledLocked(p *installed) {
	if p.config.Enabled && p.run == nil {
		_ = h.startLocked(p)
	}
}
