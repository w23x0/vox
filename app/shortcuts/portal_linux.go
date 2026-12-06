//go:build linux

package shortcuts

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/godbus/dbus/v5"
)

// portal 的 D-Bus 名字。接口文档：https://flatpak.github.io/xdg-desktop-portal/docs/doc-org.freedesktop.portal.GlobalShortcuts.html
const (
	portalBus    = "org.freedesktop.portal.Desktop"
	portalPath   = dbus.ObjectPath("/org/freedesktop/portal/desktop")
	ifaceGS      = "org.freedesktop.portal.GlobalShortcuts"
	ifaceRequest = "org.freedesktop.portal.Request"
	ifaceSession = "org.freedesktop.portal.Session"
	// 宿主程序（非 flatpak）向 portal 报自己的 app id，1.19 起有。必须在同一连接的其他 portal 调用之前。
	ifaceRegistry = "org.freedesktop.host.portal.Registry"
)

// callTimeout 是普通方法调用的上限（不含等用户在对话框里操作的时间）。
// portal 是按需激活的服务，第一次调用可能要等它起来。
const callTimeout = 10 * time.Second

// Options 是 Open 的参数。回调在本包的信号协程里调用，不要在里面阻塞太久。
type Options struct {
	// AppID 报给 portal 的程序 ID（和 .desktop 文件名一致，如 io.github.w23x0.vox）。
	// 桌面按它保存这个程序的热键；空 = 不报，由 portal 自己猜（宿主程序多半猜成空）。
	AppID string
	// OnEvent 收到按下 / 松开。
	OnEvent func(Event)
	// OnChanged 绑定变了（用户在系统设置或 ConfigureShortcuts 对话框里改了按键）。
	OnChanged func([]Shortcut)
	// OnReset portal 服务重启或退出：旧会话作废、信号不会再来，需要重新 Bind。
	OnReset func()
}

// Portal 是到 GlobalShortcuts portal 的一条连接。并发安全。
type Portal struct {
	conn    *dbus.Conn
	obj     dbus.BusObject
	version uint32
	// registerErr 是向 portal 报 app id 的结果。xdg-desktop-portal 要求宿主程序报的 app id 有同名 .desktop 文件
	// （装在 XDG_DATA_DIRS/applications 下），否则拒绝；而 GlobalShortcuts 又要求有 app id（KDE 按它保存热键），
	// 没报上时 CreateSession 会失败（1.21 + KDE 上真测："An app id is required"）。
	registerErr error
	sender      string // 本连接的唯一名，转成 portal 请求路径里的写法（去掉 ':'，'.' 换成 '_'）
	opts        Options

	mu      sync.Mutex
	session dbus.ObjectPath // 空 = 还没建会话（或 portal 重启后作废）
	waiting map[dbus.ObjectPath]chan response
	owner   string // portal 服务当前的唯一名，用来认出它重启

	sigs chan *dbus.Signal
	done chan struct{}
}

type response struct {
	code    uint32 // 0 成功，1 用户取消，2 其他
	results map[string]dbus.Variant
}

