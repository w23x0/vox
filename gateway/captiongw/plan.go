package captiongw

import (
	"context"
	"errors"
	"io"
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

// Need 只包含本次接收涉及的能力，不列已安装的插件。
type Need struct {
	Language string
	Listener routing.Listener
}

// Supply 是发声者获准提供的内容。Track 是本次可确认的来源标识。
// RelayToken 和 TranslationToken 只发给签发者核验，不转给听者。它们是 Vox 的
// 节点凭证，不是厂商令牌。后者只会在选定代译、建立独立连接之后按需签发。
type Supply struct {
	Track            string
	Speaker          routing.Speaker
	RelayToken       string
	TranslationToken string
}

// Proposal 只含选路所需的事实，三方都用 Decision 计算并校验同一条路线。
type Proposal struct {
	Pair    Pair
	Need    Need
	Track   string
	Speaker routing.Speaker
	Service routing.ServiceOffer
}

func (p Proposal) Route() Route { return p.Pair.route(p.Need.Language) }
func (p Proposal) Demand() routing.Demand {
	return routing.Demand{Source: routing.Source{Session: p.Pair.Session, Origin: p.Pair.From, Track: p.Track, Speaker: p.Speaker.ID, Utterance: p.Speaker.Utterance}, Receiver: p.Pair.To, Language: p.Need.Language}
}

func (p Proposal) Decision() (routing.Decision, error) {
	d := p.Demand()
	return routing.Choose(d, routing.Candidates(d, p.Speaker, p.Need.Listener, p.Service))
}

func optionalID(id string) bool { return id == "" || sessionName.MatchString(id) }

func (n Need) valid() bool {
	l := n.Listener
	return l.Observed.Valid() && l.GameDelay.Valid() && l.Downlink.Valid() && l.Model.Elapsed.Valid() && len(n.Language) <= 35 && languageTag.MatchString(n.Language) && n.Language == strings.ToLower(n.Language) && optionalID(l.GameTrack) && optionalID(l.GameSpeaker) && optionalID(l.GameUtterance)
}

func (p Proposal) valid() bool {
	s := p.Speaker
	return optionalID(s.ID) && optionalID(s.Utterance) && p.Service.Elapsed.Valid() && s.DirectDelay.Valid() && s.Model.Elapsed.Valid() && s.VoiceUplink.Valid() && s.TextUplink.Valid() && p.Need.valid() && sessionName.MatchString(p.Track) && p.Route().validate() == nil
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
	choice   string
	sender   bool
	ctx      context.Context
	stop     context.CancelCauseFunc
	conn     *node.TalkConn
	identity *stream.Identity
	token    string // 只留获选的数据凭证
	used     atomic.Bool
}

func (a *Agreement) Proposal() Proposal       { return a.proposal }
func (a *Agreement) Choice() string           { return a.choice }
func (a *Agreement) Context() context.Context { return a.ctx }
func (a *Agreement) Close() error             { a.stop(context.Canceled); return a.conn.Close() }

func receiveControl(ctx context.Context, c *node.TalkConn, v any) error {
	m, err := c.Recv(ctx)
	if err != nil {
		return err
	}
	if m.Done && m.Err != nil {
		return m.Err
	}
	if !strictJSON(m.JSON, v) {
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
	var need Need
	var supply Supply
	if sender {
		if err = receiveControl(wait, tc, &need.Language); err != nil {
			return nil, err
		}
		if !need.valid() {
			return nil, node.ErrBadRequest
		}
		supply, err = who.Offer(need.Language)
		if err != nil {
			return nil, err
		}
		if supply.Speaker.TextUplink == (routing.Delay{}) && supply.Speaker.SendCaptions {
			supply.Speaker.TextUplink = transport
		}
		if supply.Speaker.VoiceUplink == (routing.Delay{}) && supply.Speaker.SendVoice {
			supply.Speaker.VoiceUplink = transport
		}
		if !sessionName.MatchString(supply.Track) {
			return nil, node.ErrBadRequest
		}
		// 不发未同意的凭证，不向另一台服务器转发第三方签发的凭证。
		if !supply.Speaker.SendCaptions {
			supply.RelayToken = ""
		}
		if !supply.Speaker.SendVoice || supply.Speaker.Existing {
			supply.TranslationToken = ""
		}
		for _, raw := range []string{supply.RelayToken, supply.TranslationToken} {
			if raw == "" {
				continue
			}
			proof, e := stream.ParseToken(raw)
			if e != nil || !proof.Addr().Equal(g.Addr) {
				return nil, stream.ErrForbidden
			}
		}
		if err = tc.SendJSON(wait, supply); err != nil {
			return nil, err
		}
	} else {
		need = *who.Need
		need.Language = strings.ToLower(need.Language)
		if need.Listener.Receive && need.Listener.Downlink == (routing.Delay{}) {
			need.Listener.Downlink = transport
		}
		if !need.valid() {
			return nil, node.ErrBadRequest
		}
		if err = tc.SendJSON(wait, need); err != nil {
			return nil, err
		}
	}
	var proposal Proposal
	if err = receiveControl(wait, tc, &proposal); err != nil {
		return nil, err
	}
	if !proposal.valid() || proposal.Pair != pair || (!sender && proposal.Need != need) || proposal.Need.Language != need.Language || proposal.Service.ID != stream.EncodeID(g.Addr.Owner) || (sender && (proposal.Track != supply.Track || proposal.Speaker != supply.Speaker)) {
		return nil, stream.ErrForbidden
	}
	decision, err := proposal.Decision()
	permitted := who.Accept == nil || who.Accept(proposal)
	if err != nil {
		return nil, err
	}
	if !permitted {
		_ = tc.SendJSON(wait, "decline")
		return nil, node.ErrDenied
	}
	choice := decision.Paths[decision.Index].ID
	var token string
	if sender {
		switch choice {
		case routing.Relay:
			token = supply.RelayToken
			r, e := AuthorizedRoute(node.DialOptions{Identity: o.Identity, Token: token})
			if e != nil || r != proposal.Route() {
				return nil, stream.ErrForbidden
			}
		case routing.Translate:
			token = supply.TranslationToken
			tr, e := AuthorizedTranslation(node.DialOptions{Identity: o.Identity, Token: token})
			if e != nil || tr.Route != proposal.Route() || tr.Profile != proposal.Service.Profile || tr.Payment != proposal.Service.Payment {
				return nil, stream.ErrForbidden
			}
		}
	}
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
	result := &Agreement{proposal: proposal, choice: choice, sender: sender, ctx: live, stop: stop, conn: tc, identity: o.Identity, token: token}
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
