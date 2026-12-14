// Command sni 是隔离测试用的假托盘面板，只在私有会话总线里跑（见 ../sandbox.sh），不对真实桌面用。
//
//	sni watch          充当 org.kde.StatusNotifierWatcher（相当于有托盘的面板），每登记一个图标打印一行 "registered <服务> <路径>"
//	sni click <菜单项>   找到已登记的图标，经 com.canonical.dbusmenu 点它菜单里文字为 <菜单项> 的一项（像真面板一样，灰掉的项点不了：报错退出）
//	sni enabled <菜单项> 打印这一项现在能不能点（true / false）
//	sni tooltip         打印已登记图标的提示文字（StatusNotifierItem 的 ToolTip，标题和正文）
//
// 外壳是真的向它登记图标、真的导出菜单，所以「托盘注册」「托盘打开 / 退出」都是走真实的 D-Bus 调用。
package main

import (
	"fmt"
	"os"
	"strings"
	"sync"

	"github.com/godbus/dbus/v5"
	"github.com/godbus/dbus/v5/prop"
)

const (
	watcherName = "org.kde.StatusNotifierWatcher"
	watcherPath = "/StatusNotifierWatcher"
)

func main() {
	if len(os.Args) < 2 {
		fail("用法：sni watch | sni click <菜单项>")
	}
	conn, err := dbus.ConnectSessionBus()
	if err != nil {
		fail(err)
	}
	switch os.Args[1] {
	case "watch":
		watch(conn)
	case "tooltip":
		tooltip(conn)
	case "click", "enabled":
		if len(os.Args) != 3 {
			fail("用法：sni click|enabled <菜单项>")
		}
		click(conn, os.Args[2], os.Args[1] == "enabled")
	default:
		fail("未知子命令 " + os.Args[1])
	}
}

func fail(v any) {
	fmt.Fprintln(os.Stderr, "sni:", v)
	os.Exit(1)
}

type watcher struct {
	mu    sync.Mutex
	items []string
	props *prop.Properties
}

func (w *watcher) RegisterStatusNotifierItem(sender dbus.Sender, service string) *dbus.Error {
	path := "/StatusNotifierItem"
	if strings.HasPrefix(service, "/") { // 有的实现只给路径，服务就是调用者自己
		path, service = service, string(sender)
	}
	item := service + path
	w.mu.Lock()
	w.items = append(w.items, item)
	items := append([]string{}, w.items...)
	w.mu.Unlock()
	w.props.SetMust(watcherName, "RegisteredStatusNotifierItems", items)
	fmt.Println("registered", service, path)
	return nil
}

func (w *watcher) RegisterStatusNotifierHost(string) *dbus.Error { return nil }

func watch(conn *dbus.Conn) {
	w := &watcher{}
	if err := conn.Export(w, watcherPath, watcherName); err != nil {
		fail(err)
	}
	props, err := prop.Export(conn, watcherPath, prop.Map{watcherName: {
		"ProtocolVersion":                {Value: int32(0)},
		"IsStatusNotifierHostRegistered": {Value: true},
		"RegisteredStatusNotifierItems":  {Value: []string{}},
	}})
	if err != nil {
		fail(err)
	}
	w.props = props
	if reply, err := conn.RequestName(watcherName, dbus.NameFlagDoNotQueue); err != nil || reply != dbus.RequestNameReplyPrimaryOwner {
		fail(fmt.Sprint("拿不到 watcher 名字：", reply, err))
	}
	fmt.Println("watching")
	select {}
}

func tooltip(conn *dbus.Conn) {
	v, err := conn.Object(watcherName, watcherPath).GetProperty(watcherName + ".RegisteredStatusNotifierItems")
	if err != nil {
		fail(err)
	}
	items, _ := v.Value().([]string)
	for _, item := range items {
		i := strings.Index(item, "/")
		tv, err := conn.Object(item[:i], dbus.ObjectPath(item[i:])).GetProperty("org.kde.StatusNotifierItem.ToolTip")
		if err != nil {
			continue
		}
		// (sa(iiay)ss)：图标名、图标、标题、正文
		var tip struct {
			Icon   string
			Pixmap []struct {
				W, H int32
				Data []byte
			}
			Title, Body string
		}
		if dbus.Store([]any{tv.Value()}, &tip) == nil {
			fmt.Println(strings.TrimSpace(tip.Title + " " + tip.Body))
			return
		}
	}
	fail("没有图标或读不到提示文字")
}

type layout struct {
	ID       int32
	Props    map[string]dbus.Variant
	Children []dbus.Variant
}

func click(conn *dbus.Conn, label string, query bool) {
	var items []string
	v, err := conn.Object(watcherName, watcherPath).GetProperty(watcherName + ".RegisteredStatusNotifierItems")
	if err != nil {
		fail(err)
	}
	items, _ = v.Value().([]string)
	for _, item := range items {
		i := strings.Index(item, "/")
		service, path := item[:i], dbus.ObjectPath(item[i:])
		mv, err := conn.Object(service, path).GetProperty("org.kde.StatusNotifierItem.Menu")
		if err != nil {
			continue
		}
		menuPath, _ := mv.Value().(dbus.ObjectPath)
		menu := conn.Object(service, menuPath)
		// 像面板真的弹出菜单那样先发 AboutToShow：有的实现（Chromium）这时才重建菜单、换新的项 ID。
		menu.Call("com.canonical.dbusmenu.AboutToShow", 0, int32(0))
		var revision uint32
		var root layout
		if err := menu.Call("com.canonical.dbusmenu.GetLayout", 0, int32(0), int32(-1), []string{}).Store(&revision, &root); err != nil {
			continue
		}
		if id, enabled, ok := find(root, label); ok {
			if query {
				fmt.Println(enabled)
				return
			}
			if !enabled {
				fail(fmt.Sprintf("菜单项 %q 是灰的，点不了", label))
			}
			if err := menu.Call("com.canonical.dbusmenu.Event", 0, id, "clicked", dbus.MakeVariant(int32(0)), uint32(0)).Err; err != nil {
				fail(err)
			}
			fmt.Println("clicked", label)
			return
		}
	}
	fail(fmt.Sprintf("在 %d 个托盘图标里没找到菜单项 %q", len(items), label))
}

// find 找文字为 label 的菜单项，返回它的 ID 和能不能点（dbusmenu 的 enabled 属性缺省为 true）。
func find(l layout, label string) (int32, bool, bool) {
	if s, ok := l.Props["label"].Value().(string); ok && strings.ReplaceAll(s, "_", "") == label {
		enabled := true
		if v, ok := l.Props["enabled"]; ok {
			if b, ok := v.Value().(bool); ok {
				enabled = b
			}
		}
		return l.ID, enabled, true
	}
	for _, c := range l.Children {
		var child layout
		if dbus.Store([]any{c.Value()}, &child) == nil {
			if id, enabled, ok := find(child, label); ok {
				return id, enabled, true
			}
		}
	}
	return 0, false, false
}
