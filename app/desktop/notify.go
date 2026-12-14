package desktop

import (
	"context"
	"sync"
	"time"

	"github.com/godbus/dbus/v5"
)

// 桌面通知（org.freedesktop.Notifications）：窗口关着时语音输入失败，用它告诉用户。
// 尽力而为：没有会话总线或通知服务时什么也不做。同一时刻只留一条（新的替换旧的）。
type notifier struct {
	mu   sync.Mutex
	conn *dbus.Conn
	last uint32
}

func (n *notifier) send(summary, body string) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.conn == nil {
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
			return
		}
		n.conn = conn
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	var id uint32
	err := n.conn.Object("org.freedesktop.Notifications", "/org/freedesktop/Notifications").CallWithContext(ctx,
		"org.freedesktop.Notifications.Notify", 0, "Vox", n.last, "audio-input-microphone", summary, body,
		[]string{}, map[string]dbus.Variant{}, int32(8000)).Store(&id)
	if err == nil {
		n.last = id
	}
}

func (n *notifier) close() {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.conn != nil {
		n.conn.Close()
		n.conn = nil
	}
}
