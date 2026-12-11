package main

// 「模型」设置页的渠道和模型：渠道（协议 + 地址 + 密钥）→ 模型，存在 app-channels.json（见 app/channel），
// 密钥按渠道存在旁边的 app-keys.json（权限 600，见 secret.go）。每次改动都整体换上租户的 profile（rebuild），不打断进行中的会话。

import (
	"errors"
	"fmt"
	"log"
	"os"
	"slices"
	"strings"

	"github.com/w23x0/Vox/app/channel"
	"github.com/w23x0/Vox/contract"
)

// 密钥来源，展示给界面（只说来源，不回传密钥本身）。
const (
	keyFromFile = "file"
	keyFromEnv  = "env"
)

// ChannelsView 是「模型」设置页的渠道部分。
type ChannelsView struct {
	Channels  []ChannelView      `json:"channels"`
	Protocols []channel.Protocol `json:"protocols"`       // 编进来的协议：新建渠道时选，也是内置渠道的模板
	Error     string             `json:"error,omitempty"` // 渠道文件读不出来的原因（这时不能改）
}

// ChannelView 是一个渠道和它的状态。
type ChannelView struct {
	channel.Channel
	Protocol  string `json:"protocol"`  // 协议给人看的名字
	KeySource string `json:"keySource"` // "file" | "env" | ""（没填）
	// Status 和 Channel.Models 一一对应：每个模型的 profile 名、打不开的原因、打开后声明的能力。
	Status []ModelStatus `json:"status"`
}

// ModelStatus 是一个「渠道 × 模型」的状态。
type ModelStatus struct {
	Profile     string         `json:"profile"`               // 本机接口调用时用的模型名
	Unavailable string         `json:"unavailable,omitempty"` // 打不开的原因；空 = 可用
	Spec        *contract.Spec `json:"spec,omitempty"`        // 能做什么（driver 声明的）；没声明或打不开时为空
}

// loadChannels 在启动时读渠道文件和各渠道的密钥。没有渠道文件（第一次用这个版本）时按内置模板建渠道并写盘：
// 密钥从 app-keys.json 读；还没有这个文件时从早期版本用的系统钥匙串搬过来（见 secret.go）。
func (s *VoxService) loadChannels() {
	s.keys = map[string]string{}
	p, err := channel.DefaultPath()
	if err != nil {
		s.chErr = err.Error()
		s.channels = channel.Defaults() // 只在本次运行有效
	} else {
		var fresh bool
		s.channels, fresh, err = channel.Load(p)
		switch {
		case err != nil:
			// 文件损坏：先不用任何渠道，也不写，免得把用户的文件覆盖掉。界面上显示原因。
			log.Printf("渠道：%v", err)
			s.chErr = err.Error()
		case fresh:
			s.chPath = p
			if err := channel.Save(p, s.channels); err != nil {
				log.Printf("渠道：写入 %s 失败：%v", p, err)
			} else {
				log.Printf("渠道：已按内置模板建好渠道（%s），原来按厂商填的密钥沿用", p)
			}
		default:
			s.chPath = p
		}
	}
	if s.chPath == "" {
		return
	}
	ids := make([]string, len(s.channels))
	for i, ch := range s.channels {
		ids[i] = ch.ID
	}
	keys, err := loadKeys(keysPathFor(s.chPath), ids)
	if err != nil {
		// 密钥文件损坏或写不进去：不改任何设置，免得把用户的文件覆盖掉。界面上显示原因。
		log.Printf("密钥：%v", err)
		s.chErr, s.chPath = err.Error(), ""
	}
	for id, k := range keys {
		if k != "" {
			s.keys[id] = k
		}
	}
}

// Channels 返回渠道和各模型的状态。
func (s *VoxService) Channels() ChannelsView {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.channelsLocked()
}

func (s *VoxService) channelsLocked() ChannelsView {
	v := ChannelsView{Channels: []ChannelView{}, Protocols: channel.Protocols(), Error: s.chErr}
	specs := map[string]*contract.Spec{}
	if s.tenant != nil {
		for _, pi := range s.tenant.Profiles() {
			specs[pi.Name] = pi.Spec
		}
	}
	why := map[string]string{}
	for _, e := range s.entries {
		why[e.Profile] = e.Unavailable
	}
	for _, ch := range s.channels {
		cv := ChannelView{Channel: ch, Protocol: ch.Driver, Status: []ModelStatus{}}
		var info contract.ChannelInfo
		if i := slices.IndexFunc(v.Protocols, func(p channel.Protocol) bool { return p.Driver == ch.Driver }); i >= 0 {
			info = v.Protocols[i].ChannelInfo
			cv.Protocol = info.Name
		}
		switch {
		case s.keys[ch.ID] != "":
			cv.KeySource = keyFromFile
		case ch.Endpoint == "" && info.KeyEnv != "" && os.Getenv(info.KeyEnv) != "":
			cv.KeySource = keyFromEnv // driver 对官方地址会退回读这个环境变量
		}
		for _, m := range ch.Models {
			name := channel.ProfileName(ch.ID, m.ID)
			cv.Status = append(cv.Status, ModelStatus{Profile: name, Unavailable: why[name], Spec: specs[name]})
		}
		v.Channels = append(v.Channels, cv)
	}
	return v
}

