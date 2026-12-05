//go:build !(linux && gtk3 && cgo)

package main

import (
	"errors"
	"unsafe"
)

// 非 Linux（或不是 GTK3 构建）没有 layer-shell：探测恒为"不支持"，界面里开关置灰，悬浮窗永远不会被创建。

const (
	layerOK         = 0
	layerNotWayland = 1
	layerNoProtocol = 2
	layerNoPlatform = 3
)

func layerProbe() int { return layerNoPlatform }

func layerAttach(unsafe.Pointer) error { return errors.New("当前平台不支持悬浮字幕") }
