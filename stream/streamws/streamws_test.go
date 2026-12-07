package streamws

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/w23x0/Vox/stream"
)

func TestDialAndWrapRoundTrip(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		ws.SetReadLimit(stream.MaxMessage + 1)
		c := Wrap(ws)
		defer c.Close()
		msg, err := c.Recv(r.Context())
		if err != nil {
			return
		}
		_ = c.Send(r.Context(), append([]byte("echo:"), msg...))
	}))
	defer srv.Close()

	c, err := Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http"))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()

	want := []byte("hello-vox")
	if err := c.Send(ctx, want); err != nil {
		t.Fatal(err)
	}
	got, err := c.Recv(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, append([]byte("echo:"), want...)) {
		t.Fatalf("got %q", got)
	}
}
