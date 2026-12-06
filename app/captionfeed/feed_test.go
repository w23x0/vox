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

// 仓库里的样例录制都能读。
func TestLoadSamples(t *testing.T) {
	for _, name := range []string{"game-night.jsonl", "revise-night.jsonl"} {
		s, err := Load(filepath.Join("..", "recordings", "samples", name))
		if err != nil {
			t.Fatalf("%s：%v", name, err)
		}
		if len(s) < 100 {
			t.Fatalf("%s 只读到 %d 条", name, len(s))
		}
		for i := 1; i < len(s); i++ {
			if s[i].T < s[i-1].T {
				t.Fatalf("%s 第 %d 条时间倒退", name, i)
			}
		}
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
