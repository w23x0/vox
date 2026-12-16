package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	"github.com/w23x0/Vox/contract"
)

// 以测试二进制跑 main，客户端与服务端只共享签好的凭证。真实命令不增加任何测试入口。
func TestVoxProcess(t *testing.T) {
	if os.Getenv("VOX_TEST_PROCESS") != "1" || len(os.Args) < 4 || os.Args[2] != "--" {
		return
	}
	os.Args = append([]string{"vox"}, os.Args[3:]...)
	flag.CommandLine = flag.NewFlagSet("vox", flag.ExitOnError)
	main()
	os.Exit(0)
}

func TestCollaborationCLI(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("退出测试使用 Unix 信号")
	}
	for _, test := range []string{"service", "delegated", "caption", "multi-service", "multi-delegated", "multi-text"} {
		t.Run(test, func(t *testing.T) {
			scenario := strings.TrimPrefix(test, "multi-")
			multi := test != scenario
			op := "translate"
			if scenario == "caption" || scenario == "text" {
				op = "caption"
			}
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			home := t.TempDir()
			binary, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			cmd := func(args ...string) *exec.Cmd {
				c := exec.CommandContext(ctx, binary, append([]string{"-test.run=^TestVoxProcess$", "--"}, args...)...)
				c.Dir = home
				c.Env = []string{"HOME=" + home, "XDG_CONFIG_HOME=" + home, "VOX_TEST_PROCESS=1", "GORACE=atexit_sleep_ms=0"}
				return c
			}
			run := func(args ...string) string {
				t.Helper()
				b, err := cmd(args...).Output()
				if err != nil {
					t.Fatalf("%s failed: %v", args[0], err)
				}
				return strings.TrimSpace(string(b))
			}
			a, b := run("id", "-identity", "a.id"), run("id", "-identity", "b.id")
			issue := func(role, rights string) {
				t.Helper()
				args := []string{"token", "issue", "-identity", "s.id", "-session", "game-1", "-rights", rights}
				if role == "a" {
					args = append(args, "-holder", a, "-to", b)
				} else {
					args = append(args, "-holder", b, "-from", a)
				}
				if rights != "plan" {
					args = append(args, "-lang", "en")
				}
				if rights == "translate" {
					args = append(args, "-model", "live", "-pay", scenario)
				}
				if err := os.WriteFile(filepath.Join(home, role+"."+rights), []byte(run(args...)), 0600); err != nil {
					t.Fatal(err)
				}
			}
			if multi {
				c := run("id", "-identity", "c.id")
				issueGroup(t, home, run, scenario, a, b, c)
			} else {
				issue("a", "plan")
				issue("b", "plan")
				issue("a", op)
				issue("b", "caption")
			}
			audio := bytes.Repeat([]byte{1, 2, 3, 4}, 12000)
			var count, issued atomic.Int32
			vendor := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if scenario == "delegated" {
					if r.URL.Path == "/v1beta/auth_tokens" {
						if r.Header.Get("X-Goog-Api-Key") != "client-private-key" {
							t.Error("wrong token issuer")
						}
						issued.Add(1)
						fmt.Fprint(w, `{"name":"auth_tokens/example","uses":1}`)
						return
					}
					count.Add(1)
					acceptLiveGrant(t, ctx, w, r, audio)
					return
				}
				count.Add(1)
				if r.Header.Get("Authorization") != "Bearer test-private-key" {
					t.Error("incorrect credential")
				}
				ws, err := websocket.Accept(w, r, nil)
				if err != nil {
					t.Error(err)
					return
				}
				defer ws.CloseNow()
				send := func(event string) {
					if err := ws.Write(ctx, websocket.MessageText, []byte(event)); err != nil {
						t.Error(err)
					}
				}
				send(`{"type":"session.created"}`)
				var config struct {
					Session struct {
						Translation struct{ Language string }
						Output      []string `json:"output_modalities"`
					}
				}
				if wsjson.Read(ctx, ws, &config) != nil || config.Session.Translation.Language != "en" || strings.Join(config.Session.Output, ",") != "text" {
					t.Error("unexpected setup")
					return
				}
				send(`{"type":"session.updated"}`)
				var got []byte
				for {
					var event struct{ Type, Audio string }
					if err := wsjson.Read(ctx, ws, &event); err != nil {
						t.Error(err)
						return
					}
					if event.Type == "session.finish" {
						break
					}
					data, err := base64.StdEncoding.DecodeString(event.Audio)
					if err != nil || event.Type != "input_audio_buffer.append" {
						t.Error("unexpected upstream event")
						return
					}
					got = append(got, data...)
				}
				if !bytes.Equal(got, audio) {
					t.Errorf("audio changed: %d bytes", len(got))
				}
				send(`{"type":"conversation.item.input_audio_transcription.completed","item_id":"s1","transcript":"private-source"}`)
				send(`{"type":"conversation.item.created","item":{"id":"t1"},"previous_item_id":"s1"}`)
				send(`{"type":"response.text.delta","item_id":"t1","delta":"private-preview"}`)
				send(`{"type":"response.text.done","item_id":"t1","text":"private-final"}`)
				send(`{"type":"session.finished"}`)
			}))
			defer vendor.Close()
			serverArgs := []string{"-addr", "127.0.0.1:0", "-identity", "s.id", "-plan"}
			if op == "translate" {
				cfg := fmt.Sprintf(`{"profiles":{"live":{"driver":"dashscope","config":{"model":"qwen3.8-livetranslate-flash-realtime","api_key_env":"VOX_TEST_KEY","endpoint":%q}}},"policy":{"service":["live"],"max_calls_per_token":1,"max_audio_seconds_per_token":3,"max_session_seconds":10,"max_concurrent":1}}`, vendor.URL)
				if scenario == "delegated" {
					cfg = fmt.Sprintf(`{"policy":{"delegated":{"live":{"driver":"gemini","model":"gemini-4-live-translate","endpoint":%q,"api_version":"v1beta"}},"max_calls_per_token":1,"max_audio_seconds_per_token":3,"max_session_seconds":10,"max_concurrent":1}}`, vendor.URL)
					user := fmt.Sprintf(`{"tenants":[{"id":"local","profiles":{"mine":{"driver":"gemini","config":{"api_key_env":"CLIENT_SECRET","model":"gemini-4-live-translate","endpoint":%q}}}}]}`, vendor.URL)
					if err := os.WriteFile(filepath.Join(home, "local.json"), []byte(user), 0600); err != nil {
						t.Fatal(err)
					}
				}
				if err := os.WriteFile(filepath.Join(home, "cfg.json"), []byte(cfg), 0600); err != nil {
					t.Fatal(err)
				}
				serverArgs = append(serverArgs, "-translate-config", "cfg.json")
			} else if multi {
				serverArgs = append(serverArgs, "-flow")
			} else {
				serverArgs = append(serverArgs, "-relay")
			}
			server := cmd(serverArgs...)
			server.Env = append(server.Env, "VOX_TEST_KEY=test-private-key")
			stderr, err := server.StderrPipe()
			if err != nil {
				t.Fatal(err)
			}
			if err := server.Start(); err != nil {
				t.Fatal(err)
			}
			defer func() {
				if server.ProcessState == nil {
					_ = server.Process.Kill()
					_ = server.Wait()
				}
			}()
			var logs bytes.Buffer
			scanner := bufio.NewScanner(io.TeeReader(stderr, &logs))
			var url string
			for scanner.Scan() {
				if strings.Contains(scanner.Text(), "msg=listening") {
					for _, field := range strings.Fields(scanner.Text()) {
						if strings.HasPrefix(field, "addr=127.0.0.1:") {
							url = "ws://" + strings.TrimPrefix(field, "addr=") + "/v1/node"
						}
					}
					break
				}
			}
			if url == "" {
				t.Fatal("server failed to start")
			}
			if multi {
				runGroup(t, cmd, scenario, url, audio)
			} else {
				recv := cmd("captions", "-identity", "b.id", "-url", url, "-token-file", "b.caption", "-plan-file", "b.plan")
				var captions, receiverLog bytes.Buffer
				recv.Stdout, recv.Stderr = &captions, &receiverLog
				if err := recv.Start(); err != nil {
					t.Fatal(err)
				}
				defer func() {
					if recv.ProcessState == nil {
						_ = recv.Process.Kill()
						_ = recv.Wait()
					}
				}()
				args := []string{"-identity", "a.id", "-url", url, "-token-file", "a." + op, "-plan-file", "a.plan", "-track", "mic1"}
				var send *exec.Cmd
				if op == "translate" {
					if scenario == "delegated" {
						args = append(args, "-config", "local.json", "-profile", "mine")
					}
					send = cmd(append([]string{"translate", "-model", "live", "-pay", scenario, "-send-voice"}, args...)...)
					if scenario == "delegated" {
						send.Env = append(send.Env, "CLIENT_SECRET=client-private-key")
					}
					send.Stdin = bytes.NewReader(audio)
				} else {
					send = cmd(append([]string{"captions"}, args...)...)
					send.Stdin = strings.NewReader(`{"role":"target","id":"t1","text":"private-preview"}
{"role":"target","id":"t1","text":"private-final","final":true}
`)
				}
				out, err := send.CombinedOutput()
				if err != nil || !strings.Contains(string(out), "协商通过") {
					t.Fatalf("sender: %v %s", err, out)
				}
				if err := recv.Wait(); err != nil || !strings.Contains(receiverLog.String(), "协商通过") {
					t.Fatalf("receiver: %v %s", err, receiverLog.String())
				}
				decoder := json.NewDecoder(&captions)
				want := []string{"private-preview", "private-final"}
				if scenario == "delegated" {
					want[1] = want[0]
				}
				var sentence string
				for i, text := range want {
					var c contract.Caption
					if err := decoder.Decode(&c); err != nil || c.Role != contract.CaptionTarget || c.ID == "" || (i == 1 && c.ID != sentence) || c.Text != text || c.Final != (i == 1) {
						t.Fatalf("caption %d: %+v %v", i, c, err)
					}
					sentence = c.ID
				}
				if decoder.Decode(new(any)) != io.EOF {
					t.Fatal("unexpected extra output")
				}
			}
			if err := server.Process.Signal(os.Interrupt); err != nil {
				t.Fatal(err)
			}
			for scanner.Scan() {
			}
			if err := server.Wait(); err != nil {
				t.Fatal(err)
			}
			if op == "translate" {
				if count.Load() != 1 || strings.Count(logs.String(), "payment="+scenario) != 1 || (scenario == "delegated" && issued.Load() != 1) {
					t.Fatal("wrong invocation count or billing")
				}
				for _, key := range []string{"model_first=", "model_final="} {
					if strings.Count(logs.String(), key) != 1 {
						t.Fatal("missing or duplicate timing field", key)
					}
				}
			} else if count.Load() != 0 {
				t.Fatal("model called in relay mode")
			}
			for _, s := range []string{"vt1.", "client-private-key", "auth_tokens/example", "test-private-key", "private-source", "private-preview", "private-final"} {
				if strings.Contains(logs.String(), s) {
					t.Fatal("credential or content in server log")
				}
			}
		})
	}
}

