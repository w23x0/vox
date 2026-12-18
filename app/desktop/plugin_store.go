package desktop

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"unicode/utf8"

	"github.com/w23x0/Vox/app/plugin"
)

// 安装只复制清单、可选的入口程序和各页声明的文件。安装、启用、准许某一场的外发是三个独立操作。
type pluginConfig struct {
	Enabled bool              `json:"enabled"`
	Values  map[string]string `json:"values"`
	// Capabilities 是用户逐项授权给这个插件的能力；声明了不等于获准。
	Capabilities []string      `json:"capabilities,omitempty"`
	Source       *pluginSource `json:"source,omitempty"`
}

// pluginSource 记录插件从哪里安装来的，供显示和更新检查；本地目录安装没有来源。
type pluginSource struct {
	Repo        string `json:"repo,omitempty"`
	Tag         string `json:"tag,omitempty"`
	Commit      string `json:"commit,omitempty"`
	Asset       string `json:"asset,omitempty"`
	SHA256      string `json:"sha256,omitempty"`
	InstalledAt string `json:"installedAt,omitempty"`
}
type pluginFile struct {
	PersonalLanguage string                  `json:"personalLanguage,omitempty"`
	Paused           bool                    `json:"paused"`
	Plugins          map[string]pluginConfig `json:"plugins"`
}

// 只打开清单允许的单层文件。校验实际打开的文件，避免检查后被替换成目录外的链接。
func packageFile(dir, name string, limit int64) (*os.File, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	bad := fmt.Errorf("插件文件 %s 缺失、不是普通文件或大小不符合要求", name)
	fi, err := root.Lstat(name)
	if err != nil || !fi.Mode().IsRegular() || fi.Size() == 0 || fi.Size() > limit {
		return nil, bad
	}
	file, err := root.Open(name)
	if err != nil {
		return nil, bad
	}
	got, err := file.Stat()
	if err != nil || !os.SameFile(fi, got) {
		file.Close()
		return nil, bad
	}
	return file, nil
}
func packageText(dir, name string, limit int64) (string, error) {
	f, err := packageFile(dir, name, limit)
	if err != nil {
		return "", err
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil || len(b) == 0 || int64(len(b)) > limit || !utf8.Valid(b) {
		return "", fmt.Errorf("插件文件 %s 需要有效的 UTF-8 内容", name)
	}
	return string(b), nil
}

// readAssets 读出各页声明的文件，键是文件名。
func readAssets(dir string, m plugin.Manifest) (map[string]string, error) {
	assets := map[string]string{}
	remaining := int64(4 << 20)
	for _, v := range m.Views {
		for _, name := range []string{v.HTML, v.CSS, v.Script} {
			if name == "" || assets[name] != "" {
				continue
			}
			text, err := packageText(dir, name, min(2<<20, remaining))
			if err != nil {
				return nil, err
			}
			remaining -= int64(len(text))
			assets[name] = text
		}
	}
	return assets, nil
}

func readPlugin(dir string) (plugin.Manifest, error) {
	var m plugin.Manifest
	raw, err := packageText(dir, "plugin.json", 64<<10)
	if err != nil {
		return m, errors.New("请选择包含有效 plugin.json 的插件目录")
	}
	if err = plugin.Decode([]byte(raw), &m); err != nil {
		return m, err
	}
	if err = m.Validate(); err != nil {
		return m, err
	}
	if m.Entry != "" {
		f, e := packageFile(dir, m.Entry, 256<<20)
		if e != nil {
			return m, e
		}
		f.Close()
	}
	return m, nil
}

func copyProgram(dir, dst, name string) error {
	if name == "" {
		return nil
	}
	in, err := packageFile(dir, name, 256<<20)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(filepath.Join(dst, name), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0700)
	if err != nil {
		return err
	}
	n, err := io.Copy(out, io.LimitReader(in, 256<<20+1))
	if e := out.Close(); err == nil {
		err = e
	}
	if err != nil {
		return err
	}
	if n == 0 || n > 256<<20 {
		return errors.New("入口文件大小不符合要求")
	}
	return nil
}

func (h *pluginHost) dir(id string) string { return filepath.Join(h.root, "plugins", id) }
func (h *pluginHost) config() string       { return filepath.Join(h.root, "app-plugins.json") }
func (h *pluginHost) load() {
	b, err := os.ReadFile(h.config())
	if errors.Is(err, os.ErrNotExist) {
		return
	}
	var f pluginFile
	if err != nil || len(b) > 4<<20 || plugin.Decode(b, &f) != nil || f.Plugins == nil || !plugin.Language(f.PersonalLanguage) {
		h.problem = "插件配置无法读取，已停止加载并保留原文件"
		h.paused = true
		return
	}
	h.paused, h.personalLanguage = f.Paused, f.PersonalLanguage
	for id, c := range f.Plugins {
		if !plugin.ID(id) {
			h.problem = "插件配置标识无效，已停止加载并保留原文件"
			h.plugins = map[string]*installed{}
			h.paused = true
			return
		}
		p := &installed{config: c}
		h.plugins[id] = p
		m, e := readPlugin(h.dir(id))
		if e != nil || m.ID != id || !settingsOK(m, c.Values) {
			p.manifest = plugin.Manifest{ID: id, Name: id}
			p.problem = "安装文件不完整或设置无效，请移除后重新安装"
			p.config.Enabled = false
			continue
		}
		p.config.Capabilities = filterCapabilities(m, p.config.Capabilities)
		p.manifest = m
	}
}

// filterCapabilities 只保留清单声明的能力，按清单里的顺序排列、去重。
func filterCapabilities(m plugin.Manifest, granted []string) []string {
	out := []string{}
	for _, c := range m.Capabilities {
		if slices.Contains(granted, c) {
			out = append(out, c)
		}
	}
	return out
}

func settingsOK(m plugin.Manifest, v map[string]string) bool {
	if len(v) != len(m.Settings) {
		return false
	}
	for _, s := range m.Settings {
		if value, ok := v[s.ID]; !ok || !plugin.Label(value, 4096) || s.Kind == "language" && !plugin.Language(value) {
			return false
		}
	}
	return true
}
func (h *pluginHost) save() error {
	if h.problem != "" {
		return errors.New(h.problem)
	}
	f := pluginFile{Paused: h.paused, PersonalLanguage: h.personalLanguage, Plugins: make(map[string]pluginConfig)}
	for k, p := range h.plugins {
		f.Plugins[k] = p.config
	}
	b, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		return err
	}
	if len(b) > 4<<20 {
		return errors.New("插件配置过大")
	}
	return writeFileAtomic(h.config(), append(b, '\n'))
}

