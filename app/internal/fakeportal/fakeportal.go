// Package fakeportal 是测试用的假 xdg-desktop-portal，只实现 GlobalShortcuts 用到的部分。
// 只在私有会话总线上用（Go 测试自己起的 dbus-daemon、test-sandbox 的 bwrap 沙盒），不对真实桌面用。
//
// 它扮演「用户在桌面对话框里做了选择」：Bind 时按 Response 回应（缺省：同意并分配 Trigger 这个键）。
// 测试经 Press / Release（或总线上的 io.github.w23x0.vox.FakePortal 接口）发 Activated / Deactivated，
// 相当于用户按下 / 松开了那个键。
package fakeportal

import (
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/godbus/dbus/v5"
	"github.com/godbus/dbus/v5/prop"
)

const (
	busName     = "org.freedesktop.portal.Desktop"
	path        = dbus.ObjectPath("/org/freedesktop/portal/desktop")
	ifaceGS     = "org.freedesktop.portal.GlobalShortcuts"
	ifaceReq    = "org.freedesktop.portal.Request"
	ifaceReg    = "org.freedesktop.host.portal.Registry"
	ControlName = "io.github.w23x0.vox.FakePortal" // 控制接口（同一个对象路径）
)

// Portal 是一个假 portal。
type Portal struct {
	conn *dbus.Conn

	mu       sync.Mutex
	Trigger  string // Bind 同意时分配的键
	Response uint32 // Bind 的回应：0 同意，1 用户取消，2 拒绝
	session  dbus.ObjectPath
	bound    []string
	binds    int
	appID    string
}

type shortcut struct {
	ID    string
	Props map[string]dbus.Variant
}

// Serve 在 conn 上占住 portal 的名字、导出接口。Version 是 GlobalShortcuts 的版本号。
func Serve(conn *dbus.Conn, version uint32) (*Portal, error) {
	p := &Portal{conn: conn, Trigger: "Ctrl+Space"}
	if err := conn.Export(gs{p}, path, ifaceGS); err != nil {
		return nil, err
	}
	if err := conn.Export(reg{p}, path, ifaceReg); err != nil {
		return nil, err
	}
	if err := conn.Export(ctl{p}, path, ControlName); err != nil {
		return nil, err
	}
	if _, err := prop.Export(conn, path, prop.Map{ifaceGS: {"version": {Value: version}}}); err != nil {
		return nil, err
	}
	r, err := conn.RequestName(busName, dbus.NameFlagDoNotQueue)
	if err != nil {
		return nil, err
	}
	if r != dbus.RequestNameReplyPrimaryOwner {
		return nil, fmt.Errorf("fakeportal: %s 已经有人占了", busName)
	}
	return p, nil
}

// Binds 是收到的 BindShortcuts 次数。
func (p *Portal) Binds() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.binds
}

// AppID 是程序报上来的 app id。
func (p *Portal) AppID() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.appID
}

// SetResponse 设置之后 Bind 的回应。
func (p *Portal) SetResponse(code uint32) {
	p.mu.Lock()
	p.Response = code
	p.mu.Unlock()
}

// Press / Release 模拟用户按下 / 松开绑定的键。还没有绑定时返回错误。
func (p *Portal) Press(id string) error   { return p.activate(id, true) }
func (p *Portal) Release(id string) error { return p.activate(id, false) }

func (p *Portal) activate(id string, down bool) error {
	p.mu.Lock()
	s, bound := p.session, p.bound
	p.mu.Unlock()
	if s == "" || !contains(bound, id) {
		return fmt.Errorf("fakeportal: %q 还没有绑定", id)
	}
	member := ifaceGS + ".Deactivated"
	if down {
		member = ifaceGS + ".Activated"
	}
	return p.conn.Emit(path, member, s, id, uint64(time.Now().UnixMilli()), map[string]dbus.Variant{})
}

func contains(l []string, s string) bool {
	for _, x := range l {
		if x == s {
			return true
		}
	}
	return false
}

