// Command vox-pairing 是 Vox 的熟人配对插件：一个独立运行的小程序，由桌面外壳按插件清单（plugin.json）启动。
//
// 它只做配对和开关，真正的事都在外壳里（app/pairing）：机器身份、凭证、连接、短期令牌都不经过这里，
// 插件拿到的只有本机令牌和外壳给的状态。具体两件事：
//
//   - 一直连着外壳的 /v1/plugin/pairing/hold：连着期间外壳的节点入口开着，插件停了（或崩了）入口就关。
//   - 在外壳给的本机地址（VOX_PLUGIN_PAGE_ADDR）上提供自带的设置页（配对码、熟人列表、允许开关、对某人说话、
//     端口和地址），页面的 /api/… 请求转给外壳的 /v1/plugin/pairing/…。页面要带外壳给的 key（VOX_PLUGIN_PAGE_KEY），
//     别的网页拿不到它，调不动这些接口。
package main

import (
	"context"
	"crypto/subtle"
	"embed"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/coder/websocket"
)

//go:embed page
var page embed.FS

func main() {
	log.SetFlags(0) // 外壳收输出时自己加时间和前缀
	base, token := os.Getenv("VOX_URL"), os.Getenv("VOX_TOKEN")
	addr, key := os.Getenv("VOX_PLUGIN_PAGE_ADDR"), os.Getenv("VOX_PLUGIN_PAGE_KEY")
	if base == "" || token == "" || addr == "" || key == "" {
		log.Fatal("缺少 VOX_URL / VOX_TOKEN / VOX_PLUGIN_PAGE_ADDR / VOX_PLUGIN_PAGE_KEY：这个插件要由 Vox 启动")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		log.Fatalf("设置页开不起来：%v", err)
	}
	srv := &http.Server{Handler: handler(base, token, addr, key), ReadHeaderTimeout: 10 * time.Second}
	go srv.Serve(ln)
	log.Printf("设置页在 http://%s/", addr)
	hold(ctx, base, token)
	sctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	srv.Shutdown(sctx)
}

// hold 一直连着外壳的 /v1/plugin/pairing/hold（断了 1 秒起、最长 10 秒重连），直到 ctx 结束。
func hold(ctx context.Context, base, token string) {
	u, err := holdURL(base, token)
	if err != nil {
		log.Fatal(err)
	}
	backoff := time.Second
	for {
		connected, err := holdOnce(ctx, u)
		if ctx.Err() != nil {
			return
		}
		if connected {
			backoff = time.Second
		}
		log.Printf("和 Vox 的连接断了，%v 后重连：%v", backoff, err)
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, 10*time.Second)
	}
}

func holdURL(base, token string) (string, error) {
	u, err := url.Parse(base)
	if err != nil {
		return "", fmt.Errorf("VOX_URL 不对：%w", err)
	}
	switch u.Scheme {
	case "http":
		u.Scheme = "ws"
	case "https":
		u.Scheme = "wss"
	default:
		return "", fmt.Errorf("VOX_URL 要以 http:// 或 https:// 开头：%q", base)
	}
	u.Path = "/v1/plugin/pairing/hold"
	u.RawQuery = url.Values{"token": {token}}.Encode()
	return u.String(), nil
}

// holdOnce 连一次，连着直到断开或 ctx 结束（结束时正常关闭，外壳立刻关掉节点入口）。返回是否连上过。
func holdOnce(ctx context.Context, u string) (bool, error) {
	dctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	c, _, err := websocket.Dial(dctx, u, nil)
	cancel()
	if err != nil {
		return false, err
	}
	log.Printf("已连上 Vox，节点入口开着")
	rctx := c.CloseRead(ctx)
	<-rctx.Done()
	if ctx.Err() != nil {
		c.Close(websocket.StatusNormalClosure, "插件停止")
		return true, nil
	}
	c.CloseNow()
	return true, errors.New("连接断开")
}

// handler 是设置页：静态页面，加上转给外壳的 /api/…。
func handler(base, token, addr, key string) http.Handler {
	mux := http.NewServeMux()
	mux.Handle("/", http.FileServerFS(sub(page, "page")))
	mux.HandleFunc("/api/", func(w http.ResponseWriter, r *http.Request) {
		// 页面把 key 放在请求头里（它从地址的 # 后面读到）。别的网页读不到 key，也设不了这个头而不先被浏览器预检拦下。
		got := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		if subtle.ConstantTimeCompare([]byte(got), []byte(key)) != 1 {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		proxy(w, r, base, token)
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// 只认外壳给的这个地址（防 DNS 重绑定：别的域名解析到 127.0.0.1 来调）。
		if r.Host != addr {
			http.Error(w, "wrong host", http.StatusMisdirectedRequest)
			return
		}
		mux.ServeHTTP(w, r)
	})
}

// proxy 把 /api/<rest> 转给外壳的 /v1/plugin/pairing/<rest>，带上本机令牌。
func proxy(w http.ResponseWriter, r *http.Request, base, token string) {
	rest := strings.TrimPrefix(r.URL.Path, "/api")
	if rest == "/" {
		rest = ""
	}
	switch r.Method {
	case http.MethodGet, http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	req, err := http.NewRequestWithContext(r.Context(), r.Method, strings.TrimRight(base, "/")+"/v1/plugin/pairing"+rest, io.LimitReader(r.Body, 64<<10))
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadGateway)
		fmt.Fprintf(w, `{"error":%q}`, "连不上 Vox 的本机接口（在「接口」页打开它）："+err.Error())
		return
	}
	defer resp.Body.Close()
	w.Header().Set("Content-Type", resp.Header.Get("Content-Type"))
	w.WriteHeader(resp.StatusCode)
	io.Copy(w, resp.Body)
}

func sub(f embed.FS, dir string) fs.FS {
	s, err := fs.Sub(f, dir)
	if err != nil {
		panic(err)
	}
	return s
}
