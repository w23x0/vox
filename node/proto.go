// Package node 是节点之间互相调模型的协议：一个节点（比如朋友的桌面 App、自己的另一台电脑、
// 常开节点）把它的 profile 借给别的机器调，对调用方来说它只是又一个模型上游。
//
// 协议跑在 stream.Conn 上（有序、可靠、按消息分界），所以同一套握手和帧往返既能走 WebSocket
// 直连，也能走牵线之后的 WebRTC 点对点。鉴权沿用「流与凭证」：调用方出示节点主人签的凭证
// （权限 RightCall，地址 stream.NodeAddr），并用自己的机器身份签服务端的挑战。签挑战而不是
// 在请求头里放令牌，是因为一次握手的证明挪不到别的连接上用（防重放），点对点连上之后也没有
// HTTP 头可放。
//
// 一条连接 = 一次调用（一个会话）。消息 = 类型(1) + 内容；握手和收尾用 JSON，帧用二进制。
//
//	服务端 → 调用方  challenge  32 字节随机数
//	调用方 → 服务端  hello      op、凭证、机器公钥 + 对挑战的签名、profile、mode、params
//	服务端 → 调用方  welcome    会话 ID、能力声明、实际路线（谁在调、安全等级）；或 error 后断开
//	之后            frame      双向：调用方送输入，服务端回输出
//	调用方 → 服务端  end        输入结束
//	服务端 → 调用方  done       调用结束：错误（如有）+ 累计用量；然后断开
//
// 调用方在 hello 里带 timing 时，服务端在会话第一次出字时发一条 timing（JSON），报它自己量到的
// 「第一帧输入 → 第一个字」；调用方据此把整段延迟拆开（见 engine 的选路统计）。不带就不发，老版本两边都不受影响。
//
//	服务端 → 调用方  timing     {"first_text_us": …}，一次调用至多一条，夹在 frame 之间
//
// op 为 "ping" 时只量往返：welcome 之后调用方发 ping（带不超过 64 字节的任意内容），服务端原样回 pong，
// 调用方发 end 结束。凭证要的权限是 RightProbe（能调或能牵线的凭证都隐含它），所以调用方可以往下分一张
// 「只能量」的凭证给别的机器（听的人量自己到候选中继的延迟）。
//
//	调用方 → 服务端  ping       任意内容（≤ 64 字节）
//	服务端 → 调用方  pong       原样返回
//
// ping 的 hello 可以带 profile：凭证能调它时，welcome 里附上本节点调它出第一个字的表现（Latency）。
// 本节点能替人把字直接送到流上时 welcome 带 relay；它记得的、凭证链挂在调用方凭证之下的听众
// （调用方往下分了「只能量」的凭证给他们）最近 ping 本节点量到的往返，放在 listeners 里报回去。
// 往返是服务端量的：相邻两次 ping 的间隔（调用方收到 pong 立刻发下一个），取中位数。
//
// call 的 hello 可以带 deliver（「B 直接看 A 的字」）：调用方给了一条流的地址和一张绑定本节点、
// 能往那条流里发的凭证，本节点开会话之后把输出直接写进那条流（流托管在本节点的流入口，见 StreamPath），
// 听的人在本节点订阅，字不经过调用方。本节点做不了时回 no_deliver；接下了 welcome 里带 delivering。
// 输出照样也回给调用方。
//
// op 为 "describe" 时只回 welcome（带能力声明），不开会话。
// op 为 "list" 时不带 profile，welcome 里列出这张凭证能调的全部 profile（名字、能力声明、路线），
// 调用方据此把对方的模型一次都配成自己的上游（桌面 App 的「经别的电脑」）。
//
// 同一套握手也用于常开节点的牵线（见 signal.go）：op 为 "register"（被调的节点挂上来等人连）
// 或 "connect"（调用方要连某个节点），凭证要的权限是 RightSignal，由常开节点的主人签。
//
// 属于自家协议（试验，0.x），版本见 ProtoVersion。
package node

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/stream"
)

// ProtoVersion 是节点间调用协议的版本。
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
	msgTiming    byte = 9
	msgPing      byte = 10
	msgPong      byte = 11
)

// StreamPath 是能代送的节点托管字幕流的入口（stream 协议，WebSocket）：调用方的所有者链路和听的人都连这里。
// 和调用入口（/v1/node）同在一个地址下，见 StreamURL。
const StreamPath = "/v1/node/stream"

// StreamURL 由节点调用入口的地址（ws(s)://主机/…/v1/node）得到同一个节点的流入口地址。
func StreamURL(callURL string) (string, error) {
	base, ok := strings.CutSuffix(strings.TrimRight(callURL, "/"), "/v1/node")
	if !ok {
		return "", fmt.Errorf("node: %q 不是节点调用入口（应以 /v1/node 结尾）", callURL)
	}
	return base + StreamPath, nil
}

// maxPingPayload 是 ping 内容的上限：只用来配对往返，不该拿它传东西。
const maxPingPayload = 64

// MaxPingRounds 是一条 ping 连接最多的往返次数，防止被拿来白占连接。
const MaxPingRounds = 64

// 操作。
const (
	OpCall     = "call"
	OpDescribe = "describe"
	OpList     = "list"
	OpRegister = "register"
	OpConnect  = "connect"
	OpPing     = "ping"
)

const challengeSize = 32

