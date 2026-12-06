package stream

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/w23x0/Vox/contract"
)

// Rights 是凭证授予的权限（位掩码）。
type Rights uint8

const (
	// RightSubscribe：订阅这个流。
	RightSubscribe Rights = 1 << iota
	// RightPublish：往这个流里发帧。
	RightPublish
	// RightCall：经这个节点调模型（地址用 NodeAddr）。范围见 Caveats.Scope。
	RightCall
	// RightSignal：在这个节点上登记、请它牵线点对点（地址用 NodeAddr）。
	RightSignal
	// RightProbe：只量到这个节点的往返延迟（地址用 NodeAddr），不能调模型、不能牵线。
	// 能调或能牵线的凭证自然也能量（见 implied）；单独给它，是为了让持有者往下分一张
	// 「只能量」的给别的机器（比如中继量自己到收字方的往返），不把调模型的权限一起交出去。
	RightProbe
	// RightDeliver：往这个节点送字（地址用 NodeAddr）：「A 说的话到 B 看到的字」里，B 签给 A，
	// A 的模型出的字推给 B。A 可以往下分一张绑定中继的给中继，由中继直接推给 B（见 node 包的 deliver）。
	// 和调模型分开：允许你给我送字不等于允许你用我的模型，反过来也一样。
	RightDeliver

	rightsAll = RightSubscribe | RightPublish | RightCall | RightSignal | RightProbe | RightDeliver
)

// implied 补上一项权限隐含的权限：能调、能牵线、能送字就能量延迟（送字的那台要量自己到收字方的往返）。按层算有效权限时每层先补再取交集，
// 所以从 call 往下分出 probe 不算放宽。
func implied(r Rights) Rights {
	if r&(RightCall|RightSignal|RightDeliver) != 0 {
		r |= RightProbe
	}
	return r
}

func (r Rights) String() string {
	var s []string
	if r&RightSubscribe != 0 {
		s = append(s, "subscribe")
	}
	if r&RightPublish != 0 {
		s = append(s, "publish")
	}
	if r&RightCall != 0 {
		s = append(s, "call")
	}
	if r&RightSignal != 0 {
		s = append(s, "signal")
	}
	if r&RightProbe != 0 {
		s = append(s, "probe")
	}
	if r&RightDeliver != 0 {
		s = append(s, "deliver")
	}
	if len(s) == 0 {
		return "none"
	}
	return strings.Join(s, "+")
}

// TokenID 是凭证每一层的随机编号，撤销时用。撤销某一层，从它分出去的所有下层一起失效。
type TokenID [16]byte

func (t TokenID) String() string { return hex.EncodeToString(t[:]) }

// 凭证错误。网关据此回不同的状态码，所以分开定义。
var (
	ErrBadToken      = errors.New("stream: 凭证无效")
	ErrWrongStream   = errors.New("stream: 凭证不是这个流的")
	ErrExpired       = errors.New("stream: 凭证已过期")
	ErrNotYetValid   = errors.New("stream: 凭证还没到生效时间")
	ErrRevoked       = errors.New("stream: 凭证已被撤销")
	ErrForbidden     = errors.New("stream: 凭证没有这项权限")
	ErrSealed        = errors.New("stream: 凭证已封口，不能再往下分")
	ErrWidening      = errors.New("stream: 往下分的凭证不能比上一层权限更大")
	ErrHolderMissing = errors.New("stream: 凭证绑定了持有者机器，需要持有者证明")
	ErrHolder        = errors.New("stream: 持有者证明无效")
)

// MaxBlocks 限制凭证层数，防止有人拿几千层的凭证拖慢验证。
const MaxBlocks = 16

