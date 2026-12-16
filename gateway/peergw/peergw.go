// Package peergw 是两个互相允许的节点之间「起点说话、终点看字」（node 协议的 talk）。
//
// 起点 B 凭终点 A 签的 talk 凭证连到 A（直连 A 的 /v1/node，或经常开节点牵线后点对点；
// A 这边的入口复用 nodegw.Server，见 nodegw.Server.Talk），把字幕发过去。字幕只有两个来源：
//
//   - B 用本机自己的模型调出来（SpeakOptions.Profile）；
//   - B 本机别处已经有了结果，原样转发（SpeakOptions.Relay），同一句话不调两次模型。
//
// 节点之间不代调模型：A 不收语音、不收也不要令牌、不用自己的额度替 B 调，也就没有走法可选。
// 授权代调只属于服务器，见 gateway/captiongw。
//
// 线上：hello 的 params 是 hello，welcome 的 talk 是 offer，之后
//
//	B → A  start，字幕帧……，done{error}
//	A → B  done{error}（A 停止接收、拒绝或撤权时）
//
// 起点自己的模型用量只在本机通过 Speaker.Result 读取。
// 这是旧版协议里「起点调」的那一段，和旧版只转字幕的一端仍能互通。旧版的代调字段和消息
// （令牌、探测、终点调）一律拒绝，不忽略。属于自家协议，版本见 node.ProtoVersion。
package peergw

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/w23x0/Vox/node"
)

// startTimeout 是握手之后等 start 的上限。
const startTimeout = 15 * time.Second

var (
	// ErrNoModel：起点本机没有模型，也不是在转发已有结果。对方不会代调。
	ErrNoModel = errors.New("peergw: 本机没有指定模型，节点之间不代调")
	// ErrProtocol：对方发来的消息不合协议（对端看到的是 node.ErrBadRequest）。
	ErrProtocol = fmt.Errorf("%w：talk 消息不合协议", node.ErrBadRequest)
)

// hello 是起点在握手里报的情况（node hello 的 params）。
type hello struct {
	// Model：字幕由起点自己给出（本机调或转发）。旧版用 false 表示想让终点代调，拒绝。
	Model bool `json:"model"`
}

// offer 是终点在 welcome 里的回答。
type offer struct {
	// Target 是终点要的语种（target_language），起点调模型时译成它。空 = 模型默认。
	Target string `json:"target_language,omitempty"`
}

// start 之后起点开始发字幕。decision 是旧版的字段，这里只有一个合法值，留着是为了和旧版互通。
type start struct {
	T        string   `json:"t"`
	Decision decision `json:"decision"`
}

type decision struct {
	Route  string `json:"route"`
	Reason string `json:"reason"`
}

const (
	typeStart = "start"
	routeSelf = "self"
)

// parseStart 只认「起点自己给字幕」的 start。代调类的旧消息单独说明原因，方便对方知道该升级。
func parseStart(raw []byte) error {
	var m start
	if err := json.Unmarshal(raw, &m); err != nil {
		return fmt.Errorf("%w：%v", ErrProtocol, err)
	}
	if m.T != typeStart {
		return fmt.Errorf("%w：不支持 %q，节点之间不代调模型", node.ErrDenied, m.T)
	}
	if m.Decision.Route != routeSelf {
		return fmt.Errorf("%w：不支持走法 %q，节点之间不代调模型", node.ErrDenied, m.Decision.Route)
	}
	return strict(raw, &m)
}

// strict 解析对方发来的 JSON：认不出的字段直接报错（不支持的不悄悄忽略）。
func strict(raw []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return fmt.Errorf("%w（旧版的代调字段不再支持）：%v", ErrProtocol, err)
	}
	return nil
}

func errOr(err, def error) error {
	if err != nil {
		return err
	}
	return def
}
