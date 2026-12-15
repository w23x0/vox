package routing

import (
	"errors"
	"slices"
)

// Network 是本次需求实际涉及的能力。节点用所在位置或通道端点表示。
// 只使用调用者明确提供的输入、单向通道和模型，不推断反向连接或自动加中继。
type Network struct {
	Inputs   []Input
	Channels []Hop
	Models   []Model
}

var (
	ErrAmbiguous  = errors.New("routing: 输入、通道或模型标识缺失或重复")
	ErrTooComplex = errors.New("routing: 本次参与选路的组合过多")
)

type location struct {
	at   string
	info Info
}

// Candidates 从各处已有的信息出发，只连接位置、信息和上行范围吻合的步骤。
// 同一条路径不重复经过同一位置的同种信息。授权、可用性和限额由 Choose
// 逐条给出排除原因。耗时相同则按输入声明顺序，再按本地处理、通道的声明顺序。
func (n Network) Candidates(d Demand) ([]Path, error) {
	const maxWork = 8192
	if len(n.Inputs)+len(n.Channels)+len(n.Models) > maxWork {
		return nil, ErrTooComplex
	}
	inputs := make(map[[2]string]bool)
	for _, in := range n.Inputs {
		key := [2]string{in.At, in.ID}
		if in.ID == "" || inputs[key] {
			return nil, ErrAmbiguous
		}
		inputs[key] = true
	}
	models := make(map[location][]Model)
	// 同一转换可以由多条独立授权的入站通道提供，但不能同时声明不限通道。
	type transform struct {
		at, name      string
		input, output Info
		payment       Payment
	}
	bindings := make(map[transform]map[string]bool)
	for _, m := range n.Models {
		key := transform{m.At, m.Name, m.Input, m.Output, m.Payment}
		via := bindings[key]
		if m.Name == "" || via[m.Via] || via[""] || m.Via == "" && len(via) != 0 {
			return nil, ErrAmbiguous
		}
		if via == nil {
			via = make(map[string]bool)
			bindings[key] = via
		}
		via[m.Via] = true
		pos := location{m.At, m.Input}
		models[pos] = append(models[pos], m)
	}
	channels := make(map[string][]Hop)
	ids := make(map[[2]string]bool)
	for _, h := range n.Channels {
		// Via 指向入站通道，故同一接收节点不能给两条入站通道起同一个名字。
		key := [2]string{h.To, h.ID}
		if h.ID == "" || ids[key] {
			return nil, ErrAmbiguous
		}
		ids[key] = true
		channels[h.From] = append(channels[h.From], h)
	}

	var paths []Path
	var path Path
	seen := make(map[location]bool)
	// 约束本次枚举工作量，遇到异常密集的声明整次失败，不用部分结果选路。
	budget := maxWork
	var walk func(location, string) error
	walk = func(pos location, via string) error {
		if seen[pos] {
			return nil
		}
		budget--
		if pos.at == d.Receiver && pos.info == d.Want {
			budget -= len(path.Steps)
			if budget < 0 {
				return ErrTooComplex
			}
			paths = append(paths, Path{Input: path.Input, Steps: slices.Clone(path.Steps)})
			return nil
		}
		budget -= len(models[pos]) + len(channels[pos.at])
		if budget < 0 {
			return ErrTooComplex
		}
		seen[pos] = true
		defer delete(seen, pos)
		for _, m := range models[pos] {
			if m.Via != "" && m.Via != via {
				continue
			}
			path.Steps = append(path.Steps, m)
			if err := walk(location{pos.at, m.Output}, ""); err != nil {
				return err
			}
			path.Steps = path.Steps[:len(path.Steps)-1]
		}
		for _, h := range channels[pos.at] {
			if h.Supports&pos.info.Kind == 0 || h.Only != (Info{}) && h.Only != pos.info {
				continue
			}
			path.Steps = append(path.Steps, h)
			if err := walk(location{h.To, pos.info}, h.ID); err != nil {
				return err
			}
			path.Steps = path.Steps[:len(path.Steps)-1]
		}
		return nil
	}
	for _, in := range n.Inputs {
		path.Input = in
		if err := walk(location{in.At, in.Info}, ""); err != nil {
			return nil, err
		}
	}
	return paths, nil
}

// Plan 组合并选择一条路线，不执行任何一步。
func (n Network) Plan(d Demand, observed Samples) (Decision, error) {
	paths, err := n.Candidates(d)
	if err != nil {
		return Decision{Index: -1, Reason: err.Error()}, err
	}
	return Choose(d, paths, observed)
}