// Caveats 是一层凭证的限制。往下分时，每一层只能在上一层基础上收窄。
type Caveats struct {
	// Rights：授予的权限。往下分时为 0 表示沿用上一层。
	Rights Rights
	// Kinds：只允许这些 Kind 的帧；为空表示不限（往下分时表示沿用上一层）。
	Kinds []contract.Kind
	// NotBefore：生效时间；零值表示立即生效。
	NotBefore time.Time
	// NotAfter：过期时间。签发根凭证时必填（ROADMAP：凭证带有效期）；往下分时零值表示沿用上一层。
	NotAfter time.Time
	// Holder：绑定持有者机器的公钥。绑定后，出示凭证还要用这台机器的身份签一个挑战
	// （HolderProof），凭证泄露了别人也用不了。零值表示沿用上一层（没绑过就是不绑）。
	// 已绑定的凭证往下分时可以改绑给另一台机器（持有者把它转交出去），但不能解绑。
	Holder ed25519.PublicKey
	// Scope：只允许这些名字（调模型时是 profile 名）；为空表示不限（往下分时表示沿用上一层）。
	// 往下分只能取上一层的子集。每个名字 1–255 字节，最多 MaxScope 个。
	Scope []string
}

// MaxScope 限制一层凭证里的名字个数。
const MaxScope = 32

// 一层凭证。payload 是被签名的定长编码，解析出的字段只是它的视图。
type block struct {
	payload []byte
	sig     []byte

	id        TokenID
	addr      Addr // 只有第一层带
	hasAddr   bool
	rights    Rights
	kinds     uint32 // 位掩码（1 << Kind），0 表示不限
	notBefore int64  // unix 秒，0 表示不限
	notAfter  int64  // unix 秒，0 表示沿用上一层
	holder    ed25519.PublicKey
	scope     []string          // 排好序、去重；nil 表示不限
	next      ed25519.PublicKey // 有权签下一层的公钥
}

// Token 是一张能力式凭证：持有即授权，验证只需要流地址里的所有者公钥。
//
// 结构是一条签名链（思路同 Biscuit，格式自己定）：第一层由流的所有者签发，每层写明
// 「下一层由哪把公钥签」。持有者手里有最后那把公钥的私钥（proof），所以能再往下分一层；
// 别人截掉末尾几层想拿回更大的权限也不行，因为他没有倒数第二把私钥。
// 封口（Seal）后私钥换成一个签名，凭证就只能用、不能再分。
type Token struct {
	blocks   []block
	nextSeed []byte // 末层 next 公钥的私钥种子；封口后为 nil
	sealSig  []byte // 封口签名；未封口为 nil
}

// 签名上下文。
const (
	ctxToken  = "vox token v1"
	ctxSeal   = "vox token seal v1"
	ctxHolder = "vox token holder v1"
)

// 编码常量。
const (
	blockVersion = 1
	algEd25519   = 1 // next 公钥的算法。以后加 ML-DSA 时新增一个值，老凭证照常验证。

	flagAddr   = 1 << 0
	flagHolder = 1 << 1
	flagScope  = 1 << 2

	proofNext = 1
	proofSeal = 2

	tokenPrefix = "vt1."
)

// Issue 由流的所有者签发根凭证。
func Issue(owner *Identity, addr Addr, c Caveats) (*Token, error) {
	if !addr.Owner.Equal(owner.PublicKey()) {
		return nil, errors.New("stream: 只有流的所有者能签发根凭证")
	}
	if c.Rights == 0 || c.Rights&^rightsAll != 0 {
		return nil, errors.New("stream: 根凭证必须写明权限")
	}
	if c.NotAfter.IsZero() {
		return nil, errors.New("stream: 根凭证必须带过期时间")
	}
	b, nextSeed, err := newBlock(c, &addr)
	if err != nil {
		return nil, err
	}
	b.sig = owner.signMsg(ctxToken, b.payload)
	return &Token{blocks: []block{b}, nextSeed: nextSeed}, nil
}

