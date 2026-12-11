package dashscope

import (
	"errors"
	"slices"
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

// 内置渠道模板里的已知模型：实时翻译两个声明了各自的语种能力，识别两个声明了识别能力，地址留空时按密钥自动识别地域。
func TestChannelModelsDeclareLiveTranslate(t *testing.T) {
	d := Driver{}
	info := d.Channel()
	if info.KeyEnv != "DASHSCOPE_API_KEY" || len(info.APIs) != 0 || len(info.Models) != 5 {
		t.Fatalf("channel %+v", info)
	}
	specs := map[string]contract.Spec{}
	for _, km := range info.Models {
		raw, err := d.ChannelConfig(contract.ChannelModel{APIKey: "sk-test", Model: km.ID})
		if err != nil {
			t.Fatal(err)
		}
		m, err := d.Open(raw)
		if err != nil {
			t.Fatalf("%s: %v", km.ID, err)
		}
		specs[km.ID] = m.(contract.Describer).Spec()
	}
	auto := specs["qwen3.8-livetranslate-flash-realtime"].LiveTranslate
	src := specs["qwen3.5-livetranslate-flash-realtime"].LiveTranslate
	if !auto.CanSource("") || auto.CanSource("en") {
		t.Errorf("3.8 只能自动识别：%+v", auto)
	}
	if !src.CanSource("yue") || !src.CanSource("") {
		t.Errorf("3.5 能指定源语种：%+v", src)
	}
	if !auto.CanTarget("zh", false) || auto.CanTarget("yue", false) || !auto.CanTarget("yue", true) {
		t.Errorf("目标语种表不对：%+v", auto.Targets)
	}
	if specs["qwen3.8-livetranslate-flash-realtime"].Upstream != "alibaba-cn/qwen3.8-livetranslate-flash-realtime" {
		t.Errorf("地域没试出来前按北京站查价：%s", specs["qwen3.8-livetranslate-flash-realtime"].Upstream)
	}
	if specs[defaultModel].LiveTranslate != nil || specs[defaultModel].Transcribe != nil {
		t.Errorf("文本模型不该声明实时翻译或识别")
	}
	whole, live := specs["qwen-audio-3.1-asr-flash"], specs["qwen-audio-3.1-asr-flash-streaming"]
	if whole.Transcribe == nil || !whole.Transcribe.Diarize || !whole.Transcribe.CanLanguage("tr") || whole.Transcribe.Vocabulary != 2000 ||
		len(whole.Modes) != 1 || whole.Modes[0] != contract.Unary || whole.LiveTranslate != nil {
		t.Errorf("整段识别：%+v %+v", whole, whole.Transcribe)
	}
	if live.Transcribe == nil || live.Transcribe.Diarize || live.Transcribe.CanLanguage("tr") || !live.Transcribe.CanLanguage("") ||
		!slices.Contains(live.Modes, contract.Duplex) {
		t.Errorf("流式识别：%+v %+v", live, live.Transcribe)
	}
	if specs["qwen3.8-livetranslate-flash-realtime"].Transcribe != nil {
		t.Error("实时翻译模型不声明识别能力")
	}
	if _, err := d.ChannelConfig(contract.ChannelModel{Model: "qwen-flash", API: "chat"}); err == nil {
		t.Error("百炼没有可选的接口类型，给了 api 应报错")
	}
	// 自定义地址（反代）原样交给 Open，路径前缀保留。
	raw, _ := d.ChannelConfig(contract.ChannelModel{Endpoint: "https://proxy.example.com/ds", APIKey: "k", Model: "qwen-flash"})
	m, err := d.Open(raw)
	if err != nil {
		t.Fatal(err)
	}
	if ep := m.(*chatModel).cfg.Endpoint; ep != "https://proxy.example.com/ds" {
		t.Errorf("endpoint = %s", ep)
	}
}
