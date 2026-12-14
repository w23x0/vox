// Package captiongw 通过节点协议协商并转发译文。原声代译另行配置和授权。
// 服务器签发每个方向的权限，不依赖游戏账号、邀请方式或桌面环境。
package captiongw

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/routing"
	"github.com/w23x0/Vox/stream"
)

// Route 标识一条单向字幕流。相同会话里不同说话人、接收人或语言的字幕互不相通。
type Route struct {
	Session  string
	Language string
	From     string // 发送方机器 ID
	To       string // 接收方机器 ID
}

var (
	sessionName = regexp.MustCompile("^[a-zA-Z0-9_.-]{1,96}$")
	languageTag = regexp.MustCompile("^[a-zA-Z]{2,8}(-[a-zA-Z0-9]{1,8})*$")
)

func (r Route) validate() error {
	if !sessionName.MatchString(r.Session) {
		return errors.New("字幕会话名应为 1 到 96 个字母、数字、点、横线或下划线")
	}
	if len(r.Language) > 35 || !languageTag.MatchString(r.Language) {
		return errors.New("字幕目标语言无效")
	}
	for _, id := range []string{r.From, r.To} {
		if pk, err := stream.ParseID(id); err != nil || stream.EncodeID(pk) != id {
			return errors.New("字幕收发双方都需要有效的机器 ID")
		}
	}
	if r.From == r.To {
		return errors.New("字幕收发双方不能是同一台机器")
	}
	return nil
}

// Issue 给这一路的发送方或接收方签发一张专用凭证。两端分别签发，能单独撤销。
// 所有字段都不含斜线，组合后小于 Scope 单项的 255 字节。对端不能在握手时另指定接收者。
func (r Route) Issue(server *stream.Identity, holder string, expires time.Time) (*stream.Token, error) {
	return r.issue(server, holder, expires, stream.RightCaption, contract.KindText, "")
}

func (r Route) issue(server *stream.Identity, holder string, expires time.Time, right stream.Rights, kind contract.Kind, extra string) (*stream.Token, error) {
	if err := r.validate(); err != nil {
		return nil, err
	}
	if holder != r.From && holder != r.To {
		return nil, stream.ErrHolder
	}
	pub, _ := stream.ParseID(holder)
	scope := strings.Join([]string{r.Session, strings.ToLower(r.Language), r.From, r.To}, "/")
	scopes := []string{scope}
	if extra != "" {
		scopes = append(scopes, extra)
	}
	t, err := stream.Issue(server, stream.NodeAddr(server.PublicKey()), stream.Caveats{
		Rights: right, Holder: pub, NotAfter: expires,
		Scope: scopes, Kinds: []contract.Kind{kind},
	})
	if err != nil {
		return nil, err
	}
	return t.Seal()
}

// 只认经过节点握手验证的身份和签名范围。空范围在通用凭证中表示不限，在这里必须拒绝。
func routeFor(g *stream.Grant, id string) (Route, error) {
	scope := g.Scope()
	if len(scope) != 1 || g.Rights != stream.RightCaption || !g.AllowsKind(contract.KindText) ||
		stream.EncodeID(g.Holder) != id {
		return Route{}, stream.ErrForbidden
	}
	return parseRoute(scope[0], id)
}

func parseRoute(scope, id string) (Route, error) {
	p := strings.Split(scope, "/")
	if len(p) != 4 {
		return Route{}, stream.ErrForbidden
	}
	r := Route{Session: p[0], Language: strings.ToLower(p[1]), From: p[2], To: p[3]}
	if err := r.validate(); err != nil {
		return Route{}, fmt.Errorf("%w：%v", stream.ErrForbidden, err)
	}
	if id != r.From && id != r.To {
		return Route{}, stream.ErrHolder
	}
	return r, nil
}

// Translation 限定谁向哪个模型发送原声、谁付费、把结果交给谁。
// Profile 是部署者给单个模型的名字，不能在连接上改用其他模型或额度。
type Translation struct {
	Route
	Profile string
	Payment routing.Payment
}

var profileName = regexp.MustCompile("^[a-zA-Z0-9_./:-]{1,160}$")

func (t Translation) validModel() bool {
	return profileName.MatchString(t.Profile) && (t.Payment == routing.Service || t.Payment == routing.Delegated)
}

// Issue 只给原声所有者签发。接收端仍使用单独的字幕凭证。
func (t Translation) Issue(server *stream.Identity, expires time.Time) (*stream.Token, error) {
	if !t.validModel() {
		return nil, stream.ErrForbidden
	}
	return t.Route.issue(server, t.From, expires, stream.RightTranslate, contract.KindAudio, "!model/"+string(t.Payment)+"/"+t.Profile)
}

func translationFor(g *stream.Grant, id string) (Translation, error) {
	scope := g.Scope()
	if len(scope) != 2 || g.Rights != stream.RightTranslate || !g.AllowsKind(contract.KindAudio) || stream.EncodeID(g.Holder) != id {
		return Translation{}, stream.ErrForbidden
	}
	// Scope 按字节排序，"!model/" 在任何合法会话名之前。
	m := strings.SplitN(scope[0], "/", 3)
	if len(m) != 3 || m[0] != "!model" {
		return Translation{}, stream.ErrForbidden
	}
	r, err := parseRoute(scope[1], id)
	if err != nil {
		return Translation{}, err
	}
	t := Translation{Route: r, Profile: m[2], Payment: routing.Payment(m[1])}
	if !t.validModel() || id != t.From {
		return Translation{}, stream.ErrForbidden
	}
	return t, nil
}
