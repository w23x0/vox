package node

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/stream"
)

// 发起方这一侧的「本机名下的字幕流」（「B 直接看 A 的字」）：A 自己内核里持有流（stream.Publication），
// 给每个听的人签一张绑定他那台机器的订阅凭证；开会话时把流交给选中的中继（Delivery），中继把字直接写进去，
// 听的人在中继上订阅。
//
// 给听的人的东西打包成一个「邀请」（Invite）：订阅凭证 + 候选中继（地址和「只能量」凭证），听的人
// vox listen -invite 就能听。候选中继每次生成邀请时现取（engine.Tenant.ListenRelays），订阅凭证存着不变，
// 撤销时用它。
//
// 设了 Path 时流地址、听众和撤销名单存盘：重启后发出去的邀请还能用，撤销过的还是撤销的。流密钥不存：
// 加密流的密钥本来就是每次由 A 包给听的人（和中继），重启换一把新的没关系。

// InvitePrefix 是邀请的前缀，后面是 base64url 编码的 JSON。
const InvitePrefix = "vi1."

// Invite 是给一个听的人的全部东西。
type Invite struct {
	Token  string        `json:"token"` // 订阅凭证（流地址在凭证里）
	Relays []ListenRelay `json:"relays"`
}

func (v Invite) String() string {
	b, _ := json.Marshal(v)
	return InvitePrefix + base64.RawURLEncoding.EncodeToString(b)
}

// ParseInvite 是 Invite.String 的逆操作。
func ParseInvite(s string) (Invite, error) {
	rest, ok := strings.CutPrefix(strings.TrimSpace(s), InvitePrefix)
	if !ok {
		return Invite{}, errors.New("node: 不是 Vox 的听众邀请（应以 " + InvitePrefix + " 开头）")
	}
	b, err := base64.RawURLEncoding.DecodeString(rest)
	if err != nil {
		return Invite{}, fmt.Errorf("node: 邀请损坏：%w", err)
	}
	var v Invite
	if err := json.Unmarshal(b, &v); err != nil {
		return Invite{}, fmt.Errorf("node: 邀请损坏：%w", err)
	}
	if v.Token == "" || len(v.Relays) == 0 {
		return Invite{}, errors.New("node: 邀请里没有订阅凭证或候选中继")
	}
	return v, nil
}

// DefaultInviteTTL 是听众订阅凭证的默认有效期。
const DefaultInviteTTL = 30 * 24 * time.Hour

var (
	ErrNoCaption  = fmt.Errorf("node: caption stream: %w", contract.ErrNoStream)
	ErrNoListener = errors.New("node: no such listener")
	ErrCaptionDup = errors.New("node: caption stream already exists")
)

// CaptionsOptions 是 NewCaptions 的配置。
type CaptionsOptions struct {
	Identity *stream.Identity
	// Path 是存盘文件（权限 0600）；空 = 只在内存里，重启后流和邀请都作废。
	Path string
}

// Captions 管本机名下的字幕流。并发安全。
type Captions struct {
	id   *stream.Identity
	host *stream.Host
	path string

	mu      sync.Mutex
	streams map[string]*caption
	order   []string
}

type caption struct {
	pub *stream.Publication
	rec captionRecord
}

// 存盘格式。
type captionsFile struct {
	Version int             `json:"version"`
	Streams []captionRecord `json:"streams"`
}

type captionRecord struct {
	ID        string           `json:"id"`
	Addr      string           `json:"addr"`
	Plain     bool             `json:"plain,omitempty"`
	Listeners []listenerRecord `json:"listeners"`
	Revoked   []revokedRecord  `json:"revoked,omitempty"`
}

type listenerRecord struct {
	Machine  string    `json:"machine"`
	Name     string    `json:"name,omitempty"`
	Token    string    `json:"token"`
	NotAfter time.Time `json:"not_after"`
	Added    time.Time `json:"added"`
}

type revokedRecord struct {
	ID    stream.TokenID `json:"id"`
	Until time.Time      `json:"until"`
}

// CaptionInfo 是一条流对外的样子（不含凭证）。
type CaptionInfo struct {
	ID        string            `json:"id"`
	Addr      string            `json:"addr"`
	Sealed    bool              `json:"sealed"`
	Listeners []CaptionListener `json:"listeners"`
	// Members 是现在拿到了密钥的机器数（加密流；含中继自己），不加密的流为 0。
	Members int `json:"members"`
}

// CaptionListener 是一个听的人。
type CaptionListener struct {
	Machine  string    `json:"machine"`
	Name     string    `json:"name,omitempty"`
	NotAfter time.Time `json:"not_after"`
	Added    time.Time `json:"added"`
}

