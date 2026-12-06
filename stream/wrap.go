//go:build go1.26

package stream

import (
	"crypto/ed25519"
	"crypto/hpke"
	"crypto/sha256"
	"errors"
	"fmt"
)

// 密钥信封：把流密钥加密发给指定机器（好友、房间成员），不经过分享链接。
//
// 用 HPKE（RFC 9180）的 X25519 + ML-KEM-768 混合 KEM（X-Wing，draft-ietf-hpke-pq）：
// 流密钥会在网络上传，有人可能现在录下来、等有了量子计算机再破，所以这里用后量子混合；
// 只要 X25519 和 ML-KEM 有一个没被攻破，密钥就安全。Go 1.26 起标准库自带，不加依赖。
//
// HPKE base 模式不认发送方（谁都能给你加密一个信封），所以信封外再套一层所有者的 Ed25519 签名：
// 收件方只接受流所有者发来的密钥。签名不需要后量子——伪造签名要在签的那一刻就有量子计算机，
// 不存在「先录下来以后再破」。

const (
	ctxWrapInfo = "vox key wrap v1"
	ctxWrapSig  = "vox key wrap sig v1"
)

func wrapSuite() (hpke.KEM, hpke.KDF, hpke.AEAD) {
	return hpke.MLKEM768X25519(), hpke.HKDFSHA256(), hpke.AES256GCM()
}

func (id *Identity) kemKey() (hpke.PrivateKey, error) {
	ikm, err := id.derive(labelKEM, 32)
	if err != nil {
		return nil, err
	}
	kem, _, _ := wrapSuite()
	return kem.DeriveKeyPair(ikm)
}

// KEMPublicKey 返回这台机器收密钥用的公钥（X-Wing，1216 字节）。
// 它和身份公钥都由同一个主种子派生；交给对方时要用身份签名担保（比如放进机器名片），否则会被中间人换掉。
func (id *Identity) KEMPublicKey() ([]byte, error) {
	k, err := id.kemKey()
	if err != nil {
		return nil, err
	}
	return k.PublicKey().Bytes(), nil
}

// WrapKey 由流的所有者把密钥 k 加密发给持有 recipientKEM 的机器。
// 输出：HPKE 密文 + 所有者签名(64)，签名覆盖收件方公钥的摘要和密文，信封不能转给别人冒用。
func WrapKey(owner *Identity, addr Addr, recipientKEM []byte, k Key) ([]byte, error) {
	if !addr.Owner.Equal(owner.PublicKey()) {
		return nil, errors.New("stream: 只有流的所有者能分发流密钥")
	}
	kem, kdf, aead := wrapSuite()
	pk, err := kem.NewPublicKey(recipientKEM)
	if err != nil {
		return nil, fmt.Errorf("stream: 收件方公钥无效：%w", err)
	}
	ct, err := hpke.Seal(pk, kdf, aead, wrapInfo(addr), k.marshal())
	if err != nil {
		return nil, err
	}
	rh := sha256.Sum256(recipientKEM)
	sig := owner.signMsg(ctxWrapSig, addr.bytes(), rh[:], ct)
	return append(ct, sig...), nil
}

// UnwrapKey 由收件方解开信封，先验所有者签名再解密。
func (id *Identity) UnwrapKey(addr Addr, envelope []byte) (Key, error) {
	if len(envelope) <= ed25519.SignatureSize {
		return Key{}, errors.New("stream: 密钥信封太短")
	}
	ct, sig := envelope[:len(envelope)-ed25519.SignatureSize], envelope[len(envelope)-ed25519.SignatureSize:]
	priv, err := id.kemKey()
	if err != nil {
		return Key{}, err
	}
	rh := sha256.Sum256(priv.PublicKey().Bytes())
	if !verifyMsg(addr.Owner, sig, ctxWrapSig, addr.bytes(), rh[:], ct) {
		return Key{}, errors.New("stream: 密钥信封不是流所有者签的")
	}
	_, kdf, aead := wrapSuite()
	pt, err := hpke.Open(priv, kdf, aead, wrapInfo(addr), ct)
	if err != nil {
		return Key{}, errors.New("stream: 密钥信封解密失败")
	}
	if len(pt) != 4+KeySize {
		return Key{}, errors.New("stream: 密钥信封内容长度不对")
	}
	var k Key
	k.Epoch = uint32(pt[0])<<24 | uint32(pt[1])<<16 | uint32(pt[2])<<8 | uint32(pt[3])
	copy(k.Secret[:], pt[4:])
	return k, nil
}

func wrapInfo(addr Addr) []byte { return append([]byte(ctxWrapInfo), addr.bytes()...) }