func acceptLiveGrant(t *testing.T, ctx context.Context, w http.ResponseWriter, r *http.Request, want []byte) {
	if !strings.HasSuffix(r.URL.Path, ".BidiGenerateContentConstrained") || r.Header.Get("Authorization") != "Token auth_tokens/example" || r.Header.Get("X-Goog-Api-Key") != "" {
		t.Error("delegated credential required")
	}
	ws, err := websocket.Accept(w, r, nil)
	if err != nil {
		t.Error(err)
		return
	}
	defer ws.CloseNow()
	_, setup, err := ws.Read(ctx)
	if err != nil || !bytes.Contains(setup, []byte("models/gemini-4-live-translate")) {
		t.Error("bad setup")
		return
	}
	if err := ws.Write(ctx, websocket.MessageText, []byte(`{"setupComplete":{}}`)); err != nil {
		t.Error(err)
		return
	}
	var got []byte
	for {
		var m struct {
			RealtimeInput struct {
				Audio          struct{ Data []byte }
				AudioStreamEnd bool
			}
		}
		if err := wsjson.Read(ctx, ws, &m); err != nil {
			t.Error(err)
			return
		}
		if m.RealtimeInput.AudioStreamEnd {
			break
		}
		got = append(got, m.RealtimeInput.Audio.Data...)
	}
	if !bytes.Equal(got, want) {
		t.Errorf("delegated audio: %d bytes", len(got))
	}
	for _, v := range []string{`{"serverContent":{"outputTranscription":{"text":"private-preview"}}}`, `{"serverContent":{"turnComplete":true}}`} {
		if err := ws.Write(ctx, websocket.MessageText, []byte(v)); err != nil {
			t.Error(err)
			return
		}
	}
	_, _, _ = ws.Read(ctx)
}
