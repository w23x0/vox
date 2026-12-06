package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/gateway/nodegw"
	"github.com/w23x0/Vox/node"
	"github.com/w23x0/Vox/stream"
	"github.com/w23x0/Vox/stream/streamws"
)

// 机器身份与凭证的子命令。凭证是节点主人用自己的机器身份签的，所以签发要在节点那台机器上做：
//
//	vox id                                              打印本机的机器 ID（别人给你签凭证时要用）
//	vox token issue -rights call -holder <ID> -scope qwen -ttl 720h
//	                                                    签一张「调本机模型」的凭证，打印出来交给对方
//	vox token issue -rights signal -holder <ID> -ttl 720h
//	                                                    常开节点上：签一张「经本机牵线」的凭证
//	vox token delegate -rights probe -holder <ID> -ttl 1h <凭证>
//	                                                    从手里的凭证往下分一张（只能更小），比如「只能量延迟」的给听的人
//	vox token revoke <凭证>                             撤销一张本机签出的凭证（写进撤销名单，节点不用重启）
//	vox token show <凭证>                               看凭证内容（不验证签名）
//	vox ping -token <凭证> [-n 5] <ws://…/v1/node>     量本机到那个节点的往返（凭证要能调、能牵线或 probe）
//	vox listen -invite <邀请或邀请文件>               听的人：看别人的字幕（字由对方选的中继直接送来），一行一个 JSON
//	vox listen -token <订阅凭证> -relay <ws://…/v1/node>,<只能量的凭证文件> …
//	                                                    同上，邀请里的东西分开给

func subcommand(args []string) (handled bool, err error) {
	if len(args) == 0 {
		return false, nil
	}
	switch args[0] {
	case "id":
		return true, cmdID(args[1:])
	case "ping":
		return true, cmdPing(args[1:])
	case "listen":
		return true, cmdListen(args[1:])
	case "token":
		if len(args) < 2 {
			return true, errors.New("用法：vox token issue|delegate|revoke|show …")
		}
		switch args[1] {
		case "issue":
			return true, cmdIssue(args[2:])
		case "delegate":
			return true, cmdDelegate(args[2:])
		case "revoke":
			return true, cmdRevoke(args[2:])
		case "show":
			return true, cmdShow(args[2:])
		}
		return true, fmt.Errorf("未知子命令 token %s", args[1])
	}
	return false, nil
}

func identityFlag(fs *flag.FlagSet) *string {
	return fs.String("identity", "", "机器身份文件；缺省 $XDG_CONFIG_HOME/vox/identity，不存在就生成")
}

func loadIdentity(path string) (*stream.Identity, string, error) {
	if path == "" {
		p, err := stream.DefaultIdentityPath()
		if err != nil {
			return nil, "", err
		}
		path = p
	}
	id, err := stream.LoadOrCreateIdentity(path)
	return id, path, err
}

// defaultRevocations：撤销名单默认和身份文件放在一起。
func defaultRevocations(identityPath string) string {
	return filepath.Join(filepath.Dir(identityPath), "revoked")
}

func cmdID(args []string) error {
	fs := flag.NewFlagSet("vox id", flag.ContinueOnError)
	ip := identityFlag(fs)
	if err := fs.Parse(args); err != nil {
		return err
	}
	id, _, err := loadIdentity(*ip)
	if err != nil {
		return err
	}
	fmt.Println(id.ID())
	return nil
}

func cmdIssue(args []string) error {
	fs := flag.NewFlagSet("vox token issue", flag.ContinueOnError)
	ip := identityFlag(fs)
	rights := fs.String("rights", "call", "权限：call（调本机模型）、signal（经本机牵线）、probe（只能量延迟），可用逗号同时给")
	holder := fs.String("holder", "", "持有者的机器 ID（对方 vox id 打印的）；凭证只有那台机器能用。不给 = 谁拿到谁能用（不推荐）")
	scope := fs.String("scope", "", "允许调的 profile，逗号分隔；不给 = 不限（只对 call 有意义）")
	ttl := fs.Duration("ttl", 30*24*time.Hour, "有效期")
	if err := fs.Parse(args); err != nil {
		return err
	}
	id, _, err := loadIdentity(*ip)
	if err != nil {
		return err
	}
	c := stream.Caveats{NotAfter: time.Now().Add(*ttl)}
	if c.Rights, err = parseRights(*rights); err != nil {
		return err
	}
	if *holder != "" {
		pub, err := stream.ParseID(*holder)
		if err != nil {
			return fmt.Errorf("-holder：%w", err)
		}
		c.Holder = pub
	} else {
		fmt.Fprintln(os.Stderr, "注意：没绑定持有者，这张凭证谁拿到谁能用")
	}
	if *scope != "" {
		for _, s := range strings.Split(*scope, ",") {
			if s = strings.TrimSpace(s); s != "" {
				c.Scope = append(c.Scope, s)
			}
		}
	}
	tok, err := stream.Issue(id, stream.NodeAddr(id.PublicKey()), c)
	if err != nil {
		return err
	}
	fmt.Println(tok.String())
	return nil
}

