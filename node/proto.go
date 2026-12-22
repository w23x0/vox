// Package node 是节点（Vox 之间的机器）互相连接的协议：握手验凭证和机器身份，然后按操作分流：
//
//   - talk：两个互相允许的节点之间「起点说话、终点看字」（见 talk.go，上层在 gateway/peergw）；
//   - session / plan：通用会话协商，分别用成员凭证或定向字幕凭证接入（gateway/flowgw）；
//   - flow / caption / translate：按独立数据凭证传送信息、传送译文或委托服务翻译；
//   - 牵线：常开节点替两台机器交换 WebRTC 连接信息，之后点对点直连（见 signal.go）。
//
// 协议跑在 stream.Conn 上（有序、可靠、按消息分界），所以同一套握手既能走 WebSocket 直连，
// 也能走牵线之后的 WebRTC 点对点。鉴权沿用「流与凭证」：调用方出示节点主人签的凭证
// （地址 stream.NodeAddr），并用自己的机器身份签服务端的挑战。
// 签挑战而不是在请求头里放令牌，是因为一次握手的证明挪不到别的连接上用（防重放），点对点连上之后也没有
// HTTP 头可放。
//
// 一条连接 = 一次操作。消息 = 类型(1) + 内容；握手和收尾用 JSON，帧用二进制。
//
//	服务端 → 调用方  challenge  32 字节随机数
//	调用方 → 服务端  hello      op、凭证、机器公钥 + 对挑战的签名、params
//	服务端 → 调用方  welcome    凭证到期时间 + 服务端的身份证明；或 error 后断开
//
// op 为 "talk" 时，凭证要的权限是 RightTalk（终点允许起点发来文字），hello 的 params、
// welcome 的 talk 由上层（gateway/peergw）定义，之后只允许起点发 start 和文字帧，双方均可结束。
// op 为 "register"（被连的节点挂上常开节点等人连）或 "connect"（要连某个节点）时，
// 凭证要的权限是 RightSignal，由常开节点的主人签。
//
// 属于自家协议，版本见 ProtoVersion。
package node

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/stream"
)

// ProtoVersion 是节点协议的版本。
const ProtoVersion = 1

const (
	msgChallenge byte = 1
	msgHello     byte = 2
	msgWelcome   byte = 3
	msgError     byte = 4
	msgFrame     byte = 5
	msgEnd       byte = 6
	msgDone      byte = 7
	msgSignal    byte = 8 // 牵线消息（JSON），见 signal.go
	msgTalk      byte = 9 // talk 的控制消息（JSON），见 talk.go
)

// 操作。
const (
	OpRegister  = "register"
	OpConnect   = "connect"
	OpTalk      = "talk"
	OpCaption   = "caption"
	OpTranslate = "translate"
	OpPlan      = "plan"
	OpSession   = "session"
	OpFlow      = "flow"
	// OpEnter 用服务自己认得的东西换一张凭证。这时还没有凭证，只证明是哪台设备。
	OpEnter = "enter"
)

const challengeSize = 32

// MaxCredential 限制 OpEnter 带来的内容。它由具体服务解释，节点协议不看。
const MaxCredential = 4 << 10

// Request 是调用方在 hello 里提的请求（已通过验证的部分见 Caller）。
type Request struct {
	Op     string          `json:"op"`
	Params json.RawMessage `json:"params,omitempty"`
	// Target 是 connect 要连的节点（机器 ID）。
	Target string `json:"target,omitempty"`
}

type helloMsg struct {
	V      int             `json:"v"`
	Op     string          `json:"op"`
	Token  string          `json:"token"`
	Pub    []byte          `json:"pub"`
	Proof  []byte          `json:"proof"`
	Params json.RawMessage `json:"params,omitempty"`
	Nonce  []byte          `json:"nonce"` // 调用方的随机数，服务端签它来证明自己是这个节点
	Target string          `json:"target,omitempty"`
}

// Welcome 是服务端接受请求后的回复。
type Welcome struct {
	NotAfter int64 `json:"not_after"` // 凭证到期（unix 秒）；到期服务端断开
	// Proof 是节点用自己的身份对这次握手的签名（见 transcript），证明调用方连到的就是凭证里那个节点。
	Proof []byte `json:"proof"`
	// Talk 是业务层的握手回复。
	Talk json.RawMessage `json:"talk,omitempty"`
}

// Binder 是 stream.Conn 的可选接口：返回这条底层连接的「通道绑定」值，两端看到的必须一样。
// WebRTC 用双方 DTLS 证书指纹：牵线的节点要是偷换了 SDP 想夹在中间，两端算出的绑定值就不一样，
// 握手签名对不上。WebSocket 直连没有（明文 ws 本来就防不了中间人，跨公网请放在 wss 后面）。
type Binder interface {
	Binding() []byte
}

