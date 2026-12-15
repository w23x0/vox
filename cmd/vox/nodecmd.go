package main

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/w23x0/Vox/gateway/captiongw"
	"github.com/w23x0/Vox/gateway/flowgw"
	"github.com/w23x0/Vox/gateway/nodegw"
	"github.com/w23x0/Vox/routing"
	"github.com/w23x0/Vox/stream"
)

// 机器身份与凭证的子命令。凭证是节点主人用自己的机器身份签的，所以签发要在节点那台机器上做：
//
//	vox id                                              打印本机的机器 ID（别人给你签凭证时要用）
//	vox token issue -rights talk -holder <ID> -ttl 720h
//	                                                    签一张「允许对方说话给本机看字」的凭证，打印出来交给对方（节点之间说话，见 speakcmd.go）
//	vox token issue -rights signal -holder <ID> -ttl 720h
//	                                                    常开节点上：签一张「经本机牵线」的凭证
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
	case "translate":
		return true, cmdTranslate(args[1:])
	case "flow":
		return true, cmdFlow(args[1:])
	case "captions":
		return true, cmdCaptions(args[1:])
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
	rights := fs.String("rights", "talk", "权限：talk（对方说话、本机看字）、signal（经本机牵线），或单独签 caption（中继字幕）、translate（代译）、plan（双端协商）、session（多人协商）、flow（信息流）")
	model := fs.String("model", "", "代译服务允许的模型名")
	pay := fs.String("pay", "", "代译额度来源 service（服务方）或 delegated（受限用户授权）")
	session := fs.String("session", "", "会话名")
	peers := fs.String("peers", "", "session 可协商的机器 ID，用逗号分开")
	track := fs.String("track", "", "flow 的来源流 ID")
	speaker := fs.String("speaker", "", "可确认的原始说话人标识")
	utterance := fs.String("utterance", "", "可确认的原始发言标识")
	channel := fs.String("channel", "", "flow 的上行或下行 ID")
	kind := fs.String("kind", "", "flow 的输出类型 text、captions、voice 或 image")
	lang := fs.String("lang", "", "译文字幕目标语言")
	from := fs.String("from", "", "给字幕接收方签发时指定发送方机器 ID")
	to := fs.String("to", "", "给字幕发送方签发时指定接收方机器 ID")
	holder := fs.String("holder", "", "持有者的机器 ID（对方 vox id 打印的）；凭证只有那台机器能用。不给 = 谁拿到谁能用（不推荐）")
	ttl := fs.Duration("ttl", 30*24*time.Hour, "有效期")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 0 || *ttl <= 0 {
		return errors.New("token issue 只接受选项，-ttl 必须为正")
	}
	id, _, err := loadIdentity(*ip)
	if err != nil {
		return err
	}
	c := stream.Caveats{NotAfter: time.Now().Add(*ttl)}
	if *rights != "flow" && (*track != "" || *speaker != "" || *utterance != "" || *channel != "" || *kind != "") {
		return errors.New("来源、通道和信息类型仅适用于 flow 凭证")
	}
	if *rights != "session" && *peers != "" {
		return errors.New("-peers 仅适用于 session 凭证")
	}
	if *rights == "session" {
		if *holder == "" || *from != "" || *to != "" || *lang != "" || *model != "" || *pay != "" || *peers == "" {
			return errors.New("session 需要 -holder、-session、-peers，只授权协商")
		}
		m := flowgw.Membership{Session: *session, Peers: strings.Split(*peers, ",")}
		tok, err := m.Issue(id, *holder, c.NotAfter)
		if err != nil {
			return err
		}
		fmt.Println(tok.String())
		return nil
	}
	if *rights == "flow" {
		if *holder == "" || (*from == "") == (*to == "") {
			return errors.New("flow 需要 -holder，发布方用 -to，接收方用 -from")
		}
		info := routing.Info{Kind: map[string]routing.Content{"text": routing.Text, "voice": routing.Voice, "captions": routing.Captions, "image": routing.Image}[*kind], Language: strings.ToLower(*lang)}
		source := routing.Source{Origin: *from, Session: *session, Track: *track, Speaker: *speaker, Utterance: *utterance}
		p := flowgw.Permit{Channel: *channel, Topic: flowgw.Topic{Source: source, Info: info}}
		if *to != "" {
			p.Topic.Source.Origin = *holder
			p.Audience = strings.Split(*to, ",")
		}
		if *model != "" || *pay != "" {
			if *to == "" || info.Kind != routing.Captions || info.Language == "" || *model == "" || *pay == "" {
				return errors.New("代译上行需同时指定 -to、-kind captions、-lang、-model 和 -pay")
			}
			p.Process = &flowgw.Transform{Input: routing.Info{Kind: routing.Voice}, Model: *model, Payment: routing.Payment(*pay)}
		}
		tok, err := p.Issue(id, *holder, c.NotAfter)
		if err != nil {
			return err
		}
		fmt.Println(tok.String())
		return nil
	}
	if *rights != "translate" && (*model != "" || *pay != "") {
		return errors.New("-model 和 -pay 仅适用于 -rights translate")
	}
	if *rights == "caption" || *rights == "translate" || *rights == "plan" {
		if *holder == "" || (*from == "") == (*to == "") {
			return errors.New("字幕凭证需要 -holder，发送方用 -to，接收方用 -from")
		}
		r := captiongw.Route{Session: *session, Language: *lang, From: *from, To: *to}
		if *from == "" {
			r.From = *holder
		} else {
			r.To = *holder
		}
		var tok *stream.Token
		if *rights == "plan" {
			if *lang != "" {
				return errors.New("协商凭证不指定语种，接收方连接时再选")
			}
			pair := captiongw.Pair{Session: r.Session, From: r.From, To: r.To}
			tok, err = pair.Issue(id, *holder, c.NotAfter)
		} else if *rights == "translate" {
			if *from != "" || *model == "" || *pay == "" {
				return errors.New("代译凭证需要 -holder、-to、-model 和 -pay")
			}
			tr := captiongw.Translation{Route: r, Profile: *model, Payment: routing.Payment(*pay)}
			tok, err = tr.Issue(id, c.NotAfter)
		} else {
			tok, err = r.Issue(id, *holder, c.NotAfter)
		}
		if err != nil {
			return err
		}
		fmt.Println(tok.String())
		return nil
	}
	if *from != "" || *to != "" || *session != "" || *lang != "" {
		return errors.New("-from、-to、-session 和 -lang 需指定相应的 caption、translate 或 plan 权限")
	}
	for _, r := range strings.Split(*rights, ",") {
		switch strings.TrimSpace(r) {
		case "talk":
			c.Rights |= stream.RightTalk
		case "signal":
			c.Rights |= stream.RightSignal
		default:
			return fmt.Errorf("未知权限 %q（talk / signal，caption / translate / plan 需单独签发）", r)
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
	tokenFile := fs.String("token-file", "", "从文件读要撤销的凭证，避免出现在进程参数里")
	if err := fs.Parse(args); err != nil {
		return err
	}
	token := fs.Arg(0)
	if *tokenFile != "" && fs.NArg() == 0 {
		b, err := os.ReadFile(*tokenFile)
		if err != nil {
			return err
		}
		token = string(b)
	} else if *tokenFile != "" || fs.NArg() != 1 {
		return errors.New("用法：vox token revoke [-note 备注] (-token-file 文件 | 凭证)")
	}
	tok, err := stream.ParseToken(strings.TrimSpace(token))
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
