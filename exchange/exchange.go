// Package exchange 在几台设备之间交换信息。只有三样东西：
//
//   - 要：Want，我要谁的哪一路，什么类型、什么语言。
//   - 有：Have，我能给什么。
//   - 路：中转、直连，或者中转时由服务的模型处理一下。给的一方按实测耗时选。
//
// 谁能进来、谁能要谁的，由具体的服务决定（Server.Enter、Server.Allow）。这里不知道账号、
// 好友和邀请，也不知道内容是聊天、游戏还是别的用途。
//
// 一台设备用一条会话连接收发消息，正文另走数据连接。数据连接的凭证由服务（直连时由接收方）
// 当场签发，绑定设备和这一份内容，不用预先准备。
package exchange

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/node"
	"github.com/w23x0/Vox/routing"
	"github.com/w23x0/Vox/stream"
)

// Have 是一位成员能给的一路。Info 的语言留空表示要什么语言都可以。
type Have struct {
	Track string
	Info  []routing.Info
}

// Want 是要的一份内容。
type Want struct {
	From  string // 对方的设备 ID
	Track string
	Info  routing.Info
}

// Peer 是在场的一位成员。
type Peer struct {
	ID   string
	Name string `json:",omitempty"` // 服务给的名字，只供显示
	Have []Have `json:",omitempty"`
}

// Road 是正文走的路。
type Road string

const (
	Relay  Road = "relay"  // 经服务中转，服务看得到内容
	Direct Road = "direct" // 两台设备直接传，对方看得到本机的网络地址
)

// Process 是服务在中转时做的处理：把 Input 交给 Model，得到要的那份。
type Process struct {
	Input   routing.Info
	Model   string
	Payment routing.Payment
}

// Access 是服务准许的走法。Process 非空时给的一方上传 Input，不能直连。
type Access struct {
	Relay   bool     `json:",omitempty"`
	Direct  bool     `json:",omitempty"`
	Process *Process `json:",omitempty"`
}

func (x Access) allows(r Road) bool {
	return r == Relay && (x.Relay || x.Process != nil) || r == Direct && x.Direct && x.Process == nil
}

func (x Access) same(y Access) bool {
	return x.Relay == y.Relay && x.Direct == y.Direct && (x.Process == y.Process || x.Process != nil && y.Process != nil && *x.Process == *y.Process)
}

// 一份内容结束的原因。
const (
	Finished    = "finished"    // 给的一方正常给完
	Cancelled   = "cancelled"   // 任何一方不要或不给了
	Offline     = "offline"     // 对方不在，或传输断了
	Denied      = "denied"      // 服务不准许
	Unavailable = "unavailable" // 对方没有这份内容
	Limited     = "limit"       // 用量或并发到上限，或接收方跟不上
	Unreachable = "unreachable" // 准许的路都走不通
	Failed      = "failed"      // 服务的处理出错
)

const (
	maxControl = 64 << 10 // 一条会话消息，装得下直连的连接信息
	maxHave    = 16
	maxOpen    = 256 // 一位成员同时进行的收发份数
	queueSize  = 256
)

type message struct {
	Op     string
	ID     string          `json:",omitempty"`
	Peers  []Peer          `json:",omitempty"`
	Have   []Have          `json:",omitempty"`
	Want   *Want           `json:",omitempty"`
	To     string          `json:",omitempty"`
	Access *Access         `json:",omitempty"`
	Direct bool            `json:",omitempty"` // 要的一方能直连
	Delay  routing.Delay   `json:",omitzero"`  // 要的一方到服务的单程
	Timing routing.Timing  `json:",omitzero"`
	Rate   int             `json:",omitempty"`
	Road   Road            `json:",omitempty"`
	Group  string          `json:",omitempty"`
	Stream string          `json:",omitempty"`
	Signal json.RawMessage `json:",omitempty"`
	Token  string          `json:",omitempty"`
	Reason string          `json:",omitempty"`
}

