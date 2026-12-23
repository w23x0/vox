// vox-screen：盖在别的窗口上面的一层透明窗口，里面放一张网页（../page.html）。
//
// 它只管窗口的事：放在最上层、鼠标点得穿、没字幕时收起来。字幕长什么样、怎么动都在网页里。
// 由 voxd 启动，两边用标准输入输出说话：
//
//   进来  第一行是网页的字节数，接着是网页，之后每行一份 JSON，原样交给网页的 show()
//   出去  ready 或 unsupported，之后是用户拖动后的新位置：place 横 纵
//
// Wayland 不让普通窗口自己置顶、自己定位置。桌面的面板和通知走的是 layer-shell 协议，这里也走它。
// KDE、Sway、Hyprland 支持，GNOME 不支持。
#include <gtk/gtk.h>
#include <gio/gunixinputstream.h>
#include <gtk-layer-shell.h>
#include <webkit2/webkit2.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>

static GDataInputStream *input;
static GtkWidget *window;
static WebKitWebView *web;
static gboolean started;
static cairo_rectangle_int_t touch; // 点得到的那一块，宽为 0 时整层都点得穿

static void say(const char *line) {
    puts(line);
    fflush(stdout);
}

static void read_next(void);

static void delivered(GObject *sender, GAsyncResult *result, gpointer user) {
    JSCValue *value = webkit_web_view_call_async_javascript_function_finish(WEBKIT_WEB_VIEW(sender), result, NULL);
    if (!value) {
        fputs("字幕页面出错\n", stderr);
        gtk_main_quit();
        return;
    }
    g_object_unref(value);
    read_next();
}

static void got_line(GObject *sender, GAsyncResult *result, gpointer user) {
    char *line = g_data_input_stream_read_line_finish_utf8(G_DATA_INPUT_STREAM(sender), result, NULL, NULL);
    if (!line) { // voxd 关了管道
        gtk_main_quit();
        return;
    }
    // 内容当参数传，不拼进脚本。网页处理完再读下一份，跟不上时 voxd 只会给最新的。
    GVariantBuilder args;
    g_variant_builder_init(&args, G_VARIANT_TYPE_VARDICT);
    g_variant_builder_add(&args, "{sv}", "view", g_variant_new_take_string(line));
    webkit_web_view_call_async_javascript_function(web, "show(JSON.parse(view))", -1, g_variant_builder_end(&args),
                                                   NULL, NULL, NULL, delivered, NULL);
}

static void read_next(void) {
    g_data_input_stream_read_line_async(input, G_PRIORITY_DEFAULT, NULL, got_line, NULL);
}

// 鼠标事件只落在“输入区域”里，区域外的直接给下面的窗口。
static void apply_touch(void) {
    cairo_region_t *region = touch.width > 0 ? cairo_region_create_rectangle(&touch) : cairo_region_create();
    gtk_widget_input_shape_combine_region(window, region);
    cairo_region_destroy(region);
    gtk_widget_queue_draw(window); // 新区域跟着下一帧才生效
}

// 网页发来的消息都是一行字。
static void from_page(WebKitUserContentManager *manager, WebKitJavascriptResult *result, gpointer user) {
    char *line = jsc_value_to_string(webkit_javascript_result_get_js_value(result));
    cairo_rectangle_int_t r;
    double x, y;
    if (!strcmp(line, "show")) {
        gtk_widget_show_all(window);
        apply_touch();
    } else if (!strcmp(line, "hide")) {
        gtk_widget_hide(window); // 没有字幕时整层撤掉，全屏游戏可以直接输出画面
    } else if (sscanf(line, "touch %d %d %d %d", &r.x, &r.y, &r.width, &r.height) == 4) {
        touch = r;
        apply_touch();
    } else if (sscanf(line, "place %lf %lf", &x, &y) == 2) {
        say(line);
    }
    g_free(line);
}

static void loaded(WebKitWebView *view, WebKitLoadEvent event, gpointer user) {
    if (event != WEBKIT_LOAD_FINISHED || started) return;
    started = TRUE;
    say("ready");
    read_next();
}

// 这张网页不去别处，也不开新窗口。
static gboolean stay(WebKitWebView *view, WebKitPolicyDecision *decision, WebKitPolicyDecisionType type, gpointer user) {
    if (type == WEBKIT_POLICY_DECISION_TYPE_RESPONSE || (type == WEBKIT_POLICY_DECISION_TYPE_NAVIGATION_ACTION && !started))
        return FALSE;
    webkit_policy_decision_ignore(decision);
    return TRUE;
}

