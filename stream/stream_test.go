package stream

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/w23x0/Vox/contract"
)

func mustIdentity(t *testing.T) *Identity {
	t.Helper()
	id, err := NewIdentity()
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func mustAddr(t *testing.T, id *Identity) Addr {
	t.Helper()
	a, err := NewAddr(id.PublicKey())
	if err != nil {
		t.Fatal(err)
	}
	return a
}

var t0 = time.Unix(1_800_000_000, 0)

func at(d time.Duration) VerifyOptions { return VerifyOptions{Now: t0.Add(d)} }

func TestAddrRoundTrip(t *testing.T) {
	a := mustAddr(t, mustIdentity(t))
	b, err := ParseAddr(a.String())
	if err != nil || !a.Equal(b) {
		t.Fatalf("往返失败：%v %v", b, err)
	}
	for _, bad := range []string{"", "vox2:abc/def", "vox1:abc", "vox1:" + b64.EncodeToString(a.Owner) + "/xx"} {
		if _, err := ParseAddr(bad); err == nil {
			t.Errorf("%q 应该解析失败", bad)
		}
	}
}

func TestIdentityDeterministic(t *testing.T) {
	a := mustIdentity(t)
	b, err := IdentityFromSeed(a.Seed())
	if err != nil || !a.PublicKey().Equal(b.PublicKey()) {
		t.Fatal("同一个种子应得到同一个身份")
	}
	if _, err := IdentityFromSeed([]byte("short")); err == nil {
		t.Fatal("种子长度不对应报错")
	}
}

func TestIdentityFile(t *testing.T) {
	p := filepath.Join(t.TempDir(), "sub", "identity")
	var wg sync.WaitGroup
	ids := make([]*Identity, 8)
	errs := make([]error, 8)
	for i := range ids {
		wg.Add(1)
		go func() { defer wg.Done(); ids[i], errs[i] = LoadOrCreateIdentity(p) }()
	}
	wg.Wait()
	for i := range ids {
		if errs[i] != nil {
			t.Fatal(errs[i])
		}
		if !ids[i].PublicKey().Equal(ids[0].PublicKey()) {
			t.Fatal("并发首次启动得到了不同的身份")
		}
	}
	fi, _ := os.Stat(p)
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("权限 %o，应为 600", fi.Mode().Perm())
	}
	again, err := LoadOrCreateIdentity(p)
	if err != nil || !again.PublicKey().Equal(ids[0].PublicKey()) {
		t.Fatal("重新加载应得到同一个身份")
	}
	os.Chmod(p, 0o644)
	if _, err := LoadOrCreateIdentity(p); err == nil {
		t.Fatal("别人可读的身份文件应拒绝加载")
	}
}

