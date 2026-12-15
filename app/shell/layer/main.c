// 两套外壳共用的只读悬浮层。stdin 的首行是单个页面的资源，之后每行是它的最新画面。
// 不加载桌面运行时，没有桌面 API、网络监听、磁盘缓存或输入焦点。
#include <gtk/gtk.h>
#include <gio/gunixinputstream.h>
#include <webkit2/webkit2.h>
#include <gdk/gdkwayland.h>
#include <gdk/gdkx.h>
#ifdef HAVE_LAYER_SHELL
#include <gtk-layer-shell.h>
#endif
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include "frame.h"

static GDataInputStream *input;
static WebKitWebView *web;
static gboolean started;

static void read_next(void);

static void delivered(GObject *sender, GAsyncResult *result, gpointer user) {
    JSCValue *value = webkit_web_view_call_async_javascript_function_finish(
        WEBKIT_WEB_VIEW(sender), result, NULL);
    if (!value) {
        gtk_main_quit();
        return;
    }
    g_object_unref(value);
    read_next();
}

static void got_line(GObject *sender, GAsyncResult *result, gpointer user) {
    char *line = g_data_input_stream_read_line_finish_utf8(G_DATA_INPUT_STREAM(sender), result, NULL, NULL);
    if (!line) {
        gtk_main_quit();
        return;
    }
    // 数据用参数传递，绝不拼入可执行脚本。等待绘制完成后再读下一份。
    GVariantBuilder args;
    g_variant_builder_init(&args, G_VARIANT_TYPE_VARDICT);
    g_variant_builder_add(&args, "{sv}", "packet", g_variant_new_take_string(line));
    webkit_web_view_call_async_javascript_function(web, "window.voxLayer(JSON.parse(packet))", -1,
        g_variant_builder_end(&args), NULL, NULL, NULL, delivered, NULL);
}

static void read_next(void) {
    g_data_input_stream_read_line_async(input, G_PRIORITY_DEFAULT, NULL, got_line, NULL);
}

static void loaded(WebKitWebView *view, WebKitLoadEvent event, gpointer user) {
    if (event != WEBKIT_LOAD_FINISHED || started) return;
    started = TRUE;
    puts("ready");
    fflush(stdout);
    read_next();
}

static gboolean policy(WebKitWebView *view, WebKitPolicyDecision *decision,
                       WebKitPolicyDecisionType type, gpointer user) {
    if (type == WEBKIT_POLICY_DECISION_TYPE_NEW_WINDOW_ACTION ||
        (type == WEBKIT_POLICY_DECISION_TYPE_NAVIGATION_ACTION && started)) {
        webkit_policy_decision_ignore(decision);
        return TRUE;
    }
    return FALSE;
}

static gboolean deny(WebKitWebView *view, WebKitPermissionRequest *request, gpointer user) {
    webkit_permission_request_deny(request);
    return TRUE;
}

static void passthrough(GtkWidget *widget, gpointer user) {
    GdkWindow *window = gtk_widget_get_window(widget);
    if (!window) return;
    cairo_region_t *empty = cairo_region_create();
    gtk_widget_input_shape_combine_region(widget, empty);
    gdk_window_set_pass_through(window, TRUE);
    cairo_region_destroy(empty);
}

static void resized(GtkWidget *widget, GtkAllocation *allocation, gpointer user) {
    passthrough(widget, NULL);
}

static int unsupported(void) {
    puts("unsupported");
    return 2;
}

