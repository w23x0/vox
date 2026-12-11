package main

// 配对在外壳里的那一半：Core（app/pairing：机器身份、名单、节点入口、talk）跑在 App 进程里，
// 配对插件（plugins/pairing）经本机插件接口（/v1/plugin/pairing/…）向它要能力，插件拿不到机器私钥和密钥。
//
// 看字：配对的节点对本机说话时，字幕发进字幕总线的 pairing 这一路，带对方节点的名字作标签，悬浮窗和本机字幕页自然显示。
// 说话：「对某人说话」是麦克风那条流水线（speak）的一个输出（pipeline.Config.Peers，见 pairingAPI.StartTalk）。

import (
	"context"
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

// pairingStream 是配对的节点说的话在字幕总线上的那一路。外壳自己的路：插件只能订阅，不能往里推（防止冒充配对的节点）。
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

// pairingOwnProfile 是允许「用我的额度替 TA 调」时用的模型：程序声音那条流水线（listen）选的那个（没选就按目标语种自动挑）。
// 本机作为终点看字，读的就是这条流水线的语种，所以用它的模型最自然。
func (s *VoxService) pairingOwnProfile() string {
	cfg := s.settings().Listen
	s.mu.Lock()
	models := pipeline.Models(s.tenant, s.entries)
	s.mu.Unlock()
	m, err := pipeline.Pick(models, cfg.Model, "", cfg.Target, false, pipeline.LanguageName)
	if err != nil {
		log.Printf("配对：没有能替对方节点调的模型：%v", err)
		return ""
	}
	return m.Name
}

// onPairingTalk：配对的节点开始对本机说话。本机这一侧会话的字幕发进字幕总线（同步订阅，不漏第一句）。
func (s *VoxService) onPairingTalk(f pairing.Friend, t *peergw.Talk) {
	sub := t.Session.Subscribe(queue.Reliable, 512, contract.KindText)
	bus := s.captions().bus
	// 不同节点的句子 ID 可能一样（都是 item_1……），加上对方身份的前几位区分。
	prefix := f.ID[:8] + "/"
	log.Printf("配对：%s 开始对本机说话（%s）", f.Name, t.Decision)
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
		log.Printf("配对：%s 说完了：%v", f.Name, t.Session.Err())
	}()
}

// pairingAPI 是给插件接口的配对能力（pluginapi.Pairing）：名单和入口交给 app/pairing，
// 「对某人说话」挂在 speak 流水线（麦克风）上。
type pairingAPI struct{ s *VoxService }

func (p pairingAPI) Status() pairing.Status { return p.s.api.pair.Status() }
func (p pairingAPI) Hold() func()           { return p.s.api.pair.Hold() }

// Remove 移出名单：先停掉本机对 TA 说的话（流水线里少一路），再断开 TA 对本机说的话。
func (p pairingAPI) Remove(id string) error {
	_ = p.StopTalk(id)
	return p.s.api.pair.Remove(id)
}
func (p pairingAPI) Update(id string, patch pairing.Patch) error {
	return p.s.api.pair.Update(id, patch)
}
func (p pairingAPI) Configure(c pairing.Config) error { return p.s.api.pair.Configure(c) }
func (p pairingAPI) Add(code, name string) (pairing.Friend, error) {
	return p.s.api.pair.Add(code, name)
}

// StartTalk 开始对配对的节点说话：speak 流水线在跑就给它多加这一路；没在跑就只为配对的节点开它
// （麦克风、模型、源语种用存的设置，不开虚拟麦克风和本机字幕，这样每一路能按延迟自动选走法）。
func (p pairingAPI) StartTalk(id string) error {
	s := p.s
	if _, ok := s.api.pair.Friend(id); !ok {
		return fmt.Errorf("配对名单里没有这个节点")
	}
	s.mu.Lock()
	running := s.running[pipeline.Speak]
	s.mu.Unlock()
	if running != nil {
		return running.AddPeer(id)
	}
	cfg := s.settings().Speak
	cfg.Captions, cfg.Audio, cfg.Peers = false, false, []string{id}
	return s.Start(cfg)
}

// StopTalk 停止对配对的节点说话；只为配对的节点开的流水线一路都不剩时整条停下。
func (p pairingAPI) StopTalk(id string) error {
	s := p.s
	s.mu.Lock()
	running := s.running[pipeline.Speak]
	s.mu.Unlock()
	if running == nil {
		return nil
	}
	if running.RemovePeer(id) == 0 && !running.Local() {
		s.Stop(pipeline.Speak)
	}
	return nil
}

// pairingTalkTo 给流水线开一路「对配对的节点说话」（pipeline.Callbacks.TalkTo）。
func (s *VoxService) pairingTalkTo(ctx context.Context, r pipeline.TalkRequest) (pipeline.PeerTalk, error) {
	ten, err := s.currentTenant()
	if err != nil {
		return pipeline.PeerTalk{}, err
	}
	sp, err := s.api.pair.Talk(ctx, r.ID, peergw.SpeakOptions{Tenant: ten, Relay: r.Relay, Profile: r.Profile, Source: r.Source})
	if err != nil {
		return pipeline.PeerTalk{}, err
	}
	return pipeline.PeerTalk{Speaker: sp, Release: func() { s.api.pair.Untrack(sp) }}, nil
}

func (s *VoxService) pairingName(id string) string {
	f, _ := s.api.pair.Friend(id)
	return f.Name
}
