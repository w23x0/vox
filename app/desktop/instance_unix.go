//go:build unix

package desktop

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"sync"
	"syscall"
	"time"
)

// 单实例：运行目录里一把 flock 锁 + 一个 unix 套接字。
//
// 拿到锁的进程就是常驻的那个。后起的进程拿不到锁，用 Request 经套接字请它做事：一个连接一个请求，
// 请求和回复各是一行 JSON。例外是 events，连接一直开着，逐行推送状态变化，窗口用它。能连上的只有同一个用户（目录权限 0700）。锁由内核在进程退出（包括崩溃、被杀）
// 时自动释放，所以不会有残留的锁；残留的套接字文件在下一个拿到锁的进程监听前删掉。锁文件以 O_CLOEXEC
// 打开（Go 的缺省），插件等子进程不会继承这把锁。

// ErrRunning 表示已经有一个 Vox 在常驻，ErrNotRunning 表示没有。
var (
	ErrRunning    = errors.New("desktop: Vox 已经在运行")
	ErrNotRunning = errors.New("desktop: Vox 没有在运行")
)

const maxRequest = 4 << 20

// Instance 是拿到单实例锁的进程。
type Instance struct {
	lock *os.File
	ln   net.Listener
	sock string
	// Watching 在第一个窗口开始接收事件和最后一个窗口断开时调用。在 Serve 之前设好。
	Watching func(open bool)
	mu       sync.Mutex
	watchers map[*watcher]struct{}
}

// watcher 是一个接收事件的窗口。每种事件只留最新一份，窗口来不及读也不会拖住常驻进程。
type watcher struct {
	latest map[string]json.RawMessage
	wake   chan struct{}
}

type instanceRequest struct {
	Method string          `json:"method"`
	Params json.RawMessage `json:"params,omitempty"`
}
type instanceReply struct {
	Result json.RawMessage `json:"result,omitempty"`
	Error  string          `json:"error,omitempty"`
}

// RuntimeDir 是锁和套接字所在的目录：$XDG_RUNTIME_DIR/vox；没有时用系统临时目录下的 vox-<uid>。
func RuntimeDir() string {
	if d := os.Getenv("XDG_RUNTIME_DIR"); d != "" {
		return filepath.Join(d, "vox")
	}
	return filepath.Join(os.TempDir(), fmt.Sprintf("vox-%d", os.Getuid()))
}

