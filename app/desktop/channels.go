package desktop

import (
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/w23x0/Vox/channel"
	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/engine"
	"github.com/w23x0/Vox/transcribe"
)

// 渠道（协议 + 地址 + 密钥 → 模型）的增删改走底座库的 channel 包：同一份文件、同样的 0600 权限和「坏文件不覆盖」。
// 每次改完立刻重建本进程里的租户（engine.Tenant.Replace），语音输入下一段就用新配置，不用重启。
//
// 密钥只进不出：界面能写入、更换、清除，读回来的只有「有没有」。

// ChannelsState 是渠道配置（不含密钥本身）。
type ChannelsState struct {
	Dir   string        `json:"dir"`
	Fresh bool          `json:"fresh"`           // 还没有配置文件，列出的是内置默认渠道
	Error string        `json:"error,omitempty"` // 配置读不出来（这时不能改，免得覆盖用户的文件）
	List  []ChannelInfo `json:"list"`
}

// ChannelInfo 是一个渠道。
type ChannelInfo struct {
	ID       string      `json:"id"`
	Name     string      `json:"name"`
	Driver   string      `json:"driver"`
	Endpoint string      `json:"endpoint,omitempty"`
	Key      bool        `json:"key"` // 有没有填密钥
	Models   []ModelInfo `json:"models"`
}

// ModelInfo 是渠道下的一个模型。
type ModelInfo struct {
	ID          string `json:"id"`
	Title       string `json:"title,omitempty"`
	API         string `json:"api,omitempty"`
	Unavailable string `json:"unavailable,omitempty"` // 为什么打不开；空 = 可用
}

// TranscribeModel 是能做语音输入（整段识别）的一个模型。
type TranscribeModel struct {
	Profile      string   `json:"profile"`
	Label        string   `json:"label"` // 渠道名 / 模型名
	Languages    []string `json:"languages,omitempty"`
	AutoLanguage bool     `json:"autoLanguage"`
	AnyLanguage  bool     `json:"anyLanguage,omitempty"`
	Rate         int      `json:"rate"`
	Realtime     bool     `json:"realtime,omitempty"` // 能边说边出字（声明了 Duplex 识别）
	Unavailable  string   `json:"unavailable,omitempty"`
}

func (m TranscribeModel) canLanguage(lang string) bool {
	t := contract.Transcribe{Languages: m.Languages, AutoLanguage: m.AutoLanguage, AnyLanguage: m.AnyLanguage}
	return t.CanLanguage(lang)
}

// built 是一次重建的结果。
type built struct {
	generation   string // 重建后，本机同名模型不能接续旧的协商
	stamp        string // 重建时两个配置文件的修改时间和大小：变了（别处改过）就重建
	state        ChannelsState
	chs          []channel.Channel
	models       []TranscribeModel
	translations []TranslationModel
}

func (c *Core) fileStamp() string {
	var b strings.Builder
	for _, f := range []string{"app-channels.json", "app-keys.json"} {
		if fi, err := os.Stat(filepath.Join(c.store.Dir(), f)); err == nil {
			fmt.Fprintf(&b, "%d/%d/%o;", fi.ModTime().UnixNano(), fi.Size(), fi.Mode().Perm())
		} else {
			b.WriteString("-;")
		}
	}
	return b.String()
}

// current 返回最新的重建结果；配置文件在别处改过时先重建（不推事件：调用方本来就在取最新状态）。
func (c *Core) current() *built {
	if b := c.built.Load(); b.stamp == c.fileStamp() {
		return b
	}
	c.chMu.Lock()
	defer c.chMu.Unlock()
	if b := c.built.Load(); b.stamp == c.fileStamp() {
		return b
	}
	c.rebuild(false)
	return c.built.Load()
}

func newTenant() (*engine.Engine, *engine.Tenant, error) {
	eng := engine.New(nil)
	t, err := eng.AddTenant(engine.TenantConfig{ID: "desktop", Profiles: map[string]engine.Profile{}})
	return eng, t, err
}

