package main

import (
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// 白名单存在后端文件里（0600），重开后还在；格式不对的身份、重复的、本机自己都拒绝。
func TestAllowList(t *testing.T) {
	path := filepath.Join(t.TempDir(), "vox", "app-api.json")
	s := &VoxService{}
	s.api.path = path
	s.api.machineID = base64.RawURLEncoding.EncodeToString(make([]byte, 32))
	other := base64.RawURLEncoding.EncodeToString([]byte(strings.Repeat("x", 32)))

	if _, err := s.AddAllowedMachine("not-an-id", "笔记本"); err == nil {
		t.Fatal("格式不对的身份应被拒绝")
	}
	if _, err := s.AddAllowedMachine(s.api.machineID, "我自己"); err == nil {
		t.Fatal("本机身份不该进名单")
	}
	if _, err := s.AddAllowedMachine(other, ""); err == nil {
		t.Fatal("没起名字应被拒绝")
	}
	st, err := s.AddAllowedMachine(other, "笔记本")
	if err != nil || len(st.Allow) != 1 || st.Enforced {
		t.Fatalf("加入后应有一台、且标明还没生效：%+v %v", st, err)
	}
	if _, err := s.AddAllowedMachine(other, "又一次"); err == nil {
		t.Fatal("重复加入应被拒绝")
	}
	if fi, err := os.Stat(path); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("设置文件应为 0600：%v %v", fi.Mode(), err)
	}
	f, err := loadAPIFile(path)
	if err != nil || len(f.Allow) != 1 || f.Allow[0].Name != "笔记本" || f.Disabled {
		t.Fatalf("重新读出：%+v %v", f, err)
	}
	if st, err := s.RemoveAllowedMachine(other); err != nil || len(st.Allow) != 0 {
		t.Fatalf("删除后应为空：%+v %v", st, err)
	}
}
