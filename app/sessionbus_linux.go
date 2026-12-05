//go:build linux

package main

import "github.com/godbus/dbus/v5"

// sessionBusError 试连一次 session D-Bus，连不上返回原因。
//
// Wails 在 Linux 上用 session D-Bus 实现单实例锁（占一个总线名），连不上时直接 FATAL 退出
// （典型报错是 dbus-launch not found：没有 DBUS_SESSION_BUS_ADDRESS、也没有 $XDG_RUNTIME_DIR/bus）。
// 这种环境（最小化容器、精简的窗口管理器会话）里我们宁可不要单实例锁，也要让 App 起得来。
func sessionBusError() error {
	c, err := dbus.ConnectSessionBus()
	if err != nil {
		return err
	}
	return c.Close()
}
