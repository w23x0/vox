package captiongw

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"reflect"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/node"
	"github.com/w23x0/Vox/routing"
	"github.com/w23x0/Vox/stream"
)

// Pair 限定谁和谁可以协商。目标语种由听者在每次协商时提出，凭证不规定组队方式。
type Pair struct{ Session, From, To string }

func (p Pair) route(lang string) Route {
	return Route{Session: p.Session, Language: lang, From: p.From, To: p.To}
}

// Issue 只签协商权限，两端各一张。不能拿它牵线、传输音频或字幕。
func (p Pair) Issue(server *stream.Identity, holder string, expires time.Time) (*stream.Token, error) {
	// 协商范围中的 und 表示尚未指定目标语种。
	return p.route("und").issue(server, holder, expires, stream.RightPlan, contract.KindControl, "")
}

func planFor(g *stream.Grant, id string) (Pair, error) {
	scope := g.Scope()
	if len(scope) != 1 || g.Rights != stream.RightPlan || stream.EncodeID(g.Holder) != id || !g.AllowsKind(contract.KindControl) {
		return Pair{}, stream.ErrForbidden
	}
	r, err := parseRoute(scope[0], id)
	if err != nil || r.Language != "und" {
		return Pair{}, stream.ErrForbidden
	}
	return Pair{r.Session, r.From, r.To}, nil
}

// Participant 两个角色取其一。发声者在知道目标语种后再检查可用模型和授权。
// Accept 可以按当前用户设置否决某个提案。未提供时只按声明的能力和授权判断。
type Participant struct {
	Need   *Need
	Offer  func(language string) (Supply, error)
	Accept func(Proposal) bool
	// 控制和数据走同一网络时，可用握手耗时的一半粗估到服务端的单向时间。
	// 只填本端缺失的分段，不估算游戏和直连通道，不覆盖传入的样本。
	EstimateTransport bool
}

// Agreement 有效期跟随协商连接。对端退出、撤权或断线会取消 Context。
// 同一份协议仅供本端执行一次。改显示位置不需要重新协商。
type Agreement struct {
	proposal Proposal
	path     routing.Path
	sender   bool
	ctx      context.Context
	stop     context.CancelCauseFunc
	conn     *node.TalkConn
	identity *stream.Identity
	token    string // 只留获选的数据凭证
	used     atomic.Bool
}

func (a *Agreement) Proposal() Proposal       { return a.proposal.clone() }
func (a *Agreement) Choice() string           { return a.path.ID() }
func (a *Agreement) Context() context.Context { return a.ctx }
func (a *Agreement) Close() error             { a.stop(context.Canceled); return a.conn.Close() }

// Path 返回实际选中的输入和步骤副本。Choice 对应它的计时标识。
func (a *Agreement) Path() routing.Path {
	return routing.Path{Input: a.path.Input, Steps: slices.Clone(a.path.Steps)}
}

const maxPlanMessage = 16 << 10