int main(int argc, char **argv) {
    if (argc != 5 || !gtk_init_check(&argc, &argv)) return unsupported();
    gboolean top = !strcmp(argv[1], "top");
    int offset = atoi(argv[2]), width = atoi(argv[3]), height = atoi(argv[4]);
    GdkDisplay *display = gdk_display_get_default();
    GdkMonitor *monitor = gdk_display_get_primary_monitor(display);
    if (!monitor) monitor = gdk_display_get_monitor(display, 0);
    if (!monitor) return unsupported();
    GdkRectangle bounds;
    gdk_monitor_get_geometry(monitor, &bounds);
    width = CLAMP(width, 1, bounds.width);
    height = CLAMP(height, 1, bounds.height);
    offset = CLAMP(offset, 0, bounds.height - height);

    GtkWidget *widget = gtk_window_new(GTK_WINDOW_TOPLEVEL);
    GtkWindow *window = GTK_WINDOW(widget);
    GdkScreen *screen = gtk_widget_get_screen(widget);
    GdkVisual *visual = gdk_screen_get_rgba_visual(screen);
    if (!visual) return unsupported();
    gtk_widget_set_visual(widget, visual);
    gtk_widget_set_app_paintable(widget, TRUE);
    gtk_window_set_decorated(window, FALSE);
    gtk_window_set_focus_on_map(window, FALSE);
    gtk_window_set_accept_focus(window, FALSE);
    gtk_window_set_skip_taskbar_hint(window, TRUE);
    gtk_window_set_skip_pager_hint(window, TRUE);
    gtk_window_set_title(window, "Vox");
    gtk_window_set_resizable(window, FALSE);
    gtk_window_set_default_size(window, width, height);

    if (GDK_IS_WAYLAND_DISPLAY(display)) {
#ifdef HAVE_LAYER_SHELL
        if (!gtk_layer_is_supported()) return unsupported();
        gtk_layer_init_for_window(window);
        gtk_layer_set_namespace(window, "vox");
        gtk_layer_set_monitor(window, monitor);
        gtk_layer_set_layer(window, GTK_LAYER_SHELL_LAYER_OVERLAY);
        gtk_layer_set_keyboard_mode(window, GTK_LAYER_SHELL_KEYBOARD_MODE_NONE);
        gtk_layer_set_exclusive_zone(window, -1);
        GtkLayerShellEdge edge = top ? GTK_LAYER_SHELL_EDGE_TOP : GTK_LAYER_SHELL_EDGE_BOTTOM;
        gtk_layer_set_anchor(window, edge, TRUE);
        gtk_layer_set_margin(window, edge, offset);
#else
        return unsupported();
#endif
    } else if (GDK_IS_X11_DISPLAY(display) && gdk_screen_is_composited(screen) &&
               gdk_display_supports_input_shapes(display)) {
        gtk_window_set_type_hint(window, GDK_WINDOW_TYPE_HINT_NOTIFICATION);
        gtk_window_set_keep_above(window, TRUE);
        gtk_window_stick(window);
        gtk_window_move(window, bounds.x + (bounds.width - width) / 2,
                        bounds.y + (top ? offset : bounds.height - height - offset));
    } else {
        return unsupported();
    }

    WebKitWebContext *context = webkit_web_context_new_ephemeral();
    web = WEBKIT_WEB_VIEW(webkit_web_view_new_with_context(context));
    g_object_unref(context);
    WebKitSettings *settings = webkit_web_view_get_settings(web);
    webkit_settings_set_enable_webrtc(settings, FALSE);
    webkit_settings_set_enable_media_stream(settings, FALSE);
    webkit_settings_set_enable_write_console_messages_to_stdout(settings, FALSE);
    webkit_settings_set_javascript_can_open_windows_automatically(settings, FALSE);
    webkit_settings_set_enable_html5_local_storage(settings, FALSE);
    GdkRGBA clear = {0, 0, 0, 0};
    webkit_web_view_set_background_color(web, &clear);
    webkit_web_view_set_is_muted(web, TRUE);
    gtk_widget_set_size_request(GTK_WIDGET(web), width, height);
    gtk_widget_set_can_focus(GTK_WIDGET(web), FALSE);
    gtk_container_add(GTK_CONTAINER(widget), GTK_WIDGET(web));
    g_signal_connect(widget, "destroy", G_CALLBACK(gtk_main_quit), NULL);
    g_signal_connect(widget, "realize", G_CALLBACK(passthrough), NULL);
    g_signal_connect(widget, "map", G_CALLBACK(passthrough), NULL);
    g_signal_connect(widget, "size-allocate", G_CALLBACK(resized), NULL);
    g_signal_connect(web, "decide-policy", G_CALLBACK(policy), NULL);
    g_signal_connect(web, "permission-request", G_CALLBACK(deny), NULL);
    g_signal_connect(web, "load-changed", G_CALLBACK(loaded), NULL);
    g_signal_connect(web, "web-process-terminated", G_CALLBACK(gtk_main_quit), NULL);
    GInputStream *pipe = g_unix_input_stream_new(0, FALSE);
    input = g_data_input_stream_new(pipe);
    g_object_unref(pipe);
    char *html = g_strndup((const char *)frame_html, frame_html_len);
    webkit_web_view_load_html(web, html, "about:blank");
    g_free(html);
    gtk_widget_show_all(widget);
    gtk_main();
    g_object_unref(input);
    return 0;
}