// NewCaptions 建好并读回存盘的流（读不出来报错，不覆盖文件）。
func NewCaptions(o CaptionsOptions) (*Captions, error) {
	if o.Identity == nil {
		return nil, errors.New("node: 字幕流需要本机身份")
	}
	c := &Captions{id: o.Identity, host: stream.NewHost(stream.HostOptions{}), path: o.Path, streams: map[string]*caption{}}
	if o.Path == "" {
		return c, nil
	}
	b, err := os.ReadFile(o.Path)
	if errors.Is(err, os.ErrNotExist) {
		return c, nil
	}
	if err != nil {
		return nil, err
	}
	var f captionsFile
	if err := json.Unmarshal(b, &f); err != nil {
		return nil, fmt.Errorf("%s 内容损坏：%w", o.Path, err)
	}
	now := time.Now()
	for _, r := range f.Streams {
		addr, err := stream.ParseAddr(r.Addr)
		if err != nil {
			return nil, fmt.Errorf("%s：%w", o.Path, err)
		}
		if !addr.Owner.Equal(o.Identity.PublicKey()) {
			// 换了机器身份：以前签的凭证都对不上了，这条流作废。
			continue
		}
		pub, err := c.host.Publish(o.Identity, stream.PublishOptions{Plain: r.Plain, Addr: &addr})
		if err != nil {
			return nil, err
		}
		r.Revoked = slices.DeleteFunc(r.Revoked, func(x revokedRecord) bool { return x.Until.Before(now) })
		for _, x := range r.Revoked {
			pub.Revoke(x.ID, x.Until)
		}
		r.Listeners = slices.DeleteFunc(r.Listeners, func(l listenerRecord) bool { return l.NotAfter.Before(now) })
		c.streams[r.ID] = &caption{pub: pub, rec: r}
		c.order = append(c.order, r.ID)
	}
	return c, nil
}

// Close 关掉所有流（断开订阅方和转发链路）。
func (c *Captions) Close() { c.host.Close() }

// Create 新建一条流。id 为空时随机取一个；plain 为 true 时不加密（中继反正看得到明文，加密只挡网络上的人
// 和不调模型的中间方，默认加密）。
func (c *Captions) Create(id string, plain bool) (CaptionInfo, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if id == "" {
		var b [6]byte
		_, _ = rand.Read(b[:])
		id = hex.EncodeToString(b[:])
	}
	if _, ok := c.streams[id]; ok {
		return CaptionInfo{}, fmt.Errorf("%w: %q", ErrCaptionDup, id)
	}
	pub, err := c.host.Publish(c.id, stream.PublishOptions{Plain: plain})
	if err != nil {
		return CaptionInfo{}, err
	}
	cs := &caption{pub: pub, rec: captionRecord{ID: id, Addr: pub.Addr().String(), Plain: plain, Listeners: []listenerRecord{}}}
	c.streams[id] = cs
	c.order = append(c.order, id)
	if err := c.saveLocked(); err != nil {
		pub.Close()
		delete(c.streams, id)
		c.order = c.order[:len(c.order)-1]
		return CaptionInfo{}, err
	}
	return cs.info(), nil
}

// List 列出所有流，按建立顺序。
func (c *Captions) List() []CaptionInfo {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]CaptionInfo, 0, len(c.order))
	for _, id := range c.order {
		out = append(out, c.streams[id].info())
	}
	return out
}

// Get 返回一条流。
func (c *Captions) Get(id string) (CaptionInfo, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	cs, ok := c.streams[id]
	if !ok {
		return CaptionInfo{}, false
	}
	return cs.info(), true
}

// Remove 删掉一条流：断开所有听的人，签出去的凭证随之没用（流地址不再有人托管）。
func (c *Captions) Remove(id string) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	cs, ok := c.streams[id]
	if !ok {
		return fmt.Errorf("%w: %q", ErrNoCaption, id)
	}
	cs.pub.Close()
	delete(c.streams, id)
	c.order = slices.DeleteFunc(c.order, func(x string) bool { return x == id })
	return c.saveLocked()
}

