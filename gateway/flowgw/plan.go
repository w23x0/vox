package flowgw

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"

	"github.com/w23x0/Vox/node"
	"github.com/w23x0/Vox/routing"
)

// Channel 是这次需求涉及的一个端点。发送者与接收者分别声明方向。
// 两端直接传输时 ID 必须相同，经过服务时每段有自己的 ID。
type Channel struct {
	ID    string
	Peer  string
	Info  routing.Info
	Delay routing.Delay
}

// Resources 只列本机愿意为这次需求提供的输入、处理能力和通道。
// 只有自己能使用本地模型。任何私钥、插件配置和正文均留在本机。
type Resources struct {
	Inputs   []routing.Input
	Models   []routing.Model
	Channels []Channel
}

type Request struct {
	Demand   routing.Demand
	Receive  Resources
	Observed routing.Samples
	// CompareLocal 让接收端获准的本机处理参与持续流的延迟比较。
	// 不授予新的处理或传输权限。单句已有结果仍直接交付。
	CompareLocal bool `json:",omitempty"`
}

// Supply 的凭证按上行通道 ID 索引，只有签发者核验。其他参加者只见到获准的能力。
type Supply struct {
	Send   Resources
	Tokens map[string]string
}

// Service 提供本次可用的上行及其获准输出、可用处理步骤和已经登记的下行。
type Service struct {
	ID            string
	Outputs       map[string]routing.Info
	Models        map[string]routing.Model
	Subscriptions []string
}

type Proposal struct {
	Request Request
	Send    Resources
	Service Service
}

func (a Resources) valid(d routing.Demand, server string, sending bool) bool {
	me, other := d.Receiver, d.Source.Origin
	if sending {
		me, other = other, me
	}
	seen := make(map[string]bool)
	for _, in := range a.Inputs {
		if in.At != me || d.Source.Track != "" && in.Source != d.Source || !name.MatchString(in.ID) || seen[in.ID] || kind(in.Info) == 0 || !in.Elapsed.Valid() {
			return false
		}
		seen[in.ID] = true
	}
	for _, m := range a.Models {
		if m.At != me || m.Payment != routing.Own || !name.MatchString(m.Name) || kind(m.Input) == 0 || kind(m.Output) == 0 || m.Input == m.Output || !m.Elapsed.Valid() || m.Via != "" && !name.MatchString(m.Via) {
			return false
		}
	}
	clear(seen)
	for _, ch := range a.Channels {
		if ch.Peer != other && ch.Peer != server || !name.MatchString(ch.ID) || seen[ch.ID] || kind(ch.Info) == 0 || !ch.Delay.Valid() {
			return false
		}
		seen[ch.ID] = true
	}
	return true
}

func (r Request) valid(server string) bool {
	d := r.Demand
	return validSource(d.Source) && machine(d.Receiver) && d.Receiver != d.Source.Origin && d.Receiver != server && d.Source.Origin != server && kind(d.Want) != 0 && r.Observed.Valid() && r.Receive.valid(d, server, false)
}

func (p Proposal) valid() bool {
	s := p.Service
	d := p.Request.Demand
	if !machine(s.ID) || !p.Request.valid(s.ID) || !p.Send.valid(d, s.ID, true) {
		return false
	}
	for id, output := range s.Outputs {
		i := slices.IndexFunc(p.Send.Channels, func(ch Channel) bool { return ch.ID == id && ch.Peer == s.ID })
		if i < 0 || kind(output) == 0 {
			return false
		}
		in := p.Send.Channels[i].Info
		if m, ok := s.Models[id]; ok {
			if m.At != s.ID || m.Via != id || m.Input != in || m.Output != output || m.Input == m.Output || !profile.MatchString(m.Name) || (m.Payment != routing.Service && m.Payment != routing.Delegated) || !m.Elapsed.Valid() {
				return false
			}
		} else if in != output {
			return false
		}
	}
	for id := range s.Models {
		if _, ok := s.Outputs[id]; !ok {
			return false
		}
	}
	for _, id := range s.Subscriptions {
		if !slices.ContainsFunc(p.Request.Receive.Channels, func(c Channel) bool { return c.ID == id && c.Peer == s.ID }) {
			return false
		}
	}
	return true
}

func hop(ch Channel, from, to string) routing.Hop {
	return routing.Hop{ID: ch.ID, From: from, To: to, Only: ch.Info, Supports: ch.Info.Kind, Allowed: ch.Info.Kind, Delay: ch.Delay}
}

