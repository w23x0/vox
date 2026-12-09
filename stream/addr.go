// Package stream 提供跨机器调用所需的底层身份、能力凭证、撤销名单和传输通道抽象（Conn）。
//
// 零外部依赖；具体传输由子包 streamws（WebSocket）和 streamrtc（WebRTC DataChannel）实现。
// 签名使用 Ed25519，凭证为可收窄、可绑定持有者、可撤销的签名链（格式预留算法字段）。
package stream

import (
	"crypto/ed25519"
	"encoding/base64"
)

// addrPrefix 里的 1 同时表示「所有者公钥是 Ed25519」。换签名算法时换前缀，老地址照常解析。
const addrPrefix = "vox1:"

// IDSize 是地址里 ID 的字节数。
const IDSize = 16

// Addr 是凭证的地址：所有者机器的公钥 + 一个 ID。现在只用节点地址（NodeAddr，ID 全零）；
// ID 留着是因为它是已签发凭证编码的一部分，不能改。
//
// 为什么把所有者公钥放进地址：拿到地址就知道该用哪把公钥验凭证，不需要再查一次
// 「这个流是谁的」——这件事在点对点场景里没有中心服务器可查。
type Addr struct {
	Owner ed25519.PublicKey
	ID    [IDSize]byte
}

var b64 = base64.RawURLEncoding

// String 形如 "vox1:<所有者公钥>/<ID>"（base64url，无填充），给人看（错误信息、日志）。
func (a Addr) String() string {
	return addrPrefix + b64.EncodeToString(a.Owner) + "/" + b64.EncodeToString(a.ID[:])
}

// NodeAddr 是「这台机器作为节点」的地址：ID 全零，给 talk（RightTalk）和牵线（RightSignal）的凭证用。
func NodeAddr(owner ed25519.PublicKey) Addr { return Addr{Owner: owner} }

// Equal 报告两个地址是否相同。
func (a Addr) Equal(b Addr) bool { return a.ID == b.ID && a.Owner.Equal(b.Owner) }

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