// AddListener 给 machine（听的人的机器 ID）签一张订阅凭证并记下。已经在名单里、凭证没过期的只改名字，
// 不换凭证（换了以前发的邀请就作废了）。ttl 为 0 用 DefaultInviteTTL。
func (c *Captions) AddListener(id, machine, name string, ttl time.Duration) (CaptionListener, error) {
	pk, err := stream.ParseID(machine)
	if err != nil {
		return CaptionListener{}, fmt.Errorf("听的人的机器 ID 无效：%w", err)
	}
	if ttl <= 0 {
		ttl = DefaultInviteTTL
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	cs, ok := c.streams[id]
	if !ok {
		return CaptionListener{}, fmt.Errorf("%w: %q", ErrNoCaption, id)
	}
	now := time.Now()
	if i := cs.find(machine); i >= 0 && cs.rec.Listeners[i].NotAfter.After(now) {
		if name != "" {
			cs.rec.Listeners[i].Name = name
		}
		l := cs.rec.Listeners[i]
		return l.public(), c.saveLocked()
	}
	tok, err := cs.pub.Issue(stream.Caveats{Rights: stream.RightSubscribe, NotAfter: now.Add(ttl), Holder: pk})
	if err != nil {
		return CaptionListener{}, err
	}
	l := listenerRecord{Machine: machine, Name: name, Token: tok.String(), NotAfter: tok.NotAfter(), Added: now}
	if i := cs.find(machine); i >= 0 {
		cs.rec.Listeners[i] = l // 过期了，换一张
	} else {
		cs.rec.Listeners = append(cs.rec.Listeners, l)
	}
	return l.public(), c.saveLocked()
}

// Invite 拼出给 machine 的邀请。relays 由调用方从租户现取（engine.Tenant.ListenRelays），里面的
// 「只能量」凭证要绑定 machine。
func (c *Captions) Invite(id, machine string, relays []ListenRelay) (Invite, error) {
	if len(relays) == 0 {
		return Invite{}, errors.New("node: 没有候选中继，听的人找不到字")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	cs, ok := c.streams[id]
	if !ok {
		return Invite{}, fmt.Errorf("%w: %q", ErrNoCaption, id)
	}
	i := cs.find(machine)
	if i < 0 {
		return Invite{}, fmt.Errorf("%w: %s", ErrNoListener, machine)
	}
	return Invite{Token: cs.rec.Listeners[i].Token, Relays: relays}, nil
}

// RemoveListener 撤销听的人：踢掉他在中继上的订阅；加密流再换一把密钥，他已拿到的旧密钥解不开之后的字。
func (c *Captions) RemoveListener(ctx context.Context, id, machine string) error {
	c.mu.Lock()
	cs, ok := c.streams[id]
	if !ok {
		c.mu.Unlock()
		return fmt.Errorf("%w: %q", ErrNoCaption, id)
	}
	i := cs.find(machine)
	if i < 0 {
		c.mu.Unlock()
		return fmt.Errorf("%w: %s", ErrNoListener, machine)
	}
	l := cs.rec.Listeners[i]
	tok, err := stream.ParseToken(l.Token)
	if err != nil {
		c.mu.Unlock()
		return err
	}
	ids := tok.IDs()
	cs.pub.Revoke(ids[len(ids)-1], tok.NotAfter())
	cs.rec.Revoked = append(cs.rec.Revoked, revokedRecord{ID: ids[len(ids)-1], Until: tok.NotAfter()})
	cs.rec.Listeners = slices.Delete(cs.rec.Listeners, i, i+1)
	err = c.saveLocked()
	pub := cs.pub
	c.mu.Unlock()
	if err != nil {
		return err
	}
	if pub.Sealed() {
		return pub.Rotate(ctx)
	}
	return nil
}

// Delivery 把流交给开会话用（engine.OpenOptions.Deliver）。听众名单带上，选路只算他们报来的往返。
func (c *Captions) Delivery(id string) (*contract.Delivery, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	cs, ok := c.streams[id]
	if !ok {
		return nil, fmt.Errorf("%w: %q", ErrNoCaption, id)
	}
	d := Delivery(cs.pub)
	d.Listeners = []string{}
	now := time.Now()
	for _, l := range cs.rec.Listeners {
		if l.NotAfter.After(now) {
			d.Listeners = append(d.Listeners, l.Machine)
		}
	}
	return d, nil
}

func (cs *caption) find(machine string) int {
	return slices.IndexFunc(cs.rec.Listeners, func(l listenerRecord) bool { return l.Machine == machine })
}

func (cs *caption) info() CaptionInfo {
	ci := CaptionInfo{ID: cs.rec.ID, Addr: cs.rec.Addr, Sealed: cs.pub.Sealed(), Listeners: []CaptionListener{}}
	for _, l := range cs.rec.Listeners {
		ci.Listeners = append(ci.Listeners, l.public())
	}
	if ci.Sealed {
		ci.Members = cs.pub.Members()
	}
	return ci
}

func (l listenerRecord) public() CaptionListener {
	return CaptionListener{Machine: l.Machine, Name: l.Name, NotAfter: l.NotAfter, Added: l.Added}
}

func (c *Captions) saveLocked() error {
	if c.path == "" {
		return nil
	}
	f := captionsFile{Version: 1, Streams: make([]captionRecord, 0, len(c.order))}
	for _, id := range c.order {
		f.Streams = append(f.Streams, c.streams[id].rec)
	}
	b, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(c.path), 0o700); err != nil {
		return err
	}
	tmp := c.path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, c.path)
}
