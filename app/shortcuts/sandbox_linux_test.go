package shortcuts

// 和真 KDE portal 联调（xdg-desktop-portal + xdg-desktop-portal-kde + 无头 KWin 里的 kglobalaccel）。
// 只在 sandbox_kde.sh 搭的沙盒里跑（VOX_PORTAL_SANDBOX=kde）：私有 session bus、tmpfs 的 HOME 和
// XDG_RUNTIME_DIR，碰不到用户的桌面、session bus 和 PipeWire。
//
// 真测的：app id 注册（要有 .desktop）、CreateSession、BindShortcuts、ListShortcuts、ConfigureShortcuts 调用、
// 桌面记住按键后再次 Bind 不弹框直接返回、kglobalaccel 触发后收到 Activated。
// 绕过的：第一次 Bind 时 KDE 弹出的选键对话框无人操作（无头环境没法点），改用 kglobalaccel 的 D-Bus 接口
// setForeignShortcut 直接把按键写进桌面——等同于用户在对话框里选好了键。按键本身也不是真按的：
// 用 kglobalaccel 组件的 invokeShortcut 模拟触发（它只发按下，不发松开，所以 Deactivated 没测到）。

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/godbus/dbus/v5"
)

func TestKDESandbox(t *testing.T) {
	if os.Getenv("VOX_PORTAL_SANDBOX") != "kde" {
		t.Skip("只在 sandbox_kde.sh 搭的沙盒里跑")
	}
	const app = "io.github.w23x0.vox"
	actions := []Shortcut{{ID: "toggle-listen", Description: "开始 / 停止「程序声音」"}, {ID: "toggle-overlay", Description: "显示 / 隐藏悬浮字幕"}}

	// 还没有 .desktop：portal 拒绝 app id。补上文件、重连后应能报上（App 启用热键时就是这么做的，见 app/hotkeys.go）。
	p, err := Open(Options{AppID: app})
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Registered(); err == nil {
		t.Fatal("没有 .desktop 时 app id 不该报得上")
	} else {
		t.Logf("没有 .desktop：%v", err)
	}
	p.Close()
	dir := os.Getenv("HOME") + "/.local/share/applications"
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dir+"/"+app+".desktop", []byte("[Desktop Entry]\nType=Application\nName=Vox\nExec=/bin/true\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	// 第一次绑定：桌面不认识这些动作，会弹选键对话框，Bind 一直等。无人操作，3 秒后放弃。
	p, err = Open(Options{AppID: app})
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Registered(); err != nil {
		t.Fatalf("补上 .desktop 重连后 app id 仍没报上：%v", err)
	}
	t.Logf("GlobalShortcuts 版本 %d", p.Version())
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	_, err = p.Bind(ctx, actions, "")
	cancel()
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("第一次 Bind 应等对话框直到超时，实际 %v", err)
	}
	t.Log("第一次 Bind：等待选键对话框（预期），超时放弃")
	p.Close()

	// 绕过对话框：经 kglobalaccel 把按键写进桌面（Meta+Ctrl+L / Meta+Ctrl+O）。
	conn, err := dbus.ConnectSessionBus()
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	kga := conn.Object("org.kde.kglobalaccel", "/kglobalaccel")
	const meta, ctrl = 0x10000000, 0x04000000
	for id, key := range map[string]int32{"toggle-listen": 'L', "toggle-overlay": 'O'} {
		if err := kga.Call("org.kde.KGlobalAccel.setForeignShortcut", 0, []string{app, id, "Vox", id}, []int32{meta | ctrl | key}).Err; err != nil {
			t.Fatalf("setForeignShortcut %s：%v", id, err)
		}
	}

	// 第二次（新连接、新会话，等同于 App 重启）：桌面已有按键，Bind 应直接返回、不弹框。
	events := make(chan Event, 4)
	changed := make(chan []Shortcut, 4)
	p, err = Open(Options{AppID: app, OnEvent: func(e Event) { events <- e }, OnChanged: func(l []Shortcut) { changed <- l }})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	ctx, cancel = context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	got, err := p.Bind(ctx, actions, "")
	if err != nil {
		t.Fatalf("第二次 Bind 应直接返回：%v", err)
	}
	t.Logf("第二次 Bind：%+v", got)
	trig := map[string]string{}
	for _, s := range got {
		trig[s.ID] = s.Trigger
	}
	if trig["toggle-listen"] != "Meta+Ctrl+L" || trig["toggle-overlay"] != "Meta+Ctrl+O" {
		t.Fatalf("按键不对：%+v", got)
	}
	if l, err := p.List(ctx); err != nil || len(l) != 2 {
		t.Fatalf("List：%+v %v", l, err)
	}

	// 模拟按键：kglobalaccel 组件的 invokeShortcut。
	comp := conn.Object("org.kde.kglobalaccel", "/component/io_github_w23x0_vox")
	if err := comp.Call("org.kde.kglobalaccel.Component.invokeShortcut", 0, "toggle-overlay").Err; err != nil {
		t.Fatalf("invokeShortcut：%v", err)
	}
	select {
	case e := <-events:
		if e != (Event{ID: "toggle-overlay", Pressed: true}) {
			t.Fatalf("事件不对：%+v", e)
		}
		t.Logf("收到 Activated：%+v", e)
	case <-time.After(3 * time.Second):
		t.Fatal("没收到 Activated")
	}

	// 改键对话框：只验证调用被接受（对话框同样无人操作）。
	if err := p.Configure(ctx, "", ""); err != nil {
		t.Fatalf("ConfigureShortcuts：%v", err)
	}
	t.Log("ConfigureShortcuts 调用成功")

	// 桌面那边改键（模拟用户在系统设置里改）→ ShortcutsChanged。
	if err := kga.Call("org.kde.KGlobalAccel.setForeignShortcut", 0, []string{app, "toggle-listen", "Vox", "toggle-listen"}, []int32{meta | ctrl | 'K'}).Err; err != nil {
		t.Fatal(err)
	}
	select {
	case l := <-changed:
		t.Logf("收到 ShortcutsChanged：%+v", l)
	case <-time.After(3 * time.Second):
		t.Fatal("改键后没收到 ShortcutsChanged")
	}
}
