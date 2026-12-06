package dashscope

import (
	"errors"
	"testing"

	"github.com/w23x0/Vox/contract"
)

var errAuth = &contract.UpstreamError{Class: contract.UpstreamAuth, Code: "InvalidApiKey"}

func TestRegionAutoFallsBackOnAuth(t *testing.T) {
	r := autoRegion()
	var tried []string
	err := r.try(func(ep string) error {
		tried = append(tried, ep)
		if ep == defaultEndpoint {
			return errAuth // 密钥不是北京站的
		}
		return nil
	})
	if err != nil || len(tried) != 2 || tried[1] != intlEndpoint {
		t.Fatalf("err=%v tried=%v", err, tried)
	}
	if r.current() != intlEndpoint {
		t.Fatalf("没记住国际站：%s", r.current())
	}
	// 记住之后只用国际站，不再先试北京。
	tried = nil
	_ = r.try(func(ep string) error { tried = append(tried, ep); return nil })
	if len(tried) != 1 || tried[0] != intlEndpoint {
		t.Fatalf("tried=%v", tried)
	}
	if got := upstreamOf(r.current(), "m"); got != "alibaba/m" {
		t.Fatalf("国际站目录引用 = %s", got)
	}
}

func TestRegionAutoKeepsNonAuthUpstreamError(t *testing.T) {
	// 欠费说明密钥属于这个地域：报原错误、记住地域，不再去试另一个。
	arrears := &contract.UpstreamError{Class: contract.UpstreamPermission, Code: "Arrearage"}
	r := autoRegion()
	calls := 0
	err := r.try(func(string) error { calls++; return arrears })
	if !errors.Is(err, arrears) || calls != 1 || r.found != defaultEndpoint {
		t.Fatalf("err=%v calls=%d found=%q", err, calls, r.found)
	}
}

func TestRegionAutoNetworkErrorNotRemembered(t *testing.T) {
	r := autoRegion()
	netErr := errors.New("dial tcp: timeout")
	if err := r.try(func(string) error { return netErr }); !errors.Is(err, netErr) {
		t.Fatal(err)
	}
	if r.found != "" {
		t.Fatalf("网络错误不该记住地域：%q", r.found)
	}
}

func TestRegionBothRejectReturnsAuth(t *testing.T) {
	r := autoRegion()
	if err := r.try(func(string) error { return errAuth }); !isAuthError(err) {
		t.Fatalf("两边都拒绝时报鉴权失败，got %v", err)
	}
}

func TestPresetsDeclareLiveTranslate(t *testing.T) {
	d := Driver{}
	if v := d.Vendor(); v.ID != "dashscope" || v.KeyEnv != "DASHSCOPE_API_KEY" {
		t.Fatalf("vendor %+v", v)
	}
	ps := d.Presets("sk-test")
	if len(ps) != 2 {
		t.Fatalf("presets %d", len(ps))
	}
	specs := map[string]contract.Spec{}
	for _, p := range ps {
		m, err := d.Open(p.Config)
		if err != nil {
			t.Fatalf("%s: %v", p.Name, err)
		}
		specs[p.Name] = m.(contract.Describer).Spec()
	}
	auto, src := specs["livetranslate"].LiveTranslate, specs["livetranslate-src"].LiveTranslate
	if !auto.CanSource("") || auto.CanSource("en") {
		t.Errorf("3.8 只能自动识别：%+v", auto)
	}
	if !src.CanSource("yue") || !src.CanSource("") {
		t.Errorf("3.5 能指定源语种：%+v", src)
	}
	if !auto.CanTarget("zh") || auto.CanTarget("yue") {
		t.Errorf("目标语种表不对：%+v", auto.Targets)
	}
	if specs["livetranslate"].Upstream != "alibaba-cn/qwen3.8-livetranslate-flash-realtime" {
		t.Errorf("地域没试出来前按北京站查价：%s", specs["livetranslate"].Upstream)
	}
}
