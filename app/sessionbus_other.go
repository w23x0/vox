//go:build !linux

package main

// 别的平台的单实例锁不走 D-Bus。
func sessionBusError() error { return nil }
