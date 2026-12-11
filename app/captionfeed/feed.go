// Package captionfeed 定义字幕快照的标准化格式，并把它带时间戳录成 jsonl。
//
// 这是 Vox 各显示出口共用的字幕输入：悬浮窗、本机字幕页（OBS 浏览器源）、插件（VRChat 等）读的都是它，
// 观看平台回放的录制文件也是它。怎么配对原文译文、怎么动画，全由出口自己决定，格式里不带任何显示信息。
//
// 一条快照（Snapshot）＝某一路（stream）某一句话（id）的原文或译文（role）到目前为止的完整文本。
// 同一 stream+id+role 的后一条完整覆盖前一条，final 之后不会再有；接收方不需要关心厂商是追加还是改写。
// 译文用 ref 指向它对应的原文句子（同一 stream 内）。
//
// 录制文件：第一行是 Header，之后每行一条 Snapshot，t 不减。
//
//	{"vox":"captions","v":1,"start":"2026-12-06T08:00:00Z","streams":[{"id":"listen","from":"auto","to":"zh"}],"audio":[{"file":"talk.listen.ogg","stream":"listen","kind":"input"}]}
//	{"t":1830,"stream":"listen","id":"item_a","role":"source","text":"Hey, can","final":false}
//	{"t":2410,"stream":"listen","id":"item_b","role":"target","ref":"item_a","text":"嘿，","final":false}
package captionfeed

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"sync"
	"time"

	"github.com/w23x0/Vox/contract"
)

// Version 是格式版本。字段含义有不兼容变化时加一；只加可选字段不加。
const Version = 1

// Snapshot 是一条字幕快照。
type Snapshot struct {
	T      int64  `json:"t"`             // 毫秒，相对这份数据的起点（录制文件里＝Header.Start；音频的 0 点也在这里）
	Stream string `json:"stream"`        // 哪一路：App 里是 "listen"（程序声音）/ "speak"（麦克风）；外部来源可自取名字
	ID     string `json:"id"`            // 句子 ID，同一路内唯一
	Role   string `json:"role"`          // "source" 原文 / "target" 译文
	Ref    string `json:"ref,omitempty"` // 仅译文：对应原文句子的 ID；后续快照可能不再带，接收方按 ID 记住
	Text   string `json:"text"`          // 到目前为止的完整文本
	Final  bool   `json:"final"`         // 这一侧这句话不会再变
	// Speaker 是说话人的名字（可选）：插件推来的多人字幕（比如语音频道里谁在说）带上它，显示出口拿来做标签。
	// v1 里后加的可选字段，不认识的读方忽略即可。
	Speaker string `json:"speaker,omitempty"`
}

// Header 是录制文件的第一行。
type Header struct {
	Vox     string    `json:"vox"` // 固定 "captions"，用来认出文件
	V       int       `json:"v"`   // 格式版本
	Start   time.Time `json:"start"`
	Streams []Stream  `json:"streams,omitempty"` // 可选：已知的各路信息；没列出的路也可能出现在快照里
	Audio   []Audio   `json:"audio,omitempty"`   // 可选：与快照同一时间轴的音频，0 点对齐 t=0
	Note    string    `json:"note,omitempty"`    // 可选：给人看的说明
}

// Stream 描述一路字幕。
type Stream struct {
	ID   string `json:"id"`
	From string `json:"from,omitempty"` // 源语种，"auto" = 自动识别
	To   string `json:"to,omitempty"`   // 目标语种
}

// Audio 是一条音轨。
type Audio struct {
	File   string `json:"file"`             // 相对录制文件所在目录的路径
	Stream string `json:"stream,omitempty"` // 属于哪一路
	Kind   string `json:"kind"`             // "input" 原声 / "tts" 声音输出
}

// Recorder 把快照逐行写进 jsonl。并发安全：多路流水线可以同时写。
type Recorder struct {
	mu    sync.Mutex
	f     *os.File
	start time.Time
	err   error
}

// Create 新建录制文件并写入 Header。时间起点（t=0）就是调用这一刻，Header.Start 会被覆盖成它。
func Create(path string, h Header) (*Recorder, error) {
	f, err := os.Create(path)
	if err != nil {
		return nil, err
	}
	r := &Recorder{f: f, start: time.Now()}
	h.Vox, h.V, h.Start = "captions", Version, r.start.UTC()
	if err := r.line(h); err != nil {
		f.Close()
		return nil, err
	}
	return r, nil
}

// Since 返回从起点到现在的毫秒数（其他同时间轴的数据，比如声音输出，用它定位）。
func (r *Recorder) Since() int64 { return time.Since(r.start).Milliseconds() }

// Record 记下一条内核字幕快照，时间取当前时刻。写盘出错只记住第一个错误，由 Close 报告，不打断流水线。
func (r *Recorder) Record(stream string, c contract.Caption) {
	r.mu.Lock()
	defer r.mu.Unlock()
	// 在锁里取时间：多路并发写时，文件里的 t 才保证不减。
	s := Snapshot{T: r.Since(), Stream: stream, ID: c.ID, Role: c.Role, Ref: c.Ref, Text: c.Text, Final: c.Final}
	if r.err == nil {
		r.err = r.line(s)
	}
}

func (r *Recorder) line(v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	_, err = r.f.Write(append(b, '\n'))
	return err
}

// Close 关闭文件，返回录制期间遇到的第一个错误。
func (r *Recorder) Close() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err := r.f.Close(); r.err == nil {
		r.err = err
	}
	return r.err
}

// Load 读一份录制文件，返回其中的快照（跳过首行 Header）。回放用：开发参数 -replay、测试。
func Load(path string) ([]Snapshot, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var out []Snapshot
	for i, line := range bytes.Split(b, []byte("\n")) {
		line = bytes.TrimSpace(line)
		if len(line) == 0 {
			continue
		}
		if i == 0 {
			var h Header
			if json.Unmarshal(line, &h) == nil && h.Vox == "captions" {
				if h.V > Version {
					return nil, fmt.Errorf("录制格式版本 %d 比本程序认识的 %d 新", h.V, Version)
				}
				continue
			}
		}
		var s Snapshot
		if err := json.Unmarshal(line, &s); err != nil {
			return nil, fmt.Errorf("第 %d 行：%w", i+1, err)
		}
		out = append(out, s)
	}
	return out, nil
}
