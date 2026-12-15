package captiongw

import (
	"maps"
	"slices"
	"strings"

	"github.com/w23x0/Vox/node"
	"github.com/w23x0/Vox/routing"
	"github.com/w23x0/Vox/stream"
)

// Local 声明本机可用来把原声转换成目标字幕的模型。ID 是本次公开的别名，
// 具体的模型配置和密钥只保存在本机。更换模型时也应换别名。
type Local struct {
	ID         string
	Available  bool
	Authorized bool
	Elapsed    routing.Timing
}

// Channel 表示本次同意使用的一个单向端点。Offer 中是发给 Peer，Need 中是从
// Peer 接收。端到端通道需双方用同一个 ID 分别声明。未声明的端点没有发送权限。
type Channel struct {
	ID    string
	Peer  string
	Kind  routing.Content
	Delay routing.Delay
}

// Need 的 Inputs 只包含接收者已经拿到的副本，Elapsed 计入第三方传输时间。
// 本机显示位置不参与协商。
type Need struct {
	Language string
	Inputs   []routing.Input
	Models   []Local
	Channels []Channel
	Observed routing.Samples
}

// Offer 是来源方按目标语种给出的公开声明。Input 可以是原声或已有的目标字幕。
type Offer struct {
	Input    routing.Input
	Models   []Local
	Channels []Channel
}

// Supply.Tokens 按上行 ID 绑定协作服务器签发的数据凭证，只发给签发者核验。
// 不向另一端转发。厂商授权仅在选定代译、建立独立连接之后按需签发。
type Supply struct {
	Offer  Offer
	Tokens map[string]string
}

// Access 只表示服务器核验通过的一项权限。单纯传送字幕不含模型和额度。
type Access struct {
	Profile string
	Payment routing.Payment
	AtLimit bool
	Elapsed routing.Timing
}

// Service 的 Access 只包含本次获准使用的上行，不包含凭证或完整模型名单。
type Service struct {
	ID        string
	Receiving bool
	Access    map[string]Access
}

// Proposal 是三方共同核对的事实。只能由本端和已验证的服务各自声明能力。
type Proposal struct {
	Pair    Pair
	Need    Need
	Offer   Offer
	Service Service
}

func (p Proposal) Route() Route { return p.Pair.route(p.Need.Language) }
func (p Proposal) Demand() routing.Demand {
	return routing.Demand{Source: p.Offer.Input.Source, Receiver: p.Pair.To, Want: target(p.Need.Language)}
}

func target(language string) routing.Info {
	return routing.Info{Kind: routing.Captions, Language: language}
}

func (n Need) clone() Need {
	n.Inputs = slices.Clone(n.Inputs)
	n.Models = slices.Clone(n.Models)
	n.Channels = slices.Clone(n.Channels)
	n.Observed = maps.Clone(n.Observed)
	return n
}

func (o Offer) clone() Offer {
	o.Channels = slices.Clone(o.Channels)
	o.Models = slices.Clone(o.Models)
	return o
}

func (p Proposal) clone() Proposal {
	p.Need = p.Need.clone()
	p.Offer = p.Offer.clone()
	p.Service.Access = maps.Clone(p.Service.Access)
	return p
}

func optionalID(id string) bool { return id == "" || sessionName.MatchString(id) }
func validLanguage(lang string) bool {
	return len(lang) <= 35 && languageTag.MatchString(lang) && lang == strings.ToLower(lang)
}

func validInput(in routing.Input, pair Pair, at, lang string) bool {
	s := in.Source
	return sessionName.MatchString(in.ID) && in.At == at && s.Session == pair.Session && s.Origin == pair.From &&
		sessionName.MatchString(s.Track) && optionalID(s.Speaker) && optionalID(s.Utterance) && in.Elapsed.Valid() &&
		(in.Info == (routing.Info{Kind: routing.Voice}) || in.Info == target(lang))
}

func validEndpoints(models []Local, channels []Channel, peer, server string, sender bool) bool {
	seen := make(map[string]bool)
	for _, m := range models {
		if !sessionName.MatchString(m.ID) || seen[m.ID] || !m.Elapsed.Valid() {
			return false
		}
		seen[m.ID] = true
	}
	clear(seen)
	subscribed := false
	for _, ch := range channels {
		if !sessionName.MatchString(ch.ID) || seen[ch.ID] || !ch.Delay.Valid() || (ch.Peer != peer && ch.Peer != server) {
			return false
		}
		if ch.Kind != routing.Captions && !(sender && ch.Peer == server && ch.Kind == routing.Voice) {
			return false
		}
		if !sender && ch.Peer == server {
			// 一份 Route 在这台服务器只有一个实际登记的接收端。
			if subscribed {
				return false
			}
			subscribed = true
		}
		seen[ch.ID] = true
	}
	return true
}