// Attenuate 从这张凭证往下分出一张权限更小（或相同）的新凭证，原凭证不变。
//
// 典型用法：房主拿到「订阅 + 发布」，给成员分一张；成员再分一张「只订阅字幕、1 小时过期」
// 的放进分享链接。分出去的凭证由持有者自己签，不需要回到所有者那里。
func (t *Token) Attenuate(c Caveats) (*Token, error) {
	if t.nextSeed == nil {
		return nil, ErrSealed
	}
	if len(t.blocks) >= MaxBlocks {
		return nil, fmt.Errorf("%w：最多 %d 层", ErrBadToken, MaxBlocks)
	}
	eff := t.effective()
	if c.Rights == 0 {
		c.Rights = eff.rights
	}
	if c.Rights&^eff.rights != 0 {
		return nil, fmt.Errorf("%w：上一层只有 %s", ErrWidening, eff.rights)
	}
	if m := kindMask(c.Kinds); m != 0 && eff.kinds != 0 && m&^eff.kinds != 0 {
		return nil, fmt.Errorf("%w：Kind 超出上一层范围", ErrWidening)
	}
	if !c.NotAfter.IsZero() && c.NotAfter.Unix() > eff.notAfter {
		return nil, fmt.Errorf("%w：过期时间晚于上一层", ErrWidening)
	}
	if len(c.Scope) > 0 && eff.scope != nil {
		for _, n := range c.Scope {
			if !slices.Contains(eff.scope, n) {
				return nil, fmt.Errorf("%w：%q 不在上一层的范围里", ErrWidening, n)
			}
		}
	}
	b, nextSeed, err := newBlock(c, nil)
	if err != nil {
		return nil, err
	}
	last := t.blocks[len(t.blocks)-1]
	signer := ed25519.NewKeyFromSeed(t.nextSeed)
	b.sig = ed25519.Sign(signer, signCtx(ctxToken, last.sig, b.payload))
	nt := &Token{blocks: append(append([]block(nil), t.blocks...), b), nextSeed: nextSeed}
	return nt, nil
}

// Seal 返回封口后的凭证：只能用，不能再往下分。给不信任的接收方（比如网页上的匿名观看者）时用。
func (t *Token) Seal() (*Token, error) {
	if t.nextSeed == nil {
		return nil, ErrSealed
	}
	last := t.blocks[len(t.blocks)-1]
	sig := ed25519.Sign(ed25519.NewKeyFromSeed(t.nextSeed), signCtx(ctxSeal, last.sig))
	return &Token{blocks: append([]block(nil), t.blocks...), sealSig: sig}, nil
}

// Sealed 报告凭证是否已封口。
func (t *Token) Sealed() bool { return t.sealSig != nil }

// Addr 返回凭证所属的流（未验证）。
func (t *Token) Addr() Addr { return t.blocks[0].addr }

// IDs 返回每一层的编号（从根到末层），撤销时用。
func (t *Token) IDs() []TokenID {
	ids := make([]TokenID, len(t.blocks))
	for i, b := range t.blocks {
		ids[i] = b.id
	}
	return ids
}

// Rights 返回这张凭证（按每层取交集后）实际有的权限。只是给持有方看自己能做什么；验证仍以 Verify 为准。
func (t *Token) Rights() Rights { return t.effective().rights }

// NotAfter 返回整条链叠加后的过期时间。不验证签名，只给撤销名单决定记多久用。
func (t *Token) NotAfter() time.Time { return time.Unix(t.effective().notAfter, 0) }

func newBlock(c Caveats, addr *Addr) (block, []byte, error) {
	if c.Rights&^rightsAll != 0 {
		return block{}, nil, fmt.Errorf("%w：未知权限位", ErrBadToken)
	}
	if c.Holder != nil && len(c.Holder) != ed25519.PublicKeySize {
		return block{}, nil, errors.New("stream: 持有者公钥长度不对")
	}
	if !c.NotAfter.IsZero() && !c.NotBefore.IsZero() && !c.NotAfter.After(c.NotBefore) {
		return block{}, nil, errors.New("stream: 过期时间必须晚于生效时间")
	}
	scope, err := normScope(c.Scope)
	if err != nil {
		return block{}, nil, err
	}
	nextSeed := make([]byte, ed25519.SeedSize)
	b := block{rights: c.Rights, kinds: kindMask(c.Kinds), holder: c.Holder, scope: scope}
	if _, err := rand.Read(b.id[:]); err != nil {
		return block{}, nil, err
	}
	if _, err := rand.Read(nextSeed); err != nil {
		return block{}, nil, err
	}
	b.next = ed25519.NewKeyFromSeed(nextSeed).Public().(ed25519.PublicKey)
	if addr != nil {
		b.addr, b.hasAddr = *addr, true
	}
	if !c.NotBefore.IsZero() {
		b.notBefore = c.NotBefore.Unix()
	}
	if !c.NotAfter.IsZero() {
		b.notAfter = c.NotAfter.Unix()
	}
	b.payload = b.encode()
	return b, nextSeed, nil
}

