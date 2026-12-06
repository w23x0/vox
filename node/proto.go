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
// 「只能量」的凭证给别的机器（比如替 A 推字的中继量自己到收字方的往返）。
//
//	调用方 → 服务端  ping       任意内容（≤ 64 字节）
//	服务端 → 调用方  pong       原样返回
//
// op 为 "deliver" 时是「A 说的话到 B 看到的字」里推字：调模型的那台（A 自己，或 A 托付的中继）连收字方 B，
// welcome 之后只送 frame（文本、控制帧）和 end，B 收完回 done。凭证要 RightDeliver，地址是 B 的节点，
// 并且必须绑过持有者：根层绑定的那台就是「谁说的话」（stream.Grant.Origin）。出示方不是它时（中继），
// hello 里要带它签的来源证明 via（见 ViaProof），B 据此确认是它托付的。call 和 ping 的 hello 可以带 deliver：
// 要调模型的那台把这次的字推给哪些收字方（contract.Delegation）；ping 时被量的那台先量自己到这些收字方的往返，
// 放在 welcome 的 down 里回来，发起方据此按整段延迟选由谁调。
//
// call 带了 deliver、服务端在 welcome 里报 renews 时，调用方可以在调用进行中发 redeliver 换上新的委托（同一批收字方，
// 只是凭证换成新签的）：交给中继的委托是短期的，比它长的会话要在过期前续上，中继换用新委托连收字方，字不断。
// 服务端不认、或不是同一批收字方时忽略这条（不断会话：推字失败不拖垮会话）。老服务端不报 renews，调用方就不发。
//
//	调用方 → 服务端  redeliver  {"deliver": [...]}，可以发多次
//
// call 进行中，调用方可以发 deliver 换这次的收字方（说话中途在「送到」里开关）：内容是整组新的收字方，
// 服务端按机器 ID 比，新出现的开始推，不见了的停推，不换由谁调。服务端在 welcome 里带 updates 表示认这条消息，
// 调用方只在对方认时发（老服务端收到不认识的消息会断开调用）。
//
//	调用方 → 服务端  deliver    {"deliver": [Delegation…]}
//
// 被调的那台推字时，每个收字方的情况（连上、没送到及原因）作为 deliver 控制帧夹在输出帧里回来
// （contract.CtlDeliver），done 里再带一份最后的情况，发起方据此告诉用户每个收字方送没送到。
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
	msgRedeliver byte = 12 // 调用进行中换委托（JSON），见包注释
	msgDeliver   byte = 13 // 调用中途换收字方（JSON deliverMsg），只在 welcome 带 updates 时发
)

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
	OpDeliver  = "deliver"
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
	// Deliver：call / ping 时，调模型的那台要把字推给的收字方。
	Deliver []contract.Delegation `json:"deliver,omitempty"`
	// Via：deliver 时，出示方不是凭证的来源机器（中继替人送）要带的来源证明。
	Via []byte `json:"-"`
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
	// Deliver、Via 见 Request。老服务端不认 deliver，会悄悄只回给调用方，所以调用方要看 welcome 里的 delivering。
	Deliver []contract.Delegation `json:"deliver,omitempty"`
	Via     []byte                `json:"via,omitempty"`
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
	// Latency 只在 describe 时有，且这台调过这个 profile 才有。
	Latency *Latency `json:"latency,omitempty"`
	// Delivering：call 带了 deliver 时，服务端接下了推字（老版本不认 deliver，这里为 false，调用方据此报错）。
	Delivering bool `json:"delivering,omitempty"`
	// Down 只在 ping 带了 deliver 时有：服务端量到的自己到每个收字方（机器 ID）的往返，微秒；量不到的不列。
	Down map[string]int64 `json:"down,omitempty"`
	// Renews：call 带了 deliver 时，服务端接受调用进行中的 redeliver（换委托）。老版本没有，调用方就不续。
	Renews bool `json:"renews,omitempty"`
	// Updates：call 进行中服务端认 deliver 消息（中途换收字方）。老版本没有，调用方就不发。
	Updates bool `json:"updates,omitempty"`
}

// deliverMsg 是调用中途换收字方的消息内容。
type deliverMsg struct {
	Deliver []contract.Delegation `json:"deliver"`
}

// redeliverMsg 是 redeliver 的内容。
type redeliverMsg struct {
	Deliver []contract.Delegation `json:"deliver"`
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
	// Deliver 是服务端推字的每个收字方最后的情况（会话结束后才定下来的那部分在这里带回去）。
	Deliver []contract.Delivery `json:"deliver,omitempty"`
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
	ErrBusy           = errors.New("node: 对方太忙（到上限）")
	ErrNoRoute        = errors.New("node: 对方没有能用的路线")
	ErrOffline        = errors.New("node: 要连的节点不在线")
	ErrClosed         = errors.New("node: 连接已断开")
	ErrRemote         = errors.New("node: 对方出错")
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
