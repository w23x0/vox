package captiongw

import (
	"maps"
	"slices"
	"strings"

	"github.com/w23x0/Vox/gateway/flowgw"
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

// 旧接口只公开原声与目标字幕。这里将已声明的端点和权限映射为通用资源，
// 端点匹配、通道隔离、已有结果复用和比较耗时均由 flowgw 统一处理。
func resources(at, lang string, models []Local, channels []Channel) flowgw.Resources {
	var r flowgw.Resources
	for _, m := range models {
		r.Models = append(r.Models, routing.Model{At: at, Name: m.ID, Payment: routing.Own, Input: routing.Info{Kind: routing.Voice}, Output: target(lang),
			Available: m.Available, Authorized: m.Authorized, Elapsed: m.Elapsed})
	}
	for _, ch := range channels {
		info := target(lang)
		if ch.Kind == routing.Voice {
			info = routing.Info{Kind: routing.Voice}
		}
		r.Channels = append(r.Channels, flowgw.Channel{ID: ch.ID, Peer: ch.Peer, Info: info, Delay: ch.Delay})
	}
	return r
}

func (n Need) request(pair Pair) flowgw.Request {
	r := resources(pair.To, n.Language, n.Models, n.Channels)
	r.Inputs = n.Inputs
	return flowgw.Request{Demand: routing.Demand{Source: routing.Source{Session: pair.Session, Origin: pair.From}, Receiver: pair.To, Want: target(n.Language)}, Receive: r, Observed: n.Observed}
}

func (o Offer) send(lang string) flowgw.Resources {
	r := resources(o.Input.At, lang, o.Models, o.Channels)
	r.Inputs = []routing.Input{o.Input}
	return r
}

func (p Proposal) service() flowgw.Service {
	s := flowgw.Service{ID: p.Service.ID, Outputs: make(map[string]routing.Info), Models: make(map[string]routing.Model)}
	for id, a := range p.Service.Access {
		s.Outputs[id] = target(p.Need.Language)
		if a.Profile != "" {
			s.Models[id] = routing.Model{At: s.ID, Via: id, Name: a.Profile, Payment: a.Payment, Input: routing.Info{Kind: routing.Voice}, Output: s.Outputs[id],
				Available: true, Authorized: true, AtLimit: a.AtLimit, Elapsed: a.Elapsed}
		}
	}
	for _, ch := range p.Need.Channels {
		if ch.Peer == s.ID && p.Service.Receiving {
			s.Subscriptions = append(s.Subscriptions, ch.ID)
		}
	}
	return s
}

// Decision 适配原有 Go 接口，返回会话中各方核对的同一份路径。
func (p Proposal) Decision() (routing.Decision, error) {
	if !p.valid() {
		return routing.Decision{Index: -1}, node.ErrBadRequest
	}
	req := p.Need.request(p.Pair)
	req.Demand = p.Demand()
	offer := p.Offer.send(p.Need.Language)
	return (flowgw.Proposal{Request: req, Send: offer, Service: p.service()}).Decision()
}

// 检查对端声明的转换和通道都能由本接口完整表达，不能忽略未知步骤。
func endpoints(r flowgw.Resources, lang string) ([]Local, []Channel, error) {
	var models []Local
	var channels []Channel
	voice := routing.Info{Kind: routing.Voice}
	for _, m := range r.Models {
		if m.Input != voice || m.Output != target(lang) || m.Payment != routing.Own || m.Via != "" || m.AtLimit {
			return nil, nil, node.ErrBadRequest
		}
		models = append(models, Local{ID: m.Name, Available: m.Available, Authorized: m.Authorized, Elapsed: m.Elapsed})
	}
	for _, ch := range r.Channels {
		if ch.Info != voice && ch.Info != target(lang) {
			return nil, nil, node.ErrBadRequest
		}
		channels = append(channels, Channel{ID: ch.ID, Peer: ch.Peer, Kind: ch.Info.Kind, Delay: ch.Delay})
	}
	return models, channels, nil
}

func fromFlow(req flowgw.Request, send flowgw.Resources, service flowgw.Service) (Proposal, error) {
	d := req.Demand
	if len(send.Inputs) != 1 || d.Want.Kind != routing.Captions || d.Source != send.Inputs[0].Source {
		return Proposal{}, node.ErrBadRequest
	}
	p := Proposal{
		Pair:    Pair{Session: d.Source.Session, From: d.Source.Origin, To: d.Receiver},
		Need:    Need{Language: d.Want.Language, Inputs: req.Receive.Inputs, Observed: req.Observed},
		Offer:   Offer{Input: send.Inputs[0]},
		Service: Service{ID: service.ID, Receiving: len(service.Subscriptions) > 0, Access: make(map[string]Access)},
	}
	var err error
	p.Need.Models, p.Need.Channels, err = endpoints(req.Receive, p.Need.Language)
	if err != nil {
		return Proposal{}, err
	}
	p.Offer.Models, p.Offer.Channels, err = endpoints(send, p.Need.Language)
	if err != nil {
		return Proposal{}, err
	}
	for id, out := range service.Outputs {
		if out != d.Want {
			return Proposal{}, node.ErrBadRequest
		}
		m, ok := service.Models[id]
		if ok && (!m.Authorized || !m.Available || m.Input != (routing.Info{Kind: routing.Voice})) {
			return Proposal{}, node.ErrBadRequest
		}
		p.Service.Access[id] = Access{Profile: m.Name, Payment: m.Payment, Elapsed: m.Elapsed, AtLimit: m.AtLimit}
	}
	if !p.valid() {
		return Proposal{}, node.ErrBadRequest
	}
	return p, nil
}
