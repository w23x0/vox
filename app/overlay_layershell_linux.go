//go:build linux && gtk3 && cgo

package main

// 悬浮字幕窗的 Linux 部分：用 gtk-layer-shell（GTK3 版）把 Wails 的 GtkWindow 变成 layer-shell 表面。
//
// layer-shell 是什么：wlr-layer-shell-unstable-v1 是 Wayland 的一个扩展协议，让客户端声明
// "我是桌面的一层"（背景 / 底部 / 顶部 / overlay），由合成器按锚点和边距摆放，而不是当普通窗口管理。
// 面板、通知、屏幕键盘都靠它。普通 Wayland 窗口不能自己定位、不能指定置顶，所以悬浮字幕必须走这个协议。
// KDE Plasma（KWin）、Sway、Hyprland、labwc 等实现了它；GNOME 的 Mutter 没有实现。
//
// 为什么必须在 map（第一次显示）之前初始化：Wayland 上一个 wl_surface 的"角色"（xdg_toplevel 还是
// layer_surface）在它第一次被赋予角色时就定死了，之后不能更改。GTK 在 realize 时给窗口建 wl_surface，
// map 时赋予角色；gtk_layer_init_for_window 要赶在这之前告诉 GTK"别建 xdg_toplevel，建 layer_surface"。
// 所以悬浮窗以 Hidden 创建（未 realize），在这里初始化后再 Show。

/*
#cgo pkg-config: gtk-layer-shell-0 gtk+-3.0
#include <gtk/gtk.h>
#include <gdk/gdkwayland.h>
#include <gtk-layer-shell.h>

// 返回值与 Go 侧 layerOK 等常量一一对应。
static int vox_layer_probe(void) {
	GdkDisplay *d = gdk_display_get_default();
	if (d == NULL || !GDK_IS_WAYLAND_DISPLAY(d)) return 1;  // X11（含 Wayland 桌面下被强制走 X11 后端）
	if (!gtk_layer_is_supported()) return 2;                   // Wayland，但合成器没有 wlr-layer-shell（如 GNOME）
	return 0;
}

static int vox_layer_attach(GtkWindow *w) {
	if (gtk_widget_get_realized(GTK_WIDGET(w))) return 1; // 已经 realize 就来不及了（见文件头注释）
	gtk_layer_init_for_window(w);
	gtk_layer_set_namespace(w, "vox-captions");
	gtk_layer_set_layer(w, GTK_LAYER_SHELL_LAYER_OVERLAY);           // 最上层：盖得住全屏窗口
	gtk_layer_set_keyboard_mode(w, GTK_LAYER_SHELL_KEYBOARD_MODE_NONE); // 永不接收键盘焦点
	// 独占区为 0：不把其他窗口挤开，但会避让面板等设置了正独占区的表面（字幕不会压在任务栏上）。
	gtk_layer_set_exclusive_zone(w, 0);
	// 四边都锚定：铺满默认输出的可用区域。字幕块在页面里按样式排，没字的地方完全透明。
	gtk_layer_set_anchor(w, GTK_LAYER_SHELL_EDGE_LEFT, TRUE);
	gtk_layer_set_anchor(w, GTK_LAYER_SHELL_EDGE_RIGHT, TRUE);
	gtk_layer_set_anchor(w, GTK_LAYER_SHELL_EDGE_TOP, TRUE);
	gtk_layer_set_anchor(w, GTK_LAYER_SHELL_EDGE_BOTTOM, TRUE);
	// 输入区域设为空区域：Wayland 上 wl_surface 的 input region 为空时，所有指针/触摸事件都落到下面的窗口，
	// 即"鼠标点穿"。GTK 会在 realize 后把它设到 wl_surface 上，尺寸变化时也会重新应用。
	cairo_region_t *empty = cairo_region_create();
	gtk_widget_input_shape_combine_region(GTK_WIDGET(w), empty);
	cairo_region_destroy(empty);
	return 0;
}
*/
import "C"

import (
	"errors"
	"unsafe"
)

const (
	layerOK         = 0
	layerNotWayland = 1
	layerNoProtocol = 2
)

// layerProbe 探测当前显示后端与合成器能力。必须在 GTK 主线程调用。
func layerProbe() int { return int(C.vox_layer_probe()) }

// layerAttach 在窗口 realize 之前把它初始化为 overlay 层的 layer-shell 表面。必须在 GTK 主线程调用。
func layerAttach(win unsafe.Pointer) error {
	if C.vox_layer_attach((*C.GtkWindow)(win)) != 0 {
		return errors.New("悬浮窗在初始化 layer-shell 之前就已显示，无法设为悬浮层")
	}
	return nil
}
