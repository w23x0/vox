package node

// 「经别的机器调模型」的配置组装。调用方（桌面 App，以后也可以是 vox 命令行）只交给内核「借了哪几台机器」：
// 每台机器有哪些模型（List 问来的）、和本机同名的模型怎么合成一条路线、哪台算自己的机器，都在这里定。
// 调用方不自己拼路线，也不决定这次在哪台机器上调——那是开会话时选路（engine/route.go）的事。
//
// 合成规则：同一个 profile 名只对外露一个。本机和别的机器都有 P 时，P 变成路线，候选是本机的
// 「P@local」和每台机器的「P@<机器>」（都设 Hidden，不出现在模型列表里）；只有别的机器有时也是路线，
// 只是没有本机这个候选。本机自己的路线 profile 碰上同名的，把别的机器的候选加进去。
// 名字不变，所以插件、OBS 字幕页里写的模型名不用改，借了机器之后自动多出可走的路。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"slices"
	"strings"

	"github.com/w23x0/Vox/engine"
	vnode "github.com/w23x0/Vox/node"
	"github.com/w23x0/Vox/stream"
	"github.com/w23x0/Vox/stream/streamws"
)

// Machine 是借来当模型上游的一台机器。
type Machine struct {
	URL   string `json:"url"`   // 对方的节点入口
	Token string `json:"token"` // 对方签给本机的调用凭证（绑定本机，别人拿到用不了）
	// Mine：是自己的另一台电脑，经它调算「经自己的机器」；否则算「经别人的节点」（对方能看到内容）。
	Mine bool `json:"mine,omitempty"`
	// Identity 是本机身份文件；空 = 内核默认位置（凭证就是签给这个身份的）。
	Identity string `json:"identity,omitempty"`
	// Profiles 是上次 List 问到的对方模型。对方不在线时照样按它配好上游，开会话时连不上就换路。
	Profiles []vnode.Profile `json:"profiles,omitempty"`
}

// LocalSuffix 是本机候选的名字后缀（P → P@local）。
const LocalSuffix = "@local"

// TokenNode 从凭证里取出对方节点的机器 ID，并检查它是调节点用的凭证。
func TokenNode(token string) (string, error) {
	tok, err := stream.ParseToken(strings.TrimSpace(token))
	if err != nil {
		return "", fmt.Errorf("凭证格式不对：%w", err)
	}
	addr := tok.Addr()
	if !addr.Equal(stream.NodeAddr(addr.Owner)) {
		return "", errors.New("这不是借用模型的凭证（应是对方「接口」页「复制凭证」得到的 vt1. 开头的一串）")
	}
	return stream.EncodeID(addr.Owner), nil
}

// NormalizeURL 把用户填的地址补全成节点入口：「192.168.1.20:8787」「ws://192.168.1.20:8787」都变成
// ws://192.168.1.20:8787/v1/node。没写端口用 8787（App 节点入口的默认端口）。
func NormalizeURL(s string) (string, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", errors.New("没填地址")
	}
	if !strings.Contains(s, "://") {
		s = "ws://" + s
	}
	u, err := url.Parse(s)
	if err != nil {
		return "", fmt.Errorf("地址格式不对：%w", err)
	}
	switch u.Scheme {
	case "ws", "wss":
	case "http":
		u.Scheme = "ws"
	case "https":
		u.Scheme = "wss"
	default:
		return "", fmt.Errorf("地址格式不对：不认识 %s://", u.Scheme)
	}
	if u.Hostname() == "" {
		return "", errors.New("地址格式不对：没有主机名")
	}
	if u.Port() == "" {
		u.Host = net.JoinHostPort(u.Hostname(), "8787")
	}
	if u.Path == "" || u.Path == "/" {
		u.Path = "/v1/node"
	}
	u.RawQuery, u.Fragment = "", ""
	return u.String(), nil
}

// List 连上对方的节点入口（直连 url），问这张凭证能调哪些模型。
func List(ctx context.Context, url, token string, id *stream.Identity) ([]vnode.Profile, error) {
	conn, err := streamws.Dial(ctx, url)
	if err != nil {
		return nil, err
	}
	return vnode.List(ctx, conn, vnode.DialOptions{Identity: id, Token: strings.TrimSpace(token)})
}

// Merge 把本机的 profile 和借来的机器合成租户的 profile 集合（规则见文件开头），并给出「我自己的机器」名单
// （engine.TenantConfig.MyMachines）。local 不会被改动。
func Merge(local map[string]engine.Profile, machines []Machine) (map[string]engine.Profile, []string, error) {
	out := make(map[string]engine.Profile, len(local))
	for n, p := range local {
		out[n] = p
	}
	var mine []string
	seen := map[string]bool{}
	type remote struct {
		cand string
		prof engine.Profile
	}
	extra := map[string][]remote{} // profile 名 → 别的机器上的候选，按机器顺序
	var order []string
	for _, m := range machines {
		id, err := TokenNode(m.Token)
		if err != nil {
			return nil, nil, err
		}
		if seen[id] {
			return nil, nil, fmt.Errorf("机器 %s 重复了", id)
		}
		seen[id] = true
		if m.Mine {
			mine = append(mine, id)
		}
		for _, p := range m.Profiles {
			if p.Name == "" || strings.Contains(p.Name, "@") {
				continue // 对方的内部候选名（不该出现在列表里），不再往下套
			}
			cfg, err := json.Marshal(config{URL: m.URL, Token: m.Token, Profile: p.Name, Spec: p.Spec, Latency: p.Latency, Identity: m.Identity})
			if err != nil {
				return nil, nil, err
			}
			if _, ok := extra[p.Name]; !ok {
				order = append(order, p.Name)
			}
			extra[p.Name] = append(extra[p.Name], remote{
				cand: p.Name + "@" + id[:12],
				prof: engine.Profile{Driver: "node", Config: cfg, Hidden: true},
			})
		}
	}
	for _, name := range order {
		var cands []string
		lp, hasLocal := out[name]
		switch {
		case hasLocal && lp.Route != nil:
			// 本机自己配的路线：把别的机器的候选接在后面（复制一份，不改调用方的 RouteConfig）。
			cands = slices.Clone(lp.Route.Candidates)
		case hasLocal:
			ln := name + LocalSuffix
			if _, dup := out[ln]; dup {
				return nil, nil, fmt.Errorf("profile %q 和本机候选名冲突", ln)
			}
			lp.Hidden = true
			out[ln] = lp
			cands = []string{ln}
		}
		for _, r := range extra[name] {
			if _, dup := out[r.cand]; dup {
				return nil, nil, fmt.Errorf("profile %q 已存在", r.cand)
			}
			out[r.cand] = r.prof
			cands = append(cands, r.cand)
		}
		rc := engine.RouteConfig{Candidates: cands}
		if hasLocal && lp.Route != nil {
			rc.MinSecurity = lp.Route.MinSecurity
		}
		out[name] = engine.Profile{Route: &rc}
	}
	return out, mine, nil
}