// Open 连上 session D-Bus，确认 portal 带 GlobalShortcuts。不支持时返回包着 ErrUnsupported 的错误（errors.Is 可判），
// 错误文字里带具体原因（给日志用）。Open 不建会话、不弹任何对话框。
func Open(opts Options) (*Portal, error) {
	conn, err := dbus.SessionBusPrivateNoAutoStartup()
	if err != nil {
		return nil, fmt.Errorf("%w：没有 session D-Bus：%v", ErrUnsupported, err)
	}
	if err := conn.Auth(nil); err != nil {
		conn.Close()
		return nil, fmt.Errorf("%w：session D-Bus 认证失败：%v", ErrUnsupported, err)
	}
	if err := conn.Hello(); err != nil {
		conn.Close()
		return nil, fmt.Errorf("%w：session D-Bus 握手失败：%v", ErrUnsupported, err)
	}
	p := &Portal{
		conn:    conn,
		obj:     conn.Object(portalBus, portalPath),
		opts:    opts,
		waiting: map[dbus.ObjectPath]chan response{},
		sigs:    make(chan *dbus.Signal, 32),
		done:    make(chan struct{}),
	}
	names := conn.Names()
	if len(names) == 0 {
		conn.Close()
		return nil, fmt.Errorf("%w：session D-Bus 没有分配连接名", ErrUnsupported)
	}
	p.sender = strings.ReplaceAll(strings.TrimPrefix(names[0], ":"), ".", "_")

	ctx, cancel := context.WithTimeout(context.Background(), callTimeout)
	defer cancel()
	if opts.AppID != "" {
		// 失败不算不支持：旧版 portal 没有这个接口、程序在 flatpak 沙盒里（app id 由沙盒给）时也会失败，
		// 后面照常探测。最常见的失败是找不到同名 .desktop 文件，见 Registered。
		p.registerErr = p.obj.CallWithContext(ctx, ifaceRegistry+".Register", 0, opts.AppID, map[string]dbus.Variant{}).Err
	} else {
		p.registerErr = errors.New("没有 app id")
	}
	v, err := p.getVersion(ctx)
	if err != nil {
		conn.Close()
		return nil, fmt.Errorf("%w：%v", ErrUnsupported, err)
	}
	p.version = v

	// 先订阅再调用：请求的 Response 可能在方法返回前就到。
	matches := [][]dbus.MatchOption{
		{dbus.WithMatchInterface(ifaceGS), dbus.WithMatchObjectPath(portalPath)},
		{dbus.WithMatchInterface(ifaceRequest), dbus.WithMatchMember("Response"),
			dbus.WithMatchPathNamespace(dbus.ObjectPath("/org/freedesktop/portal/desktop/request/" + p.sender))},
		{dbus.WithMatchSender("org.freedesktop.DBus"), dbus.WithMatchMember("NameOwnerChanged"), dbus.WithMatchArg(0, portalBus)},
	}
	for _, m := range matches {
		if err := conn.AddMatchSignalContext(ctx, m...); err != nil {
			conn.Close()
			return nil, fmt.Errorf("订阅 portal 信号失败：%w", err)
		}
	}
	var owner string
	if err := conn.BusObject().CallWithContext(ctx, "org.freedesktop.DBus.GetNameOwner", 0, portalBus).Store(&owner); err == nil {
		p.owner = owner
	}
	conn.Signal(p.sigs)
	go p.loop()
	return p, nil
}

func (p *Portal) getVersion(ctx context.Context) (uint32, error) {
	var v dbus.Variant
	err := p.obj.CallWithContext(ctx, "org.freedesktop.DBus.Properties.Get", 0, ifaceGS, "version").Store(&v)
	if err != nil {
		var de dbus.Error
		if errors.As(err, &de) {
			switch de.Name {
			case "org.freedesktop.DBus.Error.ServiceUnknown", "org.freedesktop.DBus.Error.NameHasNoOwner":
				return 0, errors.New("没有 xdg-desktop-portal 服务")
			case "org.freedesktop.DBus.Error.InvalidArgs", "org.freedesktop.DBus.Error.UnknownInterface",
				"org.freedesktop.DBus.Error.UnknownProperty":
				return 0, errors.New("xdg-desktop-portal 没有 GlobalShortcuts 接口（当前桌面的 portal 后端不实现它）")
			}
		}
		return 0, fmt.Errorf("查询 GlobalShortcuts 版本失败：%w", err)
	}
	n, ok := v.Value().(uint32)
	if !ok {
		return 0, fmt.Errorf("GlobalShortcuts 版本类型不对：%s", v.Signature())
	}
	return n, nil
}

// Registered 报告 app id 有没有报上；没报上时返回原因。没报上时 Bind 多半会失败：
// 调用方应先装好同名 .desktop 文件，再 Close 并重新 Open（Register 只能是连接上的第一个 portal 调用）。
func (p *Portal) Registered() error { return p.registerErr }

// Version 是 portal 的 GlobalShortcuts 接口版本。2 起才有 ConfigureShortcuts。
func (p *Portal) Version() uint32 { return p.version }

// CanConfigure 报告能不能调 Configure 让桌面弹出改键对话框。
func (p *Portal) CanConfigure() bool { return p.version >= 2 }

// Close 关会话、断开连接。之后不会再有回调。
func (p *Portal) Close() {
	p.mu.Lock()
	s := p.session
	p.session = ""
	p.mu.Unlock()
	if s != "" {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_ = p.conn.Object(portalBus, s).CallWithContext(ctx, ifaceSession+".Close", 0).Err
		cancel()
	}
	p.conn.Close()
	<-p.done
}

