package desktop

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/w23x0/Vox/app/audio"
	"github.com/w23x0/Vox/app/shortcuts"
)

const asrPath = "/api/v1/services/aigc/multimodal-generation/generation"

// fakeRecorder 在录音期间每 20 ms 交一片 PCM（tone 为 true 是 440 Hz 正弦，否则是静音）。
type fakeRecorder struct {
	mu     sync.Mutex
	tone   bool
	err    error // Record 直接报的错
	health error // stop 时报的错
	sent   []byte
	opened int
	mics   []audio.Device // nil = 列不出设备
	device string         // 最近一次录的设备
}

func (f *fakeRecorder) Microphones() ([]audio.Device, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.mics == nil {
		return nil, errors.New("没有连上音频服务（测试）")
	}
	return append([]audio.Device(nil), f.mics...), nil
}

func (f *fakeRecorder) Record(device string, rate int, onData func([]byte)) (func() error, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return nil, f.err
	}
	if device != "" && !slices.ContainsFunc(f.mics, func(d audio.Device) bool { return d.ID == device }) {
		return nil, ErrMicrophoneGone
	}
	f.device = device
	f.opened++
	f.sent = nil
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		n := 0
		t := time.NewTicker(20 * time.Millisecond)
		defer t.Stop()
		for {
			buf := make([]byte, rate/50*2)
			f.mu.Lock()
			tone := f.tone
			f.mu.Unlock()
			for i := 0; i < len(buf); i += 2 {
				var v int16
				if tone {
					v = int16(8000 * math.Sin(2*math.Pi*440*float64(n)/float64(rate)))
				}
				binary.LittleEndian.PutUint16(buf[i:], uint16(v))
				n++
			}
			f.mu.Lock()
			f.sent = append(f.sent, buf...)
			f.mu.Unlock()
			onData(buf)
			select {
			case <-stop:
				return
			case <-t.C:
			}
		}
	}()
	return func() error {
		close(stop)
		<-done
		f.mu.Lock()
		defer f.mu.Unlock()
		return f.health
	}, nil
}

func (f *fakeRecorder) Close() {}

func (f *fakeRecorder) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.opened
}

func (f *fakeRecorder) set(fn func(f *fakeRecorder)) {
	f.mu.Lock()
	fn(f)
	f.mu.Unlock()
}

func (f *fakeRecorder) lastSent() []byte {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]byte(nil), f.sent...)
}

// fakeTools 是假的剪贴板 / 粘贴工具：记下调用，按 missing / failing 假装没装 / 失败。
type fakeTools struct {
	mu      sync.Mutex
	calls   []string // "wl-copy:文字"、"wtype"
	missing map[string]bool
	failing map[string]bool
}

func (f *fakeTools) output(wayland bool) *Output {
	return &Output{
		Wayland: wayland,
		LookPath: func(name string) (string, error) {
			f.mu.Lock()
			defer f.mu.Unlock()
			if f.missing[name] {
				return "", errors.New("not found")
			}
			return "/fake/" + name, nil
		},
		Run: func(ctx context.Context, name string, args []string, stdin string) error {
			f.mu.Lock()
			defer f.mu.Unlock()
			if f.failing[name] {
				return errors.New("exit status 2：failed to connect socket")
			}
			c := name
			if stdin != "" {
				c += ":" + stdin
			}
			f.calls = append(f.calls, c)
			return nil
		},
	}
}

func (f *fakeTools) take() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	c := f.calls
	f.calls = nil
	return c
}

func (f *fakeTools) set(fn func(f *fakeTools)) {
	f.mu.Lock()
	fn(f)
	f.mu.Unlock()
}

// upstream 是本地假的百炼原生识别接口。
type upstream struct {
	mu      sync.Mutex
	reply   func(w http.ResponseWriter)
	text    string
	calls   int
	lastWAV []byte
	block   chan struct{} // 非空时请求等它关闭（或请求被取消）
}

func (u *upstream) handler(t *testing.T) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != asrPath || r.Header.Get("Authorization") != "Bearer sk-test-123" {
			t.Errorf("请求不对：%s %q", r.URL.Path, r.Header.Get("Authorization"))
		}
		var body struct {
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
		_ = json.NewDecoder(r.Body).Decode(&body)
		var wav []byte
		if len(body.Input.Messages) == 1 && len(body.Input.Messages[0].Content) > 0 {
			s := body.Input.Messages[0].Content[0].InputAudio.Data
			wav, _ = base64.StdEncoding.DecodeString(strings.TrimPrefix(s, "data:audio/wav;base64,"))
		}
		u.mu.Lock()
		u.calls++
		u.lastWAV = wav
		reply, text, block := u.reply, u.text, u.block
		u.mu.Unlock()
		if block != nil {
			select {
			case <-block:
			case <-r.Context().Done():
				return
			}
		}
		if reply != nil {
			reply(w)
			return
		}
		b, _ := json.Marshal(map[string]any{"output": map[string]string{"text": text}, "request_id": "r"})
		w.Write(b)
	})
}

func (u *upstream) count() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.calls
}

func (u *upstream) set(fn func(u *upstream)) {
	u.mu.Lock()
	fn(u)
	u.mu.Unlock()
}

type harness struct {
	t       *testing.T
	core    *Core
	rec     *fakeRecorder
	tools   *fakeTools
	up      *upstream
	dir     string
	mu      sync.Mutex
	notes   []string
	profile string
	channel string
}

func noPortal(t *testing.T) {
	old := openPortal
	openPortal = func(shortcuts.Options) (*shortcuts.Portal, error) {
		return nil, shortcuts.ErrUnsupported
	}
	t.Cleanup(func() { openPortal = old })
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	t.Setenv("DASHSCOPE_API_KEY", "")
	dir := t.TempDir()
	h := &harness{t: t, rec: &fakeRecorder{tone: true}, tools: &fakeTools{}, up: &upstream{text: "你好，世界。"}, dir: dir}
	srv := httptest.NewServer(h.up.handler(t))
	t.Cleanup(srv.Close)
	c, err := New(Options{
		Shell: "test", Exec: []string{"/x/vox"},
		ConfigDir: filepath.Join(dir, "config"), AutostartDir: filepath.Join(dir, "autostart"),
		Recorder: h.rec, Output: h.tools.output(true),
		Notify: func(summary, body string) {
			h.mu.Lock()
			h.notes = append(h.notes, body)
			h.mu.Unlock()
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	c.Start()
	t.Cleanup(c.Close)
	h.core = c

	res := h.call("saveChannel", map[string]any{"channel": map[string]any{
		"name": "本机百炼", "driver": "dashscope", "endpoint": srv.URL,
		"models": []map[string]string{{"id": "qwen-audio-3.1-asr-flash"}, {"id": "qwen-plus"}},
	}})
	h.channel = res.(map[string]any)["id"].(string)
	h.profile = h.channel + "/qwen-audio-3.1-asr-flash"
	h.call("setKey", map[string]string{"id": h.channel, "key": "sk-test-123"})
	return h
}

func (h *harness) call(method string, params any) any {
	h.t.Helper()
	b, _ := json.Marshal(params)
	res, err := h.core.Call(method, b)
	if err != nil {
		h.t.Fatalf("%s：%v", method, err)
	}
	return res
}

func (h *harness) callErr(method string, params any) error {
	h.t.Helper()
	b, _ := json.Marshal(params)
	_, err := h.core.Call(method, b)
	return err
}

func (h *harness) notifications() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.notes...)
}
