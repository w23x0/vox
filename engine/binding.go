package engine

import (
	"context"
	"fmt"

	"github.com/w23x0/Vox/contract"
)

// ProfileBinding 标识一个租户里一次打开的直连模型，可用 == 比较或用作 map 的键。
// 同一实例反复绑定相等。Replace 成功后必须重新绑定，即使配置字节相同：
// driver 重新打开时可能从环境中读到了不同的密钥。零值无效。
type ProfileBinding struct {
	t          *Tenant
	m          *boundModel
	generation uint64
}

// BindProfile 只绑定当前的直连模型（包括隐藏的候选），不为路线选路。
func (t *Tenant) BindProfile(name string) (ProfileBinding, bool) {
	ps := t.profiles()
	m := ps.models[name]
	if m == nil || t.ctx.Err() != nil {
		return ProfileBinding{}, false
	}
	return ProfileBinding{t: t, m: m, generation: ps.generation}, true
}

// Generation 返回绑定时的租户配置版本，初始为 1，每次成功 Replace 递增，零值返回 0。
// 同一租户内可用版本号和 profile 名作为缓存键，避免缓存持有模型和密钥。
func (b ProfileBinding) Generation() uint64 { return b.generation }

// Info 返回所绑定模型的独立摘要。绑定失效后仍描述原模型，零值返回空摘要。
func (b ProfileBinding) Info() ProfileInfo {
	if b.m == nil {
		return ProfileInfo{}
	}
	return b.m.info()
}

// Valid 报告租户是否仍在使用这个实例。Open 和 IssueToken 各自检查，无需事先调用。
func (b ProfileBinding) Valid() bool {
	return b.m != nil && b.t.profiles().generation == b.generation && b.t.ctx.Err() == nil
}

// Open 用绑定的模型打开会话。o.Profile 必须与绑定名相同。
func (b ProfileBinding) Open(ctx context.Context, o OpenOptions) (*Session, error) {
	if !b.Valid() || o.Profile != b.m.name {
		return nil, ErrUnknownProfile
	}
	if err := b.t.validateOpen(o); err != nil {
		return nil, err
	}
	// 校验后直接使用绑定的实例。即使此时有人 Replace，也不会打开同名的新模型。
	return b.t.newSession(ctx, o, b.m, b.generation)
}

// IssueToken 只用绑定的实例签发短期令牌。签发期间绑定失效，丢弃结果。
func (b ProfileBinding) IssueToken(ctx context.Context, o contract.TokenOptions) (contract.ShortToken, error) {
	if !b.Valid() {
		return contract.ShortToken{}, ErrUnknownProfile
	}
	ti, ok := b.m.model.(contract.TokenIssuer)
	if !ok {
		return contract.ShortToken{}, fmt.Errorf("%w: %q (driver %s)", contract.ErrNoToken, b.m.name, b.m.driver)
	}
	tok, err := ti.IssueToken(ctx, o)
	if !b.Valid() {
		return contract.ShortToken{}, ErrUnknownProfile
	}
	if err != nil {
		return contract.ShortToken{}, err
	}
	tok.Driver = b.m.driver
	return tok, nil
}
