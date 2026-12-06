package node

// 收字方（contract.Receiver）：A 这边描述「字还要送到哪台机器」。和借模型用的是同一套连法（直连地址，或经常开节点牵线
// 走点对点），凭证是收字方签给本机、带送字权限的那张（App 节点入口的名单里勾了「可以给我送字」才有）。
//
//   - 本机调时：Open 连上收字方、握手 op deliver，内核把字推过去。
//   - 别的机器调时：Delegate 把凭证往下分成只能送字、短期、绑定那台的一张，加上本机签的来源证明，交给那台去推。
//     收字方只能牵线连到时，委托里再带一张往下分的牵线凭证（只能连收字方、绑定那台），那台经同一个常开节点点对点连过去。
//     会话比委托长时，过了一半有效期再 Delegate 一次，把新委托交给那台（见 prepared.renewLoop）。

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/engine"
	vnode "github.com/w23x0/Vox/node"
	"github.com/w23x0/Vox/stream"
)

// ReceiverConfig 描述一个收字方。URL 和 Rendezvous 必须且只能给一个（同 driver 配置）。
type ReceiverConfig struct {
	URL         string   `json:"url,omitempty"`
	Rendezvous  string   `json:"rendezvous,omitempty"`
	SignalToken string   `json:"signal_token,omitempty"`
	Token       string   `json:"token"` // 收字方签给本机的凭证，要有送字权限
	Identity    string   `json:"identity,omitempty"`
	ICEServers  []string `json:"ice_servers,omitempty"`
	// DelegateTTL 是交给别的机器的委托的有效期；0 用 engine.DeliverTTL。只给测试用（配置文件里不认）。
	DelegateTTL time.Duration `json:"-"`
}

// NewReceiver 检查配置并返回收字方；不连网（连不上是开会话时的事）。
func NewReceiver(c ReceiverConfig) (contract.Receiver, error) {
	if (c.URL == "") == (c.Rendezvous == "") {
		return nil, errors.New("node: 收字方：url 和 rendezvous 必须且只能给一个")
	}
	if c.Rendezvous != "" && c.SignalToken == "" {
		return nil, errors.New("node: 收字方：经常开节点牵线需要 signal_token")
	}
	c.Token = strings.TrimSpace(c.Token)
	tok, err := stream.ParseToken(c.Token)
	if err != nil {
		return nil, fmt.Errorf("node: 收字方：token: %w", err)
	}
	addr := tok.Addr()
	if !addr.Equal(stream.NodeAddr(addr.Owner)) {
		return nil, errors.New("node: 收字方：token 不是节点凭证")
	}
	if tok.Rights()&stream.RightDeliver == 0 {
		return nil, errors.New("node: 收字方：这张凭证没有送字权限（对方要在名单里允许本机送字，再把新凭证给本机）")
	}
	path := c.Identity
	if path == "" {
		if path, err = stream.DefaultIdentityPath(); err != nil {
			return nil, err
		}
	}
	id, err := stream.LoadOrCreateIdentity(path)
	if err != nil {
		return nil, fmt.Errorf("node: identity: %w", err)
	}
	m := &model{
		cfg:    config{URL: c.URL, Rendezvous: c.Rendezvous, SignalToken: c.SignalToken, Token: c.Token},
		id:     id,
		target: stream.EncodeID(addr.Owner),
	}
	m.peer.RTC = rtcConfig(c.ICEServers)
	ttl := c.DelegateTTL
	if ttl == 0 {
		ttl = engine.DeliverTTL
	}
	return &receiver{m: m, ttl: ttl}, nil
}

type receiver struct {
	m   *model
	ttl time.Duration
}

func (r *receiver) Node() string { return r.m.target }

func (r *receiver) Open(ctx context.Context) (contract.Pusher, error) {
	var c *vnode.ClientCall
	err := r.m.withConn(ctx, func(conn stream.Conn) (err error) {
		c, err = vnode.Deliver(ctx, conn, r.m.dialOpts(), nil)
		return err
	})
	if err != nil {
		return nil, err
	}
	return vnode.NewPusher(c), nil
}

func (r *receiver) Ping(ctx context.Context) (time.Duration, error) { return r.m.Ping(ctx) }

func (r *receiver) Delegate(x string) (contract.Delegation, error) {
	d, err := vnode.Delegate(r.m.id, r.m.cfg.Token, r.m.cfg.URL, x, r.ttl)
	if err != nil || r.m.cfg.Rendezvous == "" || x == r.m.target {
		return d, err // 交给收字方自己调时字不走网，不用牵线
	}
	// 收字方只能牵线连到：把本机的牵线凭证往下分一张只能连它的给 x，x 经同一个常开节点点对点连过去。
	sig, err := vnode.DelegateSignal(r.m.cfg.SignalToken, r.m.target, x, r.ttl)
	if err != nil {
		return contract.Delegation{}, fmt.Errorf("node: 收字方：%w", err)
	}
	d.Rendezvous, d.SignalToken = r.m.cfg.Rendezvous, sig
	return d, nil
}
