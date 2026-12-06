package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/w23x0/Vox/app/pipeline"
	"github.com/w23x0/Vox/engine"
)

// 字幕流和听的人：启动时建好、重启后读回；加、改名、删；没有听的人时不让开「送给听的人」。
// 配置目录指到临时目录，不碰 ~/.config/vox。
func TestListeners(t *testing.T) {
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	s := &VoxService{eng: engine.New(nil), running: map[pipeline.Kind]*pipeline.Pipeline{}}
	s.loadCaptions()
	if s.caps == nil {
		t.Fatal(s.capsErr)
	}
	if st := s.Listeners(); !st.Sealed || len(st.Listeners) != 0 || st.Error != "" {
		t.Fatalf("初始：%+v", st)
	}
	if _, err := s.delivery(); err == nil || !strings.Contains(err.Error(), "还没有听的人") {
		t.Fatalf("没有听的人：%v", err)
	}
	other, err := selfIdentity() // 拿本机身份当「对方」就够：这里只看名单
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.AddListener("不是机器身份", ""); err == nil {
		t.Fatal("坏的机器身份被接受")
	}
	if _, err := s.AddListener(" "+other.ID()+" ", "小王"); err != nil {
		t.Fatal(err)
	}
	st, err := s.AddListener(other.ID(), "小王的台式机")
	if err != nil || len(st.Listeners) != 1 || st.Listeners[0].Name != "小王的台式机" {
		t.Fatalf("改名：%+v %v", st, err)
	}
	d, err := s.delivery()
	if err != nil || len(d.Listeners) != 1 {
		t.Fatalf("delivery：%+v %v", d, err)
	}
	// 没有模型（没填密钥、没借机器）时复制邀请报原因，不碰剪贴板。
	if err := s.CopyListenerInvite(other.ID()); err == nil {
		t.Fatal("没有租户时复制邀请应报错")
	}
	if err := s.CopyListenerInvite("nobody"); err == nil {
		t.Fatal("名单外的人")
	}
	s.closeCaptions()

	// 重启读回。
	s2 := &VoxService{}
	s2.loadCaptions()
	defer s2.closeCaptions()
	if st := s2.Listeners(); len(st.Listeners) != 1 {
		t.Fatalf("重启后：%+v", st)
	}
	if st, err := s2.RemoveListener(other.ID()); err != nil || len(st.Listeners) != 0 {
		t.Fatalf("删除：%+v %v", st, err)
	}
	dir, _ := os.UserConfigDir()
	if fi, err := os.Stat(filepath.Join(dir, "vox", "app-captions.json")); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("存盘：%v %v", fi, err)
	}
}

// 字幕流开不起来（文件损坏）时只记原因，各方法报错而不是 panic。
func TestListenersBroken(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)
	if err := os.MkdirAll(filepath.Join(dir, "vox"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "vox", "app-captions.json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	s := &VoxService{}
	s.loadCaptions()
	if s.caps != nil || s.Listeners().Error == "" {
		t.Fatalf("损坏的文件应报错：%+v", s.Listeners())
	}
	if _, err := s.AddListener("x", ""); err == nil {
		t.Fatal("流不可用时加听的人应报错")
	}
	if _, err := s.delivery(); err == nil {
		t.Fatal("流不可用时 delivery 应报错")
	}
}