func (h *pluginHost) install(dir string) (string, error) {
	return h.installWithSource(dir, nil)
}

func (h *pluginHost) installWithSource(dir string, source *pluginSource) (string, error) {
	if !filepath.IsAbs(dir) {
		return "", errors.New("请使用插件目录的完整路径")
	}
	if filepath.Base(dir) == "plugin.json" {
		dir = filepath.Dir(dir)
	}
	m, err := readPlugin(dir)
	if err != nil {
		return "", err
	}
	if err = os.MkdirAll(h.dir(""), 0700); err != nil {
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
	if _, ok := h.plugins[m.ID]; ok {
		return "", fmt.Errorf("已经安装了 %s", m.ID)
	}
	dst := h.dir(m.ID)
	if _, e := os.Lstat(dst); !errors.Is(e, os.ErrNotExist) {
		return "", errors.New("目标目录已存在，未覆盖")
	}
	if err = os.Rename(temp, dst); err != nil {
		return "", err
	}
	p := &installed{manifest: m, config: pluginConfig{Values: map[string]string{}, Source: source}}
	for _, s := range m.Settings {
		p.config.Values[s.ID] = s.Default
	}
	h.plugins[m.ID] = p
	if err = h.save(); err != nil {
		delete(h.plugins, m.ID)
		os.RemoveAll(dst)
		return "", err
	}
	h.signal()
	return m.ID, nil
}

// stagePlugin 把清单允许的文件复制到一个临时目录，返回目录路径；调用方负责清理。
func (h *pluginHost) stagePlugin(dir string, m plugin.Manifest) (string, error) {
	temp, err := os.MkdirTemp(h.dir(""), ".install-*")
	if err != nil {
		return "", err
	}
	assets, err := readAssets(dir, m)
	if err != nil {
		os.RemoveAll(temp)
		return "", err
	}
	if err = copyProgram(dir, temp, m.Entry); err != nil {
		os.RemoveAll(temp)
		return "", err
	}
	for name, text := range assets {
		if err = os.WriteFile(filepath.Join(temp, name), []byte(text), 0600); err != nil {
			os.RemoveAll(temp)
			return "", err
		}
	}
	b, _ := json.Marshal(m)
	if err = os.WriteFile(filepath.Join(temp, "plugin.json"), b, 0600); err != nil {
		os.RemoveAll(temp)
		return "", err
	}
	return temp, nil
}

// 外发授权、会话、实时字幕和视图内容均不写入配置。
func (h *pluginHost) configure(id string, enabled *bool, settings map[string]string, remove bool) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	p := h.plugins[id]
	if h.closed || p == nil {
		return errors.New("插件不存在")
	}
	if remove {
		delete(h.plugins, id)
		if err := h.save(); err != nil {
			h.plugins[id] = p
			return err
		}
		h.stopLocked(p)
		h.signal()
		return os.RemoveAll(h.dir(id))
	}
	old := p.config
	if settings != nil {
		if !settingsOK(p.manifest, settings) {
			return errors.New("插件设置与声明不符")
		}
		p.config.Values = maps.Clone(settings)
	}
	if enabled != nil {
		p.config.Enabled = *enabled
	}
	if p.config.Enabled && p.manifest.Version != plugin.Version {
		p.config = old
		return errors.New("请重新安装这个插件")
	}
	if err := h.save(); err != nil {
		p.config = old
		if enabled != nil && !*enabled {
			h.stopLocked(p)
			h.signal()
		}
		return err
	}
	if !p.config.Enabled {
		h.stopLocked(p)
	} else if !maps.Equal(p.config.Values, old.Values) {
		if p.manifest.Entry != "" {
			h.stopLocked(p)
		} else if p.run != nil {
			// 无进程的视图更新设置时保留已授权的来源。
			for _, v := range p.run.views {
				v.revision++
			}
		}
	}
	h.signal()
	if p.config.Enabled && p.run == nil {
		return h.startLocked(p)
	}
	return nil
}

