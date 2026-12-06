package stream

import (
	"errors"
	"testing"
	"time"
)

// 能调、能牵线的凭证隐含「能量延迟」：从 call 往下分出 probe 不算放宽；只有 probe 的凭证调不了模型。
func TestProbeImplied(t *testing.T) {
	owner, _ := NewIdentity()
	addr := NodeAddr(owner.PublicKey())
	now := time.Now()
	for _, r := range []Rights{RightCall, RightSignal} {
		tok, err := Issue(owner, addr, Caveats{Rights: r, NotAfter: now.Add(time.Hour)})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tok.Verify(addr, RightProbe, VerifyOptions{Now: now}); err != nil {
			t.Fatalf("%s should imply probe: %v", r, err)
		}
		p, err := tok.Attenuate(Caveats{Rights: RightProbe})
		if err != nil {
			t.Fatalf("attenuate %s → probe: %v", r, err)
		}
		g, err := p.Verify(addr, RightProbe, VerifyOptions{Now: now})
		if err != nil || g.Rights != RightProbe {
			t.Fatalf("probe token: %+v %v", g, err)
		}
		if _, err := p.Verify(addr, r, VerifyOptions{Now: now}); !errors.Is(err, ErrForbidden) {
			t.Fatalf("probe token used for %s: %v", r, err)
		}
		if _, err := p.Attenuate(Caveats{Rights: r}); !errors.Is(err, ErrWidening) {
			t.Fatalf("probe → %s should widen: %v", r, err)
		}
	}
	sub, _ := Issue(owner, addr, Caveats{Rights: RightSubscribe, NotAfter: now.Add(time.Hour)})
	if _, err := sub.Attenuate(Caveats{Rights: RightProbe}); !errors.Is(err, ErrWidening) {
		t.Fatalf("subscribe → probe: %v", err)
	}
	if RightProbe.String() != "probe" || (RightCall|RightProbe).String() != "call+probe" {
		t.Fatalf("names: %s %s", RightProbe, RightCall|RightProbe)
	}
}