// 会话消息。成员发 have、want、drop、signal、start、finish，服务发其余的。
const (
	opHave    = "have"
	opWant    = "want"
	opDrop    = "drop"
	opSignal  = "signal"
	opStart   = "start"  // 给的一方选好了路
	opFinish  = "finish" // 直连的一份已经给完
	opPresent = "present"
	opLeft    = "left"
	opWanted  = "wanted"
	opOpen    = "open" // 给要的一方：可以接了
	opGo      = "go"   // 给给的一方：接好了，可以送了
	opEnded   = "ended"
)

var (
	name     = regexp.MustCompile("^[a-zA-Z0-9_.-]{1,96}$")
	profile  = regexp.MustCompile("^[a-zA-Z0-9_./:-]{1,160}$")
	language = regexp.MustCompile("^[a-z]{2,8}(-[a-z0-9]{1,8})*$")
)

func newID() string { return rand.Text() }

func machine(id string) bool {
	p, err := stream.ParseID(id)
	return err == nil && stream.EncodeID(p) == id
}

func validInfo(i routing.Info) bool {
	if i.Language != "" && (len(i.Language) > 35 || !language.MatchString(i.Language)) {
		return false
	}
	_, ok := kinds[i.Kind]
	return ok
}

var kinds = map[routing.Content]contract.Kind{
	routing.Text: contract.KindText, routing.Captions: contract.KindText, routing.Image: contract.KindImage, routing.Voice: contract.KindAudio,
}

func (w Want) valid() bool { return machine(w.From) && name.MatchString(w.Track) && validInfo(w.Info) }

func (p Process) valid(out routing.Info) bool {
	return validInfo(p.Input) && p.Input != out && profile.MatchString(p.Model) && (p.Payment == routing.Service || p.Payment == routing.Delegated)
}

func validHave(have []Have) bool {
	seen := make(map[string]bool)
	for _, h := range have {
		if !name.MatchString(h.Track) || seen[h.Track] || len(h.Info) == 0 || len(h.Info) > maxHave ||
			slices.ContainsFunc(h.Info, func(i routing.Info) bool { return !validInfo(i) }) {
			return false
		}
		seen[h.Track] = true
	}
	return len(have) <= maxHave
}

func gives(have []Have, w Want) bool {
	return slices.ContainsFunc(have, func(h Have) bool {
		return h.Track == w.Track && slices.ContainsFunc(h.Info, func(i routing.Info) bool {
			return i.Kind == w.Info.Kind && (i.Language == "" || i.Language == w.Info.Language)
		})
	})
}

func validLabel(s string) bool {
	return len(s) <= 200 && utf8.ValidString(s) && strings.IndexFunc(s, func(r rune) bool {
		return unicode.IsControl(r) || unicode.In(r, unicode.Bidi_Control)
	}) < 0
}

func validRate(info routing.Info, rate int) bool {
	return info.Kind == routing.Voice && rate >= 8000 && rate <= 192000 || info.Kind != routing.Voice && rate == 0
}

// validFrame 核对正文确实是说好的那种内容。
func validFrame(info routing.Info, f contract.Frame) bool {
	if len(f.Data) == 0 || f.Kind != kinds[info.Kind] {
		return false
	}
	switch info.Kind {
	case routing.Text:
		return f.Codec == contract.CodecText && utf8.Valid(f.Data)
	case routing.Image:
		return f.Codec == contract.CodecPNG
	case routing.Voice:
		return f.Codec == contract.CodecOpus || f.Codec == contract.CodecPCM16 && len(f.Data)%2 == 0
	case routing.Captions:
		var c contract.Caption
		return f.Codec == contract.CodecCaption && utf8.Valid(f.Data) && strict(f.Data, &c) == nil && c.Role == contract.CaptionTarget && strings.TrimSpace(c.ID) != ""
	}
	return false
}

