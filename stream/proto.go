package stream

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/w23x0/Vox/contract"
)

// 流协议（版本 1）。每条消息 = 类型(1) + 内容。握手用 JSON（好排查），帧用二进制。
//
//	服务端 → 客户端  challenge  32 字节随机数（连上就发，省一个来回）
//	客户端 → 服务端  hello      地址、凭证、角色、想要的 Kind、可选的机器身份证明（签 challenge）
//	服务端 → 客户端  welcome    实际授予的权限 / Kind / 过期时间；或 error 后断开
//	之后            frame      双向：订阅方只收，发布方只发
//	发布方 → 中继    revoke     撤销名单（只接受流所有者本人的连接）
//	中继 → 所有者    join/leave 证明了身份的订阅方进出（所有者据此把流密钥包给它）
//
// 服务端是「托管这个流的一方」：可能是所有者自己的内核，也可能是中继。中继只拿到流地址里的
// 所有者公钥，就能验证所有凭证，不需要所有者的任何私钥，也看不到加密帧的内容。
const (
	msgChallenge byte = 1
	msgHello     byte = 2
	msgWelcome   byte = 3
	msgError     byte = 4
	msgFrame     byte = 5
	msgRevoke    byte = 6
	msgJoin      byte = 7
	msgLeave     byte = 8
)

const protoVersion = 1

// 角色。
const (
	roleSubscribe = "subscribe"
	rolePublish   = "publish"
)

type helloMsg struct {
	V     int      `json:"v"`
	Addr  string   `json:"addr"`
	Token string   `json:"token"`
	Role  string   `json:"role"`
	Kinds []string `json:"kinds,omitempty"`
	ID    *idProof `json:"id,omitempty"`
	// Sealed：发布方声明它发的帧是加密的（中继据此拒绝混进来的明文帧）。
	Sealed bool `json:"sealed,omitempty"`
}

// idProof：可选的机器身份证明。签名覆盖流地址、服务端的 challenge 和收密钥用的公钥，
// 所以中间人换不掉 KEM 公钥，也不能把证明挪到别的连接上用。
type idProof struct {
	Pub []byte `json:"pub"`
	KEM []byte `json:"kem,omitempty"`
	Sig []byte `json:"sig"`
}

const ctxHello = "vox stream hello v1"

func makeIDProof(id *Identity, addr Addr, challenge, kem []byte) *idProof {
	return &idProof{Pub: id.PublicKey(), KEM: kem, Sig: id.signMsg(ctxHello, addr.bytes(), challenge, kem)}
}

func (p *idProof) verify(addr Addr, challenge []byte) bool {
	return p != nil && len(p.Pub) == ed25519.PublicKeySize && verifyMsg(p.Pub, p.Sig, ctxHello, addr.bytes(), challenge, p.KEM)
}

type welcomeMsg struct {
	Rights   string   `json:"rights"`
	Kinds    []string `json:"kinds,omitempty"`
	NotAfter int64    `json:"not_after"`
	Sealed   bool     `json:"sealed"`
}

type errorMsg struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// joinMsg：中继告诉所有者「有一个证明了身份的订阅方连上来了」。所有者自己重新验证凭证和身份证明，
// 不信中继的判断——中继只是转交材料。
type joinMsg struct {
	Token     string   `json:"token"`
	Challenge []byte   `json:"challenge"`
	ID        *idProof `json:"id"`
}

type leaveMsg struct {
	Pub []byte `json:"pub"`
}

type revokeMsg struct {
	IDs   []string `json:"ids"` // TokenID 的十六进制
	Until int64    `json:"until"`
}

// 错误码和错误值的对应。两边都用它，客户端拿到的 error 能直接 errors.Is。
var errorCodes = []struct {
	code string
	err  error
}{
	{"bad_token", ErrBadToken},
	{"wrong_stream", ErrWrongStream},
	{"expired", ErrExpired},
	{"not_yet_valid", ErrNotYetValid},
	{"revoked", ErrRevoked},
	{"forbidden", ErrForbidden},
	{"holder_missing", ErrHolderMissing},
	{"holder", ErrHolder},
	{"no_stream", ErrNoStream},
	{"bad_request", ErrBadRequest},
	{"closed", ErrStreamClosed},
}

// 协议层错误。
var (
	ErrNoStream     = errors.New("stream: 这里没有这个流")
	ErrBadRequest   = errors.New("stream: 请求格式不对")
	ErrStreamClosed = errors.New("stream: 流已关闭")
)

func codeOf(err error) string {
	for _, c := range errorCodes {
		if errors.Is(err, c.err) {
			return c.code
		}
	}
	return "error"
}

// RemoteError 是对端发来的错误。Is 让它能和本包的错误值比较。
type RemoteError struct {
	Code    string
	Message string
}

func (e *RemoteError) Error() string { return "stream: 对端拒绝：" + e.Message }

func (e *RemoteError) Is(target error) bool {
	for _, c := range errorCodes {
		if c.code == e.Code {
			return target == c.err
		}
	}
	return false
}

func sendJSON(ctx context.Context, c Conn, typ byte, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return c.Send(ctx, append([]byte{typ}, b...))
}

func sendError(ctx context.Context, c Conn, err error) {
	_ = sendJSON(ctx, c, msgError, errorMsg{Code: codeOf(err), Message: err.Error()})
}

func decodeJSON(body []byte, v any) error {
	if err := json.Unmarshal(body, v); err != nil {
		return fmt.Errorf("%w：%v", ErrBadRequest, err)
	}
	return nil
}

func kindNames(ks []contract.Kind) []string {
	var s []string
	for _, k := range ks {
		s = append(s, k.String())
	}
	return s
}

func parseKinds(names []string) ([]contract.Kind, error) {
	var ks []contract.Kind
	for _, n := range names {
		k, ok := contract.ParseKind(n)
		if !ok {
			return nil, fmt.Errorf("%w：未知 Kind %q", ErrBadRequest, n)
		}
		ks = append(ks, k)
	}
	return ks, nil
}

// 密钥帧：流所有者把新纪元的密钥逐个包给证明了身份的订阅方，作为控制帧混在流里广播。
//
// 为什么广播而不是单发：中继只转发、不认识「谁该收哪个信封」也没关系；信封本身只有收件方解得开，
// 而且带所有者签名，中继伪造不了。走流本身还保证了「新密钥先于新纪元的帧」大体有序
// （音频走另一条队列可能抢先，订阅端会把解不开的新纪元帧缓一下）。
//
// Data = 收件方身份公钥(32) + 信封（WrapKey 的输出）。
const ctlKey = "vox-key"

func keyFrame(recipient ed25519.PublicKey, envelope []byte) contract.Frame {
	return contract.Control(ctlKey, append(append([]byte(nil), recipient...), envelope...))
}
