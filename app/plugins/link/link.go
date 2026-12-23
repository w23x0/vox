package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/w23x0/Vox/app/plugin"
	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/exchange"
	"github.com/w23x0/Vox/node"
	"github.com/w23x0/Vox/routing"
	"github.com/w23x0/Vox/stream"
	"github.com/w23x0/Vox/stream/streamws"
)

// 能向别人要的几种。mine 表示要翻成我的语言，否则要原样的。
type sort struct {
	id   string
	kind routing.Content
	mine bool
}

var sorts = []sort{
	{"captions", routing.Captions, true},
	{"dub", routing.Voice, true},
	{"voice", routing.Voice, false},
	{"text", routing.Text, false},
	{"image", routing.Image, false},
}

func (s sort) info(language string) routing.Info {
	if s.mine {
		return routing.Info{Kind: s.kind, Language: language}
	}
	return routing.Info{Kind: s.kind}
}

// sortOf 认出对方要的是哪一种。
func sortOf(i routing.Info) sort {
	for _, s := range sorts {
		if s.kind == i.Kind && (s.kind != routing.Voice || s.mine == (i.Language != "")) {
			return s
		}
	}
	return sort{}
}

// 本机什么都能给：真正给什么，看用户给对方选了什么来源。
var mine = exchange.Have{Track: "vox", Info: []routing.Info{{Kind: routing.Captions}, {Kind: routing.Voice}, {Kind: routing.Text}, {Kind: routing.Image}}}

type link struct {
	ctx      context.Context
	send     func(plugin.Message)
	id       *stream.Identity
	address  exchange.Address
	session  string
	model    string
	language string

	s       *exchange.Session
	joined  chan *exchange.Session
	trouble chan string
	events  chan sessionEvent
	frames  chan received
	retry   chan *getting

	phase   string
	message string
	people  map[string]exchange.Peer
	wants   map[string]bool // 要收哪几种
	gets    map[string]*getting
	gives   map[string]*giving
	writers map[*exchange.Out]*giving
	serial  uint64
}

type sessionEvent struct {
	s   *exchange.Session
	e   exchange.Event
	err error
}

func newLink(ctx context.Context, id *stream.Identity, address exchange.Address, start plugin.Message, send func(plugin.Message)) *link {
	return &link{ctx: ctx, send: send, id: id, address: address, session: start.Settings["session"], model: start.Settings["model"], language: start.Language,
		joined: make(chan *exchange.Session), trouble: make(chan string), events: make(chan sessionEvent), frames: make(chan received), retry: make(chan *getting),
		phase: "connecting", wants: map[string]bool{"captions": true}}
}

// port 是这个人的这一种内容在 Vox 里的标识。带着设备编号，同名的人、重启以后也不会认错。
func port(s sort, peer string) string { return s.id + "." + peer }

func (l *link) loop(in <-chan plugin.Message) error {
	l.reset()
	go l.connect()
	l.show()
	for {
		select {
		case m, ok := <-in:
			if !ok {
				if l.s != nil {
					l.s.Close()
				}
				return nil
			}
			l.host(m)
		case s := <-l.joined:
			l.s, l.phase, l.message = s, "connected", ""
			go l.watch(s)
		case l.message = <-l.trouble:
			l.phase = "connecting"
		case x := <-l.events:
			if x.s != l.s {
				continue
			}
			if x.err != nil {
				l.reset()
				l.phase, l.message = "connecting", ""
				go l.connect()
				break
			}
			l.happened(x.e)
		case f := <-l.frames:
			l.received(f)
			continue // 正文不影响名单
		case g := <-l.retry:
			if l.gets[g.port] == g && g.flow == "" {
				l.want(g)
			}
		}
		l.show()
	}
}

