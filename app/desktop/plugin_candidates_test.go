package desktop

import (
	"bytes"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/w23x0/Vox/app/plugin"
	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/routing"
)

func TestCandidateAuthorizationIsSingleUse(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := newPluginHost(t.Context(), t.TempDir(), nil)
		defer h.close()
		r := textReceiver(t, h, "sender", plugin.Private)
		source := h.openStream(StreamInfo{Kind: "image", Provider: "private-camera"}, routing.Source{})
		a, b := new(imageReader), new(imageReader)
		first, second := a.transform(), b.transform()
		first.model.Name, second.model.Name = "private-first", "private-second"
		first.model.Elapsed.First, second.model.Elapsed.First = timingMS(90), timingMS(25)
		receive := func(m plugin.Message) {
			t.Helper()
			h.mu.Lock()
			defer h.mu.Unlock()
			if err := h.receive(r, m); err != nil {
				t.Fatal(err)
			}
		}
		next := func(op string) plugin.Message {
			t.Helper()
			select {
			case d := <-r.out:
				if d.msg.Op != op {
					t.Fatalf("等待 %s，收到 %s", op, d.msg.Op)
				}
				return d.msg
			default:
				t.Fatalf("缺少 %s", op)
			}
			return plugin.Message{}
		}
		prepare := func(scope string) (plugin.Message, plugin.Candidates) {
			t.Helper()
			receive(plugin.Message{Op: "subscribe", ID: "read", Negotiation: scope})
			if err := h.bind("sender", "read", r.requests["read"].revision, source.ID, first, second); err != nil {
				t.Fatal(err)
			}
			m := next("candidates")
			var c plugin.Candidates
			if plugin.Decode(m.Value, &c) != nil || bytes.Contains(m.Value, []byte("private-")) ||
				c.Elapsed != (routing.Timing{}) || len(c.Options) != 2 || c.Options[1].Elapsed.First != timingMS(25) {
				t.Fatalf("不应泄露名称、混淆分段或遗漏可用能力 %s", m.Value)
			}
			i := r.requests["read"].info()
			if i.Input != source.ID || i.Stream != 0 || !i.Pending || i.Revision != m.Revision {
				t.Fatal(i)
			}
			return plugin.Message{Op: "activate", ID: m.ID, Revision: m.Revision, Choice: c.Options[1].ID}, c
		}
		receive(plugin.Message{Op: "subscribe", ID: "read", Negotiation: "decline"})
		if err := h.bind("sender", "read", r.requests["read"].revision, 0); err != nil {
			t.Fatal(err)
		}
		next("end")
		stale, prior := prepare("scope-1")
		if err := h.bind("sender", "read", stale.Revision, 0); err != nil {
			t.Fatal(err)
		}
		next("end")
		current, offer := prepare("scope-2")
		if prior.Input == offer.Input || prior.Options[1].ID == offer.Options[1].ID {
			t.Fatal("不同协商沿用了匿名标识")
		}
		receive(stale)
		forged := current
		forged.Choice = prior.Options[1].ID
		receive(forged)
		next("end")
		receive(current)
		valid, again := prepare("scope-2")
		if again.Options[1].ID != offer.Options[1].ID {
			t.Fatal("同一协商无法核对相同处理")
		}
		receive(current)
		synctest.Wait()
		if a.opened.Load()+b.opened.Load() != 0 || len(source.processing) != 0 {
			t.Fatal("确认前、过期或伪造的授权启动了处理")
		}
		receive(valid)
		valid.Choice = again.Options[0].ID
		receive(valid)
		h.mu.Lock()
		h.publish(source, contract.Frame{Kind: contract.KindImage, Codec: contract.CodecPNG, Data: []byte("first")})
		h.mu.Unlock()
		synctest.Wait()
		if a.opened.Load() != 0 || b.opened.Load() != 1 || string(next("deliver").Value) != `"first"` ||
			!strings.Contains(r.requests["read"].info().Reason, "private-second") {
			t.Fatal("重复确认更换了处理、重复调用或丢了首帧")
		}
		receive(plugin.Message{Op: "unsubscribe", ID: "read"})
		synctest.Wait()
		if b.closed.Load() != 1 {
			t.Fatal("撤销后仍持有处理")
		}
		next("end")
		last, _ := prepare("scope-3")
		h.mu.Lock()
		h.closeStream(source)
		h.mu.Unlock()
		next("end")
		receive(last)
		synctest.Wait()
		if b.opened.Load() != 1 || r.requests["read"].pending != nil {
			t.Fatal("来源关闭后仍能启动处理")
		}
	})
}