func (n Need) valid(pair Pair, server string) bool {
	if !validLanguage(n.Language) || !n.Observed.Valid() || !validEndpoints(n.Models, n.Channels, pair.From, server, false) {
		return false
	}
	seen := make(map[string]bool)
	for _, in := range n.Inputs {
		if !validInput(in, pair, pair.To, n.Language) || seen[in.ID] {
			return false
		}
		seen[in.ID] = true
	}
	return true
}

func (o Offer) valid(pair Pair, server, lang string) bool {
	return validInput(o.Input, pair, pair.From, lang) && validEndpoints(o.Models, o.Channels, pair.To, server, true)
}

func (p Proposal) valid() bool {
	server := p.Service.ID
	pk, err := stream.ParseID(server)
	if err != nil || stream.EncodeID(pk) != server || server == p.Pair.From || server == p.Pair.To ||
		p.Route().validate() != nil || !p.Need.valid(p.Pair, server) || !p.Offer.valid(p.Pair, server, p.Need.Language) {
		return false
	}
	for id, a := range p.Service.Access {
		i := slices.IndexFunc(p.Offer.Channels, func(c Channel) bool { return c.ID == id && c.Peer == server })
		if i < 0 || !a.Elapsed.Valid() {
			return false
		}
		if p.Offer.Channels[i].Kind == routing.Captions {
			if a != (Access{}) {
				return false
			}
		} else if !(Translation{Profile: a.Profile, Payment: a.Payment}).validModel() || p.Offer.Input.Info.Kind != routing.Voice {
			return false
		}
	}
	return true
}

// Decision 将这次参与的端点转换为底座能力。协议只允许传输目标字幕和向获准
// 的模型发送原声，各条可执行路径由底座组合。不会把对端发来的任意拓扑拿来执行。
func (p Proposal) Decision() (routing.Decision, error) {
	if !p.valid() {
		return routing.Decision{Index: -1}, node.ErrBadRequest
	}
	d := p.Demand()
	voice := routing.Info{Kind: routing.Voice}
	n := routing.Network{Inputs: append(slices.Clone(p.Need.Inputs), p.Offer.Input)}
	if slices.ContainsFunc(n.Inputs, func(in routing.Input) bool {
		return in.Source == d.Source && in.Info == d.Want
	}) {
		// 有同源同语种译文时只比较交付方式，哪怕所有交付通道都没获准，也不重译。
		n.Inputs = slices.DeleteFunc(n.Inputs, func(in routing.Input) bool { return in.Info != d.Want })
	}
	addLocal := func(at string, models []Local) {
		for _, l := range models {
			n.Models = append(n.Models, routing.Model{At: at, Name: l.ID, Payment: routing.Own, Input: voice, Output: d.Want,
				Available: l.Available, Authorized: l.Authorized, Elapsed: l.Elapsed})
		}
	}
	addLocal(p.Pair.From, p.Offer.Models)
	addLocal(p.Pair.To, p.Need.Models)

	incoming := make(map[string]Channel)
	for _, recv := range p.Need.Channels {
		if recv.Peer == p.Service.ID {
			h := routing.Hop{ID: recv.ID, From: recv.Peer, To: p.Pair.To, Supports: recv.Kind, Delay: recv.Delay}
			if p.Service.Receiving {
				h.Allowed = recv.Kind
			}
			n.Channels = append(n.Channels, h)
		} else {
			incoming[recv.ID] = recv
		}
	}
	for _, send := range p.Offer.Channels {
		h := routing.Hop{ID: send.ID, From: p.Pair.From, To: send.Peer, Supports: send.Kind, Delay: send.Delay}
		if send.Peer == p.Pair.To {
			recv, ok := incoming[send.ID]
			if !ok || recv.Kind != send.Kind {
				continue
			}
			h.Allowed = recv.Kind
			if !h.Delay.Known() {
				h.Delay = recv.Delay
			}
		} else if a, ok := p.Service.Access[send.ID]; ok {
			h.Allowed = send.Kind
			if send.Kind == routing.Voice {
				n.Models = append(n.Models, routing.Model{At: send.Peer, Via: send.ID, Name: a.Profile, Payment: a.Payment,
					Input: voice, Output: d.Want, Available: true, Authorized: true, AtLimit: a.AtLimit, Elapsed: a.Elapsed})
			}
		}
		n.Channels = append(n.Channels, h)
	}
	return n.Plan(d, p.Need.Observed)
}
