package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"flag"
	"fmt"
	"image"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/stream"
)

// 以测试二进制跑 main，客户端只知道服务地址和会话名。真实命令不增加任何测试入口。
func TestVoxProcess(t *testing.T) {
	if os.Getenv("VOX_TEST_PROCESS") != "1" || len(os.Args) < 4 || os.Args[2] != "--" {
		return
	}
	os.Args = append([]string{"vox"}, os.Args[3:]...)
	flag.CommandLine = flag.NewFlagSet("vox", flag.ExitOnError)
	main()
	os.Exit(0)
}

type process struct {
	*testing.T
	ctx  context.Context
	home string
}

func newProcess(t *testing.T) process {
	if runtime.GOOS == "windows" {
		t.Skip("退出测试使用 Unix 信号")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	t.Cleanup(cancel)
	return process{t, ctx, t.TempDir()}
}

func (p process) cmd(args ...string) *exec.Cmd {
	p.Helper()
	binary, err := os.Executable()
	if err != nil {
		p.Fatal(err)
	}
	c := exec.CommandContext(p.ctx, binary, append([]string{"-test.run=^TestVoxProcess$", "--"}, args...)...)
	c.Dir = p.home
	c.Env = []string{"HOME=" + p.home, "XDG_CONFIG_HOME=" + p.home, "VOX_TEST_PROCESS=1", "GORACE=atexit_sleep_ms=0"}
	return c
}

func (p process) device(name string) string {
	p.Helper()
	b, err := p.cmd("id", "-identity", name+".id").Output()
	if err != nil {
		p.Fatal(err)
	}
	return strings.TrimSpace(string(b))
}

func (p process) write(name string, v any) {
	p.Helper()
	b, ok := v.(string)
	if !ok {
		raw, err := json.Marshal(v)
		if err != nil {
			p.Fatal(err)
		}
		b = string(raw)
	}
	// 先写好再换上去，服务不会读到半份。
	tmp := filepath.Join(p.home, name+".tmp")
	if err := os.WriteFile(tmp, []byte(b), 0600); err != nil {
		p.Fatal(err)
	}
	if err := os.Rename(tmp, filepath.Join(p.home, name)); err != nil {
		p.Fatal(err)
	}
}

type output struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (o *output) Write(b []byte) (int, error) { o.mu.Lock(); defer o.mu.Unlock(); return o.b.Write(b) }
func (o *output) String() string              { o.mu.Lock(); defer o.mu.Unlock(); return o.b.String() }

func (p process) until(what string, ok func() bool) {
	p.Helper()
	for !ok() {
		if p.ctx.Err() != nil {
			p.Fatal("没有等到：", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func (p process) start(c *exec.Cmd) (stdout, stderr *output) {
	p.Helper()
	stdout, stderr = new(output), new(output)
	c.Stdout, c.Stderr = stdout, stderr
	if err := c.Start(); err != nil {
		p.Fatal(err)
	}
	p.Cleanup(func() {
		if c.ProcessState == nil {
			_ = c.Process.Kill()
			_ = c.Wait()
		}
	})
	return stdout, stderr
}

// serve 开服务，返回成员填的地址、日志和正常退出的办法。
func (p process) serve(args ...string) (address string, logs *output, stop func()) {
	p.Helper()
	server := p.cmd(append([]string{"-addr", "127.0.0.1:0", "-identity", "s.id", "-sessions", "sessions.json"}, args...)...)
	server.Env = append(server.Env, "VOX_TEST_KEY=test-private-key")
	_, logs = p.start(server)
	addr := regexp.MustCompile(`msg=listening addr=(127\.0\.0\.1:\d+)`)
	p.until("服务启动", func() bool { return addr.MatchString(logs.String()) })
	return "ws://" + addr.FindStringSubmatch(logs.String())[1] + "/v1/node#" + p.device("s"), logs, func() {
		p.Helper()
		if err := server.Process.Signal(os.Interrupt); err != nil {
			p.Fatal(err)
		}
		if err := server.Wait(); err != nil {
			p.Fatal(err)
		}
	}
}

const twoCaptions = `{"role":"target","id":"t1","text":"private-preview"}
{"role":"target","id":"t1","text":"private-final","final":true}
`

// 一人给、两人收。服务代译时只收一份原声、只调一次模型。
func TestFlowCLI(t *testing.T) {
	for _, mode := range []string{"service", "delegated", "captions", "text", "voice", "image", "direct"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			p := newProcess(t)
			session := map[string]any{"members": map[string]string{p.device("a"): "安", p.device("b"): "鲍勃", p.device("c"): "卡尔"}}
			audio := bytes.Repeat([]byte{1, 2, 3, 4}, 12000)
			kind, give, want, input := "captions", []string{"-lang", "en"}, twoCaptions, []byte(twoCaptions)
			var count, issued atomic.Int32
			var args []string
			switch mode {
			case "service", "delegated":
				vendor := fakeVendor(p, mode, audio, &count, &issued)
				session["translate"] = map[string]string{"model": "live", "payment": mode}
				give, input = append(give, "-send-voice", "-pay", mode), audio
				cfg := fmt.Sprintf(`{"profiles":{"live":{"driver":"dashscope","config":{"model":"qwen3.8-livetranslate-flash-realtime","api_key_env":"VOX_TEST_KEY","endpoint":%q}}},"policy":{"service":["live"],"max_calls_per_device":1,"max_audio_seconds_per_device":3,"max_session_seconds":10,"max_concurrent":1}}`, vendor)
				if mode == "delegated" {
					cfg = fmt.Sprintf(`{"policy":{"delegated":{"live":{"driver":"gemini","model":"gemini-4-live-translate","endpoint":%q,"api_version":"v1beta"}},"max_calls_per_device":1,"max_audio_seconds_per_device":3,"max_session_seconds":10,"max_concurrent":1}}`, vendor)
					p.write("local.json", fmt.Sprintf(`{"tenants":[{"id":"local","profiles":{"mine":{"driver":"gemini","config":{"api_key_env":"CLIENT_SECRET","model":"gemini-4-live-translate","endpoint":%q}}}}]}`, vendor))
					give = append(give, "-config", "local.json", "-profile", "mine")
				}
				p.write("translate.json", cfg)
				args = []string{"-translate-config", "translate.json"}
			case "text":
				kind, give, want = "text", nil, "private-preview\nprivate-final\n"
				input = []byte(want)
			case "voice":
				kind, give, want, input = "voice", []string{"-send-voice"}, string(audio), audio
			case "image":
				var img bytes.Buffer
				if err := png.Encode(&img, image.NewGray(image.Rect(0, 0, 2, 2))); err != nil {
					t.Fatal(err)
				}
				kind, give, want, input = "image", nil, img.String(), img.Bytes()
			case "direct":
				// 用本机全部网卡。网卡很多时 -race 会慢到超过直连的 5 秒期限，竞态由 exchange 的回环测试检查。
				session["roads"] = []string{"direct"}
				give = append(give, "-direct")
			}
			p.write("sessions.json", map[string]any{"game-1": session})
			address, logs, stop := p.serve(args...)
			flow := func(who string, more ...string) *exec.Cmd {
				return p.cmd(append([]string{"flow", "-identity", who + ".id", "-at", address, "-session", "game-1"}, more...)...)
			}
			receive := []string{"-want", kind}
			if kind == "captions" {
				receive = append(receive, "-lang", "en")
			}
			if mode == "direct" {
				receive = append(receive, "-direct")
			}
			b, c := flow("b", receive...), flow("c", receive...)
			outB, errB := p.start(b)
			outC, errC := p.start(c)
			send := flow("a", append([]string{"-give", kind, "-wait-for", "2"}, give...)...)
			send.Env = append(send.Env, "CLIENT_SECRET=client-private-key")
			send.Stdin = bytes.NewReader(input)
			if out, err := send.CombinedOutput(); err != nil {
				t.Fatalf("给的一方：%v %s\n收的一方：%s\n%s\n服务：%s", err, out, errB, errC, logs)
			}
			for _, r := range []struct {
				cmd      *exec.Cmd
				out, err *output
			}{{b, outB, errB}, {c, outC, errC}} {
				if err := r.cmd.Wait(); err != nil {
					t.Fatalf("收的一方：%v %s", err, r.err)
				}
				if mode == "service" || mode == "delegated" {
					checkCaptions(t, mode, r.out.String())
				} else if r.out.String() != want {
					t.Fatalf("内容变了，收到 %d 字节：%.200q", len(r.out.String()), r.out)
				}
			}
			stop()
			if args == nil {
				if count.Load() != 0 {
					t.Fatal("没有代译却调了模型")
				}
			} else {
				if count.Load() != 1 || strings.Count(logs.String(), "payment="+mode) != 1 || mode == "delegated" && issued.Load() != 1 {
					t.Fatalf("调用 %d 次，签发 %d 次\n%s", count.Load(), issued.Load(), logs)
				}
				for _, key := range []string{"model_first=", "model_final="} {
					if strings.Count(logs.String(), key) != 1 {
						t.Fatal("耗时缺少或重复：", key)
					}
				}
			}
			for _, s := range []string{"vt1.", "client-private-key", "auth_tokens/example", "test-private-key", "private-source", "private-preview", "private-final"} {
				if strings.Contains(logs.String(), s) {
					t.Fatal("服务日志里有凭证或内容")
				}
			}
		})
	}
}

func checkCaptions(t *testing.T, mode, got string) {
	t.Helper()
	want := []string{"private-preview", "private-final"}
	if mode == "delegated" {
		want[1] = want[0]
	}
	decoder := json.NewDecoder(strings.NewReader(got))
	var sentence string
	for i, text := range want {
		var c contract.Caption
		if err := decoder.Decode(&c); err != nil || c.Role != contract.CaptionTarget || c.ID == "" || (i == 1 && c.ID != sentence) || c.Text != text || c.Final != (i == 1) {
			t.Fatalf("字幕 %d：%+v %v", i, c, err)
		}
		sentence = c.ID
	}
	if decoder.Decode(new(any)) != io.EOF {
		t.Fatal("多出了内容")
	}
}

// 名单是唯一的门：不在上面进不来，删掉马上断开，写坏了照旧，加回去又能进。
func TestSessionListReload(t *testing.T) {
	t.Parallel()
	p := newProcess(t)
	list := func(who ...string) map[string]any {
		m := map[string]string{}
		for _, w := range who {
			m[p.device(w)] = w
		}
		return map[string]any{"game-1": map[string]any{"members": m}}
	}
	both, onlyA := list("a", "b"), list("a")
	p.write("sessions.json", onlyA)
	address, logs, stop := p.serve()
	want := func() *exec.Cmd {
		return p.cmd("flow", "-identity", "b.id", "-at", address, "-session", "game-1", "-want", "text")
	}
	b := p.device("b")
	if out, err := want().CombinedOutput(); err == nil || !strings.Contains(string(out), b) {
		t.Fatalf("不在名单里也进来了，或没说编号：%v %s", err, out)
	}
	if !strings.Contains(logs.String(), b) {
		t.Fatal("日志没有记下要加的编号")
	}
	p.write("sessions.json", both)
	p.until("重读名单", func() bool { return strings.Count(logs.String(), "sessions reloaded") == 1 })
	in := want()
	_, said := p.start(in)
	p.until("进入会话", func() bool { return strings.Contains(said.String(), "已进入会话") })
	p.write("sessions.json", "{坏的")
	p.until("报错", func() bool { return strings.Contains(logs.String(), "level=ERROR") })
	if in.Process.Signal(syscall.Signal(0)) != nil || strings.Contains(logs.String(), "disconnected=1") {
		t.Fatal("名单写坏时断开了成员")
	}
	p.write("sessions.json", onlyA)
	p.until("断开", func() bool { return strings.Contains(logs.String(), "disconnected=1") })
	if err := in.Wait(); err == nil {
		t.Fatal("被移出后应以错误结束")
	}
	stop()
}

// 说好的和服务要求的不一样时，一个字节都不交出去。
func TestFlowNeedsConsent(t *testing.T) {
	t.Parallel()
	p := newProcess(t)
	p.write("sessions.json", map[string]any{"game-1": map[string]any{
		"members":   map[string]string{p.device("a"): "a", p.device("b"): "b"},
		"translate": map[string]string{"model": "live", "payment": "service"},
	}})
	var calls, issued atomic.Int32
	p.write("translate.json", fmt.Sprintf(`{"profiles":{"live":{"driver":"dashscope","config":{"model":"qwen3.8-livetranslate-flash-realtime","api_key_env":"VOX_TEST_KEY","endpoint":%q}}},"policy":{"service":["live"],"max_calls_per_device":1,"max_audio_seconds_per_device":3,"max_session_seconds":10,"max_concurrent":1}}`, fakeVendor(p, "service", nil, &calls, &issued)))
	address, _, stop := p.serve("-translate-config", "translate.json")
	give := p.cmd("flow", "-identity", "a.id", "-at", address, "-session", "game-1", "-give", "captions", "-lang", "en")
	give.Stdin = strings.NewReader(twoCaptions)
	_, said := p.start(give)
	out, err := p.cmd("flow", "-identity", "b.id", "-at", address, "-session", "game-1", "-want", "captions", "-lang", "en").CombinedOutput()
	if err == nil || strings.Contains(string(out), "private") {
		t.Fatalf("没同意也收到了：%s", out)
	}
	p.until("说明原因", func() bool { return strings.Contains(said.String(), "付费 service") })
	if calls.Load() != 0 {
		t.Fatal("没同意就调了模型")
	}
	stop()
}

func TestSessionListFormat(t *testing.T) {
	id, err := stream.NewIdentity()
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "s.json")
	good := `{"g":{"members":{"` + id.ID() + `":"安"},"roads":["relay","direct"],"translate":{"model":"live","payment":"service"}}}`
	for _, s := range []string{good, good + "{}", strings.Replace(good, id.ID(), "short", 1), strings.Replace(good, `"g"`, `"a/b"`, 1),
		strings.Replace(good, "direct", "tunnel", 1), strings.Replace(good, `"service"`, `"free"`, 1), strings.Replace(good, "roads", "road", 1)} {
		if err := os.WriteFile(path, []byte(s), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := readSessions(path); (err == nil) != (s == good) {
			t.Errorf("%s：%v", s, err)
		}
	}
}

// 没有这个命令就报错，不能当成启动服务。
func TestUnknownCommand(t *testing.T) {
	p := newProcess(t)
	if out, err := p.cmd("speak", "-addr", "127.0.0.1:0").CombinedOutput(); err == nil || !strings.Contains(string(out), "speak") {
		t.Fatalf("%v %s", err, out)
	}
}

func fakeVendor(p process, mode string, audio []byte, count, issued *atomic.Int32) string {
	ctx, t := p.ctx, p.T
	vendor := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if mode == "delegated" {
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
	t.Cleanup(vendor.Close)
	return vendor.URL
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
