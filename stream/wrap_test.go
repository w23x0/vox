//go:build go1.26

package stream

import "testing"

func TestWrapKey(t *testing.T) {
	owner, alice, mallory := mustIdentity(t), mustIdentity(t), mustIdentity(t)
	addr := mustAddr(t, owner)
	k, _ := NewKey(3)
	pub, err := alice.KEMPublicKey()
	if err != nil {
		t.Fatal(err)
	}
	env, err := WrapKey(owner, addr, pub, k)
	if err != nil {
		t.Fatal(err)
	}
	got, err := alice.UnwrapKey(addr, env)
	if err != nil || got != k {
		t.Fatalf("解开失败：%v", err)
	}
	if _, err := mallory.UnwrapKey(addr, env); err == nil {
		t.Error("别的机器不应解开")
	}
	if _, err := alice.UnwrapKey(mustAddr(t, owner), env); err == nil {
		t.Error("挪到别的流不应解开")
	}
	// 非所有者伪造信封。
	if _, err := WrapKey(mallory, addr, pub, k); err == nil {
		t.Error("非所有者不能分发密钥")
	}
	fake := append([]byte(nil), env...)
	fake[0] ^= 1
	if _, err := alice.UnwrapKey(addr, fake); err == nil {
		t.Error("改过的信封不应解开")
	}
}