// respond 在方法返回之后发 Request.Response（真 portal 也是先回 handle 再发结果）。
func (p *Portal) respond(sender dbus.Sender, opts map[string]dbus.Variant, code uint32, results map[string]dbus.Variant) dbus.ObjectPath {
	tok, _ := opts["handle_token"].Value().(string)
	h := dbus.ObjectPath("/org/freedesktop/portal/desktop/request/" + strings.ReplaceAll(strings.TrimPrefix(string(sender), ":"), ".", "_") + "/" + tok)
	go func() {
		time.Sleep(20 * time.Millisecond)
		_ = p.conn.Emit(h, ifaceReq+".Response", code, results)
	}()
	return h
}

func shortcutsResult(ids []string, trigger string) []shortcut {
	out := []shortcut{}
	for _, id := range ids {
		out = append(out, shortcut{ID: id, Props: map[string]dbus.Variant{
			"description":         dbus.MakeVariant(id),
			"trigger_description": dbus.MakeVariant(trigger),
		}})
	}
	return out
}

type gs struct{ p *Portal }

func (g gs) CreateSession(sender dbus.Sender, opts map[string]dbus.Variant) (dbus.ObjectPath, *dbus.Error) {
	tok, _ := opts["session_handle_token"].Value().(string)
	s := dbus.ObjectPath("/org/freedesktop/portal/desktop/session/" + strings.ReplaceAll(strings.TrimPrefix(string(sender), ":"), ".", "_") + "/" + tok)
	g.p.mu.Lock()
	g.p.session, g.p.bound = s, nil
	g.p.mu.Unlock()
	return g.p.respond(sender, opts, 0, map[string]dbus.Variant{"session_handle": dbus.MakeVariant(string(s))}), nil
}

func (g gs) BindShortcuts(sender dbus.Sender, session dbus.ObjectPath, list []shortcut, parent string, opts map[string]dbus.Variant) (dbus.ObjectPath, *dbus.Error) {
	g.p.mu.Lock()
	g.p.binds++
	code, trig := g.p.Response, g.p.Trigger
	var ids []string
	for _, s := range list {
		ids = append(ids, s.ID)
	}
	if code == 0 && session == g.p.session {
		g.p.bound = ids
	}
	g.p.mu.Unlock()
	res := map[string]dbus.Variant{}
	if code == 0 {
		res["shortcuts"] = dbus.MakeVariant(shortcutsResult(ids, trig))
	}
	return g.p.respond(sender, opts, code, res), nil
}

func (g gs) ListShortcuts(sender dbus.Sender, session dbus.ObjectPath, opts map[string]dbus.Variant) (dbus.ObjectPath, *dbus.Error) {
	g.p.mu.Lock()
	ids, trig := g.p.bound, g.p.Trigger
	g.p.mu.Unlock()
	return g.p.respond(sender, opts, 0, map[string]dbus.Variant{"shortcuts": dbus.MakeVariant(shortcutsResult(ids, trig))}), nil
}

func (g gs) ConfigureShortcuts(session dbus.ObjectPath, parent string, opts map[string]dbus.Variant) *dbus.Error {
	return nil
}

type reg struct{ p *Portal }

func (r reg) Register(appID string, opts map[string]dbus.Variant) *dbus.Error {
	r.p.mu.Lock()
	r.p.appID = appID
	r.p.mu.Unlock()
	return nil
}

// ctl 是给沙盒里的测试脚本用的控制接口。
type ctl struct{ p *Portal }

func (c ctl) Press(id string) *dbus.Error   { return dbusErr(c.p.Press(id)) }
func (c ctl) Release(id string) *dbus.Error { return dbusErr(c.p.Release(id)) }
func (c ctl) Binds() (int32, *dbus.Error)   { return int32(c.p.Binds()), nil }
func (c ctl) SetResponse(code uint32) *dbus.Error {
	c.p.SetResponse(code)
	return nil
}

func dbusErr(err error) *dbus.Error {
	if err == nil {
		return nil
	}
	return dbus.MakeFailedError(err)
}