// Bind 声明动作并拿到绑定结果。第一次调用时先建会话。
//
// 桌面通常会弹对话框让用户确认 / 选键（之前选过的一般直接沿用），所以这个调用可能等很久，靠 ctx 控制上限。
// 同一会话里 portal 只允许绑一次（KDE / GNOME 都是），要改键用 Configure；想换一组动作得 Reset 后重来。
// parentWindow 是 portal 约定的父窗口标识（"wayland:<xdg-foreign 句柄>" 或 "x11:<XID>"），空 = 不指定。
func (p *Portal) Bind(ctx context.Context, list []Shortcut, parentWindow string) ([]Shortcut, error) {
	session, err := p.ensureSession(ctx)
	if err != nil {
		return nil, err
	}
	type entry struct {
		ID    string
		Props map[string]dbus.Variant
	}
	req := make([]entry, 0, len(list))
	for _, s := range list {
		// 不传 preferred_trigger：默认不预设按键，让桌面在对话框里给用户选。
		req = append(req, entry{s.ID, map[string]dbus.Variant{"description": dbus.MakeVariant(s.Description)}})
	}
	r, err := p.request(ctx, ifaceGS+".BindShortcuts", dbus.ObjectPath(session), req, parentWindow)
	if err != nil {
		return nil, err
	}
	return parseShortcuts(r.results["shortcuts"].Value())
}

// List 返回本会话里已绑定的动作和按键。没有会话（还没 Bind）时返回空。
func (p *Portal) List(ctx context.Context) ([]Shortcut, error) {
	p.mu.Lock()
	session := p.session
	p.mu.Unlock()
	if session == "" {
		return nil, nil
	}
	r, err := p.request(ctx, ifaceGS+".ListShortcuts", session)
	if err != nil {
		return nil, err
	}
	return parseShortcuts(r.results["shortcuts"].Value())
}

// Configure 请桌面弹出本程序的改键对话框（portal 版本 2 起）。改完后经 OnChanged 通知。
// activationToken 是 xdg-activation 令牌，让对话框能拿到焦点；空也行，只是 Wayland 上对话框可能在后面。
func (p *Portal) Configure(ctx context.Context, parentWindow, activationToken string) error {
	if !p.CanConfigure() {
		return errors.New("当前桌面的 portal 不支持在程序里改热键（GlobalShortcuts 版本低于 2），请到系统设置里改")
	}
	p.mu.Lock()
	session := p.session
	p.mu.Unlock()
	if session == "" {
		return errors.New("还没有绑定全局热键")
	}
	opts := map[string]dbus.Variant{}
	if activationToken != "" {
		opts["activation_token"] = dbus.MakeVariant(activationToken)
	}
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	return p.obj.CallWithContext(ctx, ifaceGS+".ConfigureShortcuts", 0, session, parentWindow, opts).Err
}

// Reset 关掉当前会话（不断开连接）。之后再 Bind 会建新会话。
func (p *Portal) Reset() {
	p.mu.Lock()
	s := p.session
	p.session = ""
	p.mu.Unlock()
	if s != "" {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = p.conn.Object(portalBus, s).CallWithContext(ctx, ifaceSession+".Close", 0).Err
	}
}

func (p *Portal) ensureSession(ctx context.Context) (dbus.ObjectPath, error) {
	p.mu.Lock()
	s := p.session
	p.mu.Unlock()
	if s != "" {
		return s, nil
	}
	tok := token()
	r, err := p.request(ctx, ifaceGS+".CreateSession", withSessionToken(tok))
	if err != nil {
		return "", fmt.Errorf("建立全局热键会话失败：%w", err)
	}
	// 文档说 session_handle 是字符串（历史原因），也有实现给对象路径，两种都收。
	switch v := r.results["session_handle"].Value().(type) {
	case string:
		s = dbus.ObjectPath(v)
	case dbus.ObjectPath:
		s = v
	}
	if !s.IsValid() {
		return "", errors.New("建立全局热键会话失败：portal 没给会话句柄")
	}
	p.mu.Lock()
	p.session = s
	p.mu.Unlock()
	return s, nil
}

// withSessionToken 只是给 CreateSession 打标记：request 看到它就把 session_handle_token 一起放进 options。
type withSessionToken string

