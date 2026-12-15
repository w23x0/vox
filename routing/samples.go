package routing

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
)

// Samples 由接收方按 Path.ID 提供近期端到端耗时。网络条件变化后应更新通道
// 标识或清除旧样本。未获授权或此次未出现的路线不能凭样本参加选择。
type Samples map[string]Timing

func (s Samples) Valid() bool {
	for id, timing := range s {
		if len(id) != sha256.Size*2 || !timing.Valid() {
			return false
		}
		raw, err := hex.DecodeString(id)
		if err != nil || hex.EncodeToString(raw) != id {
			return false
		}
	}
	return true
}

// ID 只供关联同一会话、同一来源流上相同路线的计时。不含发言编号、耗时或
// 许可状态，不能代替 SameUtterance 或执行授权。通道方向、处理位置、输入输出
// 语种、模型别名和额度来源随路径参与计算。字段分开编码，避免拼接歧义。
func (p Path) ID() string {
	in := p.Input
	in.Source.Utterance = ""
	in.Elapsed = Timing{}
	h := sha256.New()
	enc := json.NewEncoder(h)
	_ = enc.Encode(in)
	for _, step := range p.Steps {
		switch s := step.(type) {
		case Hop:
			_ = enc.Encode([3]string{s.ID, s.From, s.To})
		case Model:
			_ = enc.Encode(Model{At: s.At, Name: s.Name, Input: s.Input, Output: s.Output, Payment: s.Payment})
		}
	}
	return hex.EncodeToString(h.Sum(nil))
}