// connect 一直试到连上。
func (l *link) connect() {
	credential, _ := json.Marshal(map[string]string{"session": l.session})
	dial := func(ctx context.Context) (stream.Conn, error) {
		ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
		defer cancel()
		return streamws.Dial(ctx, l.address.URL)
	}
	for wait := time.Second; ; wait = min(wait*2, 30*time.Second) {
		token, err := exchange.Enter(l.ctx, dial, l.id, l.address.Server, credential)
		if err == nil {
			var s *exchange.Session
			if s, err = exchange.Join(l.ctx, exchange.Options{Dial: dial, Identity: l.id, Token: token}); err == nil {
				if err = s.Have(l.ctx, mine); err == nil {
					select {
					case l.joined <- s:
					case <-l.ctx.Done():
						s.Close()
					}
					return
				}
				s.Close()
			}
		}
		why := "连不上服务，正在重试"
		switch {
		case errors.Is(err, node.ErrDenied):
			why = "服务没有让这台设备进入"
		case errors.Is(err, stream.ErrHolder):
			why = "连到的不是地址里写的那个服务"
		}
		select {
		case l.trouble <- why:
		case <-l.ctx.Done():
			return
		}
		select {
		case <-time.After(wait):
		case <-l.ctx.Done():
			return
		}
	}
}

func (l *link) watch(s *exchange.Session) {
	for {
		e, err := s.Recv(l.ctx)
		select {
		case l.events <- sessionEvent{s, e, err}:
		case <-l.ctx.Done():
			return
		}
		if err != nil {
			return
		}
	}
}

// reset 断开后清掉所有人和正在收发的。
func (l *link) reset() {
	for _, g := range l.gets {
		l.closeInput(g)
	}
	for _, g := range l.gives {
		l.send(plugin.Message{Op: "unsubscribe", ID: g.port, Port: plugin.KindName(g.input().Kind)})
	}
	l.s = nil
	l.people = map[string]exchange.Peer{}
	l.gets = map[string]*getting{}
	l.gives = map[string]*giving{}
	l.writers = map[*exchange.Out]*giving{}
}

func (l *link) name(peer string) string {
	if n := l.people[peer].Name; n != "" {
		return n
	}
	return peer[:min(8, len(peer))]
}

func (l *link) happened(e exchange.Event) {
	switch e.Kind {
	case exchange.Present:
		for _, p := range e.Peers {
			l.people[p.ID] = p
			for _, g := range l.gets {
				if g.peer == p.ID {
					g.tries = 0
				}
			}
		}
		l.reconcile()
	case exchange.Left:
		for _, p := range e.Peers {
			delete(l.people, p.ID)
		}
		l.reconcile()
	case exchange.Wanted:
		l.wanted(e)
	case exchange.Started:
		if e.In != nil {
			l.getStarted(e)
		} else {
			l.giveStarted(e)
		}
	case exchange.Ended:
		l.getEnded(e)
		l.giveEnded(e)
	}
}

func (l *link) host(m plugin.Message) {
	switch m.Op {
	case "language":
		l.language = m.Language
		l.reconcile()
	case "attach":
		if g := l.gives[m.ID]; g != nil {
			l.give(g, m)
		}
	case "deliver":
		if g := l.gives[m.ID]; g != nil && g.given {
			l.deliver(g, m)
		}
	case "end":
		if g := l.gives[m.ID]; g != nil && l.s != nil {
			// 用户停了，或换了来源。对方还想要就会再来要，那时按新的来。
			_ = l.s.Drop(l.ctx, g.flow)
		}
	case "event":
		var v struct {
			Receive []string `json:"receive"`
		}
		if m.ID == "people" && plugin.Decode(m.Value, &v) == nil {
			l.wants = map[string]bool{}
			for _, s := range sorts {
				l.wants[s.id] = slices.Contains(v.Receive, s.id)
			}
			l.reconcile()
		}
	}
}

// ---- 收别人的

type getting struct {
	port   string
	peer   string
	sort   sort
	info   routing.Info
	flow   string // 正在要的编号
	serial uint64 // 已经接通的流，0 表示还没有
	tries  int
}

// reconcile 让正在要的和想要的一致：谁在场、要哪几种、我的语言，任何一样变了都来一遍。
func (l *link) reconcile() {
	if l.s == nil {
		return
	}
	need := map[string]*getting{}
	for id, p := range l.people {
		for _, s := range sorts {
			if !l.wants[s.id] || s.mine && l.language == "" {
				continue
			}
			g := &getting{port: port(s, id), peer: id, sort: s, info: s.info(l.language)}
			if trackOf(p, g.info) != "" {
				need[g.port] = g
			}
		}
	}
	for id, g := range l.gets {
		if n := need[id]; n == nil || n.info != g.info {
			l.closeInput(g)
			if g.flow != "" {
				_ = l.s.Drop(l.ctx, g.flow)
			}
			delete(l.gets, id)
		}
	}
	for id, g := range need {
		if old := l.gets[id]; old == nil {
			l.gets[id] = g
			l.want(g)
		} else if old.flow == "" && old.tries == 0 {
			l.want(old)
		}
	}
}

