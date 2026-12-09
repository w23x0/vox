package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/w23x0/Vox/gateway/nodegw"
	"github.com/w23x0/Vox/stream"
)

// 机器身份与凭证的子命令。凭证是节点主人用自己的机器身份签的，所以签发要在节点那台机器上做：
//
//	vox id                                              打印本机的机器 ID（别人给你签凭证时要用）
//	vox token issue -rights call -holder <ID> -scope qwen -ttl 720h
//	                                                    签一张「调本机模型」的凭证，打印出来交给对方
//	vox token issue -rights signal -holder <ID> -ttl 720h
//	                                                    常开节点上：签一张「经本机牵线」的凭证
//	vox token issue -rights talk -holder <ID>           签一张「允许对方说话给本机看字」的凭证（熟人互相说话，见 speakcmd.go）
//	vox speak …                                         说话的一方连过去，见 speakcmd.go
//	vox token revoke <凭证>                             撤销一张本机签出的凭证（写进撤销名单，节点不用重启）
//	vox token show <凭证>                               看凭证内容（不验证签名）

func subcommand(args []string) (handled bool, err error) {
	if len(args) == 0 {
		return false, nil
	}
	switch args[0] {
	case "id":
		return true, cmdID(args[1:])
	case "speak":
		return true, cmdSpeak(args[1:])
	case "token":
		if len(args) < 2 {
			return true, errors.New("用法：vox token issue|revoke|show …")
		}
		switch args[1] {
		case "issue":
			return true, cmdIssue(args[2:])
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
	rights := fs.String("rights", "call", "权限：call（调本机模型）、signal（经本机牵线）、talk（对方说话、本机看字），可用逗号同时给")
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
	for _, r := range strings.Split(*rights, ",") {
		switch strings.TrimSpace(r) {
		case "call":
			c.Rights |= stream.RightCall
		case "signal":
			c.Rights |= stream.RightSignal
		case "talk":
			c.Rights |= stream.RightPublish
		default:
			return fmt.Errorf("未知权限 %q（call / signal / talk）", r)
		}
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
