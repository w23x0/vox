package compatgw

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/w23x0/Vox/contract"
	_ "github.com/w23x0/Vox/drivers/dashscope"
	_ "github.com/w23x0/Vox/drivers/echo"
	"github.com/w23x0/Vox/engine"
	"github.com/w23x0/Vox/gateway"
)

func TestParseChat(t *testing.T) {
	c, rep, err := parseChat([]byte(`{
		"model": "qwen",
		"stream": true,
		"stream_options": {"include_usage": true},
		"temperature": 0.2,
		"max_tokens": 64,
		"tools": [], "tool_choice": "none", "n": 1,
		"messages": [
			{"role": "developer", "content": "be brief"},
			{"role": "user", "content": [{"type": "text", "text": "a"}, {"type": "text", "text": "b"}]},
			{"role": "assistant", "content": null}
		]
	}`))
	if err != nil {
		t.Fatal(err)
	}
	if c.Model != "qwen" || !c.Stream || !rep.(*chatReply).includeUsage {
		t.Fatalf("model/stream/usage: %+v", c)
	}
	want := []contract.Message{
		contract.TextMessage(contract.RoleSystem, "be brief"),
		{Role: contract.RoleUser, Content: []contract.Part{{Type: "text", Text: "a"}, {Type: "text", Text: "b"}}},
		{Role: contract.RoleAssistant, Content: []contract.Part{}},
	}
	if !reflect.DeepEqual(c.Messages, want) {
		t.Fatalf("messages:\n got %+v\nwant %+v", c.Messages, want)
	}
	if !reflect.DeepEqual(c.Params, map[string]any{"temperature": 0.2, "max_tokens": 64.0}) {
		t.Fatalf("params: %v", c.Params)
	}
}

func TestParseResponses(t *testing.T) {
	c, rep, err := parseResponses([]byte(`{
		"model": "qwen", "instructions": "be brief", "store": true,
		"max_output_tokens": 32, "temperature": 0.5, "metadata": {"k": "v"},
		"tools": [], "text": {"format": {"type": "text"}}, "user": "u1",
		"input": [
			{"role": "user", "content": "hi"},
			{"type": "message", "id": "msg_1", "status": "completed", "role": "assistant",
			 "content": [{"type": "output_text", "text": "hello", "annotations": []}]},
			{"role": "user", "content": [{"type": "input_text", "text": "again"}]}
		]
	}`))
	if err != nil {
		t.Fatal(err)
	}
	want := []contract.Message{
		contract.TextMessage(contract.RoleSystem, "be brief"),
		contract.TextMessage(contract.RoleUser, "hi"),
		contract.TextMessage(contract.RoleAssistant, "hello"),
		contract.TextMessage(contract.RoleUser, "again"),
	}
	if !reflect.DeepEqual(c.Messages, want) {
		t.Fatalf("messages:\n got %+v\nwant %+v", c.Messages, want)
	}
	if !reflect.DeepEqual(c.Params, map[string]any{"max_tokens": 32.0, "temperature": 0.5}) {
		t.Fatalf("params: %v", c.Params)
	}
	if r := rep.(*responsesReply); r.metadata["k"] != "v" {
		t.Fatalf("metadata not kept: %v", r.metadata)
	}

	c, _, err = parseResponses([]byte(`{"model":"qwen","input":"hi","previous_response_id":"resp_x"}`))
	if err != nil || c.Thread != "resp_x" || len(c.Messages) != 1 {
		t.Fatalf("string input / previous_response_id: %+v, %v", c, err)
	}
}

