package pluginhost

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

// 插件进程的状态。
const (
	StateStopped = "stopped" // 没在跑（没启用，或用户停了）
	StateRunning = "running"
	StateCrashed = "crashed" // 不是外壳让它停的，自己退出了；不自动拉起
	StateBroken  = "broken"  // 清单坏了等原因，启动不了
)

// LogLines 是每个插件保留最近多少行输出（给用户看崩溃原因）。
const LogLines = 30

// Plugin 是一个装好的插件。
type Plugin struct {
	Manifest
	Dir     string `json:"dir"`
	Bundled bool   `json:"bundled"` // 随 App 附带的（在 App 旁边的 plugins/ 里，不能卸载）
}

// Options 配置 Host。
type Options struct {
	// Bundled 是随 App 附带的插件目录（只读）；User 是用户安装的插件目录。
	Bundled, User string
	// Env 返回启动插件时额外给的环境变量（本机接口地址、令牌），每次启动现取。
	Env func() []string
	// OnChange 在某个插件的状态变了时调用（不持锁，可能在任意 goroutine）。
	OnChange func()
}

// Host 管插件进程。
type Host struct {
	opt Options

	mu    sync.Mutex
	procs map[string]*proc // 按插件 id；停过 / 崩过的也留着，状态和输出给界面看
}

type proc struct {
	page   string // 自带设置页的地址（带校验用的 key），运行中才有
	state  string
	detail string
	logs   []string
	cancel context.CancelFunc // 运行中才有
	done   chan struct{}      // 进程退出后关闭
	asked  bool               // 是外壳让它停的
}

// New 返回一个 Host。
func New(opt Options) *Host { return &Host{opt: opt, procs: map[string]*proc{}} }

// Problem 是插件目录里一个读不出来的插件。
type Problem struct {
	Dir   string `json:"dir"`
	Error string `json:"error"`
}

// Scan 列出所有装好的插件（按 id 排序）：用户装的同 id 插件盖过随 App 附带的。读不出来的单独列出。
func (h *Host) Scan() ([]Plugin, []Problem) {
	byID := map[string]Plugin{}
	var probs []Problem
	for _, root := range []struct {
		dir     string
		bundled bool
	}{{h.opt.Bundled, true}, {h.opt.User, false}} {
		if root.dir == "" {
			continue
		}
		ents, err := os.ReadDir(root.dir)
		if err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				probs = append(probs, Problem{Dir: root.dir, Error: err.Error()})
			}
			continue
		}
		for _, e := range ents {
			if !e.IsDir() || strings.HasPrefix(e.Name(), ".") || strings.HasSuffix(e.Name(), ".old") {
				continue
			}
			dir := filepath.Join(root.dir, e.Name())
			m, err := ReadManifest(dir)
			if err == nil && m.ID != e.Name() {
				err = fmt.Errorf("清单里的 id %q 和文件夹名 %q 不一致", m.ID, e.Name())
			}
			if err != nil {
				probs = append(probs, Problem{Dir: dir, Error: err.Error()})
				continue
			}
			byID[m.ID] = Plugin{Manifest: m, Dir: dir, Bundled: root.bundled}
		}
	}
	out := make([]Plugin, 0, len(byID))
	for _, p := range byID {
		out = append(out, p)
	}
	slices.SortFunc(out, func(a, b Plugin) int { return strings.Compare(a.ID, b.ID) })
	return out, probs
}

// Find 找一个装好的插件。
func (h *Host) Find(id string) (Plugin, error) {
	ps, _ := h.Scan()
	for _, p := range ps {
		if p.ID == id {
			return p, nil
		}
	}
	return Plugin{}, fmt.Errorf("没有装插件 %s", id)
}

// State 是一个插件进程的当前状态。
type State struct {
	State  string   `json:"state"`
	Detail string   `json:"detail,omitempty"` // 崩溃 / 启动失败的原因
	Logs   []string `json:"logs"`             // 最近的输出
	// Page 是插件自带设置页的地址（清单里有 page、插件在跑时才有），外壳内嵌显示它。
	// # 后面是这次启动的 key，页面拿它向插件证明自己是外壳打开的（浏览器不会把 # 后面发给服务器，别的网页也读不到）。
	Page string `json:"page,omitempty"`
}

// State 返回插件的进程状态（从没启动过 = stopped）。
func (h *Host) State(id string) State {
	h.mu.Lock()
	defer h.mu.Unlock()
	p := h.procs[id]
	if p == nil {
		return State{State: StateStopped, Logs: []string{}}
	}
	st := State{State: p.state, Detail: p.detail, Logs: append([]string{}, p.logs...)}
	if p.state == StateRunning {
		st.Page = p.page
	}
	return st
}

