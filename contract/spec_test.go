package contract

import (
	"encoding/json"
	"reflect"
	"testing"
)

// Spec 要跨节点传：描述和帧大类都得原样往返，帧大类在 JSON 里是名字。
func TestSpecJSON(t *testing.T) {
	in := Spec{Modes: []Mode{Unary}, Description: "合成语音", Input: []Kind{KindText}, Output: []Kind{KindAudio, KindImage}}
	b, err := json.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"modes":["unary"],"description":"合成语音","input_kinds":["text"],"output_kinds":["audio","image"]}`; string(b) != want {
		t.Fatalf("got %s", b)
	}
	var out Spec
	if err := json.Unmarshal(b, &out); err != nil || !reflect.DeepEqual(in, out) {
		t.Fatalf("round trip: %+v %v", out, err)
	}
	if err := json.Unmarshal([]byte(`{"modes":[],"input_kinds":["smell"]}`), &out); err == nil {
		t.Fatal("unknown kind should fail")
	}
}

func TestDescribeKnown(t *testing.T) {
	ms := []KnownModel{{ID: "a", Description: "A"}, {ID: "b"}}
	if DescribeKnown(ms, "a") != "A" || DescribeKnown(ms, "b") != "" || DescribeKnown(ms, "c") != "" {
		t.Fatal("DescribeKnown")
	}
}
