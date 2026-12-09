package contract

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// 短期令牌：说话人用自己的长期密钥向厂商换一张短期令牌，交给替它调模型的那台机器（ROADMAP「节点网络」：谁说话谁出钱）。
// 长期密钥不离开本机；对方拿到的只是令牌和「怎么连」（模型名、地址），用它连一次厂商。
//
// 两个可选接口，各管一头：
//
//	TokenIssuer  Model 实现：持有长期密钥的一方，签一张短期令牌（ShortToken）。
//	TokenOpener  Driver 实现：拿到令牌的一方，用 ShortToken.Config 打开一个模型。
//
// 写成通用的：调用方拿说话人的短期令牌调，不关心对方是熟人的电脑还是以后的中继。

// TokenOptions 是签令牌的参数。
type TokenOptions struct {
	// TTL 是令牌能用来「开始」会话的时间；0 = DefaultTokenTTL。driver 按厂商允许的范围夹紧。
	// 会话开始之后能持续多久由厂商决定（有的到期也不断，有的会断），见各 driver 的说明。
	TTL time.Duration
}

// DefaultTokenTTL：令牌拿到就用（下一步就是连厂商），一分钟足够；短一点，漏出去也很快作废。
const DefaultTokenTTL = time.Minute

// ShortToken 是签好的短期令牌，经节点连接交给调用方。
//
// Config 是 driver 自己定义的 JSON（模型、地址、令牌本身），交给同名 driver 的 TokenOpener.OpenToken。
// 里面绝不能有长期密钥；它和令牌一样要保密（令牌在有效期内能用来调厂商）。
type ShortToken struct {
	Driver    string          `json:"driver"` // 签发方的 driver 名（内核填，driver 不用管）
	Config    json.RawMessage `json:"config"`
	ExpiresAt time.Time       `json:"expires_at"` // 过了这个时间不能再用它开始会话
}

// TokenIssuer 是 Model 的可选接口：用长期密钥签一张短期令牌。厂商不支持令牌的模型不实现。
type TokenIssuer interface {
	IssueToken(ctx context.Context, o TokenOptions) (ShortToken, error)
}

// TokenOpener 是 Driver 的可选接口：用 ShortToken.Config 打开模型。
//
// 实现必须只认令牌：不读任何环境变量里的密钥、不读本机文件。Config 来自别的机器，
// 要是照 Open 的老路解析，对方写一个 api_key_env 就能让本机悄悄用自己的密钥替它付钱。
type TokenOpener interface {
	OpenToken(config json.RawMessage) (Model, error)
}

// ErrNoToken：这个模型（或 driver）不支持短期令牌。
var ErrNoToken = errors.New("contract: model does not support short-lived tokens")

// OpenToken 按 t.Driver 找到 driver，用令牌打开模型。driver 没编进来、或不支持令牌时返回 ErrNoToken。
func OpenToken(t ShortToken) (Model, error) {
	d, ok := Lookup(t.Driver)
	if !ok {
		return nil, fmt.Errorf("%w: driver %q not compiled in", ErrNoToken, t.Driver)
	}
	o, ok := d.(TokenOpener)
	if !ok {
		return nil, fmt.Errorf("%w: driver %q", ErrNoToken, t.Driver)
	}
	if !t.ExpiresAt.IsZero() && time.Now().After(t.ExpiresAt) {
		return nil, fmt.Errorf("contract: short-lived token expired at %s", t.ExpiresAt.Format(time.RFC3339))
	}
	return o.OpenToken(t.Config)
}

// CanOpenToken 报告名为 driver 的 driver 是否编进来了、且支持用令牌打开。
func CanOpenToken(driver string) bool {
	d, ok := Lookup(driver)
	if !ok {
		return false
	}
	_, ok = d.(TokenOpener)
	return ok
}
