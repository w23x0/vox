package stream

import (
	"errors"
	"testing"
	"time"
)

// 调模型的凭证：范围往下分只能收窄，编码往返后照样验证；老格式（不带范围）不受影响。
func TestCallScope(t *testing.T) {
	node, alice, bob := mustIdentity(t), mustIdentity(t), mustIdentity(t)
	addr := NodeAddr(node.PublicKey())
	root, err := Issue(node, addr, Caveats{Rights: RightFlow, NotAfter: t0.Add(time.Hour), Holder: alice.PublicKey(), Scope: []string{"qwen", "livetranslate", "qwen"}})
	if err != nil {
		t.Fatal(err)
	}
	back, err := ParseToken(root.String())
	if err != nil {
		t.Fatal(err)
	}
	g, err := back.Verify(addr, RightFlow, at(0))
	if err != nil {
		t.Fatal(err)
	}
	if !g.AllowsScope("qwen") || !g.AllowsScope("livetranslate") || g.AllowsScope("echo") {
		t.Fatalf("范围：%v", g.Scope())
	}
	if _, err := back.Verify(addr, RightSession, at(0)); !errors.Is(err, ErrForbidden) {
		t.Fatalf("调模型的凭证不该能订阅：%v", err)
	}

	// alice 把其中一个 profile 转给 bob 的机器。
	sub, err := back.Attenuate(Caveats{Scope: []string{"livetranslate"}, Holder: bob.PublicKey()})
	if err != nil {
		t.Fatal(err)
	}
	g, err = sub.Verify(addr, RightFlow, at(0))
	if err != nil {
		t.Fatal(err)
	}
	if g.AllowsScope("qwen") || !g.AllowsScope("livetranslate") || !g.Holder.Equal(bob.PublicKey()) {
		t.Fatalf("往下分后：%v %x", g.Scope(), g.Holder)
	}
	if _, err := back.Attenuate(Caveats{Scope: []string{"echo"}}); !errors.Is(err, ErrWidening) {
		t.Fatalf("扩大范围：%v", err)
	}
	// 不写范围 = 沿用上一层。
	same, _ := back.Attenuate(Caveats{NotAfter: t0.Add(time.Minute)})
	if g, _ := same.Verify(addr, RightFlow, at(0)); g == nil || g.AllowsScope("echo") || !g.AllowsScope("qwen") {
		t.Fatal("沿用范围失败")
	}

	// 不限范围的凭证。
	any, _ := Issue(node, addr, Caveats{Rights: RightFlow | RightSession, NotAfter: t0.Add(time.Hour)})
	if g, err := any.Verify(addr, RightSession, at(0)); err != nil || !g.AllowsScope("whatever") || g.Scope() != nil {
		t.Fatalf("不限范围：%v %v", g, err)
	}

	// 身份证明：不绑持有者时也能验「是哪台机器」。
	ch := make([]byte, 32)
	proof := HolderProof(alice, addr, ch)
	if !VerifyHolderProof(alice.PublicKey(), addr, ch, proof) || VerifyHolderProof(bob.PublicKey(), addr, ch, proof) {
		t.Fatal("VerifyHolderProof")
	}
	if VerifyHolderProof(alice.PublicKey(), NodeAddr(bob.PublicKey()), ch, proof) {
		t.Fatal("证明挪到别的节点也通过了")
	}
}

func TestScopeEncodingCanonical(t *testing.T) {
	if _, err := normScope([]string{""}); err == nil {
		t.Fatal("空名字")
	}
	long := make([]byte, 256)
	if _, err := normScope([]string{string(long)}); err == nil {
		t.Fatal("超长名字")
	}
	// 手工构造一个乱序的范围编码：解析必须拒绝。
	node := mustIdentity(t)
	addr := NodeAddr(node.PublicKey())
	b, _, err := newBlock(Caveats{Rights: RightFlow, NotAfter: t0.Add(time.Hour), Scope: []string{"a", "b"}}, &addr)
	if err != nil {
		t.Fatal(err)
	}
	p := b.payload
	// 范围在 next 公钥（末 32 字节）之前：… 02 01 'a' 01 'b' next
	i := len(p) - 32 - 4
	if p[i] != 1 || p[i+1] != 'a' {
		t.Fatalf("布局变了：%x", p[i:i+4])
	}
	p[i+1], p[i+3] = 'b', 'a'
	if _, err := decodeBlock(p); !errors.Is(err, ErrBadToken) {
		t.Fatalf("乱序范围：%v", err)
	}
}

// 权限位的数值是已签发凭证的一部分。给过旧功能的位照常解析，但不能冒充现在的权限，也不能再签。
func TestRightsBitsStable(t *testing.T) {
	if RightSession != 64 || RightFlow != 128 || rightsReserved != 63 {
		t.Fatalf("权限位的数值变了：session=%d flow=%d", RightSession, RightFlow)
	}
	node := mustIdentity(t)
	addr := NodeAddr(node.PublicKey())
	for bit := Rights(1); bit < RightSession; bit <<= 1 {
		if _, err := Issue(node, addr, Caveats{Rights: bit, NotAfter: t0.Add(time.Hour)}); err == nil {
			t.Fatalf("不该再签发保留位 %d", bit)
		}
	}
	// 手工造一张带着全部旧位的凭证。
	b, next, err := newBlock(Caveats{Rights: rightsReserved, NotAfter: t0.Add(time.Hour)}, &addr)
	if err != nil {
		t.Fatal(err)
	}
	b.sig = node.signMsg(ctxToken, b.payload)
	old, err := ParseToken((&Token{blocks: []block{b}, nextSeed: next}).String())
	if err != nil {
		t.Fatalf("老凭证应能解析：%v", err)
	}
	for _, r := range []Rights{RightSession, RightFlow} {
		if _, err := old.Verify(addr, r, at(0)); !errors.Is(err, ErrForbidden) {
			t.Fatalf("老凭证不该有 %s：%v", r, err)
		}
	}
}
