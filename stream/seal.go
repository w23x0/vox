package stream

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/w23x0/Vox/contract"
)

// CodecSealed 是加密帧的 codec。Kind、Seq、TS 留在明文里（中继要按 Kind 过滤和排队，
// 订阅方要靠 Seq 发现丢帧），原来的 codec 和载荷都在密文里。
const CodecSealed = "vox-sealed"

// KeySize 是流密钥的字节数。
const KeySize = 32

// Key 是一个流在某个纪元（epoch）的对称密钥。
//
// 换密钥就是纪元加一：撤销某个订阅方时，所有者换一把新密钥只发给剩下的人，
// 被撤销的人即使还连着中继，也解不开之后的帧。也可以定期换，限制一把密钥泄露的影响范围。
// 中继只转发时看不到它：它放在分享链接的 # 片段里（不发给服务器），或用 WrapKey 加密发给指定机器。
type Key struct {
	Epoch  uint32
	Secret [KeySize]byte
}

// NewKey 生成纪元为 epoch 的随机密钥。
func NewKey(epoch uint32) (Key, error) {
	k := Key{Epoch: epoch}
	_, err := rand.Read(k.Secret[:])
	return k, err
}

// Next 生成下一个纪元的新密钥（新密钥和旧密钥无关，旧密钥泄露推不出新的）。
func (k Key) Next() (Key, error) { return NewKey(k.Epoch + 1) }

const keyPrefix = "vk1."

// String 是放进分享链接 # 片段的文本形式。
func (k Key) String() string {
	b := binary.BigEndian.AppendUint32(nil, k.Epoch)
	return keyPrefix + b64.EncodeToString(append(b, k.Secret[:]...))
}

// ParseKey 是 String 的逆操作。
func ParseKey(s string) (Key, error) {
	raw, ok := strings.CutPrefix(s, keyPrefix)
	if !ok {
		return Key{}, errors.New("stream: 不认识的密钥格式")
	}
	b, err := b64.DecodeString(raw)
	if err != nil || len(b) != 4+KeySize {
		return Key{}, errors.New("stream: 密钥内容无效")
	}
	k := Key{Epoch: binary.BigEndian.Uint32(b)}
	copy(k.Secret[:], b[4:])
	return k, nil
}

func (k Key) marshal() []byte {
	b := binary.BigEndian.AppendUint32(make([]byte, 0, 4+KeySize), k.Epoch)
	return append(b, k.Secret[:]...)
}

// 加密帧错误。
var (
	ErrNotSealed    = errors.New("stream: 不是加密帧")
	ErrUnknownEpoch = errors.New("stream: 没有这个纪元的密钥")
	ErrOpen         = errors.New("stream: 帧解密失败（密钥不对或被篡改）")
	ErrReplay       = errors.New("stream: 帧序号回退（重放或乱序）")
	ErrUnnumbered   = errors.New("stream: 未编号的帧不能加密")
)

const (
	sealVersion = 1
	saltSize    = 8
	sealHeader  = 1 + 4 + saltSize
	ctxFrameKey = "vox frame key v1"
	ctxFrameAAD = "vox frame v1"
)

// 每个发布方实例用一个随机盐派生自己的帧密钥。
//
// 为什么要盐：nonce 由 (Kind, Seq) 组成，而发布方重启后 Seq 会从 1 重来；
// 同一把密钥下 nonce 重复对 GCM 是致命的。每次启动换一个盐、派生一把新的帧密钥，就不会撞。
func frameAEAD(addr Addr, k Key, salt []byte) (cipher.AEAD, error) {
	info := ctxFrameKey + string(addr.bytes()) + string(binary.BigEndian.AppendUint32(nil, k.Epoch))
	fk, err := hkdf.Key(sha256.New, k.Secret[:], salt, info, 32)
	if err != nil {
		return nil, err
	}
	blk, err := aes.NewCipher(fk)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(blk)
}