func trackOf(p exchange.Peer, want routing.Info) string {
	for _, h := range p.Have {
		for _, i := range h.Info {
			if i.Kind == want.Kind && (i.Language == "" || i.Language == want.Language) {
				return h.Track
			}
		}
	}
	return ""
}

func (l *link) want(g *getting) {
	id, err := l.s.Want(l.ctx, exchange.Want{From: g.peer, Track: trackOf(l.people[g.peer], g.info), Info: g.info})
	if err == nil {
		g.flow = id
	}
}

func (l *link) getStarted(e exchange.Event) {
	g := l.gets[port(sortOf(e.Want.Info), e.Peer)]
	if g == nil || g.flow != e.ID {
		e.In.Close()
		return
	}
	l.serial++
	g.serial, g.tries = l.serial, 0
	open := plugin.Message{Op: "open", ID: g.port, Port: plugin.KindName(g.sort.kind), Stream: g.serial, Language: g.info.Language,
		Session: l.session, Source: g.peer, Speaker: l.name(g.peer), Track: e.Want.Track, Rate: e.Rate}
	if e.Timing != (routing.Timing{}) {
		open.Elapsed = &e.Timing
	}
	l.send(open)
	go func(serial uint64) {
		for {
			f, err := e.In.Recv(l.ctx)
			select {
			case l.frames <- received{g, serial, f, err}:
			case <-l.ctx.Done():
				return
			}
			if err != nil {
				return
			}
		}
	}(g.serial)
}

type received struct {
	g      *getting
	serial uint64
	frame  contract.Frame
	err    error
}

func (l *link) received(f received) {
	if f.g.serial != f.serial {
		return
	}
	if f.err != nil {
		l.closeInput(f.g)
		return
	}
	if value, err := plugin.Value(f.frame); err == nil {
		l.send(plugin.Message{Op: "data", ID: f.g.port, Stream: f.serial, Value: value})
	}
}

func (l *link) closeInput(g *getting) {
	if g.serial != 0 {
		l.send(plugin.Message{Op: "close", ID: g.port, Stream: g.serial})
		g.serial = 0
	}
}

// getEnded 对方停了不等于我不要了。过一会儿再要一次，越来越慢，对方有变化时从头来。
func (l *link) getEnded(e exchange.Event) {
	g := l.gets[port(sortOf(e.Want.Info), e.Peer)]
	if g == nil || g.flow != e.ID {
		return
	}
	g.flow = ""
	if e.Reason != exchange.Finished {
		l.closeInput(g) // 正常给完的，剩下的读完再关
	}
	wait := min(200*time.Millisecond<<min(g.tries, 10), 30*time.Second)
	g.tries++
	time.AfterFunc(wait, func() {
		select {
		case l.retry <- g:
		case <-l.ctx.Done():
		}
	})
}

// ---- 给别人

type giving struct {
	port    string
	flow    string
	e       exchange.Event
	given   bool
	out     *exchange.Out
	waiting []contract.Frame // 接通之前用户已经说出来的
}

const keepWaiting = 256

func (g *giving) input() routing.Info {
	if p := g.e.Process; p != nil {
		return p.Input
	}
	return g.e.Want.Info
}

// wanted 把对方的请求交给 Vox，等用户选来源。
func (l *link) wanted(e exchange.Event) {
	s := sortOf(e.Want.Info)
	g := &giving{port: port(s, e.Peer), flow: e.ID, e: e}
	if old := l.gives[g.port]; old != nil {
		l.release(old)
		_ = l.s.Drop(l.ctx, old.flow)
	}
	l.gives[g.port] = g
	in := g.input()
	m := plugin.Message{Op: "subscribe", ID: g.port, Port: plugin.KindName(in.Kind), Language: in.Language, Target: l.name(e.Peer), Rate: e.Rate}
	if p := e.Process; p != nil {
		payer := "服务付费"
		if p.Payment == routing.Delegated {
			payer = "你付费"
		}
		m.Target += fmt.Sprintf("（原声交给服务，用 %s 翻译，%s）", p.Model, payer)
	} else if in.Language != "" {
		m.Model = l.model // 来源是声音时在本机翻好再给
	}
	l.send(m)
}

