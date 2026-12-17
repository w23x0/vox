//go:build linux

package desktop

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/w23x0/Vox/app/plugin"
	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/engine"
	"github.com/w23x0/Vox/routing"
)

// 和 listenTestModel 相同，只改声明。配置 "mute" 不能生成译音，"loud" 不能只出文字。
type speechTestModel struct {
	listenTestModel
	kind string
}

func init() { contract.Register("desktop-speech-test", speechTestModel{}) }

func (speechTestModel) Open(raw json.RawMessage) (contract.Model, error) {
	var m speechTestModel
	return m, json.Unmarshal(raw, &m.kind)
}

func (m speechTestModel) Spec() contract.Spec {
	s := m.listenTestModel.Spec()
	switch m.kind {
	case "mute":
		s.AudioOut = nil
	case "loud":
		s.LiveTranslate.TextOnly = false
	}
	return s
}

func (m speechTestModel) Run(ctx context.Context, c contract.Call) error {
	// 真实模型偶尔会给空的声音增量。
	if err := c.Out.Put(ctx, contract.Frame{Kind: contract.KindAudio, Codec: contract.CodecPCM16}); err != nil {
		return err
	}
	return m.listenTestModel.Run(ctx, c)
}

type speechFixture struct {
	*testing.T
	c      *Core
	source *liveStream
}

func newSpeech(t *testing.T) speechFixture {
	c, _ := newCore(t)
	t.Cleanup(c.Close)
	profiles := map[string]engine.Profile{}
	for _, kind := range []string{"live", "mute", "loud"} {
		profiles[kind] = engine.Profile{Driver: "desktop-speech-test", Config: json.RawMessage(`"` + kind + `"`)}
	}
	mustPlugin(t, c.tenant.Replace(profiles))
	s := c.plugins.openStream(StreamInfo{Kind: "voice", Rate: 16000}, routing.Source{Session: "s", Origin: "game", Track: "mate"})
	return speechFixture{t, c, s}
}

// 插件只说明自己要哪一类信息，不知道模型怎么产出。
func (f speechFixture) receiver(id, kind string, rate int) *process {
	f.Helper()
	r := textReceiver(f.T, f.c.plugins, id, plugin.Local)
	r.p.manifest.Outputs[0].Kind, r.p.manifest.Outputs[0].Rate = kind, rate
	f.c.plugins.mu.Lock()
	defer f.c.plugins.mu.Unlock()
	mustPlugin(f.T, f.c.plugins.receive(r, plugin.Message{Op: "subscribe", ID: "read"}))
	return r
}

func (f speechFixture) bind(r *process, profile string) error {
	return f.c.bindOutput(outputBinding{ID: r.p.manifest.ID, Port: "read", Revision: r.requests["read"].revision, Stream: f.source.ID, Profiles: []string{profile}})
}

func (f speechFixture) speak() {
	h := f.c.plugins
	h.mu.Lock()
	h.publish(f.source, contract.Frame{Kind: contract.KindAudio, Codec: contract.CodecPCM16, Data: []byte{1, 2}})
	h.mu.Unlock()
	synctest.Wait()
}

func (f speechFixture) sessions(n int) {
	f.Helper()
	synctest.Wait()
	if got := len(f.c.tenant.Sessions()); got != n {
		f.Fatalf("应有 %d 次模型调用，实际 %d", n, got)
	}
}

// 取出已交付的正文，返回信息类别。声音须原样到达并带模型的采样率。
func (f speechFixture) received(r *process) (kinds string) {
	f.Helper()
	for len(r.out) > 0 {
		m := (<-r.out).msg
		if m.Op != "deliver" {
			continue
		}
		var pcm []byte
		if json.Unmarshal(m.Value, &pcm) == nil {
			if !bytes.Equal(pcm, []byte{1, 2}) || m.Rate != 24000 || m.Language != "zh" {
				f.Fatal("译音内容或格式错误", m)
			}
			kinds += "声"
		} else if !strings.HasSuffix(kinds, "字") {
			kinds += "字"
		}
	}
	return kinds
}

