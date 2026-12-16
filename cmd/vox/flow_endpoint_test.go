package main

import (
	"errors"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/w23x0/Vox/gateway/flowgw"
	"github.com/w23x0/Vox/gateway/nodegw"
	"github.com/w23x0/Vox/routing"
	"github.com/w23x0/Vox/stream"
)

// CLI 明确选择单个文件。即使同目录有等价凭证，也不允许改用另一张。
func TestFlowExplicitCredential(t *testing.T) {
	server, err := stream.NewIdentity()
	if err != nil {
		t.Fatal(err)
	}
	origin, err := stream.NewIdentity()
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	identity := filepath.Join(dir, "client.id")
	client, err := stream.LoadOrCreateIdentity(identity)
	if err != nil {
		t.Fatal(err)
	}
	rev := stream.NewRevocations()
	n := &nodegw.Server{Identity: server, Revoked: rev.Revoked}
	g := &flowgw.Server{Relay: true, Check: n.Check}
	n.Session, n.Flow = g.ServeSession, g.ServeFlow
	h := httptest.NewServer(nodegw.Handler(n))
	defer h.Close()
	expiry := time.Now().Add(time.Hour)
	member, err := (flowgw.Membership{Session: "room", Peers: []string{origin.ID()}}).Issue(server, client.ID(), expiry)
	if err != nil {
		t.Fatal(err)
	}
	write := func(name string, tok *stream.Token) string {
		t.Helper()
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(tok.String()), 0600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	flow := func(channel string) *stream.Token {
		t.Helper()
		topic := flowgw.Topic{Source: routing.Source{Session: "room", Origin: origin.ID(), Track: "text"}, Info: routing.Info{Kind: routing.Text}}
		tok, err := (flowgw.Permit{Topic: topic, Channel: channel}).Issue(server, client.ID(), expiry)
		if err != nil {
			t.Fatal(err)
		}
		return tok
	}
	selected := flow("selected")
	rev.Revoke(selected.IDs()[0], selected.NotAfter())
	write("another.flow", flow("another"))
	err = cmdFlow([]string{"-identity", identity, "-url", "ws" + strings.TrimPrefix(h.URL, "http"),
		"-session-file", write("client.session", member), "-token-file", write("selected.flow", selected)})
	if !errors.Is(err, stream.ErrRevoked) {
		t.Fatalf("应报告指定凭证被撤销，实际为 %v", err)
	}
}