func cmdRevoke(args []string) error {
	fs := flag.NewFlagSet("vox token revoke", flag.ContinueOnError)
	ip := identityFlag(fs)
	file := fs.String("revocations", "", "撤销名单文件；缺省和身份文件同目录的 revoked")
	note := fs.String("note", "", "备注（写进名单，给人看）")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return errors.New("用法：vox token revoke [-note 备注] <凭证>")
	}
	tok, err := stream.ParseToken(strings.TrimSpace(fs.Arg(0)))
	if err != nil {
		return err
	}
	id, path, err := loadIdentity(*ip)
	if err != nil {
		return err
	}
	if !tok.Addr().Owner.Equal(id.PublicKey()) {
		return errors.New("这张凭证不是本机签的，撤销名单只对本机签出的凭证有效")
	}
	if *file == "" {
		*file = defaultRevocations(path)
	}
	// 撤销最后一层：就是这一张，以及持有者从它再往下分出去的所有凭证；同一根上的其他凭证不受影响。
	ids := tok.IDs()
	if err := nodegw.AppendRevocation(*file, ids[len(ids)-1], *note); err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "已撤销 %s（写入 %s，运行中的节点一秒内生效）\n", ids[len(ids)-1], *file)
	return nil
}

func cmdShow(args []string) error {
	if len(args) != 1 {
		return errors.New("用法：vox token show <凭证>")
	}
	tok, err := stream.ParseToken(strings.TrimSpace(args[0]))
	if err != nil {
		return err
	}
	fmt.Printf("节点：%s\n层数：%d\n到期：%s\n", stream.EncodeID(tok.Addr().Owner), len(tok.IDs()), tok.NotAfter().Format(time.RFC3339))
	for i, id := range tok.IDs() {
		fmt.Printf("第 %d 层编号：%s\n", i+1, id)
	}
	return nil
}

func parseRights(s string) (stream.Rights, error) {
	var out stream.Rights
	for _, r := range strings.Split(s, ",") {
		switch strings.TrimSpace(r) {
		case "call":
			out |= stream.RightCall
		case "signal":
			out |= stream.RightSignal
		case "probe":
			out |= stream.RightProbe
		default:
			return 0, fmt.Errorf("未知权限 %q（call / signal / probe）", r)
		}
	}
	return out, nil
}

// cmdDelegate 从手里的凭证往下分一张。不需要本机身份：分凭证靠的是凭证里自带的末层私钥（见 stream.Token.Attenuate）。
// 典型用法是 A 把自己调中继的凭证分一张「只能量延迟、绑定听的人那台机器、一小时过期」的给听的人，
// 听的人用它 vox ping 那个中继，量出「中继 → 听的人」这一段，又调不了 A 的模型。
func cmdDelegate(args []string) error {
	fs := flag.NewFlagSet("vox token delegate", flag.ContinueOnError)
	rights := fs.String("rights", "probe", "分出去的权限（只能是手里凭证的子集）：call、signal、probe")
	holder := fs.String("holder", "", "持有者的机器 ID；不给 = 谁拿到谁能用（不推荐）")
	scope := fs.String("scope", "", "允许调的 profile，逗号分隔；不给 = 沿用手里的")
	ttl := fs.Duration("ttl", time.Hour, "有效期（不会晚于手里的凭证）")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return errors.New("用法：vox token delegate [-rights probe] [-holder <ID>] [-ttl 1h] <凭证>")
	}
	tok, err := stream.ParseToken(strings.TrimSpace(fs.Arg(0)))
	if err != nil {
		return err
	}
	na := time.Now().Add(*ttl)
	if tn := tok.NotAfter(); tn.Before(na) {
		na = tn
	}
	c := stream.Caveats{NotAfter: na}
	if c.Rights, err = parseRights(*rights); err != nil {
		return err
	}
	if *holder != "" {
		if c.Holder, err = stream.ParseID(*holder); err != nil {
			return fmt.Errorf("-holder：%w", err)
		}
	} else {
		fmt.Fprintln(os.Stderr, "注意：没绑定持有者，这张凭证谁拿到谁能用")
	}
	for _, s := range strings.Split(*scope, ",") {
		if s = strings.TrimSpace(s); s != "" {
			c.Scope = append(c.Scope, s)
		}
	}
	nt, err := tok.Attenuate(c)
	if err != nil {
		return err
	}
	fmt.Println(nt.String())
	return nil
}