// Request 是调用方在 hello 里提的请求（已通过验证的部分见 Caller）。
type Request struct {
	Op      string          `json:"op"`
	Profile string          `json:"profile"`
	Mode    contract.Mode   `json:"-"`
	Params  json.RawMessage `json:"params,omitempty"`
	Thread  string          `json:"thread,omitempty"`
	// Target 是 connect 要连的节点（机器 ID）。
	Target string `json:"target,omitempty"`
	// Deliver 是 call 时请本节点把输出直接写进的流（见包注释）。
	Deliver *Deliver `json:"deliver,omitempty"`
}

// Deliver 是「把输出直接写进这条流」的请求。
type Deliver struct {
	Stream string `json:"stream"` // 流地址（stream.Addr 的文本形式）
	Token  string `json:"token"`  // 流所有者签给本节点（绑定本节点）的凭证：要能发布；加密流还要能订阅，好拿到密钥
	Sealed bool   `json:"sealed,omitempty"`
}

type helloMsg struct {
	V       int             `json:"v"`
	Op      string          `json:"op"`
	Token   string          `json:"token"`
	Pub     []byte          `json:"pub"`
	Proof   []byte          `json:"proof"`
	Profile string          `json:"profile"`
	Mode    string          `json:"mode,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Thread  string          `json:"thread,omitempty"`
	Nonce   []byte          `json:"nonce"` // 调用方的随机数，服务端签它来证明自己是这个节点
	Target  string          `json:"target,omitempty"`
	// Timing：调用方想要服务端报「第一个字」的时间（msgTiming）。老服务端不认这个字段，照常工作。
	Timing bool `json:"timing,omitempty"`
	// Deliver 见 Request.Deliver。老服务端不认，会照常开会话、welcome 里不带 delivering，调用方据此知道它没接。
	Deliver *Deliver `json:"deliver,omitempty"`
}

// Timing 是服务端（真正调模型的那台）自己量到的一次调用的时间。
type Timing struct {
	// FirstTextUS：它收到第一帧输入 → 它的模型出第一个字（文本帧），微秒。不含它和调用方之间的网络。
	FirstTextUS int64 `json:"first_text_us"`
}

// Latency 是节点对外报的一个 profile 的「出第一个字」的表现（它自己调模型时量的，滑动平均）。
// 别的机器据此在没调过之前就知道「那台出第一个字」大概多久，不用先调一次。
type Latency struct {
	FirstTextMS int64 `json:"first_text_ms"`
	Samples     int   `json:"samples"`
}

// Welcome 是服务端接受请求后的回复。
type Welcome struct {
	Session  string         `json:"session,omitempty"`
	Spec     *contract.Spec `json:"spec,omitempty"`
	Route    contract.Route `json:"route"`
	NotAfter int64          `json:"not_after"` // 凭证到期（unix 秒）；到期服务端断开
	// Proof 是节点用自己的身份对这次握手的签名（见 transcript），证明调用方连到的就是凭证里那个节点。
	Proof []byte `json:"proof"`
	// Profiles 只在 list 时有：凭证能调的 profile。
	Profiles []Profile `json:"profiles,omitempty"`
	// Latency 在 describe、带 profile 的 ping 时有，且这台调过这个 profile 才有。
	Latency *Latency `json:"latency,omitempty"`
	// Delivering：call 带了 deliver 且本节点接下了。
	Delivering bool `json:"delivering,omitempty"`
	// Relay（ping 时）：本节点能代送（有流入口）。
	Relay bool `json:"relay,omitempty"`
	// Listeners（ping 时）：调用方往下分过凭证的听众最近量到的到本节点的往返。
	Listeners []ListenerRTT `json:"listeners,omitempty"`
}

// ListenerRTT 是一个听众到本节点的往返时间（服务端量的）。
type ListenerRTT struct {
	ID    string `json:"id"` // 听众的机器 ID
	RTTUS int64  `json:"rtt_us"`
	Age   int64  `json:"age_s"` // 量到距今多少秒
}

// Profile 是 list 回的一个 profile。
type Profile struct {
	Name  string         `json:"name"`
	Spec  *contract.Spec `json:"spec,omitempty"`
	Route contract.Route `json:"route"` // 对方调它会经过哪里、安全等级多少（相对对方说的）
	// Latency 是对方自己调这个 profile 时量到的出第一个字的时间；没调过就没有。
	Latency *Latency `json:"latency,omitempty"`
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

// wireError 是线上的错误。上游错误带上分类和厂商错误码，调用方那边还原成 contract.UpstreamError，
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
	ErrBadRequest     = errors.New("node: 请求格式不对")
	ErrUnknownProfile = errors.New("node: 对方没有这个 profile")
	ErrDenied         = errors.New("node: 对方拒绝了这次调用")
	ErrBusy           = errors.New("node: 对方太忙（会话数到上限）")
	ErrNoRoute        = errors.New("node: 对方没有能用的路线")
	ErrOffline        = errors.New("node: 要连的节点不在线")
	ErrClosed         = errors.New("node: 连接已断开")
	ErrRemote         = errors.New("node: 对方出错")
	ErrNoDeliver      = contract.ErrNoDelivery // 对方不能把字直接送到流上（没开流入口，或是不认 deliver 的老版本）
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
	{"unknown_profile", ErrUnknownProfile},
	{"denied", ErrDenied},
	{"busy", ErrBusy},
	{"no_route", ErrNoRoute},
	{"offline", ErrOffline},
	{"no_deliver", ErrNoDeliver},
	{"unsupported", contract.ErrUnsupported},
	{"bad_input", contract.ErrBadInput},
	{"thread_not_found", contract.ErrThreadNotFound},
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
