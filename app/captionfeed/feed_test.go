package captionfeed

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/w23x0/Vox/contract"
)

// 录下来的文件能原样读回（-replay 靠它）。
func TestRecordLoad(t *testing.T) {
	p := filepath.Join(t.TempDir(), "r.jsonl")
	r, err := Create(p, Header{Note: "test"})
	if err != nil {
		t.Fatal(err)
	}
	r.Record("listen", contract.Caption{Role: "source", ID: "a", Text: "Hey", Final: false})
	r.Record("listen", contract.Caption{Role: "target", ID: "b", Ref: "a", Text: "嘿", Final: true})
	if err := r.Close(); err != nil {
		t.Fatal(err)
	}
	got, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].Text != "Hey" || got[1].Ref != "a" || !got[1].Final || got[1].Stream != "listen" {
		t.Fatalf("读回不对：%+v", got)
	}
}

func TestLoadRejects(t *testing.T) {
	dir := t.TempDir()
	newer := filepath.Join(dir, "newer.jsonl")
	os.WriteFile(newer, []byte(`{"vox":"captions","v":99,"start":"2026-12-06T00:00:00Z"}`+"\n"), 0o644)
	if _, err := Load(newer); err == nil {
		t.Fatal("更新的格式版本应报错")
	}
	bad := filepath.Join(dir, "bad.jsonl")
	os.WriteFile(bad, []byte(`{"vox":"captions","v":1}`+"\n"+`{not json`+"\n"), 0o644)
	if _, err := Load(bad); err == nil {
		t.Fatal("坏行应报错")
	}
}
