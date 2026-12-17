package main

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/gateway/flowgw"
	"github.com/w23x0/Vox/gateway/nodegw"
	"github.com/w23x0/Vox/node"
	"github.com/w23x0/Vox/routing"
	"github.com/w23x0/Vox/stream"
	"github.com/w23x0/Vox/stream/streamws"
)

func TestFlowPublisherAtReceiver(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	identity := func() *stream.Identity {
		id, err := stream.NewIdentity()
		must(err)
		return id
	}
	dir := t.TempDir()
	sender, err := stream.LoadOrCreateIdentity(filepath.Join(dir, "sender.id"))
	must(err)
	server, left, right, local := identity(), identity(), identity(), identity()
	var uploads atomic.Int32
	n := &nodegw.Server{Identity: server}
	g := &flowgw.Server{Relay: true, Check: n.Check}
	n.Session = g.ServeSession
	n.Flow = func(ctx context.Context, sc *node.ServerConn) error {
		if sc.Caller().ID == sender.ID() {
			uploads.Add(1)
		}
		return g.ServeFlow(ctx, sc)
	}
	h := httptest.NewServer(nodegw.Handler(n))
	defer h.Close()
	url := "ws" + strings.TrimPrefix(h.URL, "http")
	topic := flowgw.Topic{Source: routing.Source{Session: "room", Origin: sender.ID(), Track: "text"}, Info: routing.Info{Kind: routing.Text}}
	expires := time.Now().Add(time.Hour)
	member := func(id *stream.Identity, peers ...string) string {
		tok, err := (flowgw.Membership{Session: topic.Source.Session, Peers: peers}).Issue(server, id.ID(), expires)
		must(err)
		return tok.String()
	}
	permit := func(id *stream.Identity, channel string, audience ...string) string {
		tok, err := (flowgw.Permit{Topic: topic, Channel: channel, Audience: audience}).Issue(server, id.ID(), expires)
		must(err)
		return tok.String()
	}
	peers := []string{left.ID(), right.ID(), local.ID()}
	must(os.WriteFile(filepath.Join(dir, "sender.session"), []byte(member(sender, peers...)), 0600))
	must(os.WriteFile(filepath.Join(dir, "sender.flow"), []byte(permit(sender, "up", peers...)), 0600))
	binary, err := os.Executable()
	must(err)
	cmd := exec.CommandContext(ctx, binary, "-test.run=^TestVoxProcess$", "--", "flow", "-identity", "sender.id",
		"-url", url, "-session-file", "sender.session", "-token-file", "sender.flow", "-wait-for", "2")
	cmd.Dir = dir
	cmd.Env = []string{"HOME=" + dir, "VOX_TEST_PROCESS=1", "GORACE=atexit_sleep_ms=0"}
	stdin, err := cmd.StdinPipe()
	must(err)
	stderr, err := cmd.StderrPipe()
	must(err)
	must(cmd.Start())
	logs := bufio.NewScanner(stderr)
	defer func() {
		if cmd.ProcessState == nil {
			_ = cmd.Process.Kill()
			for logs.Scan() {
				t.Log(logs.Text())
			}
			_ = cmd.Wait()
		}
	}()
	if !logs.Scan() || !strings.Contains(logs.Text(), "已加入会话") {
		t.Fatal("发布方未能加入会话", logs.Text())
	}

	dial := func(ctx context.Context) (stream.Conn, error) { return streamws.Dial(ctx, url) }
	join := func(id *stream.Identity) (*flowgw.Session, *flowgw.Endpoint) {
		t.Helper()
		c, err := dial(ctx)
		must(err)
		s, err := flowgw.Join(ctx, c, node.DialOptions{Identity: id, Token: member(id, sender.ID())})
		must(err)
		t.Cleanup(func() { s.Close() })
		eps, err := s.Endpoints(node.DialOptions{Identity: id, Token: permit(id, "down")})
		must(err)
		return s, eps[0]
	}
	next := func(s *flowgw.Session, kind string) flowgw.Event {
		t.Helper()
		e, err := s.Recv(ctx)
		must(err)
		if e.Kind != kind {
			t.Fatalf("等待 %s，收到 %s (%s)", kind, e.Kind, e.Reason)
		}
		return e
	}
	subscribe := func(id *stream.Identity) *flowgw.Link {
		t.Helper()
		s, ep := join(id)
		x, err := ep.Request(ctx, dial)
		must(err)
		defer x.Close()
		must(x.Accept(ctx, next(s, flowgw.Proposed)))
		pick, err := x.Ready(next(s, flowgw.Ready))
		must(err)
		if pick.Link == nil {
			t.Fatal("普通订阅未拿到下行")
		}
		t.Cleanup(func() { pick.Link.Close() })
		return pick.Link
	}

	s, ep := join(local)
	localRequest := func(withdrawAt string) {
		t.Helper()
		// 本机已有获准的同源结果，下行耗时未知。两条路径都参与协商。
		d := routing.Delay{Basis: routing.Measured, Duration: time.Millisecond}
		x, err := ep.RequestCandidates(ctx, dial, topic.Source, routing.LocalCandidates{
			Input: "copy", Info: topic.Info, Elapsed: routing.Timing{First: d, Final: d},
		})
		must(err)
		defer x.Close()
		proposal := next(s, flowgw.Proposed)
		if !x.AtReceiver(proposal) {
			t.Fatal("提案未选中接收端本机结果")
		}
		if withdrawAt != flowgw.Proposed {
			must(x.Accept(ctx, proposal))
		}
		if withdrawAt != "" {
			must(s.Cancel(ctx, x.ID()))
			if e := next(s, flowgw.Ended); e.ID != x.ID() || e.Reason != "cancelled" {
				t.Fatal("本机需求撤回失败", e.Reason)
			}
			return
		}
		pick, err := x.Ready(next(s, flowgw.Ready))
		must(err)
		if !pick.AtReceiver || pick.Choice != "copy" || pick.Link != nil {
			t.Fatal("未选中接收端本机结果")
		}
		must(s.Finish(ctx, x.ID()))
		if e := next(s, flowgw.Ended); e.ID != x.ID() || e.Reason != "finished" {
			t.Fatal("本机选择未正常结束", e.Reason)
		}
	}

	localRequest("")
	if uploads.Load() != 0 {
		t.Fatal("纯本机选择触发了上行")
	}
	a := subscribe(left)
	localRequest("")
	if uploads.Load() != 0 {
		t.Fatal("本机选择计入了 -wait-for")
	}
	b := subscribe(right)
	send := func(text string) {
		t.Helper()
		must(json.NewEncoder(stdin).Encode(contract.Text(text)))
		for _, l := range []*flowgw.Link{a, b} {
			f, err := l.Recv(ctx)
			must(err)
			if string(f.Data) != text {
				t.Fatal("共享内容不符")
			}
		}
	}
	send("before")
	// 提案到达时或确认刚发出时撤回，都不能打断正在共享的上行。
	localRequest(flowgw.Proposed)
	localRequest(flowgw.Ready)
	localRequest("")
	send("after")
	must(stdin.Close())
	for _, l := range []*flowgw.Link{a, b} {
		if _, err := l.Recv(ctx); err != io.EOF {
			t.Fatal("共享被打断", err)
		}
	}
	for logs.Scan() {
		t.Log(logs.Text())
	}
	must(logs.Err())
	must(cmd.Wait())
	if n := uploads.Load(); n != 1 {
		t.Fatalf("应只建立一条上行，实际 %d", n)
	}
}