func TestParseMessages(t *testing.T) {
	c, _, err := parseMessages([]byte(`{
		"model": "qwen", "max_tokens": 100, "stop_sequences": ["\n\n"], "top_k": 5,
		"system": [{"type": "text", "text": "be brief", "cache_control": {"type": "ephemeral"}}],
		"metadata": {"user_id": "u"}, "thinking": {"type": "disabled"},
		"messages": [
			{"role": "user", "content": "hi"},
			{"role": "assistant", "content": [{"type": "text", "text": "hello"}]}
		]
	}`))
	if err != nil {
		t.Fatal(err)
	}
	want := []contract.Message{
		contract.TextMessage(contract.RoleSystem, "be brief"),
		contract.TextMessage(contract.RoleUser, "hi"),
		contract.TextMessage(contract.RoleAssistant, "hello"),
	}
	if !reflect.DeepEqual(c.Messages, want) {
		t.Fatalf("messages:\n got %+v\nwant %+v", c.Messages, want)
	}
	if !reflect.DeepEqual(c.Params, map[string]any{"max_tokens": int64(100), "stop": []any{"\n\n"}, "top_k": 5.0}) {
		t.Fatalf("params: %#v", c.Params)
	}
}

func TestParseRejects(t *testing.T) {
	cases := map[string]struct {
		parse func([]byte) (call, reply, error)
		body  string
	}{
		"chat image part":    {parseChat, `{"model":"m","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"x"}}]}]}`},
		"chat unknown role":  {parseChat, `{"model":"m","messages":[{"role":"robot","content":"hi"}]}`},
		"chat tool calls":    {parseChat, `{"model":"m","messages":[{"role":"assistant","content":null,"tool_calls":[{"id":"1"}]}]}`},
		"chat tools":         {parseChat, `{"model":"m","tools":[{"type":"function"}],"messages":[]}`},
		"chat n=2":           {parseChat, `{"model":"m","n":2,"messages":[]}`},
		"chat no model":      {parseChat, `{"messages":[{"role":"user","content":"hi"}]}`},
		"chat bad content":   {parseChat, `{"model":"m","messages":[{"role":"user","content":42}]}`},
		"chat not json":      {parseChat, `{`},
		"resp tools":         {parseResponses, `{"model":"m","input":"hi","tools":[{"type":"web_search"}]}`},
		"resp unknown param": {parseResponses, `{"model":"m","input":"hi","background":true}`},
		"resp json schema":   {parseResponses, `{"model":"m","input":"hi","text":{"format":{"type":"json_schema"}}}`},
		"resp reasoning":     {parseResponses, `{"model":"m","input":"hi","reasoning":{"effort":"low"}}`},
		"resp image":         {parseResponses, `{"model":"m","input":[{"role":"user","content":[{"type":"input_image","image_url":"x"}]}]}`},
		"resp function item": {parseResponses, `{"model":"m","input":[{"type":"function_call_output","call_id":"1","output":"x"}]}`},
		"msg no max_tokens":  {parseMessages, `{"model":"m","messages":[{"role":"user","content":"hi"}]}`},
		"msg tools":          {parseMessages, `{"model":"m","max_tokens":5,"tools":[{"name":"x"}],"messages":[]}`},
		"msg thinking":       {parseMessages, `{"model":"m","max_tokens":5,"thinking":{"type":"enabled","budget_tokens":100},"messages":[]}`},
		"msg image":          {parseMessages, `{"model":"m","max_tokens":5,"messages":[{"role":"user","content":[{"type":"image","source":{}}]}]}`},
		"msg system role":    {parseMessages, `{"model":"m","max_tokens":5,"messages":[{"role":"system","content":"x"}]}`},
		"msg unknown param":  {parseMessages, `{"model":"m","max_tokens":5,"mcp_servers":[],"messages":[]}`},
	}
	for name, c := range cases {
		if _, _, err := c.parse([]byte(c.body)); err == nil {
			t.Errorf("%s: want error", name)
		}
	}
}

