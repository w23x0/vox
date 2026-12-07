// Package stream 提供跨机器调用所需的底层身份、能力凭证、撤销名单和传输通道抽象（Conn）。
//
// 零外部依赖；具体传输由子包 streamws（WebSocket）和 streamrtc（WebRTC DataChannel）实现。
// 签名使用 Ed25519，凭证为可收窄、可绑定持有者、可撤销的签名链（格式预留算法字段）。
package stream

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
)

// addrPrefix 里的 1 同时表示「所有者公钥是 Ed25519」。换签名算法时换前缀，老地址照常解析。
const addrPrefix = "vox1:"

// IDSize 是流 ID 的字节数。随机 128 位，同一台机器上碰撞概率可以忽略。
const IDSize = 16

// Addr 是流的地址：所有者机器的公钥 + 随机流 ID。
//
// 为什么把所有者公钥放进地址：拿到地址就知道该用哪把公钥验凭证，不需要再查一次
// 「这个流是谁的」——这件事在点对点场景里没有中心服务器可查。
type Addr struct {
	Owner ed25519.PublicKey
	ID    [IDSize]byte
}

// NewAddr 为 owner 新建一个随机流地址。
func NewAddr(owner ed25519.PublicKey) (Addr, error) {
	if len(owner) != ed25519.PublicKeySize {
		return Addr{}, errors.New("stream: 所有者公钥长度不对")
	}
	a := Addr{Owner: append(ed25519.PublicKey(nil), owner...)}
	if _, err := rand.Read(a.ID[:]); err != nil {
		return Addr{}, err
	}
	return a, nil
}

var b64 = base64.RawURLEncoding

// String 形如 "vox1:<所有者公钥>/<流 ID>"（base64url，无填充），可以直接放进链接。
func (a Addr) String() string {
	return addrPrefix + b64.EncodeToString(a.Owner) + "/" + b64.EncodeToString(a.ID[:])
}

// ParseAddr 是 String 的逆操作。
func ParseAddr(s string) (Addr, error) {
	rest, ok := strings.CutPrefix(s, addrPrefix)
	if !ok {
		return Addr{}, fmt.Errorf("stream: 不认识的地址格式 %q", s)
	}
	owner, id, ok := strings.Cut(rest, "/")
	if !ok {
		return Addr{}, fmt.Errorf("stream: 地址缺少流 ID：%q", s)
	}
	pub, err := b64.DecodeString(owner)
	if err != nil || len(pub) != ed25519.PublicKeySize {
		return Addr{}, fmt.Errorf("stream: 地址里的所有者公钥无效：%q", s)
	}
	raw, err := b64.DecodeString(id)
	if err != nil || len(raw) != IDSize {
		return Addr{}, fmt.Errorf("stream: 地址里的流 ID 无效：%q", s)
	}
	var a Addr
	a.Owner = pub
	copy(a.ID[:], raw)
	return a, nil
}

// NodeAddr 是「这台机器作为节点」的地址：流 ID 全零，留给调模型（RightCall）和牵线（RightSignal）的凭证用。
// 随机生成的流 ID 碰上全零的概率可以忽略，所以和真正的流不会混。
func NodeAddr(owner ed25519.PublicKey) Addr { return Addr{Owner: owner} }

// Equal 报告两个地址是否相同。
func (a Addr) Equal(b Addr) bool { return a.ID == b.ID && a.Owner.Equal(b.Owner) }

// IsZero 报告地址是否未设置。
func (a Addr) IsZero() bool { return len(a.Owner) == 0 }

// bytes 是地址的定长编码（公钥 32 + ID 16），用在签名和加密的关联数据里。
func (a Addr) bytes() []byte {
	b := make([]byte, 0, ed25519.PublicKeySize+IDSize)
	b = append(b, a.Owner...)
	return append(b, a.ID[:]...)
}

func addrFromBytes(b []byte) (Addr, bool) {
	if len(b) != ed25519.PublicKeySize+IDSize {
		return Addr{}, false
	}
	var a Addr
	a.Owner = append(ed25519.PublicKey(nil), b[:ed25519.PublicKeySize]...)
	copy(a.ID[:], b[ed25519.PublicKeySize:])
	return a, true
}
