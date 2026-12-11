package pairing

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/w23x0/Vox/engine"
	"github.com/w23x0/Vox/gateway/peergw"
	"github.com/w23x0/Vox/node"
	"github.com/w23x0/Vox/stream"
	"github.com/w23x0/Vox/stream/streamws"
)

// dialTimeout 是试一个地址的上限：地址里常有对方此刻不在的局域网，不能一个卡住整次连接。
var dialTimeout = 4 * time.Second

// incoming 是配对的节点正在对本机说的一路。
type incoming struct {
	friend string
	key    string // 本机在替 TA 调时用的密钥（peergw.KeyToken / KeyOwn）；只收字幕时为空
	cancel context.CancelCauseFunc
}

// outgoing 是本机正在对配对的节点说的一路。
type outgoing struct {
	friend  string
	speaker *peergw.Speaker
}

// serveTalk 接配对的节点的 talk（挂在 nodegw.Server.Talk 上；握手、名单、撤销已由 nodegw 管过）。
func (h *Host) serveTalk(ctx context.Context, sc *node.ServerConn, ten *engine.Tenant) error {
	id := sc.Caller().ID
	f, ok := h.Friend(id)
	if !ok { // admit 刚放行之后被移出了名单
		sc.Reject(fmt.Errorf("%w：你不在对方的配对名单里", node.ErrDenied))
		return node.ErrDenied
	}
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	in := &incoming{friend: id, cancel: cancel}
	var target string
	if h.o.Target != nil {
		target = h.o.Target()
	}
	v := &peergw.Viewer{
		Target: target,
		Log:    h.o.Log,
		// 每次连接现查名单：开关是此刻的。
		Policy: func(node.Caller) peergw.Policy {
			cur, ok := h.Friend(id)
			if !ok {
				return peergw.Policy{}
			}
			p := peergw.Policy{Token: cur.AllowToken}
			if cur.AllowOwn && h.o.OwnProfile != nil {
				p.Own = h.o.OwnProfile()
			}
			return p
		},
		OnTalk: func(t *peergw.Talk) {
			h.mu.Lock()
			if t.Decision.Route == peergw.RoutePeer {
				in.key = t.Decision.Key
			}
			h.in[in] = struct{}{}
			h.mu.Unlock()
			h.changed()
			if h.o.OnTalk != nil {
				h.o.OnTalk(f, t)
			}
		},
	}
	defer func() {
		h.mu.Lock()
		_, was := h.in[in]
		delete(h.in, in)
		h.mu.Unlock()
		if was {
			h.changed()
		}
	}()
	return v.Serve(ctx, sc, ten)
}

// Talk 连上配对的节点 id、按 peergw 选好走法，返回说话这一侧（Identity、Token 由这里填）。连不上就报错，不改走别的路。
// 返回的 Speaker 在 Frames 关闭前算「正在对 TA 说话」；移出名单时会被关掉。
func (h *Host) Talk(ctx context.Context, id string, o peergw.SpeakOptions) (*peergw.Speaker, error) {
	if h.o.Identity == nil {
		return nil, errNoIdentity
	}
	f, ok := h.Friend(id)
	if !ok {
		return nil, fmt.Errorf("%w：配对名单里没有这个节点", node.ErrDenied)
	}
	h.mu.Lock()
	rv, rvTok := h.cfg.Rendezvous, h.cfg.RendezvousToken
	h.mu.Unlock()
	conn, err := h.dial(ctx, f, rv, rvTok)
	if err != nil {
		return nil, err
	}
	o.Identity, o.Token = h.o.Identity, f.Invite
	s, err := peergw.Speak(ctx, conn, o)
	if err != nil {
		return nil, fmt.Errorf("和 %s 接上了，但没谈成：%w", f.Name, err)
	}
	out := &outgoing{friend: id, speaker: s}
	h.mu.Lock()
	if _, still := h.friendLocked(id); !still { // 连的时候被移出了名单
		h.mu.Unlock()
		s.Close()
		return nil, fmt.Errorf("%w：这个节点刚被移出配对名单", node.ErrDenied)
	}
	h.out[out] = struct{}{}
	h.mu.Unlock()
	h.changed()
	return s, nil
}

// Untrack 在 Speaker 的 Frames 关闭后由调用方调，状态里不再算「正在对 TA 说话」。
func (h *Host) Untrack(s *peergw.Speaker) {
	h.mu.Lock()
	n := len(h.out)
	for o := range h.out {
		if o.speaker == s {
			delete(h.out, o)
		}
	}
	changed := len(h.out) != n
	h.mu.Unlock()
	if changed {
		h.changed()
	}
}

// dial 按配对码里的地址依次直连，都不通再经牵线节点打洞（两边挂在同一个牵线节点上、本机有它的牵线凭证时）。
func (h *Host) dial(ctx context.Context, f Friend, rv, rvTok string) (stream.Conn, error) {
	var errs []string
	for _, a := range f.Addrs {
		dctx, cancel := context.WithTimeout(ctx, dialTimeout)
		c, err := streamws.Dial(dctx, a)
		cancel()
		if err == nil {
			return c, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		errs = append(errs, a+"："+err.Error())
	}
	switch {
	case f.Rendezvous == "":
	case f.Rendezvous != rv || rvTok == "":
		errs = append(errs, "对方挂在牵线节点 "+f.Rendezvous+" 上，本机没有这个牵线节点的凭证")
	default:
		c, err := peergw.DialRendezvous(ctx, rv, rvTok, h.o.Identity, f.ID, h.o.RTC)
		if err == nil {
			return c, nil
		}
		errs = append(errs, "经牵线节点打洞："+err.Error())
	}
	if len(errs) == 0 {
		return nil, fmt.Errorf("连不上 %s：对方的配对码里没有地址", f.Name)
	}
	return nil, fmt.Errorf("连不上 %s（对方要开着配对插件；直连和打洞都不通就用不了）：%s", f.Name, strings.Join(errs, "；"))
}
