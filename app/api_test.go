package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/w23x0/Vox/app/pairing"
	"github.com/w23x0/Vox/stream"
)

// 熟人名单经 App 存进设置文件（0600），和本机接口的开关在同一个文件里互不覆盖；重开后还在。
func TestPairingSettingsPersist(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "vox", "app-api.json")
	owner, _ := stream.NewIdentity()
	friendID, _ := stream.NewIdentity()
	friend := pairing.New(pairing.Options{Identity: friendID, Name: "笔记本"})
	code, err := friend.Code()
	if err != nil {
		t.Fatal(err)
	}

	s := &VoxService{}
	s.api.path = path
	s.api.cfg.Disabled = true // 本机接口关着：改名单不能把它打开
	s.api.pair = s.newPairing(owner, filepath.Join(dir, "revoked"), pairing.Settings{}, s.api.savePairing)
	t.Cleanup(s.api.pair.Close)

	if _, err := s.api.pair.Add(code, ""); err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(path); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("设置文件应为 0600：%v %v", fi, err)
	}
	f, err := loadAPIFile(path)
	if err != nil || !f.Disabled || len(f.Friends) != 1 || f.Friends[0].Name != "笔记本" || f.Friends[0].Invite == "" {
		t.Fatalf("重新读出：%+v %v", f, err)
	}
}