// give 在用户选好来源时答应对方。来源的编号就是它的名字，同一来源给几个人时共用一次上传。
func (l *link) give(g *giving, m plugin.Message) {
	if g.given {
		return
	}
	src := exchange.Source{Stream: fmt.Sprintf("s%d", m.Stream), Rate: m.Rate}
	if m.Elapsed != nil {
		src.Elapsed = *m.Elapsed
	}
	if l.s.Give(g.flow, src) != nil {
		_ = l.s.Drop(l.ctx, g.flow)
		return
	}
	g.given = true
}

// deliver 同一来源给几个人时，只由其中一份写。
func (l *link) deliver(g *giving, m plugin.Message) {
	f, err := plugin.Frame(plugin.KindName(g.input().Kind), m.Value)
	if err != nil {
		return
	}
	if f.Codec == contract.CodecCaption {
		var c contract.Caption
		if json.Unmarshal(f.Data, &c) != nil || c.Role != contract.CaptionTarget {
			return // 原文只给自己看
		}
	}
	switch {
	case g.out == nil:
		if len(g.waiting) == keepWaiting {
			g.waiting = g.waiting[1:]
		}
		g.waiting = append(g.waiting, f)
	case l.writers[g.out] == g:
		l.write(g.out, f)
	}
}

func (l *link) write(out *exchange.Out, f contract.Frame) {
	ctx, cancel := context.WithTimeout(l.ctx, 2*time.Second)
	defer cancel()
	_ = out.Send(ctx, f) // 没人收了会另外收到结束
}

func (l *link) giveStarted(e exchange.Event) {
	for _, g := range l.gives {
		if g.flow != e.ID {
			continue
		}
		g.out = e.Out
		if l.writers[g.out] == nil {
			l.writers[g.out] = g
			for _, f := range g.waiting {
				l.write(g.out, f)
			}
		}
		g.waiting = nil
	}
}

func (l *link) giveEnded(e exchange.Event) {
	for id, g := range l.gives {
		if g.flow == e.ID {
			l.release(g)
			delete(l.gives, id)
			l.send(plugin.Message{Op: "unsubscribe", ID: id, Port: plugin.KindName(g.input().Kind)})
		}
	}
}

// release 换一份来写，还在收同一来源的人不受影响。
func (l *link) release(g *giving) {
	if g.out == nil || l.writers[g.out] != g {
		return
	}
	delete(l.writers, g.out)
	for _, other := range l.gives {
		if other != g && other.out == g.out {
			l.writers[g.out] = other
			return
		}
	}
}

// ---- 页面

type panel struct {
	Phase   string   `json:"phase"`
	Message string   `json:"message,omitempty"`
	Device  string   `json:"device,omitempty"` // 服务不让进时，要把它告诉管服务的人
	Receive []string `json:"receive"`
	People  []person `json:"people"`
}

type person struct {
	Name string `json:"name"`
	Get  []item `json:"get"`
	Give []item `json:"give"`
}

type item struct {
	Sort     string `json:"sort"`
	Language string `json:"language,omitempty"`
	On       bool   `json:"on"`
}

func (l *link) show() {
	p := panel{Phase: l.phase, Message: l.message, Receive: []string{}, People: []person{}}
	if l.phase != "connected" {
		p.Device = l.id.ID()
	} else if l.language == "" {
		p.Message = "先在设置里选好我的语言"
	}
	for _, s := range sorts {
		if l.wants[s.id] {
			p.Receive = append(p.Receive, s.id)
		}
	}
	for id := range l.people {
		who := person{Name: l.name(id), Get: []item{}, Give: []item{}}
		for _, s := range sorts {
			if g := l.gets[port(s, id)]; g != nil {
				who.Get = append(who.Get, item{Sort: s.id, Language: g.info.Language, On: g.serial != 0})
			}
			if g := l.gives[port(s, id)]; g != nil {
				who.Give = append(who.Give, item{Sort: s.id, Language: g.e.Want.Info.Language, On: g.out != nil})
			}
		}
		p.People = append(p.People, who)
	}
	slices.SortFunc(p.People, func(a, b person) int { return strings.Compare(a.Name, b.Name) })
	value, _ := json.Marshal(p)
	l.send(plugin.Message{Op: "view", ID: "people", Value: value})
}
