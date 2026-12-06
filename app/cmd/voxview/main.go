// Command voxview 在本机提供字幕观看平台：回放录制的字幕快照（app/captionfeed 格式），
// 多个显示策略并排同步播放，打分和备注存成本地 JSON。只监听 127.0.0.1，录制和音频不离开本机。
//
//	cd app && ./view.sh          # 构建页面并启动，打开它打印出的地址
//	go run ./cmd/voxview -dir ~/my-recordings
//
// 接口：
//
//	GET  /                   回放页面（frontend/viewer-dist，由 npm run build:viewer 生成）
//	GET  /api/style          默认字幕样式（captionstyle.Default()，各预设在它的外观上画）
//	GET  /api/presets        显示行为预设（captionstyle.Presets()）
//	GET  /api/recordings     -dir 下所有 .jsonl 的相对路径
//	GET  /rec/<路径>          录制与音频文件（支持 Range，音频可拖动）
//	GET  /api/ratings/<轮次>  读取打分（还没有时返回 null）
//	PUT  /api/ratings/<轮次>  保存打分到 <dir>/ratings/<轮次>.json
package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/w23x0/Vox/app/captionstyle"
)

var roundName = regexp.MustCompile(`^[a-z0-9-]{1,40}$`)

func main() {
	addr := flag.String("addr", "127.0.0.1:8737", "监听地址（只应是本机地址）")
	dir := flag.String("dir", "recordings", "录制目录（递归查找 .jsonl）；打分存在它下面的 ratings/")
	web := flag.String("web", "frontend/viewer-dist", "回放页面的构建产物目录")
	flag.Parse()

	if err := run(*addr, *dir, *web); err != nil {
		fmt.Fprintln(os.Stderr, "voxview:", err)
		os.Exit(1)
	}
}

func run(addr, dir, web string) error {
	if host, _, err := net.SplitHostPort(addr); err != nil || !net.ParseIP(host).IsLoopback() {
		return fmt.Errorf("-addr 必须是本机回环地址，得到 %q", addr)
	}
	if _, err := os.Stat(filepath.Join(web, "index.html")); err != nil {
		return fmt.Errorf("找不到回放页面 %s/index.html，先在 app/frontend 里 npm run build:viewer（或用 app/view.sh）", web)
	}
	dir, _ = filepath.Abs(dir)

	mux := http.NewServeMux()
	mux.Handle("GET /", http.FileServer(http.Dir(web)))
	mux.Handle("GET /rec/", http.StripPrefix("/rec/", http.FileServer(http.Dir(dir))))
	mux.HandleFunc("GET /api/style", func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, 200, captionstyle.Default()) })
	mux.HandleFunc("GET /api/presets", func(w http.ResponseWriter, _ *http.Request) { writeJSON(w, 200, captionstyle.Presets()) })
	mux.HandleFunc("GET /api/recordings", func(w http.ResponseWriter, _ *http.Request) {
		list, err := recordings(dir)
		if err != nil {
			writeJSON(w, 500, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 200, list)
	})
	mux.HandleFunc("GET /api/ratings/{round}", func(w http.ResponseWriter, r *http.Request) {
		p, ok := ratingsPath(dir, r.PathValue("round"))
		if !ok {
			http.Error(w, "bad round", 400)
			return
		}
		b, err := os.ReadFile(p)
		if errors.Is(err, fs.ErrNotExist) {
			writeJSON(w, 200, nil) // 还没打过分
			return
		}
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write(b)
	})
	mux.HandleFunc("PUT /api/ratings/{round}", func(w http.ResponseWriter, r *http.Request) {
		p, ok := ratingsPath(dir, r.PathValue("round"))
		if !ok {
			writeJSON(w, 400, map[string]string{"error": "bad round"})
			return
		}
		body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		if err != nil || !json.Valid(body) {
			writeJSON(w, 400, map[string]string{"error": "body must be JSON"})
			return
		}
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err == nil {
			err = os.WriteFile(p, body, 0o644)
		}
		if err != nil {
			writeJSON(w, 500, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 200, map[string]string{"path": p})
	})

	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	fmt.Printf("字幕观看平台：http://%s/\n录制目录：%s\n", ln.Addr(), dir)
	return http.Serve(ln, localOnly(ln.Addr().String(), mux))
}

// localOnly 挡住别的网页借浏览器打本机端口：Host 必须是本机地址（防 DNS 重绑定），
// 写请求的 Origin 必须是本页面自己。
func localOnly(self string, h http.Handler) http.Handler {
	_, port, _ := net.SplitHostPort(self)
	okHost := map[string]bool{self: true, "localhost:" + port: true, "[::1]:" + port: true}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !okHost[r.Host] {
			http.Error(w, "forbidden host", http.StatusForbidden)
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			if o := r.Header.Get("Origin"); o != "" && o != "http://"+r.Host {
				http.Error(w, "forbidden origin", http.StatusForbidden)
				return
			}
		}
		h.ServeHTTP(w, r)
	})
}

func ratingsPath(dir, round string) (string, bool) {
	if !roundName.MatchString(round) {
		return "", false
	}
	return filepath.Join(dir, "ratings", round+".json"), true
}

func recordings(dir string) ([]string, error) {
	var out []string
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() && strings.HasSuffix(p, ".jsonl") {
			rel, _ := filepath.Rel(dir, p)
			out = append(out, filepath.ToSlash(rel))
		}
		return nil
	})
	if errors.Is(err, fs.ErrNotExist) {
		return []string{}, nil
	}
	// 样例排在最前面，其余按名字。
	sort.SliceStable(out, func(i, j int) bool {
		si, sj := strings.HasPrefix(out[i], "samples/"), strings.HasPrefix(out[j], "samples/")
		if si != sj {
			return si
		}
		return out[i] < out[j]
	})
	if out == nil {
		out = []string{}
	}
	return out, err
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	if err := json.NewEncoder(w).Encode(v); err != nil {
		log.Printf("write: %v", err)
	}
}