// rebuild 重读渠道和密钥，换掉租户里的模型，算出能做语音输入的模型。调用方持有 c.chMu。
// notify：推 changed 事件（界面里改的要推；读状态时发现文件变了顺手重建的不推，免得界面刷新又触发刷新）。
func (c *Core) rebuild(notify bool) {
	b := &built{generation: rand.Text(), stamp: c.fileStamp(), state: ChannelsState{Dir: c.store.Dir(), List: []ChannelInfo{}}, models: []TranscribeModel{}}
	defer func() {
		c.built.Store(b)
		if notify {
			c.emit("changed", nil)
		}
	}()
	chs, fresh, err := c.store.Load()
	if err != nil {
		b.state.Error = err.Error()
		_ = c.tenant.Replace(map[string]engine.Profile{})
		return
	}
	b.state.Fresh, b.chs = fresh, chs
	keys, kerr := c.store.Keys()
	if kerr != nil {
		b.state.Error = kerr.Error() // 不含密钥内容（channel 包保证）
		keys = map[string]string{}
	}
	profiles, entries := channel.Build(chs, keys)
	if err := c.tenant.Replace(profiles); err != nil {
		b.state.Error = "模型配置换不上：" + err.Error()
	}
	why := map[string]string{}
	for _, e := range entries {
		if kerr != nil && e.Unavailable == "未填写密钥" {
			e.Unavailable = "密钥文件读不出来"
		}
		why[e.Profile] = e.Unavailable
	}
	for _, ch := range chs {
		info := ChannelInfo{ID: ch.ID, Name: ch.Name, Driver: ch.Driver, Endpoint: ch.Endpoint, Key: keys[ch.ID] != "", Models: []ModelInfo{}}
		for _, m := range ch.Models {
			p := channel.ProfileName(ch.ID, m.ID)
			info.Models = append(info.Models, ModelInfo{ID: m.ID, Title: m.Title, API: m.API, Unavailable: why[p]})
			spec := c.channelSpec(ch, m, why[p])
			if model, ok := translationModel(p, ch.Name+" / "+m.Label(), why[p], spec); ok {
				b.translations = append(b.translations, model)
			}
			if tm, ok := transcribeModel(ch, m, why[p], spec); ok {
				b.models = append(b.models, tm)
			}
		}
		b.state.List = append(b.state.List, info)
	}
}

// channelSpec 读取模型的能力。打得开的看租户里的 Spec；打不开的（多半是没填密钥）
// 用一把占位密钥单独打开一次看它声明了什么（只是读声明，不连网），这样没填密钥的识别模型也能列出来、说明原因。
func (c *Core) channelSpec(ch channel.Channel, m channel.Model, unavailable string) *contract.Spec {
	p := channel.ProfileName(ch.ID, m.ID)
	var spec *contract.Spec
	if unavailable == "" {
		if info, ok := c.tenant.Profile(p); ok {
			spec = info.Spec
		}
	} else if d, ok := contract.Lookup(ch.Driver); ok {
		if cc, ok := d.(contract.Channeler); ok {
			if cfg, err := cc.ChannelConfig(contract.ChannelModel{Endpoint: ch.Endpoint, APIKey: "placeholder", Model: m.ID, API: m.API}); err == nil {
				if mod, err := d.Open(cfg); err == nil {
					if desc, ok := mod.(contract.Describer); ok {
						s := desc.Spec()
						spec = &s
					}
				}
			}
		}
	}
	return spec
}

func transcribeModel(ch channel.Channel, m channel.Model, unavailable string, spec *contract.Spec) (TranscribeModel, bool) {
	p := channel.ProfileName(ch.ID, m.ID)
	if spec == nil || spec.Transcribe == nil || !slices.Contains(spec.Modes, contract.Unary) || spec.AudioIn == nil {
		return TranscribeModel{}, false
	}
	tm := TranscribeModel{Profile: p, Label: ch.Name + " / " + m.Label(), Languages: spec.Transcribe.Languages,
		AutoLanguage: spec.Transcribe.AutoLanguage, AnyLanguage: spec.Transcribe.AnyLanguage, Rate: spec.AudioIn.Rate,
		Realtime: transcribe.CanStream(spec), Unavailable: unavailable}
	if tm.Unavailable == "" && (spec.AudioIn.Codec != contract.CodecPCM16 || spec.AudioIn.Channels != 1) {
		tm.Unavailable = "录音格式不适配（需要 16 位单声道 PCM 输入）"
	}
	return tm, true
}