// normScope 排序去重并检查长度，让同样的范围编码成同样的字节。
func normScope(names []string) ([]string, error) {
	if len(names) == 0 {
		return nil, nil
	}
	s := slices.Clone(names)
	slices.Sort(s)
	s = slices.Compact(s)
	if len(s) > MaxScope {
		return nil, fmt.Errorf("%w：范围最多 %d 个名字", ErrBadToken, MaxScope)
	}
	for _, n := range s {
		if n == "" || len(n) > 255 {
			return nil, fmt.Errorf("%w：范围里的名字长度要在 1–255 字节", ErrBadToken)
		}
	}
	return s, nil
}

func kindMask(ks []contract.Kind) uint32 {
	var m uint32
	for _, k := range ks {
		if k < 32 {
			m |= 1 << k
		}
	}
	return m
}

// payload 定长布局：版本(1) next 算法(1) 编号(16) 标志(1) [地址(48)] 权限(1) Kind 掩码(4)
// 生效(8) 过期(8) [持有者(32)] [范围：个数(1) {长度(1) 名字}…] next 公钥(32)。
// 除范围外定长；范围排好序、去重，编码没有歧义，签名才可复现。
func (b *block) encode() []byte {
	var w []byte
	w = append(w, blockVersion, algEd25519)
	w = append(w, b.id[:]...)
	var flags byte
	if b.hasAddr {
		flags |= flagAddr
	}
	if b.holder != nil {
		flags |= flagHolder
	}
	if b.scope != nil {
		flags |= flagScope
	}
	w = append(w, flags)
	if b.hasAddr {
		w = append(w, b.addr.bytes()...)
	}
	w = append(w, byte(b.rights))
	w = binary.BigEndian.AppendUint32(w, b.kinds)
	w = binary.BigEndian.AppendUint64(w, uint64(b.notBefore))
	w = binary.BigEndian.AppendUint64(w, uint64(b.notAfter))
	if b.holder != nil {
		w = append(w, b.holder...)
	}
	if b.scope != nil {
		w = append(w, byte(len(b.scope)))
		for _, n := range b.scope {
			w = append(w, byte(len(n)))
			w = append(w, n...)
		}
	}
	return append(w, b.next...)
}

// reader 是解析用的小游标：越界只记一次错，最后统一检查，省掉每步的 if err。
type reader struct {
	b   []byte
	bad bool
}

func (r *reader) take(n int) []byte {
	if r.bad || n < 0 || len(r.b) < n {
		r.bad = true
		return make([]byte, n)
	}
	p := r.b[:n]
	r.b = r.b[n:]
	return p
}
func (r *reader) u8() byte    { return r.take(1)[0] }
func (r *reader) u16() uint16 { return binary.BigEndian.Uint16(r.take(2)) }
func (r *reader) u32() uint32 { return binary.BigEndian.Uint32(r.take(4)) }
func (r *reader) u64() uint64 { return binary.BigEndian.Uint64(r.take(8)) }