func frameNonce(kind contract.Kind, seq uint64) []byte {
	n := make([]byte, 12)
	n[0] = byte(kind)
	binary.BigEndian.PutUint64(n[4:], seq)
	return n
}

// 关联数据把流地址、纪元、盐、Kind、Seq、TS 都绑进认证标签：中继改任何一个明文字段、
// 把帧挪到别的流、或者重排序号，解密都会失败或被识破。
func frameAAD(addr Addr, epoch uint32, salt []byte, f contract.Frame) []byte {
	a := make([]byte, 0, len(ctxFrameAAD)+48+4+saltSize+1+16)
	a = append(a, ctxFrameAAD...)
	a = append(a, addr.bytes()...)
	a = binary.BigEndian.AppendUint32(a, epoch)
	a = append(a, salt...)
	a = append(a, byte(f.Kind))
	a = binary.BigEndian.AppendUint64(a, f.Seq)
	return binary.BigEndian.AppendUint64(a, uint64(f.TS))
}

// Sealer 加密一个发布方发出的帧。并发安全。
type Sealer struct {
	addr Addr

	mu    sync.Mutex
	epoch uint32
	salt  [saltSize]byte
	aead  cipher.AEAD
	last  map[contract.Kind]uint64
}

// NewSealer 用密钥 k 创建加密器。
func NewSealer(addr Addr, k Key) (*Sealer, error) {
	s := &Sealer{addr: addr}
	return s, s.Rekey(k)
}

// Rekey 换成新纪元的密钥（撤销订阅方或定期换密钥时调用）。
func (s *Sealer) Rekey(k Key) error {
	var salt [saltSize]byte
	if _, err := rand.Read(salt[:]); err != nil {
		return err
	}
	aead, err := frameAEAD(s.addr, k, salt[:])
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.epoch, s.salt, s.aead = k.Epoch, salt, aead
	s.last = map[contract.Kind]uint64{}
	return nil
}

// Epoch 返回当前在用的纪元。
func (s *Sealer) Epoch() uint32 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.epoch
}

// Seal 返回 f 的加密版本。f.Seq 必须非零且在同一 Kind 内递增（内核给会话输出编号正是这样），
// 否则 nonce 可能重复，直接报错而不是冒险加密。
func (s *Sealer) Seal(f contract.Frame) (contract.Frame, error) {
	if f.Seq == 0 {
		return contract.Frame{}, ErrUnnumbered
	}
	if len(f.Codec) > 255 {
		return contract.Frame{}, errors.New("stream: codec 太长")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if f.Seq <= s.last[f.Kind] {
		return contract.Frame{}, fmt.Errorf("stream: %s 帧序号 %d 没有递增（上一个 %d）", f.Kind, f.Seq, s.last[f.Kind])
	}
	s.last[f.Kind] = f.Seq
	pt := make([]byte, 0, 1+len(f.Codec)+len(f.Data))
	pt = append(pt, byte(len(f.Codec)))
	pt = append(pt, f.Codec...)
	pt = append(pt, f.Data...)
	out := make([]byte, sealHeader, sealHeader+len(pt)+s.aead.Overhead())
	out[0] = sealVersion
	binary.BigEndian.PutUint32(out[1:], s.epoch)
	copy(out[5:], s.salt[:])
	out = s.aead.Seal(out, frameNonce(f.Kind, f.Seq), pt, frameAAD(s.addr, s.epoch, s.salt[:], f))
	return contract.Frame{Kind: f.Kind, Seq: f.Seq, TS: f.TS, Codec: CodecSealed, Data: out}, nil
}

// maxSenders 限制 Opener 同时记住的「纪元 + 盐」组合数。只有解密成功的帧才会新增条目
// （没有密钥的人造不出来），这个上限只是防发布方反复重启时状态越积越多。
const maxSenders = 64

type senderKey struct {
	epoch uint32
	salt  [saltSize]byte
}

type senderState struct {
	aead cipher.AEAD
	last map[contract.Kind]uint64
}

// Opener 解密订阅到的帧，并拒绝重放和乱序。并发安全。
//
// 乱序也当作错误，是因为我们的传输（同进程、WebSocket、有序的 DataChannel）都保证顺序；
// 出现回退只能是有人在中间重放。丢帧（序号跳号）不报错，调用方能从 Seq 自己看出来。
type Opener struct {
	addr Addr

	mu      sync.Mutex
	keys    map[uint32]Key
	senders map[senderKey]*senderState
	order   []senderKey
}

// NewOpener 创建解密器，可以一开始就给若干把密钥。
func NewOpener(addr Addr, keys ...Key) *Opener {
	o := &Opener{addr: addr, keys: map[uint32]Key{}, senders: map[senderKey]*senderState{}}
	for _, k := range keys {
		o.keys[k.Epoch] = k
	}
	return o
}

// AddKey 加入一把密钥（换密钥时，新旧纪元会短暂并存，旧纪元在途的帧还能解开）。
func (o *Opener) AddKey(k Key) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.keys[k.Epoch] = k
}

