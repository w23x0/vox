// Package flowgw 在已认证的节点间协商信息需求。一次会话可以同时包含
// 多个来源和多个接收者。参与协商、传送内容和使用服务端模型分别授权。
package flowgw

import (
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/node"
	"github.com/w23x0/Vox/routing"
	"github.com/w23x0/Vox/stream"
)

var (
	name     = regexp.MustCompile("^[a-zA-Z0-9_.-]{1,96}$")
	profile  = regexp.MustCompile("^[a-zA-Z0-9_./:-]{1,160}$")
	language = regexp.MustCompile("^[a-z]{2,8}(-[a-z0-9]{1,8})*$")
)

func machine(id string) bool {
	p, err := stream.ParseID(id)
	return err == nil && stream.EncodeID(p) == id
}

func validSource(s routing.Source) bool {
	return name.MatchString(s.Session) && machine(s.Origin) && name.MatchString(s.Track) &&
		(s.Speaker == "" || name.MatchString(s.Speaker)) && (s.Utterance == "" || name.MatchString(s.Utterance))
}

func kind(i routing.Info) contract.Kind {
	if i.Language != "" && (len(i.Language) > 35 || !language.MatchString(i.Language)) {
		return 0
	}
	switch i.Kind {
	case routing.Text, routing.Captions:
		return contract.KindText
	case routing.Image:
		return contract.KindImage
	case routing.Voice:
		return contract.KindAudio
	}
	return 0
}

// Membership 只允许与名单中同时也许可自己的成员协商。成员可以同时提出和响应需求。
// Live 时名单不固定，由签发的服务随时决定，见 Host。
type Membership struct {
	Session string
	Name    string // 服务给的名字，只供显示
	Peers   []string
	Live    bool
}

func (m Membership) includes(id string) bool { return m.Live || slices.Contains(m.Peers, id) }

func (m Membership) valid(holder string) bool {
	return name.MatchString(m.Session) && validLabel(m.Name) && (m.Live && len(m.Peers) == 0 || !m.Live && validPeers(m.Peers, holder))
}

func validPeers(peers []string, self string) bool {
	set := make(map[string]bool)
	for _, p := range peers {
		if !machine(p) || p == self || set[p] {
			return false
		}
		set[p] = true
	}
	return len(peers) > 0
}

func (m Membership) Issue(server *stream.Identity, holder string, until time.Time) (*stream.Token, error) {
	if !m.valid(holder) {
		return nil, stream.ErrForbidden
	}
	scope := []string{"session/" + m.Session}
	if m.Name != "" {
		scope = append(scope, "name/"+m.Name)
	}
	if m.Live {
		scope = append(scope, "peer/"+everyone)
	}
	for _, peer := range m.Peers {
		scope = append(scope, "peer/"+peer)
	}
	return issue(server, holder, until, stream.RightSession, contract.KindControl, scope)
}

func membership(g *stream.Grant) (Membership, error) {
	var m Membership
	if !bound(g, stream.RightSession, contract.KindControl) {
		return m, stream.ErrForbidden
	}
	for _, s := range g.Scope() {
		key, val, _ := strings.Cut(s, "/")
		switch key {
		case "session":
			if m.Session != "" {
				return m, stream.ErrForbidden
			}
			m.Session = val
		case "name":
			if m.Name != "" {
				return m, stream.ErrForbidden
			}
			m.Name = val
		case "peer":
			if val == everyone {
				m.Live = true
				continue
			}
			m.Peers = append(m.Peers, val)
		default:
			return m, stream.ErrForbidden
		}
	}
	if !m.valid(stream.EncodeID(g.Holder)) {
		return m, stream.ErrForbidden
	}
	return m, nil
}

// Topic 按来源和信息区分流。显示位置和收件人不改变这份结果。
type Topic struct {
	Source routing.Source
	Info   routing.Info
}

// Transform 只允许经指定模型和额度把 Input 转换成 Topic.Info。
type Transform struct {
	Input   routing.Info
	Model   string
	Payment routing.Payment
}

// Permit 的发布方列出允许收到结果的人。接收方的凭证只授予自己接收这一份信息的权限。
// 发布方可以将同一张凭证用于多个订阅，凭证本身不会交给接收方。
// 由服务当场签发时，发布方的 Audience 是 "*"，给谁由服务逐次决定。
type Permit struct {
	Topic    Topic
	Channel  string
	Audience []string
	Process  *Transform
}

func (p Permit) Input() routing.Info {
	if p.Process != nil {
		return p.Process.Input
	}
	return p.Topic.Info
}

func (p Permit) valid(holder string) bool {
	if !validSource(p.Topic.Source) || kind(p.Topic.Info) == 0 || !name.MatchString(p.Channel) {
		return false
	}
	if holder != p.Topic.Source.Origin {
		return len(p.Audience) == 0 && p.Process == nil
	}
	if !slices.Equal(p.Audience, []string{everyone}) && !validPeers(p.Audience, holder) {
		return false
	}
	x := p.Process
	return x == nil || kind(x.Input) != 0 && x.Input != p.Topic.Info && profile.MatchString(x.Model) && (x.Payment == routing.Service || x.Payment == routing.Delegated)
}

