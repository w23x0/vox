//go:build !(linux && gtk3 && cgo)

package main

import "unsafe"

// 别的平台没有 Wayland 激活令牌这回事：什么都不做，调用方照常用 Focus。
func presentWithToken(unsafe.Pointer, string) {}
