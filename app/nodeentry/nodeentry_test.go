package nodeentry

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/engine"
	"github.com/w23x0/Vox/gateway/nodegw"
	"github.com/w23x0/Vox/node"
	"github.com/w23x0/Vox/stream"
	"github.com/w23x0/Vox/stream/streamws"

	_ "github.com/w23x0/Vox/drivers/echo"
)

type fixture struct {
	h      *Host
	owner  *stream.Identity
	saved  Settings
	nsaves int
}

func newFixture(t *testing.T, ttl time.Duration) *fixture {
	t.Helper()
	return newFixtureWith(t, ttl, nil)
}

func newFixtureWith(t *testing.T, ttl time.Duration, inbox nodegw.Inbox) *fixture {
	t.Helper()
	owner, err := stream.NewIdentity()
	if err != nil {
		t.Fatal(err)
	}
	e := engine.New(nil)
	t.Cleanup(func() { e.Shutdown(context.Background()) })
	ten, err := e.AddTenant(engine.TenantConfig{ID: "local", Profiles: map[string]engine.Profile{"echo": {Driver: "echo"}}})
	if err != nil {
		t.Fatal(err)
	}
	f := &fixture{owner: owner}
	f.h = New(Options{
		Identity:    owner,
		Revocations: filepath.Join(t.TempDir(), "revoked"),
		Tenant:      func() (*engine.Tenant, error) { return ten, nil },
		Save:        func(s Settings) error { f.saved = s; f.nsaves++; return nil },
		TTL:         ttl,
		Addr:        "127.0.0.1:0",
		Inbox:       inbox,
	})
	t.Cleanup(f.h.Close)
	if st, err := f.h.SetOpen(true); err != nil || !st.Listening {
		t.Fatalf("open: %+v %v", st, err)
	}
	return f
}

