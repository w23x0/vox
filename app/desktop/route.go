package desktop

import (
	"encoding/json"
	"errors"
	"maps"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/w23x0/Vox/app/plugin"
	"github.com/w23x0/Vox/routing"
)

// 用户给插件的一项需求选一个来源，其余的由这里接好：打开麦克风或抓程序的声音，
// 需要翻译时用插件写明的模型。窗口随时会关，所以没人再用时也由这里收回，不靠窗口记得关。

// routeChoice 的 Source 是 "microphone"、"program:程序标识"、"stream:流编号"，空串是停止。
type routeChoice struct {
	ID, Port string
	Revision uint64
	Source   string
}

const (
	localNode             = "desktop" // 本机在来源信息里的名字
	defaultMicrophoneRate = 16000
)

type routes struct {
	mu      sync.Mutex
	wake    chan struct{}
	sources map[sourceKey]*audioSource // 这里打开的麦克风和程序声音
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
			c.restoreRoutes()
			c.routes.mu.Lock()
			c.releaseUnused()
			c.routes.mu.Unlock()
		}
	}
}

// keptRoutes 是用户选过、刚刚断开的来源：改选项重启了插件，或插件自己撤回重提（例如对方换了语言）。
// 插件又要同一份内容、去向也没变时接回去，不用用户再选一次。用户自己停掉的不记。
type keptRoutes struct {
	until  time.Time
	routes map[string]keptRoute // 按输出端口
}

type keptRoute struct{ target, source string }

// 插件就绪的时限是 8 秒，再过一会儿才来的需求多半是另一回事，不替用户接。
const keepRoutesFor = 10 * time.Second

// keepRoutes 记下现在的来源，连同上次记下还没来得及接回的：连着改几个选项也不丢。
// 调用时持有 h.mu。
func (p *installed) keepRoutes() keptRoutes {
	k := keptRoutes{until: time.Now().Add(keepRoutesFor), routes: map[string]keptRoute{}}
	if time.Now().Before(p.kept.until) {
		maps.Copy(k.routes, p.kept.routes)
	}
	if p.run != nil {
		for id, sub := range p.run.requests {
			if sub.source != "" {
				k.routes[id] = keptRoute{sub.target, sub.source}
			}
		}
	}
	return k
}

// keepRoute 在插件撤回一份需求时记下它的来源。调用时持有 h.mu。
func (p *installed) keepRoute(port string, sub *subscription) {
	if sub.source == "" {
		return
	}
	p.kept = p.keepRoutes()
	p.kept.routes[port] = keptRoute{sub.target, sub.source}
}

// restoreRoutes 把记下的来源接给重启后的插件，每份只试一次，接不上时把原因留在需求上。
func (c *Core) restoreRoutes() {
	h := c.plugins
	var todo []routeChoice
	h.mu.Lock()
	for id, p := range h.plugins {
		if p.run == nil || len(p.kept.routes) == 0 {
			continue
		}
		if time.Now().After(p.kept.until) {
			p.kept = keptRoutes{}
			continue
		}
		for port, old := range p.kept.routes {
			sub := p.run.requests[port]
			if sub == nil {
				continue
			}
			delete(p.kept.routes, port)
			if sub.target == old.target && sub.source == "" {
				todo = append(todo, routeChoice{id, port, sub.revision, old.source})
			}
		}
	}
	h.mu.Unlock()
	for _, p := range todo {
		err := c.setRoute(p)
		if err == nil {
			continue
		}
		h.mu.Lock()
		if _, sub, gone := h.lookup(requestRef{p.ID, p.Port, p.Revision}); gone == nil {
			sub.problem = err.Error()
			h.signal()
		}
		h.mu.Unlock()
	}
}

func (c *Core) setRoute(p routeChoice) error {
	c.routes.mu.Lock()
	defer c.routes.mu.Unlock()
	defer c.releaseUnused()
	h := c.plugins
	ref := requestRef{p.ID, p.Port, p.Revision}
	if p.Source == "" {
		return h.revoke(ref)
	}
	kind, rest, _ := strings.Cut(p.Source, ":")
	var id uint64
	switch {
	case kind == "microphone" && rest == "":
	case kind == "program" && rest != "":
	case kind == "stream":
		var err error
		if id, err = strconv.ParseUint(rest, 10, 64); err != nil {
			return errors.New("来源编号无效")
		}
	default:
		return errors.New("来源只能是麦克风、程序或已有的内容")
	}

	h.mu.Lock()
	_, sub, err := h.lookup(ref)
	if err != nil {
		h.mu.Unlock()
		return err
	}
	want, model, language, rate := sub.port.Kind, sub.model, sub.language, sub.rate
	if language == "" && sub.port.Scope == plugin.Local {
		language = h.personalLanguage
	}
	input := h.streams[id]
	// 现成的内容能直接用就直接用，不花模型的钱。
	direct := input != nil && sub.satisfiedBy(input) ||
		kind == "microphone" && want == plugin.KindName(routing.Voice) && sub.language == ""
	missing := sub.personal && sub.language == ""
	h.mu.Unlock()
	switch {
	case missing:
		return errNoPersonalLanguage
	case kind == "stream" && input == nil:
		return errors.New("这一路内容已结束")
	case kind == "stream" && !direct && input.Kind != plugin.KindName(routing.Voice):
		return errors.New("所选来源不是插件要的内容类型或语种")
	case kind == "program" && want != plugin.KindName(routing.Captions):
		return errors.New("程序的声音只能在本机翻成字幕，不能把原声交出去")
	}

	var t *translator
	if !direct {
		if t, err = c.translator(model, language, want); err != nil {
			return err
		}
	}
	if kind == "stream" {
		return h.bind(ref, input, t, p.Source)
	}
	key := sourceKey{rate: rate}
	if kind == "program" {
		key.program = rest
	}
	if t != nil {
		key.rate = t.inputRate
	} else if key.rate == 0 {
		key.rate = defaultMicrophoneRate
	}
	src, err := c.openSource(key)
	if err != nil {
		return err
	}
	return h.bind(ref, src.stream, t, p.Source)
}

// releaseUnused 关掉没有任何去向的麦克风和程序声音。调用时持有 routes.mu。
func (c *Core) releaseUnused() {
	if len(c.routes.sources) == 0 {
		return
	}
	used := c.plugins.usedStreams()
	for key, src := range c.routes.sources {
		if !used[src.stream] {
			c.closeSource(key)
		}
	}
}

// closeSources 在退出时关掉全部采集。
func (c *Core) closeSources() {
	c.routes.mu.Lock()
	defer c.routes.mu.Unlock()
	for key := range c.routes.sources {
		c.closeSource(key)
	}
}

// usedStreams 列出正在交给插件或页面的流，以及它们翻译前的来源。
func (h *pluginHost) usedStreams() map[*liveStream]bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	used := map[*liveStream]bool{}
	use := func(s *liveStream) {
		for s != nil && !used[s] {
			used[s] = true
			if s.producer == nil {
				return
			}
			s = s.producer.call.input
		}
	}
	for _, p := range h.plugins {
		if p.run == nil {
			continue
		}
		for _, sub := range p.run.requests {
			if sub.result != nil {
				use(sub.result.stream)
			}
		}
		for _, v := range p.run.views {
			for id := range v.sources {
				use(h.streams[id])
			}
		}
	}
	return used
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