func decodeBlock(payload []byte) (block, error) {
	r := &reader{b: payload}
	b := block{payload: bytes.Clone(payload)}
	if v := r.u8(); v != blockVersion {
		return block{}, fmt.Errorf("%w：不支持的版本 %d", ErrBadToken, v)
	}
	if alg := r.u8(); alg != algEd25519 {
		return block{}, fmt.Errorf("%w：不支持的签名算法 %d", ErrBadToken, alg)
	}
	copy(b.id[:], r.take(16))
	flags := r.u8()
	if flags&^(flagAddr|flagHolder|flagScope) != 0 {
		return block{}, fmt.Errorf("%w：未知标志位", ErrBadToken)
	}
	if flags&flagAddr != 0 {
		a, ok := addrFromBytes(r.take(ed25519.PublicKeySize + IDSize))
		if !ok {
			return block{}, ErrBadToken
		}
		b.addr, b.hasAddr = a, true
	}
	b.rights = Rights(r.u8())
	b.kinds = r.u32()
	b.notBefore = int64(r.u64())
	b.notAfter = int64(r.u64())
	if flags&flagHolder != 0 {
		b.holder = bytes.Clone(r.take(ed25519.PublicKeySize))
	}
	if flags&flagScope != 0 {
		n := int(r.u8())
		for i := 0; i < n && !r.bad; i++ {
			b.scope = append(b.scope, string(r.take(int(r.u8()))))
		}
		// 必须是规范形式（非空、排好序、无重复），否则同一范围会有多种编码。
		if norm, err := normScope(b.scope); err != nil || len(norm) != n || !slices.Equal(norm, b.scope) {
			return block{}, fmt.Errorf("%w：范围编码不规范", ErrBadToken)
		}
	}
	b.next = bytes.Clone(r.take(ed25519.PublicKeySize))
	if r.bad || len(r.b) != 0 || b.rights&^rightsAll != 0 || b.notBefore < 0 || b.notAfter < 0 {
		return block{}, ErrBadToken
	}
	return b, nil
}

// Marshal 返回凭证的二进制编码：层数(1) {payload 长度(2) payload 签名(64)}… proof 类型(1) proof。
func (t *Token) Marshal() []byte {
	var w []byte
	w = append(w, byte(len(t.blocks)))
	for _, b := range t.blocks {
		w = binary.BigEndian.AppendUint16(w, uint16(len(b.payload)))
		w = append(w, b.payload...)
		w = append(w, b.sig...)
	}
	if t.sealSig != nil {
		w = append(w, proofSeal)
		return append(w, t.sealSig...)
	}
	w = append(w, proofNext)
	return append(w, t.nextSeed...)
}

// String 返回可以放进链接或请求头的文本形式。注意它带着往下分的私钥（未封口时），
// 和凭证本身一样要保密。
func (t *Token) String() string { return tokenPrefix + b64.EncodeToString(t.Marshal()) }

// ParseToken 解析 String 的输出。只检查格式，不验证签名（验证见 Verify）。
func ParseToken(s string) (*Token, error) {
	raw, ok := strings.CutPrefix(s, tokenPrefix)
	if !ok {
		return nil, fmt.Errorf("%w：前缀不对", ErrBadToken)
	}
	b, err := b64.DecodeString(raw)
	if err != nil {
		return nil, fmt.Errorf("%w：编码错误", ErrBadToken)
	}
	return UnmarshalToken(b)
}

// UnmarshalToken 解析 Marshal 的输出。
func UnmarshalToken(data []byte) (*Token, error) {
	r := &reader{b: data}
	n := int(r.u8())
	if n == 0 || n > MaxBlocks {
		return nil, fmt.Errorf("%w：层数 %d", ErrBadToken, n)
	}
	t := &Token{}
	for i := 0; i < n && !r.bad; i++ {
		plen := int(r.u16())
		payload := r.take(plen)
		sig := bytes.Clone(r.take(ed25519.SignatureSize))
		if r.bad {
			break
		}
		b, err := decodeBlock(payload)
		if err != nil {
			return nil, err
		}
		if b.hasAddr != (i == 0) {
			return nil, fmt.Errorf("%w：只有第一层带流地址", ErrBadToken)
		}
		b.sig = sig
		t.blocks = append(t.blocks, b)
	}
	switch r.u8() {
	case proofNext:
		t.nextSeed = bytes.Clone(r.take(ed25519.SeedSize))
	case proofSeal:
		t.sealSig = bytes.Clone(r.take(ed25519.SignatureSize))
	default:
		return nil, fmt.Errorf("%w：未知 proof 类型", ErrBadToken)
	}
	if r.bad || len(r.b) != 0 {
		return nil, fmt.Errorf("%w：长度不对", ErrBadToken)
	}
	return t, nil
}

