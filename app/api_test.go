package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/w23x0/Vox/app/nodeentry"
	"github.com/w23x0/Vox/stream"
)

// 名单和签出的凭证经 App 存进设置文件（0600），和本机接口的开关在同一个文件里互不覆盖；重开后还在。
func TestNodeSettingsPersist(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "vox", "app-api.json")
	owner, _ := stream.NewIdentity()
	friend, _ := stream.NewIdentity()

	s := &VoxService{}
	s.api.path = path
	s.api.cfg.Disabled = true // 本机接口关着：改名单不能把它打开
	s.api.node = nodeentry.New(nodeentry.Options{
		Identity: owner, Revocations: filepath.Join(dir, "revoked"),
		Tenant: s.currentTenant, Save: s.api.saveNode, Addr: "127.0.0.1:0",
	})
	t.Cleanup(s.api.node.Close)

	st, err := s.AddAllowedMachine("  "+friend.ID()+" ", " 笔记本 ")
	if err != nil || len(st.Node.Machines) != 1 || st.Node.Machines[0].Name != "笔记本" || !st.Node.Machines[0].HasToken {
		t.Fatalf("add: %+v %v", st.Node, err)
	}
	if st, err = s.SetNodeOpen(true); err != nil || !st.Node.Listening {
		t.Fatalf("open: %+v %v", st.Node, err)
	}
	if fi, err := os.Stat(path); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("设置文件应为 0600：%v %v", fi, err)
	}
	f, err := loadAPIFile(path)
	if err != nil || !f.Disabled || !f.Open || len(f.Allow) != 1 || f.Allow[0].Token == "" {
		t.Fatalf("重新读出：%+v %v", f, err)
	}
	if s.machineName(friend.ID()) != "笔记本" {
		t.Fatal("面板应显示名单里的名字")
	}
	// 没填密钥时别的机器连进来：明确告诉对方没有可用的模型，而不是崩。
	if _, err := s.currentTenant(); err == nil {
		t.Fatal("没有租户时应报错")
	}
	if st, err := s.RemoveAllowedMachine(friend.ID()); err != nil || len(st.Node.Machines) != 0 {
		t.Fatalf("remove: %+v %v", st.Node, err)
	}
	if b, err := os.ReadFile(filepath.Join(dir, "revoked")); err != nil || len(b) == 0 {
		t.Fatalf("移出名单应写撤销名单：%q %v", b, err)
	}
}
