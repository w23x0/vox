package desktop

import (
	"context"

	"github.com/godbus/dbus/v5"
)

// 托盘在 Linux 上走 StatusNotifierItem：面板（KDE、各 waybar / 桌面扩展）在会话总线上注册
// org.kde.StatusNotifierWatcher，应用向它登记图标。没有这个服务（例如没装扩展的 GNOME）就没有托盘，
// 图标登记不上，外壳要改成「关窗即退出」。面板可能比 Vox 晚起（登录自启时常见），所以一直盯着它。

const (
	watcherName  = "org.kde.StatusNotifierWatcher"
	watcherPath  = "/StatusNotifierWatcher"
	hostProperty = watcherName + ".IsStatusNotifierHostRegistered"
)

func watchTray(ctx context.Context, set func(bool)) {
	conn, err := dbus.SessionBusPrivate()
	if err == nil {
		if err = conn.Auth(nil); err == nil {
			err = conn.Hello()
		}
	}
	if err != nil {
		if conn != nil {
			conn.Close()
		}
		set(false)
		return
	}
	check := func() {
		var owner string
		if conn.BusObject().Call("org.freedesktop.DBus.GetNameOwner", 0, watcherName).Store(&owner) != nil {
			set(false)
			return
		}
		// 有 watcher 但没有面板（host）时图标也显示不出来；读不到这个属性的实现按有面板算。
		v, err := conn.Object(watcherName, watcherPath).GetProperty(hostProperty)
		if host, ok := v.Value().(bool); err == nil && ok && !host {
			set(false)
			return
		}
		set(true)
	}
	conn.AddMatchSignal(dbus.WithMatchSender("org.freedesktop.DBus"), dbus.WithMatchMember("NameOwnerChanged"), dbus.WithMatchArg(0, watcherName))
	conn.AddMatchSignal(dbus.WithMatchInterface(watcherName))
	signals := make(chan *dbus.Signal, 8)
	conn.Signal(signals)
	check()
	go func() {
		defer conn.Close()
		for {
			select {
			case <-ctx.Done():
				return
			case _, ok := <-signals:
				if !ok {
					set(false)
					return
				}
				check()
			}
		}
	}()
}

// 托盘菜单里语音输入的四项（两套外壳用同样的文字和启用规则）。
const (
	TrayStart  = "开始录音"
	TrayStop   = "结束并识别"
	TrayCancel = "取消录音和识别"
	TrayRetry  = "重新识别上一段"
)

// TrayMenu 是托盘菜单里这几项现在能不能点。
type TrayMenu struct{ Start, Stop, Cancel, Retry bool }

// TrayMenuFor 按语音输入状态决定托盘菜单：没在录时能开始；在录时能结束；录音或识别中都能取消；
// 空闲且有保留的录音时能重新识别（和界面上的按钮同一条规则，结果只复制不粘贴）。
func TrayMenuFor(st DictationStatus) TrayMenu {
	return TrayMenu{Start: st.State != "recording", Stop: st.State == "recording", Cancel: st.State != "idle", Retry: st.Retryable}
}
