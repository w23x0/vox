package main

// 熟人配对在外壳里的那一半：Core（app/pairing：机器身份、名单、节点入口、talk）跑在 App 进程里，
// 配对插件（plugins/pairing）经本机插件接口（/v1/plugin/pairing/…）向它要能力，插件拿不到机器私钥和密钥。
//
// 看字：熟人对本机说话时，字幕发进字幕总线的 pairing 这一路，带熟人的名字作标签，悬浮窗和本机字幕页自然显示。
// 说话：「对某人说话」是「让别人听懂我」这条流水线的一个输出（pipeline.Config.Peers，见 pairingTalk）。

import (
	"encoding/json"
	"fmt"
	"log"
	"log/slog"
	"os"
	"strings"

	"github.com/w23x0/Vox/app/captionfeed"
	"github.com/w23x0/Vox/app/pairing"
	"github.com/w23x0/Vox/app/pipeline"
	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/gateway/peergw"
	"github.com/w23x0/Vox/queue"
	"github.com/w23x0/Vox/stream"
)

// pairingStream 是熟人说的话在字幕总线上的那一路。外壳自己的路：插件只能订阅，不能往里推（防止冒充熟人）。
const pairingStream = "pairing"

func (s *VoxService) newPairing(id *stream.Identity, revocations string, st pairing.Settings, save func(pairing.Settings) error) *pairing.Host {
	name, _ := os.Hostname()
	return pairing.New(pairing.Options{
		Identity:    id,
		Revocations: revocations,
		Tenant:      s.currentTenant,
		Settings:    st,
		Save:        save,
		Name:        name,
		Target:      func() string { return s.settings().Listen.Target },
		OwnProfile:  s.pairingOwnProfile,
		OnTalk:      s.onPairingTalk,
		Log:         slog.Default(),
	})
}

// pairingOwnProfile 是允许「用我的额度替他调」时用的模型：「听懂别人」选的那个（没选就按目标语种自动挑）。
// 看字的人读的就是这条流水线的语种，所以用它的模型最自然。
func (s *VoxService) pairingOwnProfile() string {
	cfg := s.settings().Listen
	s.mu.Lock()
	models := pipeline.Models(s.tenant, s.entries)
	s.mu.Unlock()
	m, err := pipeline.Pick(models, cfg.Model, "", cfg.Target, false, pipeline.LanguageName)
	if err != nil {
		log.Printf("熟人配对：没有能替熟人调的模型：%v", err)
		return ""
	}
	return m.Name
}

// onPairingTalk：熟人开始对本机说话。本机这一侧会话的字幕发进字幕总线（同步订阅，不漏第一句）。
func (s *VoxService) onPairingTalk(f pairing.Friend, t *peergw.Talk) {
	sub := t.Session.Subscribe(queue.Reliable, 512, contract.KindText)
	bus := s.captions().bus
	// 不同熟人的句子 ID 可能一样（都是 item_1……），加上对方身份的前几位区分。
	prefix := f.ID[:8] + "/"
	log.Printf("熟人配对：%s 开始对本机说话（%s）", f.Name, t.Decision)
	go func() {
		n := 0
		for fr := range sub.C() {
			name := f.Name
			if cur, ok := s.api.pair.Friend(f.ID); ok {
				name = cur.Name // 说话途中改了名字
			}
			snap := captionfeed.Snapshot{Stream: pairingStream, Speaker: name}
			switch fr.Codec {
			case contract.CodecCaption:
				var c contract.Caption
				if json.Unmarshal(fr.Data, &c) != nil || c.ID == "" {
					continue
				}
				snap.ID, snap.Role, snap.Text, snap.Final = prefix+c.ID, c.Role, c.Text, c.Final
				if c.Ref != "" {
					snap.Ref = prefix + c.Ref
				}
			default: // 只出整段文字的模型：每段当一句说完的译文
				n++
				snap.ID, snap.Role, snap.Text, snap.Final = fmt.Sprintf("%st%d", prefix, n), "target", string(fr.Data), true
			}
			if strings.TrimSpace(snap.Text) == "" && !snap.Final {
				continue
			}
			bus.Publish(snap)
		}
		<-t.Session.Done()
		log.Printf("熟人配对：%s 说完了：%v", f.Name, t.Session.Err())
	}()
}