// 一条链叠加后的有效限制（不含验证）。
type effective struct {
	rights    Rights
	kinds     uint32
	notBefore int64
	notAfter  int64
	holder    ed25519.PublicKey
	scope     []string // nil 表示不限
	origin    ed25519.PublicKey
}

func (t *Token) effective() effective {
	e := effective{rights: rightsAll, notAfter: math.MaxInt64}
	for _, b := range t.blocks {
		e.rights &= implied(b.rights)
		switch {
		case b.kinds == 0:
		case e.kinds == 0:
			e.kinds = b.kinds
		default:
			e.kinds &= b.kinds
		}
		e.notBefore = max(e.notBefore, b.notBefore)
		if b.notAfter != 0 {
			e.notAfter = min(e.notAfter, b.notAfter)
		}
		if b.holder != nil {
			e.holder = b.holder
			if e.origin == nil {
				e.origin = b.holder
			}
		}
		switch {
		case b.scope == nil:
		case e.scope == nil:
			e.scope = b.scope
		default: // 交集；放宽的层同样按交集算（见 Verify）
			e.scope = slices.DeleteFunc(slices.Clone(e.scope), func(n string) bool { return !slices.Contains(b.scope, n) })
			if e.scope == nil {
				e.scope = []string{}
			}
		}
	}
	return e
}

// VerifyOptions 是验证凭证时的环境。
type VerifyOptions struct {
	// Now：当前时间；零值用 time.Now()。
	Now time.Time
	// Skew：允许的时钟偏差，两台机器的时间总有差。零值用 DefaultSkew。
	Skew time.Duration
	// Revoked：某一层是否已被撤销；nil 表示不查（只有签发方或它托付的中继知道撤销名单）。
	Revoked func(TokenID) bool
}

// DefaultSkew 是默认允许的时钟偏差。
const DefaultSkew = 30 * time.Second

// Grant 是验证通过后，这张凭证实际授予的东西。
type Grant struct {
	Addr      Addr
	Rights    Rights
	NotBefore time.Time // 零值表示不限
	NotAfter  time.Time
	// Holder 非空时，出示方还必须通过 CheckHolder。
	Holder ed25519.PublicKey
	// Origin 是链上第一次绑定的持有者：所有者签给的那台机器（之后往下分改绑了也不变）。
	// 送字时它就是「谁说的话」：中继拿着改绑给自己的凭证来送，收字方据此知道字是谁的。
	Origin ed25519.PublicKey
	IDs    []TokenID
	kinds  uint32
	scope  []string
}

// AllowsScope 报告这张凭证是否允许 name（调模型时是 profile 名）。
func (g *Grant) AllowsScope(name string) bool {
	return g.scope == nil || slices.Contains(g.scope, name)
}

// Scope 返回允许的名字；nil 表示不限。
func (g *Grant) Scope() []string { return slices.Clone(g.scope) }

// AllowsKind 报告这张凭证是否允许 k 这种帧。
func (g *Grant) AllowsKind(k contract.Kind) bool {
	return g.kinds == 0 || (k < 32 && g.kinds&(1<<k) != 0)
}

// Kinds 返回允许的 Kind；nil 表示不限。可以直接交给 hub.Subscribe。
func (g *Grant) Kinds() []contract.Kind {
	if g.kinds == 0 {
		return nil
	}
	var ks []contract.Kind
	for k := contract.Kind(0); k < 32; k++ {
		if g.kinds&(1<<k) != 0 {
			ks = append(ks, k)
		}
	}
	return ks
}

