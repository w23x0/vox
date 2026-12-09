// Command vox-vrchat 是 Vox 的 VRChat 聊天框插件：一个独立运行的小程序，由桌面外壳按插件清单（plugin.json）启动。
//
// 它通过本机插件接口订阅「让别人听懂我」（speak，可选再加「听懂别人」listen）这一路的字幕，
// 把定稿译文经 OSC 发进 VRChat 头顶的聊天框（编码、切分、节流在 chatbox 包里）。
// 外壳给的环境变量：VOX_URL（本机接口地址）、VOX_TOKEN（本机令牌）、VOX_PLUGIN_SETTINGS（用户填的设置，JSON）。
// 连不上外壳就每隔几秒重连；收到 SIGINT / SIGTERM 时关掉「正在输入」再退出。
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/url"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/coder/websocket"

	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/plugins/vrchat/chatbox"
)

// Name 是插件连外壳时报的名字（主界面的流水线面板上显示「插件：VRChat 聊天框」）。
const Name = "VRChat 聊天框"

func main() {
	log.SetFlags(0) // 外壳收输出时自己加时间和前缀
	cfg, err := loadConfig(os.Getenv("VOX_PLUGIN_SETTINGS"))
	if err != nil {
		log.Fatalf("设置不对：%v", err)
	}
	base, token := os.Getenv("VOX_URL"), os.Getenv("VOX_TOKEN")
	if base == "" || token == "" {
		log.Fatal("缺少 VOX_URL / VOX_TOKEN：这个插件要由 Vox 启动")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, cfg, base, token, chatbox.DefaultTiming); err != nil {
		log.Fatal(err)
	}
}

// loadConfig 解析外壳给的设置（清单里的 host / port / speak / listen），空的补默认值。不认识的设置项报错。
func loadConfig(raw string) (chatbox.Config, error) {
	cfg := chatbox.DefaultConfig()
	if raw != "" {
		d := json.NewDecoder(bytes.NewReader([]byte(raw)))
		d.DisallowUnknownFields()
		if err := d.Decode(&cfg); err != nil {
			return cfg, err
		}
	}
	cfg = cfg.Normalize()
	return cfg, cfg.Validate()
}

// run 建聊天框输出，订阅字幕直到 ctx 结束。断线自动重连（1 秒起，最长 10 秒一次）。
func run(ctx context.Context, cfg chatbox.Config, base, token string, timing chatbox.Timing) error {
	streams := cfg.Streams()
	if len(streams) == 0 {
		log.Printf("设置里两路都没勾，什么都不发；改了设置后插件会重启")
		<-ctx.Done()
		return nil
	}
	box, err := chatbox.Dial(cfg.Addr(), timing, streams...)
	if err != nil {
		return err
	}
	defer box.Close() // 关掉亮着的「正在输入」
	u, err := subscribeURL(base, token, streams)
	if err != nil {
		return err
	}
	log.Printf("发往 %s，发这几路：%v", cfg.Addr(), streams)
	backoff := time.Second
	for {
		connected, err := follow(ctx, u, box)
		if ctx.Err() != nil {
			return nil
		}
		if connected {
			backoff = time.Second
		}
		log.Printf("和 Vox 的连接断了，%v 后重连：%v", backoff, err)
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(backoff):
		}
		backoff = min(backoff*2, 10*time.Second)
	}
}

func subscribeURL(base, token string, streams []string) (string, error) {
	u, err := url.Parse(base)
	if err != nil {
		return "", fmt.Errorf("VOX_URL 不对：%w", err)
	}
	switch u.Scheme {
	case "http":
		u.Scheme = "ws"
	case "https":
		u.Scheme = "wss"
	default:
		return "", fmt.Errorf("VOX_URL 要以 http:// 或 https:// 开头：%q", base)
	}
	u.Path = "/v1/plugin/captions"
	q := url.Values{"name": {Name}, "token": {token}, "stream": streams}
	u.RawQuery = q.Encode()
	return u.String(), nil
}

// message 是插件接口推来的消息：display（显示设置，这里用不到）或 caption（captionfeed 快照）。
type message struct {
	Type   string `json:"type"`
	Stream string `json:"stream"`
	ID     string `json:"id"`
	Role   string `json:"role"`
	Ref    string `json:"ref"`
	Text   string `json:"text"`
	Final  bool   `json:"final"`
}

// follow 连一次插件接口，把收到的字幕交给聊天框，直到断开。返回是否连上过。
func follow(ctx context.Context, u string, box *chatbox.Chatbox) (bool, error) {
	dctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	c, _, err := websocket.Dial(dctx, u, nil)
	cancel()
	if err != nil {
		return false, err
	}
	defer c.CloseNow()
	c.SetReadLimit(1 << 20)
	log.Printf("已连上 Vox")
	for {
		_, b, err := c.Read(ctx)
		if err != nil {
			return true, err
		}
		var m message
		if err := json.Unmarshal(b, &m); err != nil {
			return true, fmt.Errorf("看不懂 Vox 发来的消息：%w", err)
		}
		switch m.Type {
		case "caption":
			box.Feed(m.Stream, contract.Caption{Role: m.Role, ID: m.ID, Ref: m.Ref, Text: m.Text, Final: m.Final})
		case "display":
		default:
			return true, errors.New("Vox 发来不认识的消息类型 " + m.Type + "（插件接口版本可能不一致）")
		}
	}
}
