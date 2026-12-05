package openaigw

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/w23x0/Vox/contract"
)

func TestParseRequest(t *testing.T) {
	req, err := parseRequest([]byte(`{
		"model": "qwen",
		"stream": true,
		"stream_options": {"include_usage": true},
		"temperature": 0.2,
		"max_tokens": 64,
		"messages": [
			{"role": "developer", "content": "be brief"},
			{"role": "user", "content": [{"type": "text", "text": "a"}, {"type": "text", "text": "b"}]},
			{"role": "assistant", "content": null}
		]
	}`))
	if err != nil {
		t.Fatal(err)
	}
	if req.Model != "qwen" || !req.Stream || !req.IncludeUsage {
		t.Fatalf("model/stream/usage: %+v", req)
	}
	want := []contract.Message{
		contract.TextMessage(contract.RoleSystem, "be brief"),
		{Role: contract.RoleUser, Content: []contract.Part{{Type: "text", Text: "a"}, {Type: "text", Text: "b"}}},
		{Role: contract.RoleAssistant, Content: []contract.Part{}},
	}
	if !reflect.DeepEqual(req.Messages, want) {
		t.Fatalf("messages:\n got %+v\nwant %+v", req.Messages, want)
	}
	var params map[string]any
	if err := json.Unmarshal(req.Params, &params); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(params, map[string]any{"temperature": 0.2, "max_tokens": 64.0}) {
		t.Fatalf("params: %v", params)
	}
}

func TestParseRequestRejects(t *testing.T) {
	for name, body := range map[string]string{
		"image part":   `{"model":"m","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"x"}}]}]}`,
		"unknown role": `{"model":"m","messages":[{"role":"robot","content":"hi"}]}`,
		"tool calls":   `{"model":"m","messages":[{"role":"assistant","content":null,"tool_calls":[{"id":"1"}]}]}`,
		"no model":     `{"messages":[{"role":"user","content":"hi"}]}`,
		"bad content":  `{"model":"m","messages":[{"role":"user","content":42}]}`,
		"not json":     `{`,
	} {
		if _, err := parseRequest([]byte(body)); err == nil {
			t.Errorf("%s: want error", name)
		}
	}
}