func issue(t *testing.T, owner *Identity, addr Addr, c Caveats) *Token {
	t.Helper()
	tok, err := Issue(owner, addr, c)
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

func TestTokenBasics(t *testing.T) {
	owner := mustIdentity(t)
	addr := mustAddr(t, owner)
	tok := issue(t, owner, addr, Caveats{Rights: RightSubscribe | RightPublish, NotAfter: t0.Add(time.Hour)})

	g, err := tok.Verify(addr, RightPublish, at(0))
	if err != nil || g.Rights != RightSubscribe|RightPublish || !g.AllowsKind(contract.KindAudio) || g.Kinds() != nil {
		t.Fatalf("根凭证验证失败：%+v %v", g, err)
	}
	// 文本往返后仍然有效。
	back, err := ParseToken(tok.String())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := back.Verify(addr, RightSubscribe, at(0)); err != nil {
		t.Fatal(err)
	}

	other := mustAddr(t, owner)
	cases := []struct {
		name string
		addr Addr
		opt  VerifyOptions
		want error
	}{
		{"别的流", other, at(0), ErrWrongStream},
		{"过期", addr, at(time.Hour + time.Minute), ErrExpired},
		{"时钟偏差内不算过期", addr, at(time.Hour + 10*time.Second), nil},
		{"撤销", addr, VerifyOptions{Now: t0, Revoked: func(id TokenID) bool { return id == tok.IDs()[0] }}, ErrRevoked},
	}
	for _, c := range cases {
		_, err := tok.Verify(c.addr, RightSubscribe, c.opt)
		if !errors.Is(err, c.want) {
			t.Errorf("%s：得到 %v，应为 %v", c.name, err, c.want)
		}
	}

	if _, err := Issue(mustIdentity(t), addr, Caveats{Rights: RightSubscribe, NotAfter: t0}); err == nil {
		t.Error("别人不能给这个流签根凭证")
	}
	if _, err := Issue(owner, addr, Caveats{Rights: RightSubscribe}); err == nil {
		t.Error("根凭证必须带过期时间")
	}
	nb := issue(t, owner, addr, Caveats{Rights: RightSubscribe, NotBefore: t0.Add(time.Hour), NotAfter: t0.Add(2 * time.Hour)})
	if _, err := nb.Verify(addr, RightSubscribe, at(0)); !errors.Is(err, ErrNotYetValid) {
		t.Errorf("未生效：%v", err)
	}
}

func TestTokenAttenuate(t *testing.T) {
	owner := mustIdentity(t)
	addr := mustAddr(t, owner)
	root := issue(t, owner, addr, Caveats{Rights: RightSubscribe | RightPublish, NotAfter: t0.Add(24 * time.Hour)})

	// 房主 → 成员（沿用权限，2 小时）→ 只读字幕链接（1 小时，封口）。
	member, err := root.Attenuate(Caveats{NotAfter: t0.Add(2 * time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	link, err := member.Attenuate(Caveats{Rights: RightSubscribe, Kinds: []contract.Kind{contract.KindText}, NotAfter: t0.Add(time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	link, err = link.Seal()
	if err != nil {
		t.Fatal(err)
	}
	link, err = ParseToken(link.String())
	if err != nil {
		t.Fatal(err)
	}
	g, err := link.Verify(addr, RightSubscribe, at(0))
	if err != nil {
		t.Fatal(err)
	}
	if g.Rights != RightSubscribe || !g.AllowsKind(contract.KindText) || g.AllowsKind(contract.KindAudio) || !g.NotAfter.Equal(t0.Add(time.Hour)) {
		t.Fatalf("收窄不对：%+v", g)
	}
	if _, err := link.Verify(addr, RightPublish, at(0)); !errors.Is(err, ErrForbidden) {
		t.Errorf("只读链接不能发布：%v", err)
	}
	if _, err := link.Attenuate(Caveats{}); !errors.Is(err, ErrSealed) {
		t.Errorf("封口后不能再分：%v", err)
	}
	if _, err := link.Verify(addr, RightSubscribe, at(90*time.Minute)); !errors.Is(err, ErrExpired) {
		t.Errorf("子凭证按更早的过期时间算：%v", err)
	}
	// 撤销中间那层，下面的链接一起失效。
	rev := NewRevocations()
	rev.Revoke(member.IDs()[1], t0.Add(2*time.Hour))
	if _, err := link.Verify(addr, RightSubscribe, VerifyOptions{Now: t0, Revoked: rev.Revoked}); !errors.Is(err, ErrRevoked) {
		t.Errorf("撤销上层应连带下层：%v", err)
	}
	if _, err := root.Verify(addr, RightSubscribe, VerifyOptions{Now: t0, Revoked: rev.Revoked}); err != nil {
		t.Errorf("撤销下层不影响上层：%v", err)
	}

	ro, _ := root.Attenuate(Caveats{Rights: RightSubscribe, Kinds: []contract.Kind{contract.KindText}})
	for name, c := range map[string]Caveats{
		"加权限":    {Rights: RightPublish},
		"加 Kind": {Kinds: []contract.Kind{contract.KindAudio}},
		"延长有效期":  {NotAfter: t0.Add(48 * time.Hour)},
	} {
		if _, err := ro.Attenuate(c); !errors.Is(err, ErrWidening) {
			t.Errorf("%s 应报 ErrWidening：%v", name, err)
		}
	}
}

func TestTokenTamper(t *testing.T) {
	owner := mustIdentity(t)
	addr := mustAddr(t, owner)
	root := issue(t, owner, addr, Caveats{Rights: RightSubscribe | RightPublish, NotAfter: t0.Add(time.Hour)})
	child, _ := root.Attenuate(Caveats{Rights: RightSubscribe})

	// 截断：拿着子凭证的人去掉末层、留着自己的私钥，想拿回发布权限。
	trunc := &Token{blocks: child.blocks[:1], nextSeed: child.nextSeed}
	if _, err := trunc.Verify(addr, RightPublish, at(0)); !errors.Is(err, ErrBadToken) {
		t.Errorf("截断应被识破：%v", err)
	}

	// 改 payload 里的权限位。
	raw := child.Marshal()
	for i := range raw {
		bad := bytes.Clone(raw)
		bad[i] ^= 0x01
		tk, err := UnmarshalToken(bad)
		if err != nil {
			continue
		}
		if _, err := tk.Verify(addr, RightSubscribe, at(0)); err == nil {
			// 只有翻到 proof 私钥本身时才可能「换一把私钥」，那也会因公钥不匹配失败；任何一位都不该通过。
			t.Fatalf("改第 %d 字节后仍然通过验证", i)
		}
	}

	// 拼接：把另一张凭证的层接到这条链上。
	other := issue(t, owner, addr, Caveats{Rights: RightSubscribe | RightPublish, NotAfter: t0.Add(time.Hour)})
	otherChild, _ := other.Attenuate(Caveats{})
	splice := &Token{blocks: []block{root.blocks[0], otherChild.blocks[1]}, nextSeed: otherChild.nextSeed}
	if _, err := splice.Verify(addr, RightSubscribe, at(0)); !errors.Is(err, ErrBadToken) {
		t.Errorf("拼接应被识破：%v", err)
	}

	// 层数上限。
	tk := root
	var err error
	for i := 1; i < MaxBlocks; i++ {
		if tk, err = tk.Attenuate(Caveats{}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := tk.Attenuate(Caveats{}); err == nil {
		t.Error("超过层数上限应报错")
	}
	if _, err := tk.Verify(addr, RightSubscribe, at(0)); err != nil {
		t.Errorf("上限内的长链应能验证：%v", err)
	}
}

func TestTokenHolder(t *testing.T) {
	owner, alice, bob := mustIdentity(t), mustIdentity(t), mustIdentity(t)
	addr := mustAddr(t, owner)
	tok := issue(t, owner, addr, Caveats{Rights: RightSubscribe, NotAfter: t0.Add(time.Hour), Holder: alice.PublicKey()})
	g, err := tok.Verify(addr, RightSubscribe, at(0))
	if err != nil {
		t.Fatal(err)
	}
	ch := bytes.Repeat([]byte{7}, 32)
	if err := g.CheckHolder(ch, nil); !errors.Is(err, ErrHolderMissing) {
		t.Errorf("没有持有者证明：%v", err)
	}
	if err := g.CheckHolder(ch, HolderProof(bob, addr, ch)); !errors.Is(err, ErrHolder) {
		t.Errorf("别的机器的证明：%v", err)
	}
	if err := g.CheckHolder(ch, HolderProof(alice, mustAddr(t, owner), ch)); !errors.Is(err, ErrHolder) {
		t.Errorf("别的流的证明：%v", err)
	}
	if err := g.CheckHolder(ch, HolderProof(alice, addr, ch)); err != nil {
		t.Errorf("正确的证明：%v", err)
	}
	// Alice 转交给 Bob：改绑。
	toBob, _ := tok.Attenuate(Caveats{Holder: bob.PublicKey()})
	g, _ = toBob.Verify(addr, RightSubscribe, at(0))
	if err := g.CheckHolder(ch, HolderProof(bob, addr, ch)); err != nil {
		t.Errorf("改绑后 Bob 的证明：%v", err)
	}
	// 不写 Holder 的下层沿用绑定，不会变成谁都能用。
	inherit, _ := tok.Attenuate(Caveats{})
	g, _ = inherit.Verify(addr, RightSubscribe, at(0))
	if !g.Holder.Equal(alice.PublicKey()) {
		t.Error("下层应沿用持有者绑定")
	}
}

func TestRevocationsPrune(t *testing.T) {
	r := NewRevocations()
	r.Revoke(TokenID{1}, t0)
	r.Revoke(TokenID{2}, t0.Add(time.Hour))
	r.Prune(t0.Add(time.Minute))
	if r.Revoked(TokenID{1}) || !r.Revoked(TokenID{2}) || r.Len() != 1 {
		t.Fatal("过期条目应被清掉，未过期的留着")
	}
}

func TestFrameRoundTrip(t *testing.T) {
	in := contract.Frame{Kind: contract.KindText, Seq: 7, TS: 123456, Codec: contract.CodecCaption, Data: []byte(`{"text":"你好"}`)}
	raw := AppendFrame(nil, in)
	out, err := DecodeFrame(raw)
	if err != nil || out.Kind != in.Kind || out.Seq != in.Seq || out.TS != in.TS || out.Codec != in.Codec || !bytes.Equal(out.Data, in.Data) {
		t.Fatalf("帧编解码往返失败：%v %+v", err, out)
	}
}
