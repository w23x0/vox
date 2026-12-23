package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"sync"
	"time"

	"github.com/w23x0/Vox/engine"
	"github.com/w23x0/Vox/exchange"
	"github.com/w23x0/Vox/exchange/translator"
	"github.com/w23x0/Vox/gateway/nodegw"
	"github.com/w23x0/Vox/node"
	"github.com/w23x0/Vox/routing"
	"github.com/w23x0/Vox/stream"
)

// 自带的服务只认一份名单文件：哪台设备进哪个会话、叫什么、内容怎么走。没有账号和邀请，
// 要那些的服务自己实现 exchange.Server 的 Enter 和 Allow。文件改了马上生效，不用重启。
//
//	{
//	  "game-1": {
//	    "members": {"<vox id 打印的编号>": "安", "<另一台的编号>": "鲍勃"},
//	    "roads": ["relay", "direct"],
//	    "translate": {"model": "live", "payment": "service"}
//	  }
//	}
//
// roads 不写就是只中转。写了 translate 时，字幕由服务拿说话人的原声翻译，其他内容照走 roads。
type sessionList map[string]struct {
	Members   map[string]string `json:"members"`
	Roads     []exchange.Road   `json:"roads"`
	Translate *struct {
		Model   string          `json:"model"`
		Payment routing.Payment `json:"payment"`
	} `json:"translate"`
}

func readSessions(path string) (sessionList, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var l sessionList
	if err := strictJSON(raw, &l); err != nil {
		return nil, fmt.Errorf("会话名单 %s 格式错误：%w", path, err)
	}
	for name, s := range l {
		for id, label := range s.Members {
			if err := (exchange.Ticket{Session: name, Name: label}).Check(id); err != nil {
				return nil, fmt.Errorf("会话 %q 的成员 %q（%s）：%w", name, label, id, err)
			}
		}
		for _, r := range s.Roads {
			if r != exchange.Relay && r != exchange.Direct {
				return nil, fmt.Errorf("会话 %q 的 roads 只能是 relay 或 direct", name)
			}
		}
		if t := s.Translate; t != nil && (t.Model == "" || t.Payment != routing.Service && t.Payment != routing.Delegated) {
			return nil, fmt.Errorf("会话 %q 的 translate 需要 model，payment 是 service 或 delegated", name)
		}
	}
	return l, nil
}

func strictJSON(raw []byte, v any) error {
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if err := d.Decode(v); err != nil {
		return err
	}
	if d.Decode(new(any)) != io.EOF {
		return errors.New("末尾有多余内容")
	}
	return nil
}

// sessionService 按名单回答底座的两个问题：这是谁，给不给。
type sessionService struct {
	path string
	log  *slog.Logger
	node *nodegw.Server
	hub  *exchange.Server

	mu   sync.Mutex
	list sessionList
	mod  time.Time
}

func newSessionService(path string, id *stream.Identity, log *slog.Logger) (*sessionService, error) {
	s := &sessionService{path: path, log: log}
	// 先记时间再读，读的时候被改了，watch 会再读一次。
	st, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	s.mod = st.ModTime()
	if s.list, err = readSessions(path); err != nil {
		return nil, err
	}
	s.hub = &exchange.Server{Identity: id, Enter: s.enter, Allow: s.allow}
	s.node = &nodegw.Server{Identity: id, Enter: s.hub.ServeEnter, Session: s.hub.ServeSession, Flow: s.hub.ServeFlow, Admit: s.admit}
	return s, nil
}

const ticketLife = 12 * time.Hour

func (s *sessionService) enter(_ context.Context, device string, raw json.RawMessage) (exchange.Admission, error) {
	var c struct{ Session string }
	if err := json.Unmarshal(raw, &c); err != nil {
		return exchange.Admission{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	label, ok := s.list[c.Session].Members[device]
	if !ok {
		// 设备编号不是秘密，记下来方便加进名单。
		s.log.Info("not in session list", "session", c.Session, "device", device)
		return exchange.Admission{}, errors.New("不在名单里")
	}
	return exchange.Admission{Ticket: exchange.Ticket{Session: c.Session, Name: label}, Until: time.Now().Add(ticketLife)}, nil
}

// admit 让从名单里删掉的设备立即断开，旧凭证也回不来。
func (s *sessionService) admit(c node.Caller, req node.Request) error {
	if req.Op != node.OpSession {
		return nil // 进入时由 enter 认人，正文跟着会话走
	}
	t, err := exchange.TicketOf(c.Grant)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if label, ok := s.list[t.Session].Members[c.ID]; !ok || label != t.Name {
		return errors.New("不在名单里")
	}
	return nil
}

func (s *sessionService) allow(a exchange.Ask) (exchange.Access, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	l, ok := s.list[a.Session]
	if !ok {
		return exchange.Access{}, false
	}
	if t := l.Translate; t != nil && a.Info.Kind == routing.Captions && a.Info.Language != "" {
		return exchange.Access{Process: &exchange.Process{Input: routing.Info{Kind: routing.Voice}, Model: t.Model, Payment: t.Payment}}, true
	}
	x := exchange.Access{Relay: len(l.Roads) == 0}
	for _, r := range l.Roads {
		x.Relay = x.Relay || r == exchange.Relay
		x.Direct = x.Direct || r == exchange.Direct
	}
	return x, true
}

// watch 盯着名单文件。写坏了就保留上一份并报错，宁可旧也不清空。
func (s *sessionService) watch(ctx context.Context) {
	tick := time.NewTicker(500 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
		st, err := os.Stat(s.path)
		if err != nil || st.ModTime().Equal(s.mod) {
			continue
		}
		s.mod = st.ModTime()
		l, err := readSessions(s.path)
		if err != nil {
			s.log.Error("sessions", "err", err)
			continue
		}
		s.mu.Lock()
		s.list = l
		s.mu.Unlock()
		cut := s.node.Recheck()
		s.hub.Recheck()
		s.log.Info("sessions reloaded", "sessions", len(l), "disconnected", cut)
	}
}

// loadTranslation 读代译专用的模型和限额，和对外网关的租户分开。
func loadTranslation(path string, log *slog.Logger) (*translator.Translator, *engine.Engine, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, nil, err
	}
	var cfg struct {
		Profiles map[string]engine.Profile `json:"profiles"`
		Policy   translator.Policy         `json:"policy"`
	}
	if strictJSON(raw, &cfg) != nil {
		return nil, nil, errors.New("代译配置格式错误，请检查 profiles 和 policy")
	}
	e := engine.New(nil)
	fail := func(err error) (*translator.Translator, *engine.Engine, error) {
		e.Shutdown(context.Background())
		return nil, nil, err
	}
	ten, err := e.AddTenant(engine.TenantConfig{ID: "translation", Profiles: cfg.Profiles, MaxSessions: cfg.Policy.MaxConcurrent})
	if err != nil {
		return fail(errors.New("无法加载代译模型，请检查模型配置和服务方密钥"))
	}
	t, err := translator.New(ten, cfg.Policy, func(u translator.Usage) {
		args := []any{"model", u.Model, "payment", u.Payment, "audio_seconds", u.AudioSeconds, "reported", u.Reported, "usage", usageJSON(u.Usage)}
		if u.Elapsed.First.Known() {
			args = append(args, "model_first", u.Elapsed.First.Duration)
		}
		if u.Elapsed.Final.Known() {
			args = append(args, "model_final", u.Elapsed.Final.Duration)
		}
		log.Info("translation", args...)
	})
	if err != nil {
		return fail(err)
	}
	return t, e, nil
}
