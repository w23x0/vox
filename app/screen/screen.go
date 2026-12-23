// Package screen 把字幕显示在别的窗口上面。
//
// 窗口由单独的小程序 vox-screen 开（window/linux.c），voxd 因此不用链接图形库，窗口出错也不影响后台。
// 字幕的样子和动态都在 page.html 里。这里启动小程序，把现在该显示的内容交给它。
package screen

import (
	"bufio"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

//go:embed page.html
var page string

// View 是此刻的全貌。每次都给全，页面自己比对出哪句是新的，中间漏掉几份也没关系。
type View struct {
	Streams []Stream `json:"streams"`
	Grab    bool     `json:"grab"` // 点得到：能拖动、往回翻。否则鼠标直接穿过去
	Place   Place    `json:"place"`
}

// Stream 是一路字幕最近的几句，每句是一个 contract.Caption。
type Stream struct {
	ID      uint64            `json:"id"`
	Speaker string            `json:"speaker,omitempty"`
	Lines   []json.RawMessage `json:"lines"`
}

// Place 是字幕在屏幕上的位置，按屏幕宽高的比例算。X 是中线，Y 在上半屏时是顶边，在下半屏时是底边。
type Place struct {
	X float64 `json:"x"`
	Y float64 `json:"y"`
}

// Bottom 是默认位置。
var Bottom = Place{X: .5, Y: .92}

func (p Place) Valid() bool { return p.X >= 0 && p.X <= 1 && p.Y >= 0 && p.Y <= 1 }

var (
	ErrUnsupported = errors.New("当前桌面不支持在别的窗口上显示字幕，需要 KDE、Sway、Hyprland 这类支持 layer-shell 的 Wayland 桌面")
	ErrMissing     = errors.New("没有找到显示字幕的程序 vox-screen，它要和 voxd 放在一起")
	errClosed      = errors.New("屏幕字幕已关闭")
)

// Program 是 vox-screen 的位置，和正在运行的程序放在同一个目录。
func Program() string {
	exe, err := os.Executable()
	if err != nil {
		return "vox-screen"
	}
	return filepath.Join(filepath.Dir(exe), "vox-screen")
}

// Window 是开着的字幕窗口。没有字幕时它自己收起来，不挡画面。
type Window struct {
	in   io.WriteCloser
	enc  *json.Encoder
	stop context.CancelFunc
	done chan struct{}
	err  error // done 关闭后读取
}

// Open 启动 program，等它准备好。用户拖动字幕后调 moved。
func Open(ctx context.Context, program string, moved func(Place)) (*Window, error) {
	ctx, stop := context.WithCancel(ctx)
	cmd := exec.CommandContext(ctx, program)
	cmd.WaitDelay = time.Second
	fail := func(err error) (*Window, error) { stop(); return nil, err }
	in, err := cmd.StdinPipe()
	if err != nil {
		return fail(err)
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		return fail(err)
	}
	var said tail
	cmd.Stderr = &said
	if err := cmd.Start(); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			err = ErrMissing
		}
		return fail(err)
	}
	w := &Window{in: in, enc: json.NewEncoder(in), stop: stop, done: make(chan struct{})}
	w.enc.SetEscapeHTML(false)
	ready := make(chan bool, 1)
	go func() {
		defer close(w.done)
		lines := bufio.NewScanner(out)
		for lines.Scan() {
			var p Place
			switch line := lines.Text(); {
			case line == "ready":
				ready <- true
			case line == "unsupported":
				w.err = ErrUnsupported
			default:
				if n, _ := fmt.Sscanf(line, "place %g %g", &p.X, &p.Y); n == 2 && p.Valid() {
					moved(p)
				}
			}
		}
		err := cmd.Wait()
		switch {
		case w.err != nil:
		case ctx.Err() != nil:
			w.err = errClosed
		case said.String() != "":
			w.err = errors.New("屏幕字幕意外退出：" + said.String())
		default:
			w.err = fmt.Errorf("屏幕字幕意外退出：%v", err)
		}
	}()
	go func() { _, _ = fmt.Fprintf(in, "%d\n%s", len(page), page) }()
	late := time.NewTimer(15 * time.Second)
	defer late.Stop()
	select {
	case <-ready:
		return w, nil
	case <-w.done:
		stop()
		return nil, w.err
	case <-late.C:
		stop()
		<-w.done
		return nil, errors.New("屏幕字幕没有在 15 秒内打开")
	}
}

// Show 换成 v。页面忙不过来时会等，所以总是给最新的，不要排队。
func (w *Window) Show(v View) error {
	if v.Streams == nil {
		v.Streams = []Stream{}
	}
	if err := w.enc.Encode(v); err != nil {
		w.Close()
		return w.err
	}
	return nil
}

// Done 在窗口关掉后关闭，原因见 Err。
func (w *Window) Done() <-chan struct{} { return w.done }

func (w *Window) Err() error { <-w.done; return w.err }

// Close 关掉窗口。
func (w *Window) Close() {
	// 先让它自己退出，不行再强制结束。
	_ = w.in.Close()
	select {
	case <-w.done:
	case <-time.After(500 * time.Millisecond):
	}
	w.stop()
	<-w.done
}

// tail 只留最后一行有内容的输出，出错时告诉用户。
type tail struct{ last string }

func (t *tail) Write(b []byte) (int, error) {
	for line := range strings.Lines(string(b)) {
		if s := strings.TrimSpace(line); s != "" {
			t.last = strings.ToValidUTF8(s[:min(len(s), 300)], "")
		}
	}
	return len(b), nil
}

func (t *tail) String() string { return t.last }
