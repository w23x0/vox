package pairing

// 节点入口：配对的节点凭配对码里的凭证连进来（/v1/node），只放行此刻还在名单里的机器。
//
// 为什么单独开一个端口、而不是把本机接口（127.0.0.1:8080）改听所有地址：本机接口靠本机令牌鉴权，
// 那把令牌是给本机插件用的，不该暴露到网络上。节点入口只挂 /v1/node 一个路径，鉴权全在节点协议里
// （本机签的凭证 + 对方证明自己是名单里的那台机器），本机接口照旧只听本机。
//
// 只在有人持有（Hold）时打开：配对插件在跑时一直持有，停用插件（或插件退出）就关掉、断开所有连接。

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"syscall"
	"time"

	"github.com/w23x0/Vox/gateway/nodegw"
	"github.com/w23x0/Vox/node"
)

// entry 是节点入口的运行状态（受 Host.mu 保护）。
type entry struct {
	http       *http.Server
	ln         net.Listener
	err        string
	stopRV     context.CancelFunc // 挂在牵线节点上的那个循环
	registered bool
	rvErr      string
}

// Hold 打开节点入口（第一个持有者时真的开），返回的函数放手（最后一个放手时关掉并断开所有连接）。
// 开不起来只记在状态里。
func (h *Host) Hold() (release func()) {
	h.mu.Lock()
	h.holds++
	if h.holds == 1 {
		h.listenLocked()
	}
	h.mu.Unlock()
	h.changed()
	var released bool
	return func() {
		h.mu.Lock()
		if released {
			h.mu.Unlock()
			return
		}
		released = true
		if h.holds == 0 { // Close 之后才放手
			h.mu.Unlock()
			return
		}
		h.holds--
		last := h.holds == 0
		if last {
			h.closeLocked()
		}
		h.mu.Unlock()
		if last {
			h.recheck() // 没在听时 admit 一律不放行：断开进行中的连接
		}
		h.changed()
	}
}

// admit 只放行此刻还在配对名单里的节点。凭证（签名、过期、撤销）和对方的身份已由节点协议验过。
func (h *Host) admit(c node.Caller, _ node.Request) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.ent.http == nil {
		return errors.New("对方没开配对")
	}
	if _, ok := h.friendLocked(c.ID); !ok {
		return errors.New("你不在对方的配对名单里")
	}
	return nil
}

func (h *Host) listenLocked() {
	h.ent.err = ""
	if h.srv == nil {
		h.ent.err = errNoIdentity.Error()
		return
	}
	addr := h.o.Addr
	if addr == "" {
		addr = ":" + strconv.Itoa(h.port())
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		if errors.Is(err, syscall.EADDRINUSE) {
			h.ent.err = fmt.Sprintf("端口 %d 已被占用（可能开着 vox -node），在设置里换一个端口", h.port())
		} else {
			h.ent.err = err.Error()
		}
		return
	}
	mux := http.NewServeMux()
	mux.Handle("GET "+nodegw.Path, nodegw.Handler(h.srv))
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 10 * time.Second, MaxHeaderBytes: 16 << 10}
	h.ent.http, h.ent.ln = srv, ln
	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			h.mu.Lock()
			if h.ent.http == srv {
				h.ent.http, h.ent.ln, h.ent.err = nil, nil, err.Error()
			}
			h.mu.Unlock()
			h.changed()
		}
	}()
	if h.cfg.Rendezvous != "" && h.cfg.RendezvousToken != "" {
		ctx, cancel := context.WithCancel(context.Background())
		h.ent.stopRV = cancel
		go h.register(ctx, h.cfg.Rendezvous, h.cfg.RendezvousToken)
	}
}

// register 把本机挂在牵线节点上，配对的节点经它牵线后点对点（WebRTC，打洞）连进来，进的是同一个 nodegw.Server。
func (h *Host) register(ctx context.Context, url, token string) {
	err := h.srv.Register(ctx, nodegw.RegisterOptions{URL: url, Token: token, RTC: h.o.RTC, OnState: func(ok bool, err error) {
		h.mu.Lock()
		if ctx.Err() == nil {
			h.ent.registered, h.ent.rvErr = ok, ""
			if err != nil {
				h.ent.rvErr = err.Error()
			}
		}
		h.mu.Unlock()
		h.changed()
	}})
	if ctx.Err() == nil && err != nil {
		h.mu.Lock()
		h.ent.registered, h.ent.rvErr = false, "牵线节点不收本机的凭证："+err.Error()
		h.mu.Unlock()
		h.changed()
	}
}

// closeLocked 关监听、离开牵线节点。进行中的连接由调用方随后 recheck 断开（WebSocket 被 hijack 了，Shutdown 管不到）。
func (h *Host) closeLocked() {
	if h.ent.stopRV != nil {
		h.ent.stopRV()
		h.ent.stopRV = nil
	}
	h.ent.registered, h.ent.rvErr = false, ""
	if h.ent.http == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = h.ent.http.Shutdown(ctx)
	h.ent.http, h.ent.ln = nil, nil
}

// reopenLocked 按新设置重开（端口、牵线节点变了）。
func (h *Host) reopenLocked() {
	h.closeLocked()
	h.listenLocked()
}

// watchRevocations 每秒重查一次进行中的连接：撤销名单是和 vox 命令行共用的文件，
// 在命令行里 vox token revoke 也要能断开 App 上正在进行的会话（和 vox -node 的行为一致）。
func (h *Host) watchRevocations() {
	t := time.NewTicker(time.Second)
	defer t.Stop()
	for {
		select {
		case <-h.done:
			return
		case <-t.C:
			h.recheck()
		}
	}
}

func (h *Host) recheck() {
	if h.srv != nil {
		h.srv.Recheck()
	}
}

// Close 关掉节点入口、停掉本机正在说的话（App 退出时）。不改存盘的设置。之后 Host 不再使用。
func (h *Host) Close() {
	h.closeOnce.Do(func() { close(h.done) })
	h.mu.Lock()
	h.holds = 0
	h.closeLocked()
	outs := make([]*outgoing, 0, len(h.out))
	for o := range h.out {
		outs = append(outs, o)
	}
	h.mu.Unlock()
	h.recheck()
	for _, o := range outs {
		o.speaker.Close()
	}
}

// ListenAddr 返回实际监听的地址（测试用：端口给 0 时由系统分配）。没在听时为空。
func (h *Host) ListenAddr() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.ent.ln == nil {
		return ""
	}
	return h.ent.ln.Addr().String()
}

// urls 按本机网卡列出别的机器能连的地址：回环和链路本地地址对别的机器没用，不列。
func urls(port int) []string {
	var out []string
	ifs, err := net.Interfaces()
	if err != nil {
		return nil
	}
	for _, ifc := range ifs {
		if ifc.Flags&net.FlagUp == 0 || ifc.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, _ := ifc.Addrs()
		for _, a := range addrs {
			ipn, ok := a.(*net.IPNet)
			if !ok || !ipn.IP.IsGlobalUnicast() {
				continue
			}
			out = append(out, "ws://"+net.JoinHostPort(ipn.IP.String(), itoa(port))+nodegw.Path)
		}
	}
	return out
}
