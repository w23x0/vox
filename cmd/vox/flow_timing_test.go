package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/w23x0/Vox/gateway/captiongw"
	"github.com/w23x0/Vox/gateway/flowgw"
	"github.com/w23x0/Vox/gateway/nodegw"
	"github.com/w23x0/Vox/node"
	"github.com/w23x0/Vox/routing"
	"github.com/w23x0/Vox/stream"
)

func TestFlowStdinTiming(t *testing.T) {
	dir := t.TempDir()
	identity := filepath.Join(dir, "sender.id")
	sender, err := stream.LoadOrCreateIdentity(identity)
	if err != nil {
		t.Fatal(err)
	}
	server, err := stream.NewIdentity()
	if err != nil {
		t.Fatal(err)
	}
	receiver, err := stream.NewIdentity()
	if err != nil {
		t.Fatal(err)
	}
	source := routing.Source{Session: "room", Origin: sender.ID(), Track: "input", Utterance: "one"}
	peers := []string{receiver.ID()}
	expiry := time.Now().Add(time.Hour)
	member, err := (flowgw.Membership{Session: source.Session, Peers: peers}).Issue(server, sender.ID(), expiry)
	if err != nil {
		t.Fatal(err)
	}
	session := filepath.Join(dir, "sender.session")
	if err := os.WriteFile(session, []byte(member.String()), 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		kind routing.Content
	}{
		{"text", routing.Text}, {"image", routing.Image}, {"voice", routing.Voice},
		{"captions", routing.Captions}, {"translate", routing.Captions},
	} {
		t.Run(tc.name, func(t *testing.T) {
			info := routing.Info{Kind: tc.kind, Language: "en"}
			p := flowgw.Permit{Topic: flowgw.Topic{Source: source, Info: info}, Channel: "up", Audience: peers}
			run := cmdFlow
			var args []string
			if tc.name == "translate" {
				p.Process = &flowgw.Transform{Input: routing.Info{Kind: routing.Voice}, Model: "live", Payment: routing.Service}
				run = cmdTranslate
				args = append(args, "-model", "live", "-pay", "service")
			}
			if p.Input().Kind == routing.Voice {
				args = append(args, "-send-voice")
			}
			tok, err := p.Issue(server, sender.ID(), expiry)
			if err != nil {
				t.Fatal(err)
			}
			file := filepath.Join(dir, "sender.flow")
			if err := os.WriteFile(file, []byte(tok.String()), 0600); err != nil {
				t.Fatal(err)
			}

			d := routing.Demand{Source: source, Receiver: receiver.ID(), Want: info}
			url, offers := flowOfferServer(t, server, d)
			args = append(args, "-identity", identity, "-url", url, "-session-file", session, "-token-file", file)
			if err := run(args); !errors.Is(err, io.EOF) {
				t.Fatalf("等待协商声明后结束，实际为 %v", err)
			}
			send := <-offers
			if len(send.Inputs) != 1 || send.Inputs[0].Info != p.Input() {
				t.Fatalf("输入声明与凭证不符，实际为 %+v", send.Inputs)
			}
			if len(send.Channels) != 1 || send.Channels[0].Delay.Basis != routing.Estimated {
				t.Fatalf("应保留握手估算的上行耗时，实际为 %+v", send.Channels)
			}
			delay := send.Channels[0].Delay
			up := routing.Timing{First: delay, Final: delay}
			elapsed := send.Inputs[0].Elapsed
			if elapsed != (routing.Timing{}) || elapsed.Add(up) != (routing.Timing{}) {
				t.Fatalf("前段和合计耗时应为未知，实际为 %v 和 %v", elapsed, elapsed.Add(up))
			}
			// 对同一段上行，确知原始起点时才可以从零开始累计。
			if got := routing.Original(source, p.Input()).Elapsed.Add(up); got != up {
				t.Fatalf("原始输入加上行应为 %v，实际为 %v", up, got)
			}
		})
	}
	t.Run("plan-translate", func(t *testing.T) {
		r := captiongw.Route{Session: source.Session, From: sender.ID(), To: receiver.ID(), Language: "en"}
		plan, err := (captiongw.Pair{Session: r.Session, From: r.From, To: r.To}).Issue(server, r.From, expiry)
		if err != nil {
			t.Fatal(err)
		}
		p := planFlags{file: filepath.Join(dir, "sender.plan"), track: source.Track}
		if err := os.WriteFile(p.file, []byte(plan.String()), 0600); err != nil {
			t.Fatal(err)
		}
		tok, err := (captiongw.Translation{Route: r, Profile: "live", Payment: routing.Service}).Issue(server, expiry)
		if err != nil {
			t.Fatal(err)
		}
		src := routing.Source{Session: r.Session, Origin: r.From}
		url, offers := flowOfferServer(t, server, routing.Demand{Source: src, Receiver: r.To, Want: routing.Info{Kind: routing.Captions, Language: r.Language}})
		data := node.DialOptions{Identity: sender, Token: tok.String()}
		if _, err := p.start(t.Context(), url, data, r, routing.Voice); !errors.Is(err, io.EOF) {
			t.Fatalf("等待代译协商声明后结束，实际为 %v", err)
		}
		src.Track = p.track
		want := routing.Input{ID: p.track, At: r.From, Source: src, Info: routing.Info{Kind: routing.Voice}}
		if got := (<-offers).Inputs; len(got) != 1 || got[0] != want {
			t.Fatalf("代译应保留原声音轨并将前段耗时留为未知，实际为 %+v", got)
		}
	})
}

// 只取命令实际发出的协商声明，在读取标准输入或启动代译之前结束。
func flowOfferServer(t *testing.T, server *stream.Identity, d routing.Demand) (string, <-chan flowgw.Resources) {
	t.Helper()
	offers := make(chan flowgw.Resources, 1)
	n := &nodegw.Server{Identity: server}
	n.Session = func(ctx context.Context, sc *node.ServerConn) error {
		defer sc.Close()
		defer close(offers)
		ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		if err := sc.Welcome(ctx, node.Welcome{}); err != nil {
			return err
		}
		conn := sc.Talk()
		if err := conn.SendJSON(ctx, map[string]any{"Op": flowgw.Requested, "ID": "test", "Demand": d}); err != nil {
			return err
		}
		msg, err := conn.Recv(ctx)
		if err != nil {
			return err
		}
		var offer struct{ Supply flowgw.Supply }
		if err := json.Unmarshal(msg.JSON, &offer); err != nil {
			return err
		}
		offers <- offer.Supply.Send
		return conn.SendDone(ctx, nil, nil)
	}
	n.Plan = n.Session
	h := httptest.NewServer(nodegw.Handler(n))
	t.Cleanup(h.Close)
	return "ws" + strings.TrimPrefix(h.URL, "http"), offers
}
