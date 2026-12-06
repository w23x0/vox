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

func TestKeyString(t *testing.T) {
	k, _ := NewKey(7)
	back, err := ParseKey(k.String())
	if err != nil || back != k {
		t.Fatalf("往返失败：%v", err)
	}
}

func TestSealOpen(t *testing.T) {
	addr := mustAddr(t, mustIdentity(t))
	k, _ := NewKey(1)
	s, err := NewSealer(addr, k)
	if err != nil {
		t.Fatal(err)
	}
	o := NewOpener(addr, k)

	in := contract.Frame{Kind: contract.KindText, Seq: 1, TS: 1234, Codec: contract.CodecCaption, Data: []byte(`{"text":"你好"}`)}
	sf, err := s.Seal(in)
	if err != nil {
		t.Fatal(err)
	}
	if sf.Codec != CodecSealed || bytes.Contains(sf.Data, in.Data) || sf.Kind != in.Kind || sf.Seq != in.Seq || sf.TS != in.TS {
		t.Fatalf("加密帧不对：%+v", sf)
	}
	out, err := o.Open(sf)
	if err != nil || out.Codec != in.Codec || !bytes.Equal(out.Data, in.Data) || out.TS != in.TS {
		t.Fatalf("解密不对：%+v %v", out, err)
	}
	if _, err := o.Open(sf); !errors.Is(err, ErrReplay) {
		t.Errorf("重放：%v", err)
	}

	sf2, _ := s.Seal(contract.Frame{Kind: contract.KindText, Seq: 2, Codec: "text", Data: []byte("x")})
	for name, mut := range map[string]func(*contract.Frame){
		"改 Kind": func(f *contract.Frame) { f.Kind = contract.KindAudio },
		"改 Seq":  func(f *contract.Frame) { f.Seq = 5 },
		"改 TS":   func(f *contract.Frame) { f.TS = 99 },
		"改密文":    func(f *contract.Frame) { f.Data = bytes.Clone(f.Data); f.Data[len(f.Data)-1] ^= 1 },
	} {
		f := sf2
		mut(&f)
		if _, err := NewOpener(addr, k).Open(f); !errors.Is(err, ErrOpen) {
			t.Errorf("%s 应解密失败：%v", name, err)
		}
	}
	if _, err := NewOpener(mustAddr(t, mustIdentity(t)), k).Open(sf2); !errors.Is(err, ErrOpen) {
		t.Errorf("挪到别的流应解密失败：%v", err)
	}
	if _, err := s.Seal(contract.Frame{Kind: contract.KindText, Seq: 2}); err == nil {
		t.Error("序号不递增应拒绝加密（防 nonce 重复）")
	}
	if _, err := s.Seal(contract.Frame{Kind: contract.KindText}); !errors.Is(err, ErrUnnumbered) {
		t.Error("未编号帧应拒绝加密")
	}
	// 跳号（丢帧）不算错。
	sf9, _ := s.Seal(contract.Frame{Kind: contract.KindText, Seq: 9, Codec: "text"})
	if _, err := o.Open(sf9); err != nil {
		t.Errorf("跳号应能解开：%v", err)
	}
}

func TestSealRekeyAndRestart(t *testing.T) {
	addr := mustAddr(t, mustIdentity(t))
	k1, _ := NewKey(1)
	s, _ := NewSealer(addr, k1)
	kept := NewOpener(addr, k1)    // 留下来的订阅方
	revoked := NewOpener(addr, k1) // 被撤销的订阅方

	f1, _ := s.Seal(contract.Frame{Kind: contract.KindText, Seq: 1, Codec: "text", Data: []byte("a")})
	if _, err := revoked.Open(f1); err != nil {
		t.Fatal(err)
	}
	k2, _ := k1.Next()
	if err := s.Rekey(k2); err != nil {
		t.Fatal(err)
	}
	kept.AddKey(k2)
	f2, _ := s.Seal(contract.Frame{Kind: contract.KindText, Seq: 1, Codec: "text", Data: []byte("b")})
	if out, err := kept.Open(f2); err != nil || string(out.Data) != "b" {
		t.Errorf("新纪元：%v", err)
	}
	if _, err := revoked.Open(f2); !errors.Is(err, ErrUnknownEpoch) {
		t.Errorf("被撤销的人解不开新纪元：%v", err)
	}
	// 在途的旧纪元帧还能解，丢掉旧密钥后就不能了。
	f1b := f1
	f1b.Seq = 1
	kept.DropKeysBefore(2)
	if _, err := kept.Open(f1b); !errors.Is(err, ErrUnknownEpoch) {
		t.Errorf("丢掉旧密钥后：%v", err)
	}

	// 发布方重启（同一把密钥、序号从 1 重来）：换了盐，不会和之前的帧撞 nonce，订阅方照常解开。
	s2, _ := NewSealer(addr, k2)
	r, _ := s2.Seal(contract.Frame{Kind: contract.KindText, Seq: 1, Codec: "text", Data: []byte("c")})
	if bytes.Equal(r.Data[5:13], f2.Data[5:13]) {
		t.Fatal("重启后盐应该不同")
	}
	if out, err := kept.Open(r); err != nil || string(out.Data) != "c" {
		t.Errorf("重启后的发布方：%v", err)
	}
}
