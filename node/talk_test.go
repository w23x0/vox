package node

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/stream"
)

func talkPair(t *testing.T, rights stream.Rights) (viewer, speaker *stream.Identity, token string) {
	t.Helper()
	var err error
	if viewer, err = stream.NewIdentity(); err != nil {
		t.Fatal(err)
	}
	if speaker, err = stream.NewIdentity(); err != nil {
		t.Fatal(err)
	}
	tok, err := stream.Issue(viewer, stream.NodeAddr(viewer.PublicKey()), stream.Caveats{
		Rights: rights, NotAfter: time.Now().Add(time.Hour), Holder: speaker.PublicKey(),
	})
	if err != nil {
		t.Fatal(err)
	}
	return viewer, speaker, tok.String()
}

// talk：说话人凭看字的人签的 publish 凭证连进来，之后双方对等地收发控制消息、帧、结束。
func TestTalk(t *testing.T) {
	viewer, speaker, token := talkPair(t, stream.RightPublish)
	a, b := stream.Pipe()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	type opened struct {
		c   *ClientCall
		err error
	}
	op := make(chan opened, 1)
	go func() {
		c, err := Open(ctx, b, DialOptions{Identity: speaker, Token: token}, Request{Op: OpTalk, Params: json.RawMessage(`{"x":1}`)})
		op <- opened{c, err}
	}()
	sc, err := Accept(ctx, a, AcceptOptions{Identity: viewer})
	if err != nil {
		t.Fatal(err)
	}
	if sc.Request().Op != OpTalk || string(sc.Request().Params) != `{"x":1}` || sc.Caller().ID != speaker.ID() {
		t.Fatalf("request %+v caller %s", sc.Request(), sc.Caller().ID)
	}
	if err := sc.Welcome(ctx, Welcome{Talk: json.RawMessage(`{"y":2}`)}); err != nil {
		t.Fatal(err)
	}
	o := <-op
	if o.err != nil {
		t.Fatal(o.err)
	}
	if string(o.c.Welcome.Talk) != `{"y":2}` {
		t.Fatalf("welcome %s", o.c.Welcome.Talk)
	}
	sv, sp := sc.Talk(), o.c.Talk()

	if err := sp.SendJSON(ctx, map[string]int{"n": 1}); err != nil {
		t.Fatal(err)
	}
	if err := sp.SendFrame(ctx, contract.Text("hi")); err != nil {
		t.Fatal(err)
	}
	if err := sp.SendEnd(ctx); err != nil {
		t.Fatal(err)
	}
	if m, _ := sv.Recv(ctx); string(m.JSON) != `{"n":1}` {
		t.Fatalf("json %+v", m)
	}
	if m, _ := sv.Recv(ctx); m.Frame == nil || string(m.Frame.Data) != "hi" {
		t.Fatalf("frame %+v", m)
	}
	if m, _ := sv.Recv(ctx); !m.End {
		t.Fatalf("end %+v", m)
	}
	if err := sv.SendDone(ctx, contract.ErrBadInput, &contract.Usage{InputTokens: 3}); err != nil {
		t.Fatal(err)
	}
	m, err := sp.Recv(ctx)
	if err != nil || !m.Done || !errors.Is(m.Err, contract.ErrBadInput) || m.Usage == nil || m.Usage.InputTokens != 3 {
		t.Fatalf("done %+v %v", m, err)
	}
	sv.Close()
	if _, err := sp.Recv(ctx); err == nil {
		t.Fatal("recv after close")
	}
}

// 只有「调模型」权限的凭证不能用来 talk：互相允许推话是单独给的。
func TestTalkNeedsPublish(t *testing.T) {
	viewer, speaker, token := talkPair(t, stream.RightCall)
	a, b := stream.Pipe()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	go func() { _, _ = Accept(ctx, a, AcceptOptions{Identity: viewer}) }()
	_, err := Open(ctx, b, DialOptions{Identity: speaker, Token: token}, Request{Op: OpTalk})
	if !errors.Is(err, stream.ErrForbidden) {
		t.Fatalf("want forbidden, got %v", err)
	}
}