// cmdPing 量本机到一个节点的往返。打印每一轮和中位数（毫秒）；-json 时打一行 JSON，给脚本用。
func cmdPing(args []string) error {
	fs := flag.NewFlagSet("vox ping", flag.ContinueOnError)
	ip := identityFlag(fs)
	token := fs.String("token", "", "那个节点主人签的（或往下分出来的）凭证；权限要 call、signal 或 probe")
	n := fs.Int("n", 5, "往返次数")
	asJSON := fs.Bool("json", false, "输出一行 JSON")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 1 || *token == "" {
		return errors.New("用法：vox ping -token <凭证> [-n 5] <ws://主机:端口/v1/node>")
	}
	id, _, err := loadIdentity(*ip)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	conn, err := streamws.Dial(ctx, fs.Arg(0))
	if err != nil {
		return err
	}
	res, err := node.Ping(ctx, conn, node.DialOptions{Identity: id, Token: strings.TrimSpace(*token)}, *n)
	if err != nil {
		return err
	}
	ms := func(d time.Duration) float64 { return float64(d.Microseconds()) / 1000 }
	if *asJSON {
		rtts := make([]float64, len(res.RTTs))
		for i, d := range res.RTTs {
			rtts[i] = ms(d)
		}
		return json.NewEncoder(os.Stdout).Encode(map[string]any{"rtt_ms": rtts, "min_ms": ms(res.Min()), "median_ms": ms(res.Median())})
	}
	for i, d := range res.RTTs {
		fmt.Printf("第 %d 次：%.2f ms\n", i+1, ms(d))
	}
	fmt.Printf("最小 %.2f ms，中位数 %.2f ms（单程约为一半）\n", ms(res.Min()), ms(res.Median()))
	return nil
}

// cmdListen 是听的人：在候选中继里找到托管着对方字幕流的那台，订阅并把收到的帧一行一个 JSON 打到标准输出
// （{"relay":…,"kind":"text","seq":…,"text":…}），订阅换台、量延迟的情况打到标准错误。
// 候选中继和「只能量」的凭证由说话的人给：他把自己调那台中继的凭证 vox token delegate -rights probe -holder <本机 ID>
// 分一张给本机，本机定期拿它 ping 那台，那台据此知道本机离它多远，报给说话的人选路。
func cmdListen(args []string) error {
	fs := flag.NewFlagSet("vox listen", flag.ContinueOnError)
	ip := identityFlag(fs)
	invite := fs.String("invite", "", "说话的人给本机的邀请（vi1. 开头），或存着邀请的文件")
	token := fs.String("token", "", "说话的人签给本机的订阅凭证")
	every := fs.Duration("probe-every", 30*time.Second, "多久量一轮候选中继")
	var relays []node.ListenRelay
	fs.Func("relay", "候选中继：<ws://…/v1/node>,<只能量的凭证文件>（可重复）", func(v string) error {
		u, f, ok := strings.Cut(v, ",")
		if !ok {
			return errors.New("要写成 <ws://…/v1/node>,<凭证文件>")
		}
		b, err := os.ReadFile(f)
		if err != nil {
			return err
		}
		relays = append(relays, node.ListenRelay{URL: u, Probe: strings.TrimSpace(string(b))})
		return nil
	})
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *invite != "" {
		v := *invite
		if !strings.HasPrefix(strings.TrimSpace(v), node.InvitePrefix) {
			b, err := os.ReadFile(v)
			if err != nil {
				return fmt.Errorf("-invite 既不是邀请也读不出文件：%w", err)
			}
			v = string(b)
		}
		inv, err := node.ParseInvite(v)
		if err != nil {
			return err
		}
		*token = inv.Token
		relays = append(relays, inv.Relays...)
	}
	if *token == "" || len(relays) == 0 {
		return errors.New("用法：vox listen -invite <邀请>，或 vox listen -token <订阅凭证> -relay <ws://…/v1/node>,<凭证文件> [-relay …]")
	}
	id, _, err := loadIdentity(*ip)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	var mu sync.Mutex
	current := ""
	out := make(chan contract.Frame, 64)
	errc := make(chan error, 1)
	go func() {
		errc <- node.Listen(ctx, node.ListenOptions{
			Identity: id, Token: strings.TrimSpace(*token), Relays: relays, ProbeEvery: *every,
			OnSubscribe: func(relay string, err error) {
				mu.Lock()
				defer mu.Unlock()
				if err == nil {
					current = relay
					fmt.Fprintf(os.Stderr, "subscribed relay=%s\n", relay)
				} else {
					current = ""
					fmt.Fprintf(os.Stderr, "unsubscribed relay=%s err=%v\n", relay, err)
				}
			},
			OnProbe: func(relay string, rtt time.Duration, err error) {
				fmt.Fprintf(os.Stderr, "probe relay=%s rtt_ms=%.2f err=%v\n", relay, float64(rtt.Microseconds())/1000, err)
			},
		}, out)
	}()
	enc := json.NewEncoder(os.Stdout)
	for {
		select {
		case err := <-errc:
			if errors.Is(err, context.Canceled) {
				return nil
			}
			return err
		case f := <-out:
			mu.Lock()
			relay := current
			mu.Unlock()
			line := map[string]any{"relay": relay, "kind": f.Kind.String(), "seq": f.Seq}
			if f.Kind == contract.KindText || f.Kind == contract.KindControl {
				line["codec"], line["text"] = f.Codec, string(f.Data)
			}
			if err := enc.Encode(line); err != nil {
				return err
			}
		}
	}
}
