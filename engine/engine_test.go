package engine

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/queue"
)

// failing 先发一个控制帧再报错，用来检查内核发出的错误帧接着编号。
// 它是测试专用的 driver，不模拟任何厂商。
type failing struct{}

func (failing) Open(json.RawMessage) (contract.Model, error) { return failing{}, nil }
func (failing) Run(ctx context.Context, c contract.Call) error {
	if err := c.Out.Put(ctx, contract.Control(contract.CtlReady, nil)); err != nil {
		return err
	}
	return errors.New("boom")
}

func init() { contract.Register("engine-test-failing", failing{}) }

func TestClosingOldTenantKeepsReplacement(t *testing.T) {
	e := New(nil)
	cfg := TenantConfig{ID: "t"}
	old, err := e.AddTenant(cfg)
	if err != nil {
		t.Fatal(err)
	}
	old.Close()
	current, err := e.AddTenant(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer current.Close()
	old.Close() // 迟到的清理只属于旧实例
	if got, ok := e.Tenant(cfg.ID); !ok || got != current {
		t.Fatal("closing the old tenant removed its replacement")
	}
}

func TestShutdownStopsAdmission(t *testing.T) {
	e := New(nil)
	ten, err := e.AddTenant(TenantConfig{ID: "t", Profiles: map[string]Profile{"m": echoProfile("p/m")}})
	if err != nil {
		t.Fatal(err)
	}
	opts := OpenOptions{Profile: "m", Mode: contract.Duplex}
	s, err := ten.Open(t.Context(), opts)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.Shutdown(t.Context()); err != nil {
		t.Fatal(err)
	}
	select {
	case <-s.Done():
	default:
		t.Fatal("Shutdown left a registered session behind")
	}
	if _, err := ten.Open(t.Context(), opts); err == nil {
		t.Fatal("opened session after Shutdown")
	}
	if _, err := e.AddTenant(TenantConfig{ID: "next"}); err == nil {
		t.Fatal("added tenant after Shutdown")
	}
}

func TestErrorFrameIsNumbered(t *testing.T) {
	e := New(nil)
	ten, err := e.AddTenant(TenantConfig{ID: "t", Profiles: map[string]Profile{"f": {Driver: "engine-test-failing"}}})
	if err != nil {
		t.Fatal(err)
	}
	s, err := ten.Open(context.Background(), OpenOptions{Profile: "f", Mode: contract.Unary})
	if err != nil {
		t.Fatal(err)
	}
	sub := s.Subscribe(queue.Reliable, 16)
	s.Start()
	var seqs []uint64
	var codecs []string
	for f := range sub.C() {
		seqs = append(seqs, f.Seq)
		codecs = append(codecs, f.Codec)
	}
	if len(seqs) != 2 || codecs[1] != contract.CtlError || seqs[0] != 1 || seqs[1] != 2 {
		t.Fatalf("control frames %v seqs %v, want [ready error] [1 2]", codecs, seqs)
	}
}

func TestThreadNotFound(t *testing.T) {
	e := New(nil)
	ten, _ := e.AddTenant(TenantConfig{ID: "t", Profiles: map[string]Profile{"f": {Driver: "engine-test-failing"}}})
	if _, err := ten.Open(context.Background(), OpenOptions{Profile: "f", Mode: contract.Unary, Thread: "abc"}); !errors.Is(err, contract.ErrThreadNotFound) {
		t.Fatalf("err = %v, want ErrThreadNotFound", err)
	}
}
