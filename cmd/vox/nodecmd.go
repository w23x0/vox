package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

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
//	vox token issue -rights deliver -holder <ID> -ttl 720h
//	                                                    签一张「可以给本机送字」的凭证（对方说的话翻好推给本机）
//	vox token delegate -rights probe -holder <ID> -ttl 1h <凭证>
//	                                                    从手里的凭证往下分一张（只能更小），比如「只能量延迟」的
//	vox token revoke <凭证>                             撤销一张本机签出的凭证（写进撤销名单，节点不用重启）
//	vox token show <凭证>                               看凭证内容（不验证签名）
//	vox ping -token <凭证> [-n 5] <ws://…/v1/node>     量本机到那个节点的往返（凭证要能调、能牵线或 probe）

func subcommand(args []string) (handled bool, err error) {
	if len(args) == 0 {
		return false, nil
	}
	switch args[0] {
	case "id":
		return true, cmdID(args[1:])
	case "ping":
		return true, cmdPing(args[1:])
	case "say":
		return true, cmdSay(args[1:])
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
	rights := fs.String("rights", "call", "权限：call（调本机模型）、signal（经本机牵线）、probe（只能量延迟）、deliver（给本机送字），可用逗号同时给")
	holder := fs.String("holder", "", "持有者的机器 ID（对方 vox id 打印的）；凭证只有那台机器能用。不给 = 谁拿到谁能用（不推荐）")
	scope := fs.String("scope", "", "call：允许调的 profile；signal：允许连的节点（机器 ID，带范围的牵线凭证不能用来挂上来）。逗号分隔；不给 = 不限")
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
		case "deliver":
			out |= stream.RightDeliver
		default:
			return 0, fmt.Errorf("未知权限 %q（call / signal / probe / deliver）", r)
		}
	}
	return out, nil
}

// cmdDelegate 从手里的凭证往下分一张。不需要本机身份：分凭证靠的是凭证里自带的末层私钥（见 stream.Token.Attenuate）。
// 典型用法是把手里的凭证分一张「只能量延迟、绑定另一台机器、一小时过期」的给它，让它量得到又调不了模型。
func cmdDelegate(args []string) error {
	fs := flag.NewFlagSet("vox token delegate", flag.ContinueOnError)
	rights := fs.String("rights", "probe", "分出去的权限（只能是手里凭证的子集）：call、signal、probe、deliver")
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