func newID(t *testing.T) *stream.Identity {
	t.Helper()
	id, err := stream.NewIdentity()
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// dial 真走 TCP + WebSocket 连节点入口，按 mode 发起一次 echo 调用。
func (f *fixture) dial(t *testing.T, who *stream.Identity, token string, mode contract.Mode) (*node.ClientCall, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	conn, err := streamws.Dial(ctx, "ws://"+f.h.Addr()+"/v1/node")
	if err != nil {
		t.Fatal(err)
	}
	return node.Open(ctx, conn, node.DialOptions{Identity: who, Token: token}, node.Request{Op: node.OpCall, Profile: "echo", Mode: mode})
}

func roundTrip(t *testing.T, call *node.ClientCall) string {
	t.Helper()
	ctx := context.Background()
	if err := call.Send(ctx, contract.Text("你好")); err != nil {
		t.Fatal(err)
	}
	_ = call.End(ctx)
	var text string
	for {
		fr, err := call.Recv(ctx)
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		if fr.Kind == contract.KindText {
			text += string(fr.Data)
		}
	}
	if _, err := call.Result(); err != nil {
		t.Fatal(err)
	}
	return text
}

// waitEnd 等进行中的调用结束，返回对方给的结束原因。
func waitEnd(t *testing.T, call *node.ClientCall) error {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for {
		if _, err := call.Recv(ctx); err != nil {
			if _, res := call.Result(); res != nil {
				return res
			}
			if err == io.EOF {
				return nil
			}
			return err
		}
	}
}

func TestAllowListAdmission(t *testing.T) {
	f := newFixture(t, time.Hour)
	friend, stranger := newID(t), newID(t)

	if _, err := f.h.Add(f.owner.ID(), "我自己"); err == nil {
		t.Fatal("本机身份不该进名单")
	}
	if _, err := f.h.Add("not-an-id", "笔记本"); err == nil {
		t.Fatal("格式不对的身份应被拒绝")
	}
	if _, err := f.h.Add(friend.ID(), ""); err == nil {
		t.Fatal("没起名字应被拒绝")
	}
	st, err := f.h.Add(friend.ID(), "小王的笔记本")
	if err != nil || len(st.Machines) != 1 || !st.Machines[0].HasToken || st.Machines[0].Expired {
		t.Fatalf("add: %+v %v", st, err)
	}
	if _, err := f.h.Add(friend.ID(), "又一次"); err == nil {
		t.Fatal("重复加入应被拒绝")
	}
	if len(f.saved.Allow) != 1 || f.saved.Allow[0].Token == "" || !f.saved.Open {
		t.Fatalf("没存盘：%+v", f.saved)
	}
	if f.h.Name(friend.ID()) != "小王的笔记本" || f.h.Name(stranger.ID()) != "" {
		t.Fatal("Name")
	}
	tok, err := f.h.Token(friend.ID())
	if err != nil {
		t.Fatal(err)
	}

	// 名单里的机器凭自己的凭证：能调。
	call, err := f.dial(t, friend, tok, contract.Unary)
	if err != nil {
		t.Fatal(err)
	}
	if got := roundTrip(t, call); got != "你好" {
		t.Fatalf("echo = %q", got)
	}

	// 别的机器偷了这张凭证：绑定的不是它。
	if _, err := f.dial(t, stranger, tok, contract.Unary); !errors.Is(err, stream.ErrHolder) {
		t.Fatalf("stolen token: %v", err)
	}
	// 本机签的、绑定在陌生机器上的凭证（比如用 vox token issue 签的），但它不在名单里。
	pub := stranger.PublicKey()
	own, _ := stream.Issue(f.owner, stream.NodeAddr(f.owner.PublicKey()), stream.Caveats{Rights: stream.RightCall, Holder: pub, NotAfter: time.Now().Add(time.Hour)})
	if _, err := f.dial(t, stranger, own.String(), contract.Unary); !errors.Is(err, node.ErrDenied) {
		t.Fatalf("unlisted: %v", err)
	}
	// 别的节点签的凭证。
	other := newID(t)
	foreign, _ := stream.Issue(other, stream.NodeAddr(other.PublicKey()), stream.Caveats{Rights: stream.RightCall, Holder: friend.PublicKey(), NotAfter: time.Now().Add(time.Hour)})
	if _, err := f.dial(t, friend, foreign.String(), contract.Unary); !errors.Is(err, stream.ErrWrongStream) {
		t.Fatalf("foreign: %v", err)
	}
	// 乱写的凭证。
	if _, err := f.dial(t, friend, "vt1.garbage", contract.Unary); !errors.Is(err, stream.ErrBadToken) {
		t.Fatalf("garbage: %v", err)
	}
}

func TestRemoveCutsAndRevokes(t *testing.T) {
	f := newFixture(t, time.Hour)
	friend := newID(t)
	f.h.Add(friend.ID(), "笔记本")
	tok, _ := f.h.Token(friend.ID())

	live, err := f.dial(t, friend, tok, contract.Duplex)
	if err != nil {
		t.Fatal(err)
	}
	if st := f.h.Status(); st.Machines[0].Active != 1 {
		t.Fatalf("active = %+v", st.Machines)
	}
	if _, err := f.h.Remove(friend.ID()); err != nil {
		t.Fatal(err)
	}
	if err := waitEnd(t, live); !errors.Is(err, node.ErrDenied) {
		t.Fatalf("live call after remove: %v", err)
	}
	// 再加回来也不能用旧凭证：它已经写进撤销名单（vox 命令行同一个文件）。
	time.Sleep(1100 * time.Millisecond) // 撤销名单每秒最多重读一次
	f.h.Add(friend.ID(), "笔记本")
	if _, err := f.dial(t, friend, tok, contract.Unary); !errors.Is(err, stream.ErrRevoked) {
		t.Fatalf("old token after re-add: %v", err)
	}
	newTok, _ := f.h.Token(friend.ID())
	if newTok == tok {
		t.Fatal("re-add should issue a new token")
	}
	call, err := f.dial(t, friend, newTok, contract.Unary)
	if err != nil {
		t.Fatal(err)
	}
	roundTrip(t, call)
}

func TestRenewAndExpiry(t *testing.T) {
	f := newFixture(t, 2*time.Second)
	friend := newID(t)
	f.h.Add(friend.ID(), "笔记本")
	old, _ := f.h.Token(friend.ID())

	live, err := f.dial(t, friend, old, contract.Duplex)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.h.Renew(friend.ID()); err != nil {
		t.Fatal(err)
	}
	fresh, _ := f.h.Token(friend.ID())
	if fresh == old {
		t.Fatal("renew should issue a new token")
	}
	// 撤销名单最多每秒重读一次，Renew 里那次 Recheck 可能还没看到，所以这条最迟到旧凭证过期（2 秒 + 偏差）时断开。
	// 这里只要求它结束，原因可能是撤销也可能是过期。
	if err := waitEnd(t, live); err == nil {
		t.Fatal("live call on old token should end")
	}
	time.Sleep(1100 * time.Millisecond)
	if _, err := f.dial(t, friend, old, contract.Unary); !errors.Is(err, stream.ErrRevoked) && !errors.Is(err, stream.ErrExpired) {
		t.Fatalf("old token after renew: %v", err)
	}
}

func TestExpired(t *testing.T) {
	f := newFixture(t, time.Second)
	friend := newID(t)
	f.h.Add(friend.ID(), "笔记本")
	tok, _ := f.h.Token(friend.ID())
	// 握手允许 30 秒时钟偏差，所以用过期很久的凭证测「过期被拒」：手动签一张。
	pub := friend.PublicKey()
	expired, _ := stream.Issue(f.owner, stream.NodeAddr(f.owner.PublicKey()), stream.Caveats{
		Rights: stream.RightCall, Holder: pub, NotBefore: time.Now().Add(-2 * time.Hour), NotAfter: time.Now().Add(-time.Hour),
	})
	if _, err := f.dial(t, friend, expired.String(), contract.Unary); !errors.Is(err, stream.ErrExpired) {
		t.Fatalf("expired: %v", err)
	}
	time.Sleep(1500 * time.Millisecond)
	if st := f.h.Status(); !st.Machines[0].Expired {
		t.Fatalf("界面应显示已过期：%+v", st.Machines[0])
	}
	_ = tok
}

func TestCloseCutsCalls(t *testing.T) {
	f := newFixture(t, time.Hour)
	friend := newID(t)
	f.h.Add(friend.ID(), "笔记本")
	tok, _ := f.h.Token(friend.ID())
	live, err := f.dial(t, friend, tok, contract.Duplex)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.h.SetOpen(false); err != nil {
		t.Fatal(err)
	}
	if err := waitEnd(t, live); !errors.Is(err, node.ErrDenied) {
		t.Fatalf("after close: %v", err)
	}
	if f.saved.Open {
		t.Fatal("关闭应存盘")
	}
	if st := f.h.Status(); st.Listening || len(st.URLs) != 0 {
		t.Fatalf("status after close: %+v", st)
	}
}

// 存盘失败时设置不变。
func TestSaveFailureKeepsSettings(t *testing.T) {
	f := newFixture(t, time.Hour)
	f.h.o.Save = func(Settings) error { return errors.New("磁盘满") }
	if _, err := f.h.Add(newID(t).ID(), "x"); err == nil || !strings.Contains(err.Error(), "磁盘满") {
		t.Fatalf("err = %v", err)
	}
	if st := f.h.Status(); len(st.Machines) != 0 {
		t.Fatalf("machines = %+v", st.Machines)
	}
}

func TestSettingsJSON(t *testing.T) {
	// App 把 Settings 并进 app-api.json，老文件里的 allow 字段要还能读。
	var s Settings
	if err := json.Unmarshal([]byte(`{"allow":[{"id":"x","name":"y","added":"2026-12-06T00:00:00Z"}]}`), &s); err != nil || len(s.Allow) != 1 || s.Open {
		t.Fatalf("%+v %v", s, err)
	}
}

// inboxRec 记下推进来的每一路：谁的字、谁替它推的、字和结束原因。
type inboxRec struct {
	got chan string // "from|via|字|结束"
}

func (r *inboxRec) inbox(in nodegw.Inbound) (func(contract.Frame) error, func(error)) {
	var text strings.Builder
	return func(f contract.Frame) error {
			if f.Kind == contract.KindText {
				text.Write(f.Data)
			}
			return nil
		}, func(err error) {
			end := "ok"
			if err != nil {
				end = "err"
			}
			r.got <- in.From + "|" + in.Via + "|" + text.String() + "|" + end
		}
}

func (f *fixture) deliver(t *testing.T, who *stream.Identity, token string, via []byte) (*node.ClientCall, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	conn, err := streamws.Dial(ctx, "ws://"+f.h.Addr()+"/v1/node")
	if err != nil {
		t.Fatal(err)
	}
	return node.Deliver(ctx, conn, node.DialOptions{Identity: who, Token: token}, via)
}

func (r *inboxRec) next(t *testing.T) string {
	t.Helper()
	select {
	case s := <-r.got:
		return s
	case <-time.After(5 * time.Second):
		t.Fatal("收字方没收到")
		return ""
	}
}

// TestDeliverSwitch：送字按名单上「可以给我送字」放行，按「字是谁的」判断（中继不用在名单里），关掉立即断开。
func TestDeliverSwitch(t *testing.T) {
	rec := &inboxRec{got: make(chan string, 4)}
	f := newFixtureWith(t, time.Hour, rec.inbox)
	friend, relay := newID(t), newID(t)
	st, err := f.h.Add(friend.ID(), "小王")
	if err != nil || st.Machines[0].Deliver || !st.Machines[0].TokenDeliver {
		t.Fatalf("add: %+v %v", st, err)
	}
	tok, _ := f.h.Token(friend.ID())

	// 开关默认关：调模型照常，送字不行。
	if _, err := f.deliver(t, friend, tok, nil); !errors.Is(err, node.ErrDenied) {
		t.Fatalf("开关关着却能送字：%v", err)
	}
	if st, err = f.h.SetDeliver(friend.ID(), true); err != nil || !st.Machines[0].Deliver || !f.saved.Allow[0].Deliver {
		t.Fatalf("SetDeliver: %+v %v", st, err)
	}

	// 自己推。
	ctx := context.Background()
	c, err := f.deliver(t, friend, tok, nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = c.Send(ctx, contract.Text("你好"))
	if err := node.DeliverClose(ctx, c); err != nil {
		t.Fatal(err)
	}
	if got, want := rec.next(t), friend.ID()+"||你好|ok"; got != want {
		t.Fatalf("自己推：%q，要 %q", got, want)
	}

	// 托付中继推：中继不在名单里，凭小王往下分的凭证和来源证明进来，放行看小王。
	d, err := node.Delegate(friend, tok, "ws://"+f.h.Addr()+"/v1/node", relay.ID(), time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	c, err = f.deliver(t, relay, d.Token, d.Via)
	if err != nil {
		t.Fatal(err)
	}
	_ = c.Send(ctx, contract.Text("经中继"))
	if err := node.DeliverClose(ctx, c); err != nil {
		t.Fatal(err)
	}
	if got, want := rec.next(t), friend.ID()+"|"+relay.ID()+"|经中继|ok"; got != want {
		t.Fatalf("中继推：%q，要 %q", got, want)
	}
	// 中继拿着往下分的凭证不能自己去调模型（凭证没给它调用权限，也不在名单里）。
	if _, err := f.dial(t, relay, d.Token, contract.Unary); err == nil {
		t.Fatal("中继不该凭委托调本机模型")
	}

	// 正在推的时候主人关掉开关：立即断开。
	c, err = f.deliver(t, relay, d.Token, d.Via)
	if err != nil {
		t.Fatal(err)
	}
	_ = c.Send(ctx, contract.Text("半句"))
	if _, err := f.h.SetDeliver(friend.ID(), false); err != nil {
		t.Fatal(err)
	}
	if err := waitEnd(t, c); err == nil {
		t.Fatal("关掉开关后推字应被断开")
	}
	if got := rec.next(t); !strings.HasSuffix(got, "|err") {
		t.Fatalf("断开时 Inbox 应收到错误结束：%q", got)
	}

	// 早先签的只有调用权限的凭证：状态里看得出来要重签。
	f.h.mu.Lock()
	f.h.cfg.Allow[0].Token = func() string {
		old, _ := stream.Issue(f.owner, stream.NodeAddr(f.owner.PublicKey()), stream.Caveats{Rights: stream.RightCall, Holder: friend.PublicKey(), NotAfter: time.Now().Add(time.Hour)})
		return old.String()
	}()
	f.h.mu.Unlock()
	if st := f.h.Status(); st.Machines[0].TokenDeliver {
		t.Fatal("旧凭证不该显示带送字权限")
	}
}
