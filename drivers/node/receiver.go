package node

// 收字方（contract.Receiver）：A 这边描述「字还要送到哪台机器」。和借模型用的是同一套连法（直连地址，或经常开节点牵线
// 走点对点），凭证是收字方签给本机、带送字权限的那张（App 节点入口的名单里勾了「可以给我送字」才有）。
//
//   - 本机调时：Open 连上收字方、握手 op deliver，内核把字推过去。
//   - 别的机器调时：Delegate 把凭证往下分成只能送字、短期、绑定那台的一张，加上本机签的来源证明，交给那台去推。
//     中继这一期只用直连地址找收字方，所以收字方只能牵线连到时，只有「本机调」和「收字方自己调」两种走法。

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/pion/webrtc/v4"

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
	m.rtc.Settings = testRTCSettings
	for _, u := range c.ICEServers {
		m.rtc.ICEServers = append(m.rtc.ICEServers, webrtc.ICEServer{URLs: []string{u}})
	}
	return &receiver{m: m}, nil
}

type receiver struct{ m *model }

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
	return vnode.Delegate(r.m.id, r.m.cfg.Token, r.m.cfg.URL, x, engine.DeliverTTL)
}
