// Command fake 是隔离测试用的假桌面服务，只在私有沙盒里跑（见 ../sandbox.sh），不对真实桌面、真实服务用。
//
//	fake portal              充当 xdg-desktop-portal 的 GlobalShortcuts（app/internal/fakeportal）：
//	                         绑定时「用户」同意并分配 Ctrl+Space，打印 "ready"
//	fake press|release <id>  模拟按下 / 松开绑定的键（经假 portal 发 Activated / Deactivated）
//	fake binds               打印假 portal 收到的绑定次数
//	fake asr <地址> <模式文件>  本地假的百炼整段识别接口：模式文件内容是 deny 时回 401（密钥不对），
//	                         否则回「沙盒里的一句话。」；每个请求打印一行 JSON（音频字节数、采样率、峰值）
package main

import (
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"

	"github.com/godbus/dbus/v5"

	"github.com/w23x0/Vox/app/internal/fakeportal"
)

func main() {
	if len(os.Args) < 2 {
		fail("用法：fake portal | press <id> | release <id> | binds | asr <地址> <模式文件>")
	}
	switch os.Args[1] {
	case "portal":
		conn, err := dbus.ConnectSessionBus()
		if err != nil {
			fail(err)
		}
		if _, err := fakeportal.Serve(conn, 2); err != nil {
			fail(err)
		}
		fmt.Println("ready")
		select {}
	case "press", "release", "binds":
		conn, err := dbus.ConnectSessionBus()
		if err != nil {
			fail(err)
		}
		obj := conn.Object("org.freedesktop.portal.Desktop", "/org/freedesktop/portal/desktop")
		if os.Args[1] == "binds" {
			var n int32
			if err := obj.Call(fakeportal.ControlName+".Binds", 0).Store(&n); err != nil {
				fail(err)
			}
			fmt.Println(n)
			return
		}
		if len(os.Args) != 3 {
			fail("缺少动作 ID")
		}
		method := map[string]string{"press": "Press", "release": "Release"}[os.Args[1]]
		if err := obj.Call(fakeportal.ControlName+"."+method, 0, os.Args[2]).Err; err != nil {
			fail(err)
		}
	case "asr":
		if len(os.Args) != 4 {
			fail("用法：fake asr <地址> <模式文件>")
		}
		asr(os.Args[2], os.Args[3])
	default:
		fail("未知子命令 " + os.Args[1])
	}
}

func fail(v any) {
	fmt.Fprintln(os.Stderr, "fake:", v)
	os.Exit(1)
}

func asr(addr, modeFile string) {
	http.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Model string `json:"model"`
			Input struct {
				Messages []struct {
					Content []struct {
						InputAudio struct {
							Data string `json:"data"`
						} `json:"input_audio"`
					} `json:"content"`
				} `json:"messages"`
			} `json:"input"`
		}
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &body)
		info := map[string]any{"path": r.URL.Path, "model": body.Model, "auth": r.Header.Get("Authorization") == "Bearer sk-sandbox"}
		if len(body.Input.Messages) == 1 && len(body.Input.Messages[0].Content) > 0 {
			wav, _ := base64.StdEncoding.DecodeString(strings.TrimPrefix(body.Input.Messages[0].Content[0].InputAudio.Data, "data:audio/wav;base64,"))
			if len(wav) >= 44 {
				info["rate"] = binary.LittleEndian.Uint32(wav[24:])
				info["bytes"] = len(wav) - 44
				peak := 0
				for i := 44; i+1 < len(wav); i += 2 {
					v := int(int16(binary.LittleEndian.Uint16(wav[i:])))
					peak = max(peak, v, -v)
				}
				info["peak"] = peak
			}
		}
		line, _ := json.Marshal(info)
		fmt.Println(string(line))
		mode, _ := os.ReadFile(modeFile)
		if strings.TrimSpace(string(mode)) == "deny" {
			w.WriteHeader(401)
			io.WriteString(w, `{"code":"InvalidApiKey","message":"Invalid API-key provided.","request_id":"sandbox"}`)
			return
		}
		io.WriteString(w, `{"output":{"text":"沙盒里的一句话。"},"request_id":"sandbox"}`)
	})
	fmt.Fprintln(os.Stderr, "fake asr listening on", addr)
	fail(http.ListenAndServe(addr, nil))
}