// applyChannels 换上新的渠道和密钥：先换租户的 profile，再写盘；任何一步失败都退回原样。调用方持有 s.mu。
func (s *VoxService) applyChannels(next []channel.Channel, keys map[string]string) error {
	if s.chPath == "" {
		return errors.New("渠道设置不可用：" + s.chErr)
	}
	if err := channel.Validate(next); err != nil {
		return err
	}
	oldCh, oldKeys := s.channels, s.keys
	s.channels, s.keys = next, keys
	if err := s.rebuild(); err != nil {
		s.channels, s.keys = oldCh, oldKeys
		return err
	}
	if err := channel.Save(s.chPath, next); err != nil {
		s.channels, s.keys = oldCh, oldKeys
		if rerr := s.rebuild(); rerr != nil {
			log.Printf("渠道：退回原配置失败：%v", rerr)
		}
		return fmt.Errorf("保存渠道失败：%w", err)
	}
	return nil
}

func (s *VoxService) channelIndex(id string) (int, error) {
	i := slices.IndexFunc(s.channels, func(c channel.Channel) bool { return c.ID == id })
	if i < 0 {
		return -1, fmt.Errorf("没有渠道 %q", id)
	}
	return i, nil
}

// SaveChannel 新建（ID 为空）或修改一个渠道：名字、地址、模型列表。协议建好后不能改（换协议请新建渠道）。
// 新建时 ID 由名字生成（见 channel.NewID），之后不变：profile 名和密钥文件里的键都靠它。
func (s *VoxService) SaveChannel(ch channel.Channel) (ChannelsView, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ch = ch.Normalize()
	next := slices.Clone(s.channels)
	if ch.ID == "" {
		ch.ID = channel.NewID(ch.Name, ch.Driver, func(id string) bool {
			return slices.ContainsFunc(next, func(c channel.Channel) bool { return c.ID == id })
		})
		next = append(next, ch)
	} else {
		i, err := s.channelIndex(ch.ID)
		if err != nil {
			return s.channelsLocked(), err
		}
		if next[i].Driver != ch.Driver {
			return s.channelsLocked(), errors.New("渠道的协议建好后不能改，请新建一个渠道")
		}
		next[i] = ch
	}
	err := s.applyChannels(next, s.keys)
	return s.channelsLocked(), err
}

// DeleteChannel 删掉一个渠道，连同它的密钥。
func (s *VoxService) DeleteChannel(id string) (ChannelsView, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	i, err := s.channelIndex(id)
	if err != nil {
		return s.channelsLocked(), err
	}
	if s.chPath == "" {
		return s.channelsLocked(), errors.New("渠道设置不可用：" + s.chErr)
	}
	// 先删密钥：删不掉就不删渠道，免得以后同 ID 的新渠道接上旧密钥。
	keys := withKey(s.keys, id, "")
	if err := writeKeys(keysPathFor(s.chPath), keys); err != nil {
		return s.channelsLocked(), fmt.Errorf("删除密钥失败：%w", err)
	}
	err = s.applyChannels(slices.Delete(slices.Clone(s.channels), i, i+1), keys)
	return s.channelsLocked(), err
}

// SetChannelKey 保存一个渠道的密钥并立即生效：之后开始的会话用新密钥，正在进行的不打断。
func (s *VoxService) SetChannelKey(id, key string) (ChannelsView, error) {
	key = strings.TrimSpace(key)
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := s.channelIndex(id); err != nil {
		return s.channelsLocked(), err
	}
	if key == "" {
		return s.channelsLocked(), errors.New("密钥为空")
	}
	err := s.applyKeys(withKey(s.keys, id, key))
	return s.channelsLocked(), err
}

// DeleteChannelKey 删掉一个渠道的密钥（本机服务这类不用密钥的渠道，或要换成环境变量时）。
func (s *VoxService) DeleteChannelKey(id string) (ChannelsView, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := s.channelIndex(id); err != nil {
		return s.channelsLocked(), err
	}
	err := s.applyKeys(withKey(s.keys, id, ""))
	return s.channelsLocked(), err
}

// applyKeys 换上新的密钥并写进密钥文件（渠道文件不变）：先换租户的 profile，再写盘；任何一步失败都退回原样。调用方持有 s.mu。
func (s *VoxService) applyKeys(keys map[string]string) error {
	if s.chPath == "" {
		return errors.New("渠道设置不可用：" + s.chErr)
	}
	old := s.keys
	s.keys = keys
	if err := s.rebuild(); err != nil {
		s.keys = old
		return err
	}
	if err := writeKeys(keysPathFor(s.chPath), keys); err != nil {
		s.keys = old
		if rerr := s.rebuild(); rerr != nil {
			log.Printf("密钥：退回原配置失败：%v", rerr)
		}
		return fmt.Errorf("保存密钥失败：%w", err)
	}
	return nil
}

// withKey 返回换掉（key 为空 = 去掉）一个渠道密钥后的副本，不改原来的表（失败时要能退回）。
func withKey(keys map[string]string, id, key string) map[string]string {
	out := make(map[string]string, len(keys)+1)
	for k, v := range keys {
		out[k] = v
	}
	if key == "" {
		delete(out, id)
	} else {
		out[id] = key
	}
	return out
}
