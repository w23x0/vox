package desktop

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"time"
)

// LayerPlacement 使用逻辑像素。只有用户能开关悬浮层或改变位置。
type LayerPlacement struct {
	Anchor string `json:"anchor"`
	Offset int    `json:"offset"`
	Width  int    `json:"width"`
	Height int    `json:"height"`
}

func (p LayerPlacement) valid() bool {
	return (p.Anchor == "top" || p.Anchor == "bottom") && p.Offset >= 0 && p.Offset <= 1200 &&
		p.Width >= 160 && p.Width <= 3840 && p.Height >= 48 && p.Height <= 2160
}

// 原生层只收到一个页面的资源和画面，不持有桌面桥接，也不能发回插件指令。
type layerProcess struct {
	place    LayerPlacement
	stop     context.CancelFunc
	wake     chan struct{}
	revision uint64
}

func (h *pluginHost) hideLayers() {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, p := range h.plugins {
		if r := p.run; r != nil {
			for _, v := range r.views {
				if v.layer != nil {
					v.layer.stop()
					v.layer = nil
					h.signal()
				}
			}
		}
	}
}
func (h *pluginHost) flushLayers() {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, p := range h.plugins {
		if r := p.run; r != nil {
			for _, v := range r.views {
				if a := v.layer; a != nil && a.revision != v.revision {
					select {
					case a.wake <- struct{}{}:
					default:
					}
				}
			}
		}
	}
}
func (h *pluginHost) viewLayer(ref ViewRef, place *LayerPlacement) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	r, v, err := h.findView(ref)
	if err != nil {
		return err
	}
	if !v.spec.Overlay {
		return errors.New("此页未声明悬浮显示")
	}
	if place != nil && !place.valid() {
		return errors.New("悬浮层的位置或大小超出范围")
	}
	if v.layer != nil {
		if place != nil && v.layer.place == *place {
			return nil
		}
		v.layer.stop()
		v.layer = nil
	}
	v.problem = ""
	h.signal()
	if place == nil {
		return nil
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	ctx, stop := context.WithCancel(r.ctx)
	a := &layerProcess{place: *place, stop: stop, wake: make(chan struct{}, 1)}
	v.layer = a
	path := filepath.Join(filepath.Dir(exe), "vox-layer")
	h.workers.Go(func() { h.runLayer(ctx, r, v, a, path) })
	return nil
}

func (h *pluginHost) runLayer(ctx context.Context, r *process, v *viewRun, a *layerProcess, path string) {
	problem := "无法启动悬浮层，请检查是否安装了 vox-layer。仍可使用独立窗口。"
	defer func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		if r.p.run == r && v.layer == a {
			v.layer = nil
			v.problem = problem
			h.signal()
		}
		a.stop()
	}()
	p := a.place
	cmd := exec.CommandContext(ctx, path, p.Anchor, strconv.Itoa(p.Offset), strconv.Itoa(p.Width), strconv.Itoa(p.Height))
	configurePluginProcess(cmd)
	cmd.Env = pluginEnv()
	// 继承桌面后端和 WebKit 绘制选项，隔离桌面与真实桌面走相同路径。
	for _, key := range []string{"GDK_BACKEND", "XDG_CACHE_HOME", "XDG_SESSION_TYPE", "WEBKIT_DISABLE_COMPOSITING_MODE"} {
		if value, ok := os.LookupEnv(key); ok {
			cmd.Env = append(cmd.Env, key+"="+value)
		}
	}
	in, err := cmd.StdinPipe()
	if err != nil {
		return
	}
	defer in.Close()
	out, err := cmd.StdoutPipe()
	if err != nil {
		return
	}
	defer out.Close()
	if cmd.Start() != nil {
		return
	}
	defer func() { a.stop(); _ = cmd.Wait() }()
	timer := time.AfterFunc(12*time.Second, a.stop)
	ready, _ := bufio.NewReader(out).ReadString('\n')
	timer.Stop()
	if ready == "unsupported\n" {
		problem = "当前桌面不支持透明穿透的悬浮层。可以改用独立窗口。"
		return
	}
	if ready != "ready\n" {
		return
	}
	problem = "悬浮层意外退出，可重新打开。"
	// 画面较大时只保留最新一次唤醒，不在宿主锁内等待 WebKit 或管道。
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer a.stop()
		enc := json.NewEncoder(in)
		enc.SetEscapeHTML(false)
		if enc.Encode(struct {
			Mode   string     `json:"mode"`
			Bundle ViewBundle `json:"bundle"`
		}{"overlay", v.bundle}) != nil {
			return
		}
		for {
			h.mu.Lock()
			if v.layer != a || r.p.run != r || ctx.Err() != nil {
				h.mu.Unlock()
				return
			}
			frame := h.viewDataLocked(r, v)
			a.revision = v.revision
			h.mu.Unlock()
			if enc.Encode(frame) != nil {
				return
			}
			select {
			case <-ctx.Done():
				return
			case <-a.wake:
			}
		}
	}()
	// 子进程只有就绪这一条消息。退出时关闭读端，写入中的管道也会随之释放。
	var b [1]byte
	_, _ = out.Read(b[:])
	a.stop()
	in.Close()
	<-done
}