// Start 启动插件，values 是合好默认值的设置。已经在跑就先停掉再启动（设置变了时这样用）。
func (h *Host) Start(p Plugin, values map[string]any) error {
	h.Stop(p.ID)
	settings, err := json.Marshal(values)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(context.Background())
	cmd := exec.CommandContext(ctx, filepath.Join(p.Dir, p.Exec))
	cmd.Dir = p.Dir
	cmd.Env = append(os.Environ(), "VOX_PLUGIN_ID="+p.ID, "VOX_PLUGIN_SETTINGS="+string(settings))
	if h.opt.Env != nil {
		cmd.Env = append(cmd.Env, h.opt.Env()...)
	}
	var page string
	if p.Page != "" {
		addr, key, err := pageAddr()
		if err != nil {
			cancel()
			return fmt.Errorf("插件 %s 的设置页找不到空闲端口：%w", p.Name, err)
		}
		cmd.Env = append(cmd.Env, "VOX_PLUGIN_PAGE_ADDR="+addr, "VOX_PLUGIN_PAGE_KEY="+key)
		page = "http://" + addr + p.Page + "#key=" + key
	}
	// 让插件先自己收尾（比如关掉 VRChat 的「正在输入」），3 秒还不退再强杀。
	cmd.Cancel = func() error { return cmd.Process.Signal(os.Interrupt) }
	cmd.WaitDelay = 3 * time.Second
	setDeathSignal(cmd) // App 自己崩了也不留下孤儿插件（Linux）
	out, err := cmd.StdoutPipe()
	if err != nil {
		cancel()
		return err
	}
	cmd.Stderr = cmd.Stdout // 一起收
	pr := &proc{state: StateRunning, page: page, cancel: cancel, done: make(chan struct{})}
	if err := cmd.Start(); err != nil {
		cancel()
		pr.state, pr.detail, pr.cancel = StateBroken, "启动失败："+err.Error(), nil
		close(pr.done)
		h.set(p.ID, pr)
		return fmt.Errorf("插件 %s 启动失败：%w", p.Name, err)
	}
	h.set(p.ID, pr)
	log.Printf("插件 %s：已启动（pid %d）", p.ID, cmd.Process.Pid)
	go h.collect(p.ID, pr, out)
	go func() {
		err := cmd.Wait()
		h.mu.Lock()
		pr.cancel = nil
		if pr.asked {
			pr.state, pr.detail = StateStopped, ""
		} else {
			pr.state = StateCrashed
			pr.detail = exitText(err)
		}
		state, detail := pr.state, pr.detail
		h.mu.Unlock()
		close(pr.done)
		log.Printf("插件 %s：%s %s", p.ID, state, detail)
		h.changed()
	}()
	return nil
}

// pageAddr 给插件的设置页找一个本机空闲端口，并生成这次启动的 key。端口先占再放给插件，中间被别人抢走的话插件起不来，用户重启插件即可。
func pageAddr() (addr, key string, err error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", "", err
	}
	addr = ln.Addr().String()
	ln.Close()
	b := make([]byte, 16)
	if _, err := rand.Read(b); err != nil {
		return "", "", err
	}
	return addr, hex.EncodeToString(b), nil
}

func exitText(err error) string {
	var ee *exec.ExitError
	switch {
	case err == nil:
		return "插件自己退出了（退出码 0）"
	case errors.As(err, &ee) && ee.Exited():
		return fmt.Sprintf("插件异常退出（退出码 %d）", ee.ExitCode())
	default:
		return "插件异常退出：" + err.Error()
	}
}

func (h *Host) set(id string, p *proc) {
	h.mu.Lock()
	if old := h.procs[id]; old != nil && len(p.logs) == 0 {
		p.logs = old.logs // 重启时保留上一次的输出，直到有新的
	}
	h.procs[id] = p
	h.mu.Unlock()
	h.changed()
}

// collect 收插件的输出：记最近 LogLines 行，也写进 App 的日志。
func (h *Host) collect(id string, p *proc, r io.Reader) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 4096), 64<<10)
	first := true
	for sc.Scan() {
		line := sc.Text()
		log.Printf("插件 %s：%s", id, line)
		h.mu.Lock()
		if first {
			p.logs, first = nil, false
		}
		p.logs = append(p.logs, line)
		if len(p.logs) > LogLines {
			p.logs = p.logs[len(p.logs)-LogLines:]
		}
		h.mu.Unlock()
	}
}

// Stop 停插件并等它退出（没在跑什么都不做）。
func (h *Host) Stop(id string) {
	h.mu.Lock()
	p := h.procs[id]
	if p == nil || p.cancel == nil {
		h.mu.Unlock()
		return
	}
	p.asked = true
	p.cancel()
	h.mu.Unlock()
	<-p.done
}

// StopAll 停掉所有插件（App 退出时）。
func (h *Host) StopAll() {
	h.mu.Lock()
	ids := make([]string, 0, len(h.procs))
	for id := range h.procs {
		ids = append(ids, id)
	}
	h.mu.Unlock()
	var wg sync.WaitGroup
	for _, id := range ids {
		wg.Go(func() { h.Stop(id) })
	}
	wg.Wait()
}

// InstallDir 从本地文件夹安装（或升级）插件，装进用户插件目录。正在跑的同 id 插件由调用方先停。
func (h *Host) InstallDir(src string) (Plugin, error) {
	if h.opt.User == "" {
		return Plugin{}, errors.New("找不到用户插件目录")
	}
	return installDir(h.opt.User, src)
}

// InstallURL 从一个地址（.zip / .tar.gz）安装插件。
func (h *Host) InstallURL(ctx context.Context, url string) (Plugin, error) {
	if h.opt.User == "" {
		return Plugin{}, errors.New("找不到用户插件目录")
	}
	return installURL(ctx, h.opt.User, url)
}

// Remove 卸载用户装的插件（先停掉）。随 App 附带的插件卸载不了。
func (h *Host) Remove(id string) error {
	p, err := h.Find(id)
	if err != nil {
		return err
	}
	if p.Bundled {
		return errors.New("这个插件随 App 附带，不能卸载（不想用就停用）")
	}
	h.Stop(id)
	if err := os.RemoveAll(p.Dir); err != nil {
		return err
	}
	h.mu.Lock()
	delete(h.procs, id)
	h.mu.Unlock()
	h.changed()
	return nil
}

func (h *Host) changed() {
	if h.opt.OnChange != nil {
		h.opt.OnChange()
	}
}