static gboolean no_menu(WebKitWebView *view, WebKitContextMenu *menu, GdkEvent *event, WebKitHitTestResult *hit, gpointer user) {
    return TRUE;
}

static void crashed(WebKitWebView *view, WebKitWebProcessTerminationReason reason, gpointer user) {
    fputs("字幕页面意外退出\n", stderr);
    gtk_main_quit();
}

static char *read_page(void) {
    char *line = g_data_input_stream_read_line(input, NULL, NULL, NULL);
    gsize size = line ? g_ascii_strtoull(line, NULL, 10) : 0, got = 0;
    g_free(line);
    if (size == 0 || size > 1 << 20) return NULL;
    char *page = g_malloc0(size + 1);
    if (!g_input_stream_read_all(G_INPUT_STREAM(input), page, size, &got, NULL, NULL) || got != size) {
        g_free(page);
        return NULL;
    }
    return page;
}

int main(int argc, char **argv) {
    gdk_set_allowed_backends("wayland");
    if (!gtk_init_check(&argc, &argv) || !gtk_layer_is_supported()) {
        say("unsupported");
        return 0;
    }
    GInputStream *pipe = g_unix_input_stream_new(0, FALSE);
    input = g_data_input_stream_new(pipe);
    char *page = read_page();
    if (!page) {
        fputs("没有收到字幕页面\n", stderr);
        return 1;
    }

    window = gtk_window_new(GTK_WINDOW_TOPLEVEL);
    GdkVisual *visual = gdk_screen_get_rgba_visual(gtk_widget_get_screen(window));
    if (visual) gtk_widget_set_visual(window, visual);
    gtk_widget_set_app_paintable(window, TRUE);
    // 要在窗口第一次显示之前说明它是 layer-shell 的一层，之后就改不了了。
    // 不指定屏幕，每次重新显示时由桌面放到用户正在用的那块上。
    gtk_layer_init_for_window(GTK_WINDOW(window));
    gtk_layer_set_namespace(GTK_WINDOW(window), "vox-captions");
    gtk_layer_set_layer(GTK_WINDOW(window), GTK_LAYER_SHELL_LAYER_OVERLAY);
    gtk_layer_set_keyboard_mode(GTK_WINDOW(window), GTK_LAYER_SHELL_KEYBOARD_MODE_NONE);
    gtk_layer_set_exclusive_zone(GTK_WINDOW(window), -1);
    for (int edge = 0; edge < GTK_LAYER_SHELL_EDGE_ENTRY_NUMBER; edge++)
        gtk_layer_set_anchor(GTK_WINDOW(window), edge, TRUE);

    WebKitUserContentManager *manager = webkit_user_content_manager_new();
    g_signal_connect(manager, "script-message-received::vox", G_CALLBACK(from_page), NULL);
    webkit_user_content_manager_register_script_message_handler(manager, "vox");
    WebKitWebContext *context = webkit_web_context_new_ephemeral();
    web = WEBKIT_WEB_VIEW(g_object_new(WEBKIT_TYPE_WEB_VIEW, "web-context", context, "user-content-manager", manager, NULL));
    GdkRGBA clear = {0, 0, 0, 0};
    webkit_web_view_set_background_color(web, &clear);
    // 字幕大部分时间不动，用 CPU 画更省：实测内存少约 100 MB，也不碰各家显卡驱动的毛病。
    webkit_settings_set_hardware_acceleration_policy(webkit_web_view_get_settings(web), WEBKIT_HARDWARE_ACCELERATION_POLICY_NEVER);
    webkit_web_context_set_cache_model(context, WEBKIT_CACHE_MODEL_DOCUMENT_VIEWER);
    g_signal_connect(web, "load-changed", G_CALLBACK(loaded), NULL);
    g_signal_connect(web, "decide-policy", G_CALLBACK(stay), NULL);
    g_signal_connect(web, "context-menu", G_CALLBACK(no_menu), NULL);
    g_signal_connect(web, "web-process-terminated", G_CALLBACK(crashed), NULL);
    g_signal_connect(window, "destroy", G_CALLBACK(gtk_main_quit), NULL);
    gtk_container_add(GTK_CONTAINER(window), GTK_WIDGET(web));
    webkit_web_view_load_html(web, page, "about:blank");
    g_free(page);
    gtk_main();
    return 0;
}
