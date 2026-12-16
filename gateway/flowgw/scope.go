package flowgw

import (
	"context"

	"github.com/w23x0/Vox/node"
	"github.com/w23x0/Vox/routing"
	"github.com/w23x0/Vox/stream"
)

// Scope 将只允许一次单向订阅的旧凭证接到同一个会话协议。
// 同名会话里不同收发对的凭证互不通用。信息类型和数据权限由接入方核对。
type Scope struct {
	Session, From, To string
}

func (s Scope) member(id string) (Membership, error) {
	if !name.MatchString(s.Session) || s.From == s.To || !machine(s.From) || !machine(s.To) || id != s.From && id != s.To {
		return Membership{}, stream.ErrForbidden
	}
	peer := s.From
	if id == peer {
		peer = s.To
	}
	return Membership{Session: s.Session, Peers: []string{peer}}, nil
}

// Resolve 只从本机登记的端点和授权生成服务声明，不向对端转发凭证。
// Reserve 在双方确认后按选中的路径复查并占用实际端点。ctx 取消时释放，
// 端点在执行前失效时调用 lost。两步均在会话锁内，不能进行网络 I/O。
type Resolve func(node.Caller, Request, Supply) (Service, Reserve, error)
type Reserve func(ctx context.Context, path routing.Path, lost func()) error

// ServeScoped 由入口核验协商凭证、提取范围后调用。使用通用的请求、提案、
// 投票和退出处理，实际数据端点的权限和占用仍由所属服务提供。
func (s *Server) ServeScoped(ctx context.Context, sc *node.ServerConn, scope Scope, resolve Resolve) error {
	m, err := scope.member(sc.Caller().ID)
	if err != nil || resolve == nil || sc.Request().Op != node.OpPlan {
		sc.Reject(stream.ErrForbidden)
		return stream.ErrForbidden
	}
	return s.serve(ctx, sc, m, scope, resolve)
}

// Authorize 将本端选用的数据凭证解释成可以公开的收发和处理范围。
type Authorize func(node.DialOptions, routing.Demand, Channel) (Permit, error)

// JoinScoped 将已核验的单向凭证接入会话。发声端在回应需求时补齐来源。
// 只有此种凭证允许接收端先请求一种信息，再由指定来源声明音轨。
func JoinScoped(ctx context.Context, c stream.Conn, o node.DialOptions, scope Scope, authorize Authorize) (*Session, error) {
	g, err := verify(o, stream.RightPlan)
	if err != nil {
		c.Close()
		return nil, err
	}
	m, err := scope.member(o.Identity.ID())
	if err != nil || authorize == nil {
		c.Close()
		return nil, stream.ErrForbidden
	}
	return join(ctx, c, o, g, m, scope, authorize)
}

func (s Scope) accepts(d routing.Demand) bool {
	return d.Source == (routing.Source{Session: s.Session, Origin: s.From}) && d.Receiver == s.To && kind(d.Want) != 0
}

// bindSource 只允许补全事先留空的来源字段。普通订阅必须逐字段一致。
func bindSource(d routing.Demand, resources Resources) (routing.Demand, bool) {
	if d.Source.Track != "" {
		return d, true
	}
	if len(resources.Inputs) != 1 {
		return routing.Demand{}, false
	}
	src := resources.Inputs[0].Source
	if !validSource(src) || src.Session != d.Source.Session || src.Origin != d.Source.Origin {
		return routing.Demand{}, false
	}
	d.Source = src
	return d, true
}

func (s Scope) validDemand(d routing.Demand) bool {
	if s == (Scope{}) {
		return validSource(d.Source)
	}
	return s.accepts(d)
}

func (r Request) validRequest(server string, scope Scope) bool {
	if scope == (Scope{}) {
		return r.valid(server)
	}
	if r.CompareLocal || !scope.accepts(r.Demand) {
		return false
	}
	// 这里仍缺发送方的音轨声明。接收端的输入必须来自范围内的来源，
	// 得到回应后再按完整 Source 核对。
	for _, in := range r.Receive.Inputs {
		if !validSource(in.Source) || in.Source.Session != scope.Session || in.Source.Origin != scope.From {
			return false
		}
	}
	return r.Observed.Valid() && r.Receive.valid(r.Demand, server, false)
}