// request 调一个走 Request 对象的 portal 方法：最后一个参数是 options（这里自动补 handle_token），
// 方法返回 Request 路径，结果稍后经该路径的 Response 信号送来。
func (p *Portal) request(ctx context.Context, method string, args ...any) (response, error) {
	tok := token()
	opts := map[string]dbus.Variant{"handle_token": dbus.MakeVariant(tok)}
	if len(args) > 0 {
		if st, ok := args[len(args)-1].(withSessionToken); ok {
			opts["session_handle_token"] = dbus.MakeVariant(string(st))
			args = args[:len(args)-1]
		}
	}
	args = append(args, opts)
	want := dbus.ObjectPath("/org/freedesktop/portal/desktop/request/" + p.sender + "/" + tok)
	ch := make(chan response, 1)
	p.mu.Lock()
	p.waiting[want] = ch
	p.mu.Unlock()
	defer func() {
		p.mu.Lock()
		delete(p.waiting, want)
		p.mu.Unlock()
	}()

	cctx, cancel := context.WithTimeout(ctx, callTimeout)
	var handle dbus.ObjectPath
	err := p.obj.CallWithContext(cctx, method, 0, args...).Store(&handle)
	cancel()
	if err != nil {
		return response{}, err
	}
	if handle != want { // 很旧的 portal 不按 handle_token 定路径；改等它给的路径
		p.mu.Lock()
		delete(p.waiting, want)
		p.waiting[handle] = ch
		p.mu.Unlock()
		defer func() {
			p.mu.Lock()
			delete(p.waiting, handle)
			p.mu.Unlock()
		}()
	}
	select {
	case r := <-ch:
		switch r.code {
		case 0:
			return r, nil
		case 1:
			return r, ErrCancelled
		default:
			return r, errors.New("桌面拒绝了请求")
		}
	case <-ctx.Done():
		// 让桌面把还开着的对话框关掉。
		cctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		_ = p.conn.Object(portalBus, handle).CallWithContext(cctx, ifaceRequest+".Close", 0).Err
		cancel()
		return response{}, ctx.Err()
	case <-p.done:
		return response{}, errors.New("D-Bus 连接已断开")
	}
}

func (p *Portal) loop() {
	defer close(p.done)
	for sig := range p.sigs {
		switch sig.Name {
		case ifaceRequest + ".Response":
			var r response
			if dbus.Store(sig.Body, &r.code, &r.results) != nil {
				continue
			}
			p.mu.Lock()
			ch := p.waiting[sig.Path]
			p.mu.Unlock()
			if ch != nil {
				select {
				case ch <- r:
				default:
				}
			}
		case ifaceGS + ".Activated", ifaceGS + ".Deactivated":
			var session dbus.ObjectPath
			var id string
			if len(sig.Body) < 2 || dbus.Store(sig.Body[:2], &session, &id) != nil || !p.ours(session) {
				continue
			}
			if p.opts.OnEvent != nil {
				p.opts.OnEvent(Event{ID: id, Pressed: sig.Name == ifaceGS+".Activated"})
			}
		case ifaceGS + ".ShortcutsChanged":
			var session dbus.ObjectPath
			if len(sig.Body) < 2 || dbus.Store(sig.Body[:1], &session) != nil || !p.ours(session) {
				continue
			}
			list, err := parseShortcuts(sig.Body[1])
			if err == nil && p.opts.OnChanged != nil {
				p.opts.OnChanged(list)
			}
		case "org.freedesktop.DBus.NameOwnerChanged":
			var name, old, now string
			if dbus.Store(sig.Body, &name, &old, &now) != nil || name != portalBus {
				continue
			}
			p.mu.Lock()
			lost := p.session != "" && p.owner != now
			p.owner = now
			if lost {
				p.session = ""
			}
			p.mu.Unlock()
			if lost && p.opts.OnReset != nil {
				p.opts.OnReset()
			}
		}
	}
}

func (p *Portal) ours(session dbus.ObjectPath) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return session != "" && session == p.session
}

// parseShortcuts 解 portal 的 a(sa{sv})。
func parseShortcuts(v any) ([]Shortcut, error) {
	if v == nil {
		return nil, nil
	}
	var raw []struct {
		ID    string
		Props map[string]dbus.Variant
	}
	if err := dbus.Store([]any{v}, &raw); err != nil {
		return nil, fmt.Errorf("解析热键列表失败：%w", err)
	}
	out := make([]Shortcut, 0, len(raw))
	for _, r := range raw {
		s := Shortcut{ID: r.ID}
		if d, ok := r.Props["description"].Value().(string); ok {
			s.Description = d
		}
		if t, ok := r.Props["trigger_description"].Value().(string); ok {
			s.Trigger = t
		}
		out = append(out, s)
	}
	return out, nil
}

func token() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return "vox_" + hex.EncodeToString(b)
}