func bindingOf(c stream.Conn) []byte {
	if b, ok := c.(Binder); ok {
		return b.Binding()
	}
	return nil
}

// transcript 是双方签名的内容：角色、服务端挑战、调用方随机数、通道绑定，各带长度前缀。
// 角色不同，调用方的签名和服务端的签名互相挪不过去。
func transcript(role byte, challenge, nonce, binding []byte) []byte {
	out := []byte{role}
	for _, p := range [][]byte{challenge, nonce, binding} {
		out = append(out, byte(len(p)>>8), byte(len(p)))
		out = append(out, p...)
	}
	return out
}

const (
	roleCaller byte = 'c'
	roleNode   byte = 'n'
)

type doneMsg struct {
	Error *wireError      `json:"error,omitempty"`
	Usage *contract.Usage `json:"usage,omitempty"`
}

// wireError 是线上的错误。上游错误带上分类和厂商错误码，对端那边还原成 contract.UpstreamError，
// 这样「朋友那台机器的阿里云欠费了」能原样传回来，而不是笼统的「远端出错」。
type wireError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	Class   uint8  `json:"class,omitempty"`  // contract.ErrorClass，Code 为 upstream 时有效
	Status  int    `json:"status,omitempty"` // 上游 HTTP 状态码
	Vendor  string `json:"vendor,omitempty"` // 厂商错误码
}

// 节点协议自己的错误。
var (
	ErrBadRequest = errors.New("node: 请求格式不对")
	ErrDenied     = errors.New("node: 对方拒绝了这次请求")
	ErrLimit      = errors.New("node: 服务用量或并发已达上限")
	ErrNoRoute    = errors.New("node: 对方没有能用的路线")
	ErrOffline    = errors.New("node: 要连的节点不在线")
	ErrClosed     = errors.New("node: 连接已断开")
	ErrRemote     = errors.New("node: 对方出错")
)

// 错误码和错误值的对应。凭证类错误沿用 stream 的错误值，调用方能直接 errors.Is(err, stream.ErrRevoked)。
var errorCodes = []struct {
	code string
	err  error
}{
	{"bad_token", stream.ErrBadToken},
	{"wrong_node", stream.ErrWrongStream},
	{"expired", stream.ErrExpired},
	{"not_yet_valid", stream.ErrNotYetValid},
	{"revoked", stream.ErrRevoked},
	{"forbidden", stream.ErrForbidden},
	{"holder_missing", stream.ErrHolderMissing},
	{"holder", stream.ErrHolder},
	{"bad_request", ErrBadRequest},
	{"denied", ErrDenied},
	{"limit", ErrLimit},
	{"no_route", ErrNoRoute},
	{"offline", ErrOffline},
	{"unsupported", contract.ErrUnsupported},
	{"bad_input", contract.ErrBadInput},
}

func toWire(err error) *wireError {
	if err == nil {
		return nil
	}
	var ue *contract.UpstreamError
	if errors.As(err, &ue) {
		return &wireError{Code: "upstream", Message: ue.Message, Class: uint8(ue.Class), Status: ue.Status, Vendor: ue.Code}
	}
	for _, c := range errorCodes {
		if errors.Is(err, c.err) {
			return &wireError{Code: c.code, Message: err.Error()}
		}
	}
	return &wireError{Code: "remote", Message: err.Error()}
}

// RemoteError 是对端发来的错误。Is 让它能和本包、stream、contract 的错误值比较。
type RemoteError struct {
	Code    string
	Message string
}

func (e *RemoteError) Error() string { return "node: 对端：" + e.Message }

func (e *RemoteError) Is(target error) bool {
	if target == ErrRemote {
		return true
	}
	for _, c := range errorCodes {
		if c.code == e.Code && c.err == target {
			return true
		}
	}
	return false
}

func fromWire(w *wireError) error {
	if w == nil {
		return nil
	}
	if w.Code == "upstream" {
		return &contract.UpstreamError{Class: contract.ErrorClass(w.Class), Status: w.Status, Code: w.Vendor, Message: w.Message}
	}
	return &RemoteError{Code: w.Code, Message: w.Message}
}

func sendJSON(ctx context.Context, c stream.Conn, typ byte, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return c.Send(ctx, append([]byte{typ}, b...))
}

func decodeJSON(body []byte, v any) error {
	if err := json.Unmarshal(body, v); err != nil {
		return fmt.Errorf("%w：%v", ErrBadRequest, err)
	}
	return nil
}

func sendFrame(ctx context.Context, c stream.Conn, buf []byte, f contract.Frame) ([]byte, error) {
	buf = stream.AppendFrame(append(buf[:0], msgFrame), f)
	if len(buf) > stream.MaxMessage {
		return buf, stream.ErrTooLarge
	}
	return buf, c.Send(ctx, buf)
}
