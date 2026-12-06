package main

// 「把字直接送给听的人」（SCENARIOS 第 9 节）：App 开一条字幕流，主人按机器 ID 加听的人、把邀请复制给对方，
// 对方用 vox listen -invite 看字。说话时打开「送给听的人」，内核从借来的、开着中继的机器里挑一台调模型，
// 那台把字直接写进这条流，不绕回本机。挑哪台由内核按整段延迟定（A → 中继 → 出字 → 听的人），App 只显示结果。
//
// 听的人名单和签出去的订阅凭证存在后端（$XDG_CONFIG_HOME/vox/app-captions.json，0600），邀请只写剪贴板，
// 不经过前端：和本机令牌、节点凭证一样。

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/engine"
	"github.com/w23x0/Vox/node"
)

// captionID 是 App 的字幕流。目前一条就够：说话的那条流水线往里写；以后要分开（比如每个房间一条）再加。
const captionID = "app"

// ListenersStatus 是「听的人」页的整块状态。
type ListenersStatus struct {
	Listeners []node.CaptionListener `json:"listeners"`
	Sealed    bool                   `json:"sealed"`          // 流是否加密（默认加密：只有中继和听的人看得到字）
	Error     string                 `json:"error,omitempty"` // 流开不起来的原因（机器身份读不到、文件损坏等）
}

func captionsPath() (string, error) {
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "vox", "app-captions.json"), nil
}

// loadCaptions 在启动时读回字幕流；没有就建一条。失败只记在状态里，不影响 App 其余部分。
func (s *VoxService) loadCaptions() {
	err := func() error {
		id, err := selfIdentity()
		if err != nil {
			return fmt.Errorf("读取本机的机器身份失败：%w", err)
		}
		p, err := captionsPath()
		if err != nil {
			return err
		}
		c, err := node.NewCaptions(node.CaptionsOptions{Identity: id, Path: p})
		if err != nil {
			return err
		}
		if _, ok := c.Get(captionID); !ok {
			if _, err := c.Create(captionID, false); err != nil {
				c.Close()
				return err
			}
		}
		s.caps = c
		return nil
	}()
	if err != nil {
		log.Printf("字幕流：%v", err)
		s.capsErr = err.Error()
	}
}

func (s *VoxService) closeCaptions() {
	if s.caps != nil {
		s.caps.Close()
	}
}

// Listeners 列出听的人。
func (s *VoxService) Listeners() ListenersStatus {
	st := ListenersStatus{Listeners: []node.CaptionListener{}, Error: s.capsErr}
	if s.caps == nil {
		return st
	}
	if ci, ok := s.caps.Get(captionID); ok {
		st.Listeners, st.Sealed = ci.Listeners, ci.Sealed
	}
	return st
}

func (s *VoxService) captions() (*node.Captions, error) {
	if s.caps == nil {
		return nil, errors.New("字幕流不可用：" + s.capsErr)
	}
	return s.caps, nil
}

// AddListener 加一个听的人：machine 是对方的机器身份（对方运行 vox id 或在 App「接口」页看到的那串），
// name 是给对方起的名字。已经在名单里的只改名字，以前发的邀请照样能用。
func (s *VoxService) AddListener(machine, name string) (ListenersStatus, error) {
	c, err := s.captions()
	if err != nil {
		return s.Listeners(), err
	}
	if _, err := c.AddListener(captionID, strings.TrimSpace(machine), strings.TrimSpace(name), 0); err != nil {
		return s.Listeners(), err
	}
	return s.Listeners(), nil
}

// RemoveListener 不再让这个人看字：撤销签给他的凭证，加密流换一把密钥。
func (s *VoxService) RemoveListener(machine string) (ListenersStatus, error) {
	c, err := s.captions()
	if err != nil {
		return s.Listeners(), err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	err = c.RemoveListener(ctx, captionID, machine)
	return s.Listeners(), err
}

// CopyListenerInvite 把给某个听的人的邀请写进剪贴板，主人再发给对方。邀请里有候选中继：现在借来的、
// 能把字直接送给听的人的机器，每台一张只给对方用的「只能量」凭证。以后借了新的中继要重新复制一次。
func (s *VoxService) CopyListenerInvite(machine string) error {
	c, err := s.captions()
	if err != nil {
		return err
	}
	ci, _ := c.Get(captionID)
	var notAfter time.Time
	for _, l := range ci.Listeners {
		if l.Machine == machine {
			notAfter = l.NotAfter
		}
	}
	if notAfter.IsZero() {
		return errors.New("名单里没有这个听的人")
	}
	t, err := s.currentTenant()
	if err != nil {
		return err
	}
	relays, err := t.ListenRelays("", machine, notAfter)
	if errors.Is(err, engine.ErrNoRoute) {
		return errNoRelay
	}
	if err != nil {
		return err
	}
	inv, err := c.Invite(captionID, machine, nodeRelays(relays))
	if err != nil {
		return err
	}
	if !s.app.Clipboard.SetText(inv.String()) {
		return errors.New("写入剪贴板失败")
	}
	return nil
}

// errNoRelay：借来的机器里没有能当中继的。中继要对方用 vox -node -relay 开着（App 自己的节点入口还不能当中继）。
var errNoRelay = errors.New("还没有能把字直接送给听的人的机器：先在「模型」页借一台开着中继的机器（对方运行 vox -node -relay）")

func nodeRelays(rs []engine.ListenRelay) []node.ListenRelay {
	out := make([]node.ListenRelay, len(rs))
	for i, r := range rs {
		out[i] = node.ListenRelay{URL: r.URL, Probe: r.Probe}
	}
	return out
}

// delivery 给流水线开会话用：没有听的人时报错（没人看，送了也白送，还会让选路没有依据）。
func (s *VoxService) delivery() (*contract.Delivery, error) {
	c, err := s.captions()
	if err != nil {
		return nil, err
	}
	d, err := c.Delivery(captionID)
	if err != nil {
		return nil, err
	}
	if len(d.Listeners) == 0 {
		return nil, errors.New("还没有听的人：先在「听的人」页加一个，把邀请发给对方")
	}
	return d, nil
}