// Decision 在三方独立重算。只把同一上行所授权的输出交给下行，避免把仅准
// 处理的输入直接转发，或借另一上行的凭证换模型。接收端也能自行再处理。
func (p Proposal) Decision() (routing.Decision, error) {
	invalid := routing.Decision{Index: -1}
	if !p.valid() {
		return invalid, node.ErrBadRequest
	}
	d, b, s := p.Request.Demand, p.Request.Receive, p.Service
	n := routing.Network{Inputs: slices.Concat(b.Inputs, p.Send.Inputs), Models: slices.Concat(p.Send.Models, b.Models)}
	for _, ch := range p.Send.Channels {
		if ch.Peer != d.Receiver {
			continue
		}
		for _, in := range b.Channels {
			if in.Peer != d.Source.Origin || in.ID != ch.ID || in.Info != ch.Info {
				continue
			}
			if !ch.Delay.Known() {
				ch.Delay = in.Delay
			}
			n.Channels = append(n.Channels, hop(ch, d.Source.Origin, d.Receiver))
		}
	}
	paths, err := n.Candidates(d)
	if err != nil {
		return invalid, err
	}
	// 每条服务上行的权限独立。其他模型和通道不能成为它的后续步骤。
	for _, up := range p.Send.Channels {
		out, ok := s.Outputs[up.ID]
		if up.Peer != s.ID {
			continue
		}
		incoming := hop(up, d.Source.Origin, s.ID)
		if !ok {
			// 不推断任何服务端处理。纯转发也需明示授权，保留拒绝原因供诊断。
			out = up.Info
			incoming.Allowed = 0
		}
		via := routing.Network{Models: slices.Clone(n.Models), Channels: []routing.Hop{incoming}}
		for _, in := range n.Inputs {
			if in.At == d.Source.Origin {
				via.Inputs = append(via.Inputs, in)
			}
		}
		if m, ok := s.Models[up.ID]; ok {
			via.Models = append(via.Models, m)
		}
		for _, down := range b.Channels {
			if down.Peer == s.ID && down.Info == out {
				h := hop(down, s.ID, d.Receiver)
				if !slices.Contains(s.Subscriptions, down.ID) {
					h.Allowed = 0
				}
				via.Channels = append(via.Channels, h)
			}
		}
		if len(via.Channels) == 1 {
			continue
		}
		extra, err := via.Candidates(d)
		if err != nil {
			return invalid, err
		}
		paths = append(paths, extra...)
	}
	if slices.ContainsFunc(n.Inputs, func(in routing.Input) bool { return in.Info == d.Want }) {
		return chooseWithExisting(p.Request, paths)
	}
	return routing.Choose(d, paths, p.Request.Observed)
}

// 只在接收端明确提交了持续流比较请求，且本机尚无所需结果时比较。
func (r Request) compareLocalStream() bool {
	return r.CompareLocal && r.Demand.Source.Utterance == "" &&
		!slices.ContainsFunc(r.Receive.Inputs, func(in routing.Input) bool { return in.Info == r.Demand.Want })
}

// 各输入共用原来的枚举上限。已有结果只按原样交付，不能因交付失败改传原声。
func chooseWithExisting(req Request, paths []routing.Path) (routing.Decision, error) {
	d, observed := req.Demand, req.Observed
	var delivery []routing.Path
	eligible := paths[:0]
	for _, path := range paths {
		if path.Input.Info == d.Want {
			if slices.ContainsFunc(path.Steps, func(step routing.Step) bool {
				_, ok := step.(routing.Model)
				return ok
			}) {
				continue
			}
			delivery = append(delivery, path)
		} else if path.Input.Info.Kind == routing.Voice && len(path.Steps) > 0 {
			if _, sendsVoice := path.Steps[0].(routing.Hop); sendsVoice {
				continue
			}
		}
		eligible = append(eligible, path)
	}
	if len(delivery) > 0 {
		choice, err := routing.Choose(d, delivery, observed)
		if err == nil {
			// 对持续流，发布端能提供目标格式不代表接收端已经拿到后续内容。
			// 只额外比较接收端自己持有的输入，不改变发布端的上行和处理范围。
			if req.compareLocalStream() {
				compare := slices.DeleteFunc(eligible, func(p routing.Path) bool {
					return p.Input.At != d.Receiver && p.Input.Info != d.Want
				})
				if len(compare) > len(delivery) {
					return routing.Choose(d, compare, observed)
				}
			}
			choice.Reason = "优先交付已有结果，" + choice.Reason
			return choice, nil
		}
		if len(delivery) == len(eligible) || !errors.Is(err, routing.ErrNoRoute) {
			return choice, err
		}
	}
	// 一并保留交付路径的排除原因和各候选的声明顺序。
	choice, err := routing.Choose(d, eligible, observed)
	if err == nil {
		choice.Reason = "已有结果无法直接交付，" + choice.Reason
	}
	return choice, err
}

// digest 不复用跨发言的计时键。即使最终路径相同，换需求、输入或授权也要重新同意。
func digest(id string, p Proposal, path routing.Path) string {
	raw, _ := json.Marshal(struct {
		ID       string
		Proposal Proposal
		Path     routing.Path
	}{id, p, path})
	h := sha256.Sum256(raw)
	return hex.EncodeToString(h[:])
}