// Claim 在 dir 里抢单实例锁。抢到返回 Instance，接着要调用 Serve；已有常驻的 Vox 时返回 ErrRunning。
func Claim(dir string) (*Instance, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	// 目录必须是自己的、别人不可写（临时目录下的情况），否则别的用户能抢先占住。
	fi, err := os.Lstat(dir)
	if err != nil {
		return nil, err
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !fi.IsDir() || !ok || int(st.Uid) != os.Getuid() || fi.Mode().Perm()&0o022 != 0 {
		return nil, fmt.Errorf("desktop: 运行目录 %s 不是当前用户私有的", dir)
	}
	f, err := os.OpenFile(filepath.Join(dir, "desktop.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	sock := filepath.Join(dir, "desktop.sock")
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		if !errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, err
		}
		return nil, ErrRunning
	}
	os.Remove(sock)
	ln, err := net.Listen("unix", sock)
	if err != nil {
		f.Close()
		return nil, err
	}
	return &Instance{lock: f, ln: ln, sock: sock}, nil
}

// Serve 处理别的进程发来的请求，直到 Close。call 会被并发调用。
func (in *Instance) Serve(call func(method string, params json.RawMessage) (any, error)) {
	for {
		c, err := in.ln.Accept()
		if err != nil {
			return
		}
		go func() {
			defer c.Close()
			c.SetReadDeadline(time.Now().Add(2 * time.Second))
			var r instanceRequest
			if json.NewDecoder(io.LimitReader(c, maxRequest)).Decode(&r) != nil {
				return
			}
			if r.Method == "events" {
				in.watch(c)
				return
			}
			// 处理时间不设上限：启用热键要等用户在桌面的对话框里选键。
			var reply instanceReply
			v, err := call(r.Method, r.Params)
			if err == nil {
				reply.Result, err = json.Marshal(v)
			}
			if err != nil {
				reply = instanceReply{Error: err.Error()}
			}
			json.NewEncoder(c).Encode(reply)
		}()
	}
}

type instanceEvent struct {
	Event string          `json:"event"`
	Data  json.RawMessage `json:"data,omitempty"`
}

// Emit 把一个事件推给所有正在接收的窗口。同名事件只保留最新的，所以 data 应是完整状态。
func (in *Instance) Emit(name string, data any) {
	in.mu.Lock()
	defer in.mu.Unlock()
	if len(in.watchers) == 0 {
		return
	}
	raw, err := json.Marshal(data)
	if err != nil {
		return
	}
	for w := range in.watchers {
		w.latest[name] = raw
		select {
		case w.wake <- struct{}{}:
		default:
		}
	}
}

// watch 让连接一直开着，先回一行 ready，再逐行推送事件，直到对方断开。
func (in *Instance) watch(c net.Conn) {
	w := &watcher{latest: map[string]json.RawMessage{}, wake: make(chan struct{}, 1)}
	in.setWatcher(w, true)
	defer in.setWatcher(w, false)
	c.SetReadDeadline(time.Time{})
	gone := make(chan struct{})
	go func() {
		defer close(gone)
		io.Copy(io.Discard, c)
	}()
	send := func(e instanceEvent) bool {
		c.SetWriteDeadline(time.Now().Add(5 * time.Second))
		return json.NewEncoder(c).Encode(e) == nil
	}
	if !send(instanceEvent{Event: "ready"}) {
		return
	}
	for {
		select {
		case <-gone:
			return
		case <-w.wake:
		}
		in.mu.Lock()
		batch := w.latest
		w.latest = map[string]json.RawMessage{}
		in.mu.Unlock()
		for name, data := range batch {
			if !send(instanceEvent{name, data}) {
				return
			}
		}
	}
}

func (in *Instance) setWatcher(w *watcher, on bool) {
	in.mu.Lock()
	defer in.mu.Unlock()
	before := len(in.watchers)
	if in.watchers == nil {
		in.watchers = map[*watcher]struct{}{}
	}
	if on {
		in.watchers[w] = struct{}{}
	} else {
		delete(in.watchers, w)
	}
	if in.Watching != nil && (before == 0) != (len(in.watchers) == 0) {
		in.Watching(on)
	}
}

// Request 请 dir 里常驻的那个进程执行一个方法，result 可为 nil。没有常驻的 Vox 时返回 ErrNotRunning。
func Request(dir, method string, params, result any) error {
	raw, err := json.Marshal(params)
	if err != nil {
		return err
	}
	c, err := net.DialTimeout("unix", filepath.Join(dir, "desktop.sock"), time.Second)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ECONNREFUSED) {
			return ErrNotRunning
		}
		return err
	}
	defer c.Close()
	if err := json.NewEncoder(c).Encode(instanceRequest{Method: method, Params: raw}); err != nil {
		return err
	}
	var reply instanceReply
	if err := json.NewDecoder(bufio.NewReader(c)).Decode(&reply); err != nil {
		return errors.New("desktop: 常驻的 Vox 没有给出结果，可能已经退出")
	}
	if reply.Error != "" {
		return errors.New(reply.Error)
	}
	if result == nil {
		return nil
	}
	return json.Unmarshal(reply.Result, result)
}

// Close 停止监听、删掉套接字、放开锁。
func (in *Instance) Close() error {
	in.ln.Close()
	os.Remove(in.sock)
	return in.lock.Close() // 关掉文件即放开 flock
}
