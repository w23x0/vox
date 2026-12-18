package desktop

import (
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"sync"

	"github.com/w23x0/Vox/app/plugin"
	"github.com/w23x0/Vox/routing"
)

// 用户给插件的一项请求选一个来源，其余的由这里接好：需要时打开麦克风或抓程序的声音，
// 需要翻译时选一个能用的模型。窗口随时会关，所以没人再用时也由这里收回，不靠窗口记得关。

// routeChoice 的 Source 是 "microphone"、"program:程序标识"、"stream:流编号"，空串是停止。
type routeChoice struct {
	ID, Port string
	Revision uint64
	Source   string
}

type routes struct {
	mu      sync.Mutex
	wake    chan struct{}
	mic     bool              // 麦克风是这里打开的，用命令单独打开的不管
	listens map[uint64]uint64 // 这里开始的本机翻译，译文的流编号 → 请求编号
}

func (r *routes) changed(event string) {
	if r.wake == nil || event != "workspace" {
		return
	}
	select {
	case r.wake <- struct{}{}:
	default:
	}
}

func (c *Core) runRoutes() {
	for {
		select {
		case <-c.ctx.Done():
			return
		case <-c.routes.wake:
			c.routes.mu.Lock()
			c.releaseUnused()
			c.routes.mu.Unlock()
		}
	}
}

func (c *Core) setRoute(p routeChoice) error {
	c.routes.mu.Lock()
	defer c.routes.mu.Unlock()
	defer c.releaseUnused()
	b := outputBinding{ID: p.ID, Port: p.Port, Revision: p.Revision}
	if p.Source == "" {
		return c.bindOutput(b)
	}
	h := c.plugins
	h.mu.Lock()
	_, sub, _, err := h.lookupBinding(b)
	if err != nil {
		h.mu.Unlock()
		return err
	}
	port, language := sub.port, sub.language
	if language == "" && port.Scope == plugin.Local {
		language = h.personalLanguage
	}
	fixed := sub.language != ""
	h.mu.Unlock()

	kind, rest, _ := strings.Cut(p.Source, ":")
	listen := ListenOptions{Language: language}
	switch kind {
	case "microphone":
		if err := c.routeMicrophone(&b); err != nil {
			return err
		}
		listen.Stream = b.Stream
	case "program":
		if rest == "" {
			return errors.New("没有说明要听哪个程序")
		}
		if port.Kind != "captions" {
			return errors.New("程序的声音只能在本机翻成字幕，不能把原声交出去")
		}
		listen.Program = rest
	case "stream":
		if b.Stream, err = strconv.ParseUint(rest, 10, 64); err != nil || b.Stream == 0 {
			return errors.New("来源编号无效")
		}
		listen.Stream = b.Stream
	default:
		return errors.New("来源只能是麦克风、程序或已有的内容")
	}

	// 现成的内容能直接用就直接用，不花模型的钱。
	if listen.Program == "" {
		err := c.bindOutput(b)
		if err == nil {
			h.markRoute(b, p.Source, "")
			return nil
		}
		if !errors.Is(err, routing.ErrNoRoute) {
			return err
		}
	}
	profile, err := c.routeModel(language, port.Kind)
	if err != nil {
		return err
	}
	if fixed && listen.Program == "" {
		b.Profiles = []string{profile}
	} else {
		// 请求没有固定语种，或来源是程序：先在本机翻好，再把译文交过去。
		listen.Profile = profile
		state, err := c.requestListening(listen)
		if err != nil {
			return err
		}
		if c.routes.listens == nil {
			c.routes.listens = map[uint64]uint64{}
		}
		c.routes.listens[state.Output] = state.ID
		b.Stream = state.Output
	}
	if err := c.bindOutput(b); err != nil {
		return err
	}
	h.markRoute(b, p.Source, profile)
	return nil
}

func (c *Core) routeMicrophone(b *outputBinding) error {
	on := c.plugins.snapshot().MicrophoneOn()
	if !on {
		if err := c.setCollaborationMic(true); err != nil {
			return err
		}
		c.routes.mic = true
	}
	for _, s := range c.plugins.snapshot().Streams {
		if s.Microphone && s.Provider == "" {
			b.Stream = s.ID
			return nil
		}
	}
	return errors.New("麦克风没有打开")
}

// routeModel 选第一个能用的实时翻译模型，用的是用户自己的密钥。
func (c *Core) routeModel(language, kind string) (string, error) {
	if kind != "captions" && kind != "voice" {
		return "", errors.New("这个来源不能变成插件要的内容")
	}
	if language == "" {
		return "", errors.New("先选好要翻成哪种语言")
	}
	for _, m := range c.current().translations {
		if m.Unavailable == "" && m.Ability.CanTarget(language, kind == "captions") && (kind == "captions" || m.Playback) {
			return m.Profile, nil
		}
	}
	return "", errors.New("没有能翻成这种语言的模型，先在设置里填写密钥")
}

// releaseUnused 关掉这里打开过、现在没有任何去向的麦克风和翻译。调用时持有 routes.mu。
func (c *Core) releaseUnused() {
	r := &c.routes
	if !r.mic && len(r.listens) == 0 {
		return
	}
	used := c.plugins.usedStreams()
	for output, id := range r.listens {
		if !used[output] {
			delete(r.listens, output)
			_, _ = c.listeningState(id, true) // 已经自己结束时报错，不用管
		}
	}
	if !r.mic {
		return
	}
	c.listen.mu.Lock()
	for _, req := range c.listen.active {
		used[req.state.Options.Stream] = true
	}
	c.listen.mu.Unlock()
	for _, s := range c.plugins.snapshot().Streams {
		if s.Microphone && s.Provider == "" && used[s.ID] {
			return
		}
	}
	r.mic = false
	_ = c.setCollaborationMic(false)
}

// usedStreams 列出正在交给插件或页面的流，含它们处理前的来源。
func (h *pluginHost) usedStreams() map[uint64]bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	used := map[uint64]bool{}
	for _, p := range h.plugins {
		if p.run == nil {
			continue
		}
		for _, sub := range p.run.requests {
			used[sub.stream] = true
			if sub.result != nil {
				used[sub.result.input.ID] = true
			}
			if sub.pending != nil {
				used[sub.pending.plan.input.ID] = true
			}
		}
		for _, v := range p.run.views {
			for id := range v.sources {
				used[id] = true
			}
		}
	}
	return used
}

// markRoute 记下用户选的是什么，窗口重新打开时照样能显示。换绑或撤销时随授权一起清掉。
func (h *pluginHost) markRoute(b outputBinding, source, profile string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if p := h.plugins[b.ID]; p != nil && p.run != nil {
		if sub := p.run.requests[b.Port]; sub != nil && (sub.stream != 0 || sub.pending != nil) {
			sub.source, sub.profile = source, profile
			h.signal()
		}
	}
}

func (c *Core) routeCall(params json.RawMessage) (any, error) {
	var p routeChoice
	if err := decode(params, &p); err != nil {
		return nil, err
	}
	if err := c.setRoute(p); err != nil {
		return nil, err
	}
	return c.plugins.snapshot(), nil
}