// setCapabilities 设置用户明确授权给插件的能力集合；没声明或不存在的项会报错。
// 和设置一样持久保存，改变了就重启空闲插件进程，撤销的能力立刻失效。
func (h *pluginHost) setCapabilities(id string, caps []string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	p := h.plugins[id]
	if h.closed || p == nil {
		return errors.New("插件不存在")
	}
	if caps == nil {
		caps = []string{}
	}
	seen := map[string]bool{}
	for _, c := range caps {
		if !slices.Contains(p.manifest.Capabilities, c) {
			return fmt.Errorf("插件没有声明 %q 能力", c)
		}
		if seen[c] {
			return fmt.Errorf("能力 %q 重复", c)
		}
		seen[c] = true
	}
	if slices.Equal(p.config.Capabilities, caps) {
		return nil
	}
	old := p.config
	p.config.Capabilities = append([]string(nil), caps...)
	if err := h.save(); err != nil {
		p.config = old
		return err
	}
	if p.run != nil {
		h.stopLocked(p)
	}
	h.signal()
	if p.config.Enabled {
		return h.startLocked(p)
	}
	return nil
}

func (h *pluginHost) pause(v bool) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return errors.New("Vox 正在退出")
	}
	if h.paused == v {
		return nil
	}
	h.paused = v
	err := h.save()
	if err != nil && !v {
		h.paused = true
		return err
	}
	// 暂停即使写盘失败也在本次运行中生效。失效代号让暂停前排队的数据在恢复后也不能出站。
	h.epoch++
	for _, p := range h.plugins {
		if r := p.run; r != nil && r.out != nil {
			h.queue(r, delivery{msg: plugin.Message{Op: "pause", Paused: v}})
		}
	}
	h.signal()
	return err
}

func sortedKeys[K ~string | ~uint64, V any](m map[K]V) []K { return slices.Sorted(maps.Keys(m)) }