// Verify 验证凭证属于 addr、签名链完整、未撤销、在有效期内、包含 need 权限。
//
// 顺序有讲究：先验签名（没验过签名的字段一个都不能信），再查撤销、时间、权限。
// 持有者绑定要靠一次挑战应答，所以这里只把 Holder 放进 Grant，由调用方接着 CheckHolder。
func (t *Token) Verify(addr Addr, need Rights, o VerifyOptions) (*Grant, error) {
	if len(t.blocks) == 0 || len(t.blocks) > MaxBlocks {
		return nil, ErrBadToken
	}
	if !t.blocks[0].hasAddr || !t.blocks[0].addr.Equal(addr) {
		return nil, ErrWrongStream
	}
	if t.blocks[0].notAfter == 0 {
		return nil, fmt.Errorf("%w：根凭证没有过期时间", ErrBadToken)
	}
	signer := addr.Owner
	var prevSig []byte
	for i, b := range t.blocks {
		var ok bool
		if i == 0 {
			ok = verifyMsg(signer, b.sig, ctxToken, b.payload)
		} else {
			ok = verifyMsg(signer, b.sig, ctxToken, prevSig, b.payload)
		}
		if !ok {
			return nil, fmt.Errorf("%w：第 %d 层签名不对", ErrBadToken, i+1)
		}
		signer, prevSig = b.next, b.sig
	}
	switch {
	case t.sealSig != nil:
		if !verifyMsg(signer, t.sealSig, ctxSeal, prevSig) {
			return nil, fmt.Errorf("%w：封口签名不对", ErrBadToken)
		}
	case len(t.nextSeed) == ed25519.SeedSize:
		pub := ed25519.NewKeyFromSeed(t.nextSeed).Public().(ed25519.PublicKey)
		if !pub.Equal(signer) {
			return nil, fmt.Errorf("%w：末层私钥不匹配（凭证被截断？）", ErrBadToken)
		}
	default:
		return nil, ErrBadToken
	}
	// 放宽的层不报错，按交集算：签名都是真的，说明是持有者自己签的，交集就是他实际有的。
	if o.Revoked != nil {
		for _, b := range t.blocks {
			if o.Revoked(b.id) {
				return nil, ErrRevoked
			}
		}
	}
	e := t.effective()
	now, skew := o.Now, o.Skew
	if now.IsZero() {
		now = time.Now()
	}
	if skew == 0 {
		skew = DefaultSkew
	}
	if e.notBefore != 0 && now.Add(skew).Unix() < e.notBefore {
		return nil, ErrNotYetValid
	}
	if now.Add(-skew).Unix() >= e.notAfter {
		return nil, ErrExpired
	}
	if need&^e.rights != 0 {
		return nil, fmt.Errorf("%w：需要 %s，凭证只有 %s", ErrForbidden, need, e.rights)
	}
	g := &Grant{Addr: addr, Rights: e.rights, NotAfter: time.Unix(e.notAfter, 0), Holder: e.holder, Origin: e.origin, IDs: t.IDs(), kinds: e.kinds, scope: e.scope}
	if e.notBefore != 0 {
		g.NotBefore = time.Unix(e.notBefore, 0)
	}
	return g, nil
}

// HolderProof 由持有者机器对验证方发来的挑战签名，证明凭证在它手里。
// 挑战由验证方随机生成（至少 16 字节），签名里绑定流地址，换一个流就不能复用。
func HolderProof(holder *Identity, addr Addr, challenge []byte) []byte {
	return holder.signMsg(ctxHolder, addr.bytes(), challenge)
}

// VerifyHolderProof 检查 pub 这台机器对挑战的签名（HolderProof 的输出）。
// 凭证没绑定持有者、但验证方仍想知道「是哪台机器在连」时用（比如节点记下调用方）。
func VerifyHolderProof(pub ed25519.PublicKey, addr Addr, challenge, proof []byte) bool {
	return len(pub) == ed25519.PublicKeySize && len(challenge) >= 16 && verifyMsg(pub, proof, ctxHolder, addr.bytes(), challenge)
}

// CheckHolder 检查持有者证明。凭证没绑定持有者时直接通过。
func (g *Grant) CheckHolder(challenge, proof []byte) error {
	if g.Holder == nil {
		return nil
	}
	if len(challenge) < 16 {
		return errors.New("stream: 挑战太短")
	}
	if proof == nil {
		return ErrHolderMissing
	}
	if !verifyMsg(g.Holder, proof, ctxHolder, g.Addr.bytes(), challenge) {
		return ErrHolder
	}
	return nil
}
