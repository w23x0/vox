package dashscope

// 用量解析的测试。这些样例都抄自官方发布的东西，不是我们调上游录下来的（阿里云账号欠费，测不了真调用）：
//
//	兼容接口 usage        dashscope-sdk-python v2.1.5 tests/test_protocols.py（OpenAI 协议适配的样例）
//	实时翻译 response.done 百炼文档「Qwen-LiveTranslate-Realtime 服务端事件」的样例（复数 *_tokens_details）
//	                      dashscope-sdk-python v2.1.5 tests/test_audio_ws_integration.py 的样例（单数 *_token_details）

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/w23x0/Vox/contract"
)

type nopSink struct{}

func (nopSink) Put(context.Context, contract.Frame) error { return nil }

func capture() (contract.Call, *[]contract.Usage) {
	var got []contract.Usage
	return contract.Call{Out: nopSink{}, Report: func(u contract.Usage) { got = append(got, u) }}, &got
}

func sum(us []contract.Usage) contract.Usage {
	var t contract.Usage
	for _, u := range us {
		t = t.Add(u)
	}
	return t
}

func TestChatUsageDetails(t *testing.T) {
	// test_protocols.py: test_openai_usage_details_survive_translation 的 usage。
	body := `{"id":"chatcmpl-2","choices":[{"message":{"content":"ok"}}],"usage":{
		"prompt_tokens":100,"completion_tokens":20,"total_tokens":120,
		"prompt_tokens_details":{"cached_tokens":64},
		"completion_tokens_details":{"reasoning_tokens":12}}}`
	c, got := capture()
	if err := readUnary(context.Background(), strings.NewReader(body), c); err != nil {
		t.Fatal(err)
	}
	want := contract.Usage{InputTokens: 100, OutputTokens: 20, CacheReadTokens: 64, ReasoningTokens: 12}
	if len(*got) != 1 || (*got)[0] != want {
		t.Fatalf("reported %+v, want [%+v]", *got, want)
	}
}

func TestChatStreamUsage(t *testing.T) {
	// 流式：usage 只在最后一个 choices 为空的块里（stream_options.include_usage）。
	// test_protocols.py: test_openai_stream_usage_details_survive_translation 的 usage。
	stream := "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n" +
		"data: {\"choices\":[],\"usage\":{\"prompt_tokens\":7,\"completion_tokens\":3,\"prompt_tokens_details\":{\"cached_tokens\":5}}}\n\n" +
		"data: [DONE]\n\n"
	c, got := capture()
	if err := readSSE(context.Background(), strings.NewReader(stream), c); err != nil {
		t.Fatal(err)
	}
	want := contract.Usage{InputTokens: 7, OutputTokens: 3, CacheReadTokens: 5}
	if len(*got) != 1 || (*got)[0] != want {
		t.Fatalf("reported %+v, want [%+v]", *got, want)
	}
	// 没给 details（老模型）：只有总数。
	c, got = capture()
	_ = readSSE(context.Background(), strings.NewReader("data: {\"choices\":[],\"usage\":{\"prompt_tokens\":1,\"completion_tokens\":2}}\n\ndata: [DONE]\n\n"), c)
	if len(*got) != 1 || (*got)[0] != (contract.Usage{InputTokens: 1, OutputTokens: 2}) {
		t.Fatalf("plain usage %+v", *got)
	}
}

func liveEv(t *testing.T, raw string) liveEvent {
	t.Helper()
	var ev liveEvent
	if err := json.Unmarshal([]byte(raw), &ev); err != nil {
		t.Fatal(err)
	}
	return ev
}

func TestLiveUsageDocSample(t *testing.T) {
	// 文档样例的 usage（其余字段从略）：输入 text 20 + audio 27，输出 text 2 + audio 7。
	doc := `{"type":"response.done","response":{"id":"resp_1","status":"completed","usage":{
		"total_tokens":56,"input_tokens":47,"output_tokens":9,
		"input_tokens_details":{"text_tokens":20,"audio_tokens":27},
		"output_tokens_details":{"text_tokens":2,"audio_tokens":7}}}}`
	c, got := capture()
	r := &liveReceiver{call: c}
	if err := r.handle(context.Background(), liveEv(t, doc)); err != nil {
		t.Fatal(err)
	}
	want := contract.Usage{InputTokens: 47, InputAudioTokens: 27, OutputTokens: 9, OutputAudioTokens: 7}
	if len(*got) != 1 || (*got)[0] != want {
		t.Fatalf("reported %+v, want [%+v]", *got, want)
	}
}

func TestLiveUsageSDKSpelling(t *testing.T) {
	// SDK 测试样例用单数 input_token_details / output_token_details。
	sdk := `{"type":"response.done","response":{"id":"r","usage":{
		"total_tokens":19,"input_tokens":12,"output_tokens":7,
		"input_token_details":{"audio_tokens":10,"text_tokens":2},
		"output_token_details":{"audio_tokens":5,"text_tokens":2}}}}`
	c, got := capture()
	r := &liveReceiver{call: c}
	if err := r.handle(context.Background(), liveEv(t, sdk)); err != nil {
		t.Fatal(err)
	}
	want := contract.Usage{InputTokens: 12, InputAudioTokens: 10, OutputTokens: 7, OutputAudioTokens: 5}
	if len(*got) != 1 || (*got)[0] != want {
		t.Fatalf("reported %+v, want [%+v]", *got, want)
	}
}

func TestLiveUsageCumulative(t *testing.T) {
	// 文档：每次 response.done 给的是会话累计值。上报增量，累加起来等于最后一次。
	// （数字是构造的，只验证增量换算。）
	evs := []string{
		`{"type":"response.done","response":{"usage":{"input_tokens":30,"output_tokens":5,"input_tokens_details":{"text_tokens":20,"audio_tokens":10},"output_tokens_details":{"text_tokens":1,"audio_tokens":4}}}}`,
		`{"type":"response.done","response":{"usage":{"input_tokens":47,"output_tokens":9,"input_tokens_details":{"text_tokens":20,"audio_tokens":27},"output_tokens_details":{"text_tokens":2,"audio_tokens":7}}}}`,
		`{"type":"response.done","response":{"status":"completed"}}`, // 没带 usage 的不报
	}
	c, got := capture()
	r := &liveReceiver{call: c}
	for _, e := range evs {
		if err := r.handle(context.Background(), liveEv(t, e)); err != nil {
			t.Fatal(err)
		}
	}
	if len(*got) != 2 {
		t.Fatalf("reports = %+v", *got)
	}
	if (*got)[1] != (contract.Usage{InputTokens: 17, InputAudioTokens: 17, OutputTokens: 4, OutputAudioTokens: 3}) {
		t.Errorf("second delta = %+v", (*got)[1])
	}
	want := contract.Usage{InputTokens: 47, InputAudioTokens: 27, OutputTokens: 9, OutputAudioTokens: 7}
	if s := sum(*got); s != want {
		t.Errorf("sum of deltas = %+v, want %+v", s, want)
	}
}