func (p Permit) reaches(id string) bool {
	return slices.Contains(p.Audience, id) || slices.Contains(p.Audience, everyone)
}

func (p Permit) rights() stream.Rights {
	if p.Process != nil {
		return stream.RightFlow | stream.RightTranslate
	}
	return stream.RightFlow
}

func infoString(i routing.Info) string { return strconv.Itoa(int(i.Kind)) + "/" + i.Language }

func parseInfo(s string) routing.Info {
	raw, lang, ok := strings.Cut(s, "/")
	n, err := strconv.ParseUint(raw, 10, 32)
	if err != nil || !ok {
		return routing.Info{}
	}
	return routing.Info{Kind: routing.Content(n), Language: lang}
}

func (p Permit) scope() []string {
	s := p.Topic.Source
	scope := []string{"session/" + s.Session, "origin/" + s.Origin, "track/" + s.Track, "channel/" + p.Channel, "output/" + infoString(p.Topic.Info)}
	if s.Speaker != "" {
		scope = append(scope, "speaker/"+s.Speaker)
	}
	if s.Utterance != "" {
		scope = append(scope, "utterance/"+s.Utterance)
	}
	for _, id := range p.Audience {
		scope = append(scope, "to/"+id)
	}
	if x := p.Process; x != nil {
		scope = append(scope, "input/"+infoString(x.Input), "model/"+x.Model, "pay/"+string(x.Payment))
	}
	slices.Sort(scope)
	return scope
}

func (p Permit) Issue(server *stream.Identity, holder string, until time.Time) (*stream.Token, error) {
	if !p.valid(holder) {
		return nil, stream.ErrForbidden
	}
	return issue(server, holder, until, p.rights(), kind(p.Input()), p.scope())
}

func issue(server *stream.Identity, holder string, until time.Time, r stream.Rights, k contract.Kind, scope []string) (*stream.Token, error) {
	if server == nil || !machine(holder) || server.ID() == holder {
		return nil, stream.ErrForbidden
	}
	pub, _ := stream.ParseID(holder)
	t, err := stream.Issue(server, stream.NodeAddr(server.PublicKey()), stream.Caveats{Holder: pub, Rights: r, Kinds: []contract.Kind{k}, Scope: scope, NotAfter: until})
	if err != nil {
		return nil, err
	}
	return t.Seal()
}

func bound(g *stream.Grant, r stream.Rights, k contract.Kind) bool {
	return g != nil && len(g.IDs) == 1 && g.Holder != nil && g.Rights == r && slices.Equal(g.Kinds(), []contract.Kind{k})
}

func permit(g *stream.Grant) (Permit, error) {
	var p Permit
	var x Transform
	scope := g.Scope()
	s := &p.Topic.Source
	for _, field := range scope {
		key, val, _ := strings.Cut(field, "/")
		switch key {
		case "session":
			s.Session = val
		case "origin":
			s.Origin = val
		case "track":
			s.Track = val
		case "speaker":
			s.Speaker = val
		case "utterance":
			s.Utterance = val
		case "channel":
			p.Channel = val
		case "output":
			p.Topic.Info = parseInfo(val)
		case "to":
			p.Audience = append(p.Audience, val)
		case "input":
			x.Input = parseInfo(val)
		case "model":
			x.Model = val
		case "pay":
			x.Payment = routing.Payment(val)
		}
	}
	if x != (Transform{}) {
		p.Process = &x
	}
	if !bound(g, p.rights(), kind(p.Input())) || !p.valid(stream.EncodeID(g.Holder)) || !slices.Equal(scope, p.scope()) {
		return Permit{}, stream.ErrForbidden
	}
	return p, nil
}

func verify(o node.DialOptions, right stream.Rights) (*stream.Grant, error) {
	if o.Identity == nil {
		return nil, stream.ErrHolderMissing
	}
	t, err := stream.ParseToken(o.Token)
	if err != nil {
		return nil, err
	}
	if !t.Sealed() {
		return nil, stream.ErrForbidden
	}
	now := time.Now()
	g, err := t.Verify(t.Addr(), right, stream.VerifyOptions{Now: now})
	if err != nil {
		return nil, err
	}
	if !now.Before(g.NotAfter) || now.Before(g.NotBefore) || g.Holder == nil || stream.EncodeID(g.Holder) != o.Identity.ID() {
		return nil, stream.ErrForbidden
	}
	return g, nil
}

// Authorized 在本机核对持有者、方向、来源、受众和处理范围。服务端还会复查撤权。
func Authorized(o node.DialOptions) (Permit, error) {
	g, err := verify(o, stream.RightFlow)
	if err != nil {
		return Permit{}, err
	}
	return permit(g)
}
