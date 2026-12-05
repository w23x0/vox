package dashscope

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/w23x0/Vox/contract"
)

func feed(frames ...contract.Frame) <-chan contract.Frame {
	ch := make(chan contract.Frame, len(frames))
	for _, f := range frames {
		ch <- f
	}
	close(ch)
	return ch
}

func TestCollectMessages(t *testing.T) {
	got, err := collectMessages(context.Background(), feed(
		contract.TextMessage(contract.RoleSystem, "sys").Frame(),
		contract.Text("hel"),
		contract.Text("lo"),
		contract.TextMessage(contract.RoleAssistant, "hi").Frame(),
		contract.Text("again"),
	))
	if err != nil {
		t.Fatal(err)
	}
	want := []chatMessage{
		{"system", "sys"}, {"user", "hello"}, {"assistant", "hi"}, {"user", "again"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v\nwant %+v", got, want)
	}
}

func TestCollectMessagesBadInput(t *testing.T) {
	image := contract.Message{Role: "user", Content: []contract.Part{{Type: "image"}}}.Frame()
	tool := contract.TextMessage(contract.RoleTool, "x").Frame()
	for name, in := range map[string]<-chan contract.Frame{
		"empty":      feed(),
		"empty text": feed(contract.Text("")),
		"image part": feed(image),
		"tool role":  feed(tool),
		"bad json":   feed(contract.Frame{Kind: contract.KindText, Codec: contract.CodecMessage, Data: []byte("{")}),
	} {
		if _, err := collectMessages(context.Background(), in); !errors.Is(err, contract.ErrBadInput) {
			t.Errorf("%s: err = %v, want ErrBadInput", name, err)
		}
	}
}