func strict(raw []byte, v any) error {
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if err := d.Decode(v); err != nil {
		return err
	}
	if d.Decode(new(any)) != io.EOF {
		return node.ErrBadRequest
	}
	return nil
}

func encode(m message) (json.RawMessage, error) {
	b, err := json.Marshal(m)
	if err != nil || len(b) > maxControl {
		return nil, node.ErrBadRequest
	}
	return b, nil
}

func write(ctx context.Context, c *node.TalkConn, m message) error {
	b, err := encode(m)
	if err != nil {
		return err
	}
	return c.SendJSON(ctx, b)
}

func read(ctx context.Context, c *node.TalkConn) (message, error) {
	var out message
	m, err := c.Recv(ctx)
	switch {
	case err != nil:
		return out, err
	case m.Done && m.Err != nil:
		return out, m.Err
	case m.Done:
		return out, io.EOF
	case len(m.JSON) == 0 || len(m.JSON) > maxControl || strict(m.JSON, &out) != nil || out.ID != "" && !name.MatchString(out.ID):
		return message{}, node.ErrBadRequest
	}
	return out, nil
}

// ---- 凭证

// issue 签一张绑定设备、不能再分的凭证。scope 的第一段说明用途。
func issue(by *stream.Identity, holder string, until time.Time, right stream.Rights, scope ...string) (string, error) {
	pub, err := stream.ParseID(holder)
	if err != nil {
		return "", err
	}
	t, err := stream.Issue(by, stream.NodeAddr(by.PublicKey()), stream.Caveats{Holder: pub, Rights: right, Scope: scope, NotAfter: until})
	if err != nil {
		return "", err
	}
	if t, err = t.Seal(); err != nil {
		return "", err
	}
	return t.String(), nil
}

// purpose 取出数据凭证指定的那一份，如 down/编号。
func purpose(g *stream.Grant) (use, id string) {
	if g == nil || len(g.Scope()) != 1 {
		return "", ""
	}
	use, id, _ = strings.Cut(g.Scope()[0], "/")
	return use, id
}

// Ticket 是会话凭证的内容：这台设备进哪个会话，叫什么。
type Ticket struct {
	Session string
	Name    string
}

// Check 核对会话名、名字和设备编号的写法。
func (t Ticket) Check(device string) error {
	switch {
	case !name.MatchString(t.Session):
		return errors.New("会话名应为 1 到 96 个字母、数字、点、横线或下划线")
	case !validLabel(t.Name):
		return errors.New("名字过长或带有控制字符")
	case !machine(device):
		return errors.New("设备编号不完整")
	}
	return nil
}

// Issue 签一张会话凭证。服务有自己的登录接口时可以直接用它，不经过 Server.Enter。
func (t Ticket) Issue(server *stream.Identity, device string, until time.Time) (string, error) {
	if err := t.Check(device); err != nil {
		return "", err
	}
	if server == nil || server.ID() == device {
		return "", stream.ErrForbidden
	}
	scope := []string{"session/" + t.Session}
	if t.Name != "" {
		scope = append(scope, "name/"+t.Name)
	}
	return issue(server, device, until, stream.RightSession, scope...)
}

// TicketOf 读出一张已经验过的会话凭证，供服务的 Admit 判断。
func TicketOf(g *stream.Grant) (Ticket, error) {
	var t Ticket
	if g == nil {
		return t, stream.ErrForbidden
	}
	for _, s := range g.Scope() {
		key, val, _ := strings.Cut(s, "/")
		switch {
		case key == "session" && t.Session == "":
			t.Session = val
		case key == "name" && t.Name == "":
			t.Name = val
		default:
			return Ticket{}, stream.ErrForbidden
		}
	}
	if !name.MatchString(t.Session) || !validLabel(t.Name) {
		return Ticket{}, stream.ErrForbidden
	}
	return t, nil
}