// TestHTTP 走真实的引擎和 driver（echo 不联网；dashscope 只 Open 不发请求），检查不经上游就能确定的路径。
func TestHTTP(t *testing.T) {
	t.Setenv("DASHSCOPE_API_KEY", "unused")
	t.Setenv("VOX_ALIYUN_ENDPOINT", "")
	eng := engine.New(nil)
	if _, err := eng.AddTenant(engine.TenantConfig{ID: "local", Profiles: map[string]engine.Profile{
		"echo":          {Driver: "echo"},
		"qwen":          {Driver: "dashscope", Config: json.RawMessage(`{"model":"qwen-flash"}`)},
		"livetranslate": {Driver: "dashscope", Config: json.RawMessage(`{"model":"qwen3.8-livetranslate-flash-realtime"}`)},
	}}); err != nil {
		t.Fatal(err)
	}
	const tok = "tok"
	h := gateway.Guard(New(gateway.HeaderResolver(eng, "local"), nil), gateway.GuardConfig{Token: tok, Deny: Deny})
	srv := httptest.NewServer(h)
	defer srv.Close()

	do := func(method, path, body string, hdr ...string) (int, map[string]any) {
		req, _ := http.NewRequest(method, srv.URL+path, strings.NewReader(body))
		for i := 0; i+1 < len(hdr); i += 2 {
			req.Header.Set(hdr[i], hdr[i+1])
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		var v map[string]any
		_ = json.Unmarshal(b, &v)
		return resp.StatusCode, v
	}
	errOf := func(v map[string]any) map[string]any { e, _ := v["error"].(map[string]any); return e }
	bearer := []string{"Authorization", "Bearer " + tok}

	// previous_response_id → 409，提示用完整历史重放。
	st, v := do("POST", "/v1/responses", `{"model":"echo","input":"hi","previous_response_id":"resp_1"}`, bearer...)
	if e := errOf(v); st != http.StatusConflict || e["code"] != "thread_not_found" ||
		!strings.Contains(e["message"].(string), "full conversation") {
		t.Fatalf("previous_response_id: %d %v", st, v)
	}
	// 不支持的参数 → 400，OpenAI 格式。
	if st, v = do("POST", "/v1/responses", `{"model":"echo","input":"hi","tools":[{"type":"web_search"}]}`, bearer...); st != 400 || errOf(v) == nil {
		t.Fatalf("responses tools: %d %v", st, v)
	}
	// Anthropic：x-api-key 认令牌；未知 profile → 404 not_found_error；鉴权失败 → 401 authentication_error。
	if st, v = do("POST", "/v1/messages", `{"model":"nope","max_tokens":5,"messages":[{"role":"user","content":"hi"}]}`, "X-Api-Key", tok); st != 404 ||
		v["type"] != "error" || errOf(v)["type"] != "not_found_error" {
		t.Fatalf("messages unknown model: %d %v", st, v)
	}
	if st, v = do("POST", "/v1/messages", `{}`, "X-Api-Key", "wrong"); st != 401 || errOf(v)["type"] != "authentication_error" {
		t.Fatalf("messages bad key: %d %v", st, v)
	}
	if st, v = do("POST", "/v1/messages", `{"model":"echo","max_tokens":5,"tools":[{"name":"x"}],"messages":[]}`, "X-Api-Key", tok); st != 400 ||
		errOf(v)["type"] != "invalid_request_error" {
		t.Fatalf("messages tools: %d %v", st, v)
	}
	if st, v = do("POST", "/v1/chat/completions", `{"model":"echo"}`, "Authorization", "Bearer wrong"); st != 401 ||
		errOf(v)["code"] != "invalid_api_key" {
		t.Fatalf("chat bad key: %d %v", st, v)
	}

	// /v1/models（OpenAI 格式）列全部：echo 只有基本字段；qwen 带目录信息；livetranslate 带调用方式和翻译能力。
	st, v = do("GET", "/v1/models", "", bearer...)
	if st != 200 {
		t.Fatalf("models: %d %v", st, v)
	}
	got := map[string]map[string]any{}
	for _, m := range v["data"].([]any) {
		mm := m.(map[string]any)
		got[mm["id"].(string)] = mm
	}
	if len(got) != 3 {
		t.Fatalf("models listed: %v", got)
	}
	if lt := got["livetranslate"]; lt["live_translate"] == nil || fmt.Sprint(lt["modes"]) != "[duplex]" {
		t.Fatalf("livetranslate should carry modes and live_translate: %v", lt)
	}
	if _, ok := got["echo"]["context_length"]; ok {
		t.Fatalf("echo should only have basic fields: %v", got["echo"])
	}
	q := got["qwen"]
	if q["upstream"] != "alibaba-cn/qwen-flash" || q["context_length"] == nil || q["pricing"] == nil || q["created"].(float64) == 0 {
		t.Fatalf("qwen catalog fields: %v", q)
	}
	// OpenAI 格式的单个模型。
	if st, v = do("GET", "/v1/models/qwen", "", bearer...); st != 200 || v["id"] != "qwen" || v["object"] != "model" {
		t.Fatalf("model qwen: %d %v", st, v)
	}
	if st, v = do("GET", "/v1/models/livetranslate", "", bearer...); st != 200 || v["id"] != "livetranslate" {
		t.Fatalf("model livetranslate: %d %v", st, v)
	}
	if st, v = do("GET", "/v1/models/nope", "", bearer...); st != 404 || errOf(v)["code"] != "model_not_found" {
		t.Fatalf("model nope: %d %v", st, v)
	}

	// Anthropic 格式：带 anthropic-version 头。
	anth := []string{"X-Api-Key", tok, "anthropic-version", "2023-06-01"}
	st, v = do("GET", "/v1/models", "", anth...)
	data, _ := v["data"].([]any)
	if st != 200 || len(data) != 2 || v["has_more"] != false || v["first_id"] != "echo" || v["last_id"] != "qwen" {
		t.Fatalf("anthropic models: %d %v", st, v)
	}
	if st, v = do("GET", "/v1/models/livetranslate", "", anth...); st != 404 {
		t.Fatalf("anthropic model livetranslate should be 404: %d %v", st, v)
	}
	e, qa := data[0].(map[string]any), data[1].(map[string]any)
	if e["type"] != "model" || e["display_name"] != "echo" || e["created_at"] != "1970-01-01T00:00:00Z" || e["lifecycle"] != "active" ||
		e["max_tokens"] != nil || e["deprecated_at"] != nil {
		t.Fatalf("anthropic echo: %v", e)
	}
	if qa["display_name"] == "qwen" || qa["max_input_tokens"] == nil || qa["max_tokens"] == nil || qa["created_at"] == "1970-01-01T00:00:00Z" || qa["pricing"] != nil {
		t.Fatalf("anthropic qwen: %v", qa)
	}
	// 分页：limit=1 往后翻；before_id 往前翻。
	if st, v = do("GET", "/v1/models?limit=1", "", anth...); st != 200 || v["first_id"] != "echo" || v["has_more"] != true {
		t.Fatalf("page 1: %d %v", st, v)
	}
	if st, v = do("GET", "/v1/models?limit=1&after_id=echo", "", anth...); st != 200 || v["first_id"] != "qwen" || v["has_more"] != false {
		t.Fatalf("page 2: %d %v", st, v)
	}
	if st, v = do("GET", "/v1/models?limit=5&before_id=qwen", "", anth...); st != 200 || v["last_id"] != "echo" || v["has_more"] != false {
		t.Fatalf("before: %d %v", st, v)
	}
	if st, v = do("GET", "/v1/models?lifecycle[]=retired", "", anth...); st != 200 || len(v["data"].([]any)) != 0 || v["first_id"] != nil {
		t.Fatalf("retired: %d %v", st, v)
	}
	for _, bad := range []string{"?limit=0", "?limit=1001", "?after_id=nope", "?after_id=echo&before_id=qwen", "?lifecycle[]=gone", "?order=asc"} {
		if st, v = do("GET", "/v1/models"+bad, "", anth...); st != 400 || errOf(v)["type"] != "invalid_request_error" {
			t.Fatalf("%s: %d %v", bad, st, v)
		}
	}
	if st, v = do("GET", "/v1/models", "", append(anth, "anthropic-workspace-id", "w")...); st != 400 {
		t.Fatalf("workspace: %d %v", st, v)
	}
	if st, v = do("GET", "/v1/models/qwen", "", anth...); st != 200 || v["type"] != "model" || v["id"] != "qwen" {
		t.Fatalf("anthropic model qwen: %d %v", st, v)
	}
	if st, v = do("GET", "/v1/models/nope", "", anth...); st != 404 || errOf(v)["type"] != "not_found_error" {
		t.Fatalf("anthropic model nope: %d %v", st, v)
	}
	// 鉴权失败也按 Anthropic 格式回。
	if st, v = do("GET", "/v1/models", "", "X-Api-Key", "wrong", "anthropic-version", "2023-06-01"); st != 401 || errOf(v)["type"] != "authentication_error" {
		t.Fatalf("anthropic models bad key: %d %v", st, v)
	}
	if st, v = do("GET", "/v1/models/qwen", "", "Authorization", "Bearer wrong"); st != 401 || errOf(v)["code"] != "invalid_api_key" {
		t.Fatalf("openai model bad key: %d %v", st, v)
	}
}

// 三种格式的 usage 都从 contract.Usage 取，并各按自己的口径写：
// OpenAI 的 prompt_tokens 含缓存命中，Anthropic 的 input_tokens 不含缓存读写。
// 用量是 echo 配置里写死的数（只验证换算，不代表任何上游）。
func TestUsageFields(t *testing.T) {
	eng := engine.New(nil)
	if _, err := eng.AddTenant(engine.TenantConfig{ID: "local", Profiles: map[string]engine.Profile{
		"echo": {Driver: "echo", Config: json.RawMessage(
			`{"usage":{"input_tokens":100,"output_tokens":20,"cache_read_tokens":64,"cache_write_tokens":6,"reasoning_tokens":12}}`)},
	}}); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(New(gateway.HeaderResolver(eng, "local"), nil))
	defer srv.Close()
	post := func(path, body string) map[string]any {
		resp, err := http.Post(srv.URL+path, "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		var v map[string]any
		if err := json.NewDecoder(resp.Body).Decode(&v); err != nil || resp.StatusCode != 200 {
			t.Fatalf("%s: %d %v", path, resp.StatusCode, err)
		}
		u, _ := v["usage"].(map[string]any)
		return u
	}
	sub := func(m map[string]any, k string) map[string]any { s, _ := m[k].(map[string]any); return s }

	u := post("/v1/chat/completions", `{"model":"echo","messages":[{"role":"user","content":"hi"}]}`)
	if u["prompt_tokens"] != 100.0 || u["completion_tokens"] != 20.0 || u["total_tokens"] != 120.0 ||
		sub(u, "prompt_tokens_details")["cached_tokens"] != 64.0 || sub(u, "completion_tokens_details")["reasoning_tokens"] != 12.0 {
		t.Errorf("chat usage = %v", u)
	}
	u = post("/v1/responses", `{"model":"echo","input":"hi"}`)
	if u["input_tokens"] != 100.0 || u["output_tokens"] != 20.0 ||
		sub(u, "input_tokens_details")["cached_tokens"] != 64.0 || sub(u, "output_tokens_details")["reasoning_tokens"] != 12.0 {
		t.Errorf("responses usage = %v", u)
	}
	u = post("/v1/messages", `{"model":"echo","max_tokens":5,"messages":[{"role":"user","content":"hi"}]}`)
	if u["input_tokens"] != 30.0 || u["cache_read_input_tokens"] != 64.0 || u["cache_creation_input_tokens"] != 6.0 || u["output_tokens"] != 20.0 {
		t.Errorf("messages usage = %v", u)
	}
}
