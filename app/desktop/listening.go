package desktop

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"

	"github.com/w23x0/Vox/app/plugin"
)

type ListenOptions struct {
	UsePersonalLanguage bool   `json:"usePersonalLanguage,omitempty"`
	Program             string `json:"program,omitempty"`
	Stream              uint64 `json:"stream,omitempty"`
	Profile             string `json:"profile"`
	Language            string `json:"language"`
	Playback            bool   `json:"playback"`
}
type Listening struct {
	ID      uint64             `json:"id,omitempty"` // 需求编号，多份需求可以得到同一个 Output
	Options ListenOptions      `json:"options"`
	Active  bool               `json:"active"`
	Output  uint64             `json:"output"`
	Problem string             `json:"problem,omitempty"`
	Models  []TranslationModel `json:"models"`
}
type listener struct {
	opening sync.RWMutex // 退出时等候在途的开启操作，平时各请求独立
	mu      sync.Mutex
	active  map[uint64]*listenRequest
	last    Listening
}
type listenRequest struct {
	state Listening
	stop  context.CancelFunc
	done  chan struct{}
}

func (c *Core) listeningCall(method string, params json.RawMessage) (any, error) {
	switch method {
	case "programs":
		if err := decode(params, &struct{}{}); err != nil {
			return nil, err
		}
		sys, ok := c.recorder.(listenAudio)
		if !ok {
			return nil, errors.New("当前平台不支持按程序抓音")
		}
		return sys.Programs()
	case "listen":
		var o ListenOptions
		if err := decode(params, &o); err != nil {
			return nil, err
		}
		return c.requestListening(o)
	}
	var ref struct{ ID uint64 }
	if err := decode(params, &ref); err != nil {
		return nil, err
	}
	return c.listeningState(ref.ID, method == "stopListening")
}

func (c *Core) listeningState(id uint64, stop bool) (Listening, error) {
	l := &c.listen
	l.mu.Lock()
	if id == 0 {
		if stop && len(l.active) > 1 {
			l.mu.Unlock()
			return Listening{}, errors.New("有多项正在进行的请求，请指定要停止的 id")
		}
		for key := range l.active {
			id = max(id, key)
		}
	}
	req := l.active[id]
	state := l.last
	if req != nil {
		state = req.state
	} else if id != 0 && id != state.ID {
		l.mu.Unlock()
		return Listening{}, errors.New("这项请求已结束")
	}
	l.mu.Unlock()
	if stop && req != nil {
		req.stop()
		<-req.done
		state = req.state
	}
	state.Models = c.current().translations
	return state, nil
}

func (c *Core) listening() Listening {
	state, _ := c.listeningState(0, false)
	return state
}

// 退出时撤销全部本机请求。公开的 stopListening 只撤销指定的一项。
func (c *Core) stopListening() {
	l := &c.listen
	l.opening.Lock()
	defer l.opening.Unlock()
	l.mu.Lock()
	var requests []*listenRequest
	for _, req := range l.active {
		requests = append(requests, req)
		req.stop()
	}
	l.mu.Unlock()
	for _, req := range requests {
		<-req.done
	}
}

func (c *Core) startListening(o ListenOptions) error {
	_, err := c.requestListening(o)
	return err
}

func (c *Core) requestListening(o ListenOptions) (Listening, error) {
	if (o.Program == "") == (o.Stream == 0) {
		return Listening{}, errors.New("请只选一路程序或已有声音")
	}
	o.Language = strings.ToLower(strings.TrimSpace(o.Language))
	if o.UsePersonalLanguage {
		if o.Language != "" {
			return Listening{}, errors.New("不能同时指定固定语种和个人目标语种")
		}
		c.plugins.mu.Lock()
		o.Language = c.plugins.personalLanguage
		// 状态返回已获准的确切选项，可原样再次使用。
		o.UsePersonalLanguage = false
		c.plugins.mu.Unlock()
		if o.Language == "" {
			return Listening{}, errNoPersonalLanguage
		}
	}
	if !plugin.Language(o.Language) || o.Language == "" {
		return Listening{}, errors.New("请填写目标语种")
	}
	variant := translateCaptions
	if o.Playback {
		variant = translatePlayback
	}
	t, err := c.translation(o.Profile, o.Language, variant)
	if err != nil {
		return Listening{}, err
	}
	l := &c.listen
	l.opening.RLock()
	defer l.opening.RUnlock()
	if c.closing.Load() {
		return Listening{}, errors.New("Vox 正在退出")
	}

	result, err := c.processAudio(o.Program, o.Stream, t)
	if err != nil {
		return Listening{}, err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	id := result.id
	ctx, stop := context.WithCancel(c.ctx)
	state := Listening{ID: id, Active: true, Options: o, Output: result.stream.ID}
	req := &listenRequest{state: state, stop: stop, done: make(chan struct{})}
	if l.active == nil {
		l.active = make(map[uint64]*listenRequest)
	}
	l.active[id] = req
	state.Models = t.config.translations
	go func() {
		c.emit("listening", state)
		err := result.wait(ctx)
		stop()
		ended := Listening{ID: id, Options: o}
		if err != nil && !errors.Is(err, context.Canceled) {
			ended.Problem = err.Error()
		}
		l.mu.Lock()
		delete(l.active, id)
		req.state, l.last = ended, ended
		close(req.done)
		l.mu.Unlock()
		ended.Models = c.current().translations
		c.emit("listening", ended)
	}()
	return state, nil
}
