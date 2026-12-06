package node

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/w23x0/Vox/stream"
)

func testIdent(t *testing.T, dir, name string) *stream.Identity {
	t.Helper()
	id, err := stream.LoadOrCreateIdentity(filepath.Join(dir, name))
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// 建流、加听众、邀请往返；重启后流地址和凭证不变（以前发的邀请照样能用），撤销记录还在，
// 过期的听众被丢掉；换了机器身份的流不读回来。
func TestCaptionsPersist(t *testing.T) {
	dir := t.TempDir()
	a := testIdent(t, dir, "a")
	b := testIdent(t, dir, "b")
	c2 := testIdent(t, dir, "c")
	path := filepath.Join(dir, "captions.json")

	caps, err := NewCaptions(CaptionsOptions{Identity: a, Path: path})
	if err != nil {
		t.Fatal(err)
	}
	ci, err := caps.Create("", false)
	if err != nil {
		t.Fatal(err)
	}
	if !ci.Sealed || ci.ID == "" {
		t.Fatalf("created %+v", ci)
	}
	if _, err := caps.Create(ci.ID, false); !errors.Is(err, ErrCaptionDup) {
		t.Fatalf("dup: %v", err)
	}
	if _, err := caps.AddListener(ci.ID, "不是机器ID", "", 0); err == nil {
		t.Fatal("bad machine id accepted")
	}
	if _, err := caps.AddListener("nope", b.ID(), "", 0); !errors.Is(err, ErrNoCaption) {
		t.Fatalf("unknown stream: %v", err)
	}
	if _, err := caps.AddListener(ci.ID, b.ID(), "B", 0); err != nil {
		t.Fatal(err)
	}
	if _, err := caps.AddListener(ci.ID, c2.ID(), "C", time.Hour); err != nil {
		t.Fatal(err)
	}
	relays := []ListenRelay{{URL: "ws://relay.invalid/v1/node", Probe: "p"}}
	inv, err := caps.Invite(ci.ID, b.ID(), relays)
	if err != nil {
		t.Fatal(err)
	}
	back, err := ParseInvite(inv.String())
	if err != nil || back.Token != inv.Token || len(back.Relays) != 1 || back.Relays[0] != relays[0] {
		t.Fatalf("invite round trip: %+v %v", back, err)
	}
	tok, err := stream.ParseToken(inv.Token)
	if err != nil {
		t.Fatal(err)
	}
	if tok.Addr().String() != caps.streams[ci.ID].pub.Addr().String() {
		t.Fatal("invite token not for this stream")
	}
	// 再加一次同一个人只改名字，凭证不换。
	if _, err := caps.AddListener(ci.ID, b.ID(), "B2", 0); err != nil {
		t.Fatal(err)
	}
	if inv2, _ := caps.Invite(ci.ID, b.ID(), relays); inv2.Token != inv.Token {
		t.Fatal("re-adding a listener changed the token")
	}
	if _, err := caps.Invite(ci.ID, a.ID(), relays); !errors.Is(err, ErrNoListener) {
		t.Fatalf("invite for non-listener: %v", err)
	}
	if _, err := caps.Invite(ci.ID, b.ID(), nil); err == nil {
		t.Fatal("invite without relays accepted")
	}
	d, err := caps.Delivery(ci.ID)
	if err != nil || len(d.Listeners) != 2 {
		t.Fatalf("delivery %+v %v", d, err)
	}
	if err := caps.RemoveListener(context.Background(), ci.ID, c2.ID()); err != nil {
		t.Fatal(err)
	}
	if err := caps.RemoveListener(context.Background(), ci.ID, c2.ID()); !errors.Is(err, ErrNoListener) {
		t.Fatalf("second remove: %v", err)
	}
	addr := ci.Addr
	caps.Close()

	// 重启：同一个身份读回。
	caps, err = NewCaptions(CaptionsOptions{Identity: a, Path: path})
	if err != nil {
		t.Fatal(err)
	}
	got, ok := caps.Get(ci.ID)
	if !ok || got.Addr != addr || len(got.Listeners) != 1 || got.Listeners[0].Name != "B2" {
		t.Fatalf("reloaded %+v", got)
	}
	if inv3, _ := caps.Invite(ci.ID, b.ID(), relays); inv3.Token != inv.Token {
		t.Fatal("token changed across restart")
	}
	if caps.streams[ci.ID].pub.Addr().String() != addr {
		t.Fatal("publication address changed across restart")
	}
	caps.Close()

	var f captionsFile
	raw, _ := os.ReadFile(path)
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatal(err)
	}
	if len(f.Streams) != 1 || len(f.Streams[0].Revoked) != 1 {
		t.Fatalf("revocation not persisted: %s", raw)
	}
	if fi, _ := os.Stat(path); fi.Mode().Perm() != 0o600 {
		t.Fatalf("file mode %v", fi.Mode().Perm())
	}
	// 听众过期：读回时丢掉。
	f.Streams[0].Listeners[0].NotAfter = time.Now().Add(-time.Minute)
	raw, _ = json.Marshal(f)
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	caps, err = NewCaptions(CaptionsOptions{Identity: a, Path: path})
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := caps.Get(ci.ID); len(got.Listeners) != 0 {
		t.Fatalf("expired listener kept: %+v", got)
	}
	caps.Close()

	// 换了身份：这条流作废，不读回来。
	other, err := NewCaptions(CaptionsOptions{Identity: b, Path: path})
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	if len(other.List()) != 0 {
		t.Fatal("stream of another identity restored")
	}
}

func TestCaptionsRemove(t *testing.T) {
	dir := t.TempDir()
	a := testIdent(t, dir, "a")
	caps, err := NewCaptions(CaptionsOptions{Identity: a})
	if err != nil {
		t.Fatal(err)
	}
	defer caps.Close()
	ci, err := caps.Create("app", true)
	if err != nil {
		t.Fatal(err)
	}
	if ci.Sealed {
		t.Fatal("plain stream reported sealed")
	}
	if err := caps.Remove("app"); err != nil {
		t.Fatal(err)
	}
	if _, err := caps.Delivery("app"); !errors.Is(err, ErrNoCaption) {
		t.Fatalf("delivery after remove: %v", err)
	}
	if _, err := ParseInvite("vi1.???"); err == nil {
		t.Fatal("bad invite accepted")
	}
}
