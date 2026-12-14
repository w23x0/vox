// Package shortcuts 是全局热键：Linux 上走 xdg-desktop-portal 的 org.freedesktop.portal.GlobalShortcuts。
//
// Wayland 不允许普通程序自己监听全局按键，只能请桌面代劳：程序声明「我有这几个动作」（BindShortcuts），
// 桌面弹一个对话框让用户给每个动作选按键组合（或沿用上次选的），之后用户按下 / 松开时，
// 桌面通过 D-Bus 信号（Activated / Deactivated）告诉程序。按键组合由桌面保管，程序只知道它的文字描述。
//
// 一次绑定的生命周期挂在一个 portal 会话上（CreateSession）：连接断开、会话关闭后信号就不再来，
// 下次启动要重新建会话、重新 BindShortcuts（桌面记得上次的选择，一般不会再弹框，KDE 上已真测）。
//
// 本包不认识 Vox 的动作，只负责和 portal 打交道；动作的意义在桌面核心里定（app/desktop/hotkey.go）。
package shortcuts

import "errors"

// Shortcut 是一个动作及其当前绑定。
type Shortcut struct {
	ID          string `json:"id"`
	Description string `json:"description"` // 给用户看的动作名，桌面在绑定对话框和系统设置里显示它
	// Trigger 是桌面给出的按键组合文字描述（如 "Ctrl+Alt+T"），空 = 还没绑定按键。只读：程序没法直接设。
	Trigger string `json:"trigger"`
}

// Event 是一次按下或松开。
type Event struct {
	ID      string
	Pressed bool // true = 按下（Activated），false = 松开（Deactivated）
}

// ErrUnsupported：当前环境没有 GlobalShortcuts（没有 session D-Bus、没有 portal、portal 不带这个接口，或不是 Linux）。
var ErrUnsupported = errors.New("当前桌面不支持全局热键")

// ErrCancelled：用户在桌面的对话框里点了取消。
var ErrCancelled = errors.New("已取消")