func (c *Core) transcribeModels() []TranscribeModel { return c.current().models }

func (c *Core) currentTenant() *engine.Tenant { return c.tenant }

// editChannels 读 → 改 → 存 → 重建。配置读不出来时不改（不覆盖坏文件）。
func (c *Core) editChannels(fn func(chs []channel.Channel) ([]channel.Channel, error)) error {
	c.chMu.Lock()
	defer c.chMu.Unlock()
	chs, _, err := c.store.Load()
	if err != nil {
		return err
	}
	chs, err = fn(chs)
	if err != nil {
		return err
	}
	_, err = c.store.Save(chs)
	c.rebuild(true)
	return err
}

// SaveChannel 新建（ID 为空）或修改一个渠道，返回它的 ID。协议建好后不能改。
func (c *Core) SaveChannel(in channel.Channel) (string, error) {
	in = in.Normalize()
	if in.Models == nil {
		in.Models = []channel.Model{}
	}
	id := in.ID
	err := c.editChannels(func(chs []channel.Channel) ([]channel.Channel, error) {
		if in.ID == "" {
			if !slices.ContainsFunc(channel.Protocols(), func(p channel.Protocol) bool { return p.Driver == in.Driver }) {
				return nil, fmt.Errorf("不支持的协议 %q", in.Driver)
			}
			in.ID = channel.NewID(in.Name, in.Driver, func(s string) bool {
				return slices.ContainsFunc(chs, func(ch channel.Channel) bool { return ch.ID == s })
			})
			id = in.ID
			return append(chs, in), nil
		}
		i := slices.IndexFunc(chs, func(ch channel.Channel) bool { return ch.ID == in.ID })
		if i < 0 {
			return nil, errors.New("这个渠道已经不在了（可能在别处删掉了），请刷新")
		}
		if in.Driver != chs[i].Driver {
			return nil, errors.New("渠道建好后不能换协议：请新建一个渠道")
		}
		chs[i] = in
		return chs, nil
	})
	return id, err
}

// DeleteChannel 删掉渠道和它的密钥。
func (c *Core) DeleteChannel(id string) error {
	err := c.editChannels(func(chs []channel.Channel) ([]channel.Channel, error) {
		i := slices.IndexFunc(chs, func(ch channel.Channel) bool { return ch.ID == id })
		if i < 0 {
			return nil, errors.New("这个渠道已经不在了")
		}
		return slices.Delete(chs, i, i+1), nil
	})
	if err != nil {
		return err
	}
	c.chMu.Lock()
	defer c.chMu.Unlock()
	kerr := c.store.SetKey(id, "")
	c.rebuild(true)
	if kerr != nil {
		return fmt.Errorf("渠道已删除，但密钥没能从密钥文件里删掉：%w", kerr)
	}
	return nil
}

// SetKey 写入或更换（key 非空）、清除（key 为空）渠道的密钥。还没有渠道文件时先把内置渠道写下来，
// 免得密钥挂在一个只存在于内存里的渠道上。
func (c *Core) SetKey(id, key string) error {
	key = strings.TrimSpace(key)
	if strings.ContainsAny(key, "\r\n\t ") {
		return errors.New("密钥里不能有空白或换行，请检查是不是多粘了内容")
	}
	c.chMu.Lock()
	defer c.chMu.Unlock()
	chs, fresh, err := c.store.Load()
	if err != nil {
		return err
	}
	if !slices.ContainsFunc(chs, func(ch channel.Channel) bool { return ch.ID == id }) {
		return errors.New("这个渠道已经不在了")
	}
	if fresh && key != "" {
		if _, err := c.store.Save(chs); err != nil {
			return err
		}
	}
	err = c.store.SetKey(id, key)
	c.rebuild(true)
	return err
}
