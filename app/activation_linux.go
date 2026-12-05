//go:build linux && gtk3 && cgo

package main

// 第二次启动时把已有窗口叫到前面。
//
// Wayland 不允许程序自己抢焦点：要激活一个窗口，得出示一张激活令牌（xdg-activation-v1 协议），
// 令牌由合成器发给"用户刚刚操作过的那个程序"——比如用户在启动器里点了图标，启动器申请令牌，
// 再通过环境变量 XDG_ACTIVATION_TOKEN 交给被启动的程序。X11 下对应的是 DESKTOP_STARTUP_ID
// （启动通知协议，里面带着用户点击的时间戳，窗口管理器据此判断该不该给焦点）。
//
// 被启动的是第二个实例，令牌在它手里，而要激活的是首实例的窗口。所以第二个实例把令牌随单实例消息
// 一起交给首实例，首实例用 gtk_window_set_startup_id 把令牌交给 GTK，再 present：GTK 在 Wayland 上
// 拿它去调 xdg_activation_v1.activate，在 X11 上用里面的时间戳设置用户时间。
// 没有令牌时只能裸 present，Wayland 合成器多半会拒绝（只会让任务栏图标闪一下）。

/*
#cgo pkg-config: gtk+-3.0
#include <stdlib.h>
#include <gtk/gtk.h>

static void vox_present_with_startup_id(GtkWindow *w, const char *id) {
	gtk_window_set_startup_id(w, id);
	gtk_window_present(w);
}
*/
import "C"

import "unsafe"

// presentWithToken 用激活令牌把窗口叫到前面。必须在 GTK 主线程调用。
func presentWithToken(win unsafe.Pointer, token string) {
	cs := C.CString(token)
	defer C.free(unsafe.Pointer(cs))
	C.vox_present_with_startup_id((*C.GtkWindow)(win), cs)
}
