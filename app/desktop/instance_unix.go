//go:build unix

package desktop

import (
	"bufio"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// 单实例：运行目录里一把 flock 锁 + 一个 unix 套接字。
//
// 拿到锁的进程就是常驻的那个，在套接字上等「叫出窗口」的请求。后起的进程拿不到锁，就连套接字发
// activate，对方回 ok 后自己退出。锁由内核在进程退出（包括崩溃、被杀）时自动释放，所以不会有残留的锁；
// 残留的套接字文件在下一个拿到锁的进程监听前删掉。锁文件以 O_CLOEXEC 打开（Go 的缺省），
// 外壳起的子进程（WebKit、Chromium 的辅助进程）不会继承这把锁。

// ErrRunning 表示已经有一个 Vox 在常驻，并且已经叫它把窗口拿出来了。
var ErrRunning = errors.New("desktop: Vox 已经在运行")

// Instance 是拿到单实例锁的进程。
type Instance struct {
	lock     *os.File
	ln       net.Listener
	sock     string
	activate chan struct{}
}

// RuntimeDir 是锁和套接字所在的目录：$XDG_RUNTIME_DIR/vox；没有时用系统临时目录下的 vox-<uid>。
func RuntimeDir() string {
	if d := os.Getenv("XDG_RUNTIME_DIR"); d != "" {
		return filepath.Join(d, "vox")
	}
	return filepath.Join(os.TempDir(), fmt.Sprintf("vox-%d", os.Getuid()))
}

// Claim 在 dir 里抢单实例锁。抢到返回 Instance；已有常驻的 Vox 时叫它开窗口，返回 ErrRunning。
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
		return nil, activate(sock)
	}
	os.Remove(sock)
	ln, err := net.Listen("unix", sock)
	if err != nil {
		f.Close()
		return nil, err
	}
	in := &Instance{lock: f, ln: ln, sock: sock, activate: make(chan struct{}, 1)}
	go in.serve()
	return in, nil
}

// Activations 在别的进程请求叫出窗口时收到一个值（来不及处理的请求合并成一个）。
func (in *Instance) Activations() <-chan struct{} { return in.activate }

func (in *Instance) serve() {
	for {
		c, err := in.ln.Accept()
		if err != nil {
			return
		}
		go func() {
			defer c.Close()
			c.SetDeadline(time.Now().Add(2 * time.Second))
			line, err := bufio.NewReader(c).ReadString('\n')
			if err != nil || strings.TrimSpace(line) != "activate" {
				return
			}
			select {
			case in.activate <- struct{}{}:
			default:
			}
			c.Write([]byte("ok\n"))
		}()
	}
}

// Close 停止监听、删掉套接字、放开锁。
func (in *Instance) Close() error {
	in.ln.Close()
	os.Remove(in.sock)
	return in.lock.Close() // 关掉文件即放开 flock
}

// activate 请求常驻的那个进程开窗口。对方可能刚拿到锁还没开始监听，所以重试一小会儿。
func activate(sock string) error {
	var last error
	for deadline := time.Now().Add(3 * time.Second); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		c, err := net.DialTimeout("unix", sock, time.Second)
		if err != nil {
			last = err
			continue
		}
		c.SetDeadline(time.Now().Add(2 * time.Second))
		_, err = c.Write([]byte("activate\n"))
		var line string
		if err == nil {
			line, err = bufio.NewReader(c).ReadString('\n')
		}
		c.Close()
		if err == nil && strings.TrimSpace(line) == "ok" {
			return ErrRunning
		}
		last = err
	}
	return fmt.Errorf("desktop: 另一个 Vox 占着单实例锁但没有响应: %v", last)
}