// DropKeysBefore 丢掉早于 epoch 的密钥和相关状态。
func (o *Opener) DropKeysBefore(epoch uint32) {
	o.mu.Lock()
	defer o.mu.Unlock()
	for e := range o.keys {
		if e < epoch {
			delete(o.keys, e)
		}
	}
	kept := o.order[:0]
	for _, sk := range o.order {
		if sk.epoch < epoch {
			delete(o.senders, sk)
		} else {
			kept = append(kept, sk)
		}
	}
	o.order = kept
}

// Open 解密一帧，返回原始帧（Kind、Seq、TS 不变，codec 和载荷还原）。
func (o *Opener) Open(f contract.Frame) (contract.Frame, error) {
	if f.Codec != CodecSealed {
		return contract.Frame{}, ErrNotSealed
	}
	if len(f.Data) < sealHeader || f.Data[0] != sealVersion {
		return contract.Frame{}, ErrOpen
	}
	var sk senderKey
	sk.epoch = binary.BigEndian.Uint32(f.Data[1:])
	copy(sk.salt[:], f.Data[5:sealHeader])

	o.mu.Lock()
	defer o.mu.Unlock()
	st := o.senders[sk]
	if st == nil {
		k, ok := o.keys[sk.epoch]
		if !ok {
			return contract.Frame{}, fmt.Errorf("%w：%d", ErrUnknownEpoch, sk.epoch)
		}
		aead, err := frameAEAD(o.addr, k, sk.salt[:])
		if err != nil {
			return contract.Frame{}, err
		}
		st = &senderState{aead: aead, last: map[contract.Kind]uint64{}}
	}
	pt, err := st.aead.Open(nil, frameNonce(f.Kind, f.Seq), f.Data[sealHeader:], frameAAD(o.addr, sk.epoch, sk.salt[:], f))
	if err != nil {
		return contract.Frame{}, ErrOpen
	}
	if f.Seq <= st.last[f.Kind] {
		return contract.Frame{}, fmt.Errorf("%w：%s %d ≤ %d", ErrReplay, f.Kind, f.Seq, st.last[f.Kind])
	}
	if len(pt) < 1 || len(pt) < 1+int(pt[0]) {
		return contract.Frame{}, ErrOpen
	}
	st.last[f.Kind] = f.Seq
	if _, ok := o.senders[sk]; !ok {
		o.senders[sk] = st
		o.order = append(o.order, sk)
		if len(o.order) > maxSenders {
			delete(o.senders, o.order[0])
			o.order = o.order[1:]
		}
	}
	cl := int(pt[0])
	return contract.Frame{Kind: f.Kind, Seq: f.Seq, TS: f.TS, Codec: string(pt[1 : 1+cl]), Data: pt[1+cl:]}, nil
}