// vote 包含本次发言和双方看到的完整声明。不能用可跨句复用的计时标识来授权。
func vote(p Proposal, path routing.Path) string {
	raw, _ := json.Marshal(struct {
		Proposal Proposal
		Path     routing.Path
	}{p, path})
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func sendControl(ctx context.Context, c *node.TalkConn, v any) error {
	b, err := json.Marshal(v)
	if err != nil || len(b) > maxPlanMessage {
		return node.ErrBadRequest
	}
	return c.SendJSON(ctx, json.RawMessage(b))
}

func estimate(channels []Channel, server string, transport routing.Delay) {
	for i, ch := range channels {
		if ch.Peer == server && ch.Delay == (routing.Delay{}) {
			channels[i].Delay = transport
		}
	}
}

func uplink(path routing.Path, server string) (routing.Hop, bool) {
	for _, step := range path.Steps {
		if h, ok := step.(routing.Hop); ok && h.To == server {
			return h, true
		}
	}
	return routing.Hop{}, false
}

// selectedToken 只允许使用所选上行声明的凭证，不能借另一条获准通道换模型或换付款方。
func selectedToken(p Proposal, path routing.Path, supply Supply, id *stream.Identity) (string, error) {
	h, ok := uplink(path, p.Service.ID)
	if !ok {
		return "", nil
	}
	o := node.DialOptions{Identity: id, Token: supply.Tokens[h.ID]}
	switch h.Supports {
	case routing.Captions:
		r, err := AuthorizedRoute(o)
		if err != nil || r != p.Route() {
			return "", stream.ErrForbidden
		}
	case routing.Voice:
		a := p.Service.Access[h.ID]
		tr, err := AuthorizedTranslation(o)
		if err != nil || tr.Route != p.Route() || tr.Profile != a.Profile || tr.Payment != a.Payment {
			return "", stream.ErrForbidden
		}
	default:
		return "", stream.ErrForbidden
	}
	return o.Token, nil
}

func receiveControl(ctx context.Context, c *node.TalkConn, v any) error {
	m, err := c.Recv(ctx)
	if err != nil {
		return err
	}
	if m.Done && m.Err != nil {
		return m.Err
	}
	if len(m.JSON) > maxPlanMessage || !strictJSON(m.JSON, v) {
		return node.ErrBadRequest
	}
	return nil
}

// Negotiate 只在显式连接后运行。任一方否决或无法选路时，两端都不会开始翻译。
// 即使没有可用路线，Accept 也能取得完整提案并通过 Decision 查看排除原因。
func Negotiate(ctx context.Context, conn stream.Conn, o node.DialOptions, who Participant) (*Agreement, error) {
	if o.Identity == nil {
		conn.Close()
		return nil, stream.ErrHolderMissing
	}
	tok, err := stream.ParseToken(o.Token)
	if err != nil {
		conn.Close()
		return nil, err
	}
	g, err := tok.Verify(tok.Addr(), stream.RightPlan, stream.VerifyOptions{})
	if err != nil {
		conn.Close()
		return nil, err
	}
	pair, err := planFor(g, o.Identity.ID())
	if err != nil {
		conn.Close()
		return nil, err
	}
	sender := o.Identity.ID() == pair.From
	if sender != (who.Offer != nil) || sender == (who.Need != nil) {
		conn.Close()
		return nil, node.ErrBadRequest
	}
	wait, cancel := context.WithTimeout(ctx, 35*time.Second)
	defer cancel()
	opened := time.Now()
	call, err := node.Open(wait, conn, o, node.Request{Op: node.OpPlan})
	transport := routing.Delay{}
	if who.EstimateTransport {
		transport = routing.Delay{Duration: time.Since(opened) / 2, Basis: routing.Estimated}
	}
	if err != nil {
		return nil, err
	}
	tc := call.Talk()
	ok := false
	defer func() {
		if !ok {
			tc.Close()
		}
	}()
	server := stream.EncodeID(g.Addr.Owner)
	var need Need
	var supply Supply
	if sender {
		if err = receiveControl(wait, tc, &need.Language); err != nil {
			return nil, err
		}
		if !validLanguage(need.Language) {
			return nil, node.ErrBadRequest
		}
		local, err := who.Offer(need.Language)
		if err != nil {
			return nil, err
		}
		supply.Offer = local.Offer.clone()
		if !supply.Offer.valid(pair, server, need.Language) {
			return nil, node.ErrBadRequest
		}
		estimate(supply.Offer.Channels, server, transport)
		// 只将本次声明的上行凭证交给签发它的服务。直连和已撤下通道的凭证不出本机。
		supply.Tokens = make(map[string]string)
		for _, ch := range supply.Offer.Channels {
			if ch.Peer != server || ch.Kind == routing.Voice && supply.Offer.Input.Info.Kind != routing.Voice {
				continue
			}
			raw := local.Tokens[ch.ID]
			if raw == "" {
				continue
			}
			proof, e := stream.ParseToken(raw)
			if e != nil || !proof.Addr().Equal(g.Addr) {
				return nil, stream.ErrForbidden
			}
			supply.Tokens[ch.ID] = raw
		}
		if err = sendControl(wait, tc, supply); err != nil {
			return nil, err
		}
	} else {
		need = who.Need.clone()
		need.Language = strings.ToLower(need.Language)
		estimate(need.Channels, server, transport)
		if !need.valid(pair, server) {
			return nil, node.ErrBadRequest
		}
		if err = sendControl(wait, tc, need); err != nil {
			return nil, err
		}
	}
	var proposal Proposal
	if err = receiveControl(wait, tc, &proposal); err != nil {
		return nil, err
	}
	if !proposal.valid() || proposal.Pair != pair || proposal.Service.ID != server || proposal.Need.Language != need.Language ||
		!sender && !reflect.DeepEqual(proposal.Need, need) || sender && !reflect.DeepEqual(proposal.Offer, supply.Offer) {
		return nil, stream.ErrForbidden
	}
	decision, err := proposal.Decision()
	permitted := who.Accept == nil || who.Accept(proposal.clone())
	if err != nil {
		// 等服务端把同一份提案交给另一端再关连接，否则先算完的一方
		// 会让另一方误报「对端离线」，拿不到排除原因。
		_, _ = tc.Recv(wait)
		return nil, err
	}
	if !permitted {
		_ = tc.SendJSON(wait, "decline")
		return nil, node.ErrDenied
	}
	path := decision.Paths[decision.Index].Path
	var token string
	if sender {
		token, err = selectedToken(proposal, path, supply, o.Identity)
		if err != nil {
			return nil, err
		}
	}
	choice := vote(proposal, path)
	if err = tc.SendJSON(wait, choice); err != nil {
		return nil, err
	}
	var confirmed string
	if err = receiveControl(wait, tc, &confirmed); err != nil {
		return nil, err
	}
	if confirmed != choice {
		return nil, node.ErrDenied
	}
	live, stop := context.WithCancelCause(ctx)
	result := &Agreement{proposal: proposal, path: path, sender: sender, ctx: live, stop: stop, conn: tc, identity: o.Identity, token: token}
	ok = true
	go func() {
		defer tc.Close()
		m, err := tc.Recv(live)
		switch {
		case err != nil:
			stop(node.ErrClosed)
		case m.Done && m.Err == nil:
			stop(io.EOF)
		case m.Done && m.Err != nil:
			stop(m.Err)
		default:
			stop(node.ErrBadRequest)
		}
	}()
	return result, nil
}

var ErrExecuted = errors.New("这次协作已执行，不能重复翻译")

// Finish 在两端都处理完最后一帧后再释放控制连接，避免先退出的一端打断对端收尾。
// Run 成功时自动调用。手动控制数据连接时由两端分别调用，强制停止用 Close。
func (a *Agreement) Finish() error {
	if err := a.conn.SendJSON(a.ctx, "finished"); err != nil {
		return err
	}
	<-a.ctx.Done()
	if cause := context.Cause(a.ctx); cause != io.EOF {
		return cause
	}
	return nil
}
