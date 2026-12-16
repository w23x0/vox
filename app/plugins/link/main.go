// voxlink 是在桌面运行的独立进程。服务接入和凭证由它管理，Vox 只交付用户选中的信息。
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/w23x0/Vox/app/plugin"
	"github.com/w23x0/Vox/gateway/flowgw"
	"github.com/w23x0/Vox/node"
	"github.com/w23x0/Vox/routing"
	"github.com/w23x0/Vox/stream"
)

func main() { _ = run(os.Stdin, os.Stdout) }

type emit func(plugin.Message)

type panelState struct {
	Phase     string      `json:"phase"`
	Identity  string      `json:"identity,omitempty"`
	Server    string      `json:"server,omitempty"`
	Message   string      `json:"message,omitempty"`
	Transfers []flowState `json:"transfers,omitempty"`
}
type flowState struct {
	ID        string          `json:"id,omitempty"`
	Channel   string          `json:"channel,omitempty"`
	Session   string          `json:"session"`
	Speaker   string          `json:"speaker,omitempty"`
	Utterance string          `json:"utterance,omitempty"`
	Audience  []string        `json:"audience,omitempty"`
	Ready     []string        `json:"ready"`
	Routes    []routeState    `json:"routes,omitempty"`
	Failures  []failureState  `json:"failures,omitempty"`
	Model     string          `json:"model,omitempty"`
	Payment   routing.Payment `json:"payment,omitempty"`
	Sending   bool            `json:"sending"`
	Active    bool            `json:"active"`
	LocalOnly bool            `json:"localOnly,omitempty"`
	Track     string          `json:"track"`
	Kind      string          `json:"kind"`
	Language  string          `json:"language,omitempty"`
	Peer      string          `json:"peer"`
}

type failureState struct {
	Receiver string `json:"receiver,omitempty"` // 发送时区分同一端点的接收成员
	Reason   string `json:"reason"`
}

func (send emit) panel(state panelState) {
	value, _ := json.Marshal(state)
	send(plugin.Message{Op: "view", ID: "connection", Value: value})
}
func command(m plugin.Message) string {
	var action string
	if m.Op != "event" || m.ID != "connection" || json.Unmarshal(m.Value, &action) != nil {
		return ""
	}
	return action
}

func run(input io.Reader, output io.Writer) error {
	in := make(chan plugin.Message)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		defer close(in)
		sc := bufio.NewScanner(input)
		sc.Buffer(nil, plugin.MaxLine)
		for sc.Scan() {
			var m plugin.Message
			if plugin.Decode(sc.Bytes(), &m) != nil {
				return
			}
			select {
			case in <- m:
			case <-ctx.Done():
				return
			}
		}
	}()
	first, ok := <-in
	if !ok || first.Op != "start" {
		return errors.New("缺少启动信息")
	}
	enc := json.NewEncoder(output)
	var send emit = func(m plugin.Message) { _ = enc.Encode(m) }
	send(plugin.Message{Op: "ready"})
	idFile := first.Settings["identity"]
	if idFile == "" {
		idFile, _ = stream.DefaultIdentityPath()
	}
	id, err := stream.LoadOrCreateIdentity(idFile)
	if err != nil {
		send.panel(panelState{Phase: "error", Message: "无法读取设备身份，请检查文件和权限"})
		for range in {
		}
		return nil
	}
	state := "请先配置节点地址、会话凭证和收发凭证目录。"
	if first.Settings["url"] != "" && first.Settings["session"] != "" && first.Settings["flows"] != "" {
		state = ""
	}
	var serial uint64
	for {
		send.panel(panelState{Phase: "idle", Identity: id.ID(), Message: state})
		m, ok := <-in
		if !ok {
			return nil
		}
		action := command(m)
		if action != "connect" && action != "connectWithLocal" {
			continue
		}
		conf, e := load(first.Settings, id)
		if e != nil {
			state = e.Error()
			continue
		}
		conf.compare = action == "connectWithLocal"
		send.panel(panelState{Phase: "connecting", Server: conf.address})
		state = conf.serve(ctx, in, send, &serial)
	}
}

type config struct {
	address string
	session node.DialOptions
	grants  []node.DialOptions
	rate    int
	compare bool
}

func token(path string, id *stream.Identity) (node.DialOptions, *stream.Token, error) {
	bad := errors.New("请提供本机可读、权限为 600 的凭证文件")
	fi, err := os.Lstat(path)
	if err != nil || !fi.Mode().IsRegular() || fi.Mode().Perm()&0077 != 0 || fi.Size() > 64<<10 {
		return node.DialOptions{}, nil, bad
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return node.DialOptions{}, nil, bad
	}
	o := node.DialOptions{Identity: id, Token: strings.TrimSpace(string(raw))}
	t, err := stream.ParseToken(o.Token)
	if err != nil {
		return node.DialOptions{}, nil, errors.New("凭证格式无效")
	}
	return o, t, nil
}
func load(v map[string]string, id *stream.Identity) (config, error) {
	var c config
	c.address = v["url"]
	u, e := url.Parse(c.address)
	if e != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || u.Scheme != "wss" && !(u.Scheme == "ws" && (strings.EqualFold(u.Hostname(), "localhost") || net.ParseIP(u.Hostname()).IsLoopback())) {
		return c, errors.New("请填写 wss:// 节点地址。仅本机可用 ws://，地址中不能包含凭证")
	}
	c.rate, e = strconv.Atoi(v["rate"])
	if e != nil || c.rate < 8000 || c.rate > 192000 {
		return c, errors.New("采样率应在 8000 到 192000 Hz 之间")
	}
	var t *stream.Token
	c.session, t, e = token(v["session"], id)
	if e != nil {
		return c, e
	}
	entries, e := os.ReadDir(v["flows"])
	if e != nil {
		return c, errors.New("无法读取收发凭证目录")
	}
	for _, entry := range entries {
		if filepath.Ext(entry.Name()) != ".flow" {
			continue
		}
		o, proof, err := token(filepath.Join(v["flows"], entry.Name()), id)
		if err != nil {
			return c, err
		}
		p, err := flowgw.Authorized(o)
		if err != nil || !proof.Addr().Equal(t.Addr()) {
			return c, errors.New("收发凭证已失效，或不属于本机与当前服务器")
		}
		if p.Process != nil && p.Process.Payment != routing.Service {
			return c, errors.New("此插件未接入用户临时额度，请使用已配置临时授权的命令行客户端")
		}
		if len(c.grants) >= 128 {
			return c, errors.New("单次连接最多载入 128 份凭证")
		}
		c.grants = append(c.grants, o)
	}
	if len(c.grants) == 0 {
		return c, errors.New("目录中没有 .flow 凭证")
	}
	return c, nil
}