func TestTranslatedVoiceFollowsPortKind(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newSpeech(t)
		voice, captions := f.receiver("voice", "voice", 0), f.receiver("captions", "captions", 0)
		mustPlugin(t, f.bind(voice, "live"))
		f.sessions(1)
		// 译音的那次调用本来就带译文，另一个插件要译文时不再调用。
		mustPlugin(t, f.bind(captions, "live"))
		f.sessions(1)
		if a, b := voice.requests["read"], captions.requests["read"]; a.stream == b.stream || a.result.input != b.result.input {
			t.Fatal("两类信息应来自同一输入，各自成流")
		}
		f.speak()
		if a, b := f.received(voice), f.received(captions); a != "声" || b != "字" {
			t.Fatalf("收到了没有要求的类别 %q %q", a, b)
		}
		path := voice.requests["read"].result.currentPath()
		if len(path.Steps) != 1 || path.Steps[0].Output != (FormatInfo{Kind: "voice", Language: "zh", Rate: 24000}) || !path.Steps[0].Elapsed.First.Known() {
			t.Fatal("译音没有自己的格式和计时", path)
		}
		// 各自撤回，最后一份需求离开才结束调用。
		unbind := func(r *process) {
			mustPlugin(t, f.c.bindOutput(outputBinding{ID: r.p.manifest.ID, Port: "read", Revision: r.requests["read"].revision}))
		}
		kept := captions.requests["read"].result
		unbind(voice)
		f.sessions(1)
		f.speak()
		// 假模型重复使用字幕编号，第二遍的译文会按已定稿过滤，这里只看绑定。
		if got := f.received(voice); got != "" || captions.requests["read"].result != kept || kept.stream.closed {
			t.Fatalf("撤回译音后仍在交付，或影响了译文 %q", got)
		}
		unbind(captions)
		f.sessions(0)
		if len(f.source.processing) != 0 || len(f.c.plugins.streams) != 1 {
			t.Fatal("未释放处理或结果")
		}
	})
}

func TestCaptionsDoNotRequestVoice(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newSpeech(t)
		captions, voice := f.receiver("captions", "captions", 0), f.receiver("voice", "voice", 0)
		mustPlugin(t, f.bind(captions, "live"))
		if len(f.source.processing) != 1 {
			t.Fatal("只要译文时不应声明译音")
		}
		// 正在只出文字，译音需要另开一次。两边各收各的。
		mustPlugin(t, f.bind(voice, "live"))
		f.sessions(2)
		f.speak()
		if a, b := f.received(voice), f.received(captions); a != "声" || b != "字" {
			t.Fatalf("交付错误 %q %q", a, b)
		}
	})
	// 不能只出文字的模型本来就在生成声音，先要译文也能共用。
	synctest.Test(t, func(t *testing.T) {
		f := newSpeech(t)
		captions, voice := f.receiver("captions", "captions", 0), f.receiver("voice", "voice", 0)
		mustPlugin(t, f.bind(captions, "loud"))
		mustPlugin(t, f.bind(voice, "loud"))
		f.sessions(1)
	})
}

func TestTranslatedVoiceUnavailable(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newSpeech(t)
		if err := f.bind(f.receiver("voice", "voice", 0), "mute"); err == nil || !strings.Contains(err.Error(), "不能生成译音") {
			t.Fatal("应说明模型没有译音，不能改交译文", err)
		}
		if err := f.bind(f.receiver("fixed", "voice", 48000), "live"); err == nil || !strings.Contains(err.Error(), "24000") {
			t.Fatal("应说明采样率不符", err)
		}
		f.sessions(0)
		mustPlugin(t, f.bind(f.receiver("captions", "captions", 0), "mute"))
	})
}
