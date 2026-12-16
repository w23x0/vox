package captiongw

import (
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/engine"
	"github.com/w23x0/Vox/internal/timing"
	"github.com/w23x0/Vox/node"
	"github.com/w23x0/Vox/routing"
	"github.com/w23x0/Vox/stream"
)

// TranslationPolicy 的两个名单独立。服务方只允许直连模型，用户额度只允许厂商
// 能限制用途的短令牌。每张 translate 凭证的用量在同一服务进程的多次连接间累计。
type TranslationPolicy struct {
	Service           []string                              `json:"service"`
	Delegated         map[string]contract.TranslationTarget `json:"delegated"`
	MaxConcurrent     int                                   `json:"max_concurrent"`
	MaxSessionSeconds int                                   `json:"max_session_seconds"`
	MaxCalls          int                                   `json:"max_calls_per_token"`
	MaxAudioSeconds   int                                   `json:"max_audio_seconds_per_token"`
}

// TranslationUsage 不含凭证和正文。UsageReported 只表示厂商是否回报，不能由缺失推断免费。
type TranslationUsage struct {
	Profile       string
	Payment       routing.Payment
	AudioSeconds  float64
	Usage         contract.Usage
	UsageReported bool
	Elapsed       routing.Timing // 本次调用从首帧合法原声到可读译文的实测耗时
}

// Translator 与字幕中继共用同一个接收端登记表，保证同一路只能有一个发送端。
// 使用独立租户，避免把厂商错误和原始业务数据交给对外网关的日志。
type Translator struct {
	server    *Server
	tenant    *engine.Tenant
	policy    TranslationPolicy
	models    map[modelKey]modelConfig
	report    func(TranslationUsage)
	mu        sync.Mutex
	active    int
	used      map[stream.TokenID]*budget
	latencies timing.Cache[timingKey]
}
type modelKey struct {
	profile string
	payment routing.Payment
}
type modelConfig struct {
	binding engine.ProfileBinding
	driver  string
	spec    contract.Spec
	target  *contract.TranslationTarget
}
type budget struct {
	expires time.Time
	calls   int
	samples int64
	busy    bool
}

func validAudio(a *contract.AudioFormat) bool {
	return a != nil && a.Codec == contract.CodecPCM16 && a.Rate > 0 && a.Rate <= 192000 && a.Channels == 1
}

func compatible(s contract.Spec) bool {
	return slices.Contains(s.Modes, contract.Duplex) && validAudio(s.AudioIn) && s.LiveTranslate != nil && s.LiveTranslate.CanSource("")
}

// NewTranslator 在接入之前检查配置。profile 名称固定，不选备用模型，不把任何本地
// 配置交给对端。report 可空，非空时可能被并发调用。
func NewTranslator(server *Server, tenant *engine.Tenant, p TranslationPolicy, report func(TranslationUsage)) (*Translator, error) {
	if server == nil || tenant == nil || p.MaxConcurrent <= 0 || p.MaxCalls <= 0 || p.MaxSessionSeconds <= 0 || p.MaxAudioSeconds <= 0 || int64(p.MaxSessionSeconds) > int64((1<<63-1)/time.Second) || int64(p.MaxAudioSeconds) > (1<<63-1)/192000 {
		return nil, errors.New("代译需要独立租户、字幕接收端和有效的并发、时长、调用及音频上限")
	}
	t := &Translator{server: server, tenant: tenant, policy: p, report: report, models: make(map[modelKey]modelConfig), used: make(map[stream.TokenID]*budget)}
	for _, name := range p.Service {
		binding, ok := tenant.BindProfile(name)
		pi := binding.Info()
		if !profileName.MatchString(name) || !ok || pi.Spec == nil || !compatible(*pi.Spec) {
			return nil, fmt.Errorf("服务方代译需要单个支持实时翻译的模型 %q", name)
		}
		t.models[modelKey{name, routing.Service}] = modelConfig{binding: binding, driver: pi.Driver, spec: *pi.Spec}
	}
	for name, target := range p.Delegated {
		d, err := target.Delegator()
		if err != nil || !profileName.MatchString(name) {
			return nil, fmt.Errorf("模型 %q 不支持受限用户授权", name)
		}
		spec, err := d.TranslationSpec(target)
		if err != nil || !compatible(spec) {
			return nil, fmt.Errorf("代译模型 %q 的授权范围无效", name)
		}
		t.models[modelKey{name, routing.Delegated}] = modelConfig{driver: target.Driver, spec: spec, target: &target}
	}
	if len(t.models) == 0 {
		return nil, errors.New("没有获准代译的模型")
	}
	return t, nil
}

func (t *Translator) model(tr Translation) (modelConfig, error) {
	m, ok := t.models[modelKey{tr.Profile, tr.Payment}]
	if !ok || (tr.Payment == routing.Service && !m.binding.Valid()) || !m.spec.LiveTranslate.CanTarget(tr.Language, true) {
		return modelConfig{}, node.ErrNoRoute
	}
	return m, nil
}

// 凭证按一路绑定。同一张凭证在释放前不能重复使用。并发名额从握手前算，
// 次数和音频用量从首帧合法音频算。下一次有人连接时清掉已过期的记录。
func (t *Translator) acquire(g *stream.Grant, rate int) (*budget, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.active >= t.policy.MaxConcurrent {
		return nil, node.ErrLimit
	}
	now := time.Now()
	for id, b := range t.used {
		if !b.busy && !b.expires.After(now) {
			delete(t.used, id)
		}
	}
	id := g.IDs[0]
	b := t.used[id]
	if b == nil {
		b = &budget{expires: g.NotAfter}
		t.used[id] = b
	}
	if t.atLimit(b, rate) {
		return nil, node.ErrLimit
	}
	t.active++
	b.busy = true
	return b, nil
}

func (t *Translator) release(b *budget) {
	t.mu.Lock()
	defer t.mu.Unlock()
	b.busy = false
	t.active--
}

// 由持锁方调用。忙碌时用量只由运行中的调用读写，释放前不能读取。
func (t *Translator) atLimit(b *budget, rate int) bool {
	return b != nil && (b.busy || b.calls >= t.policy.MaxCalls || b.samples >= int64(rate)*int64(t.policy.MaxAudioSeconds))
}

// 两种协商入口共用模型、额度和计时检查，不预扣。接收原声前再原子地申请名额。
func (t *Translator) inspect(tr Translation, id stream.TokenID) (routing.Timing, bool, error) {
	m, err := t.model(tr)
	if err != nil {
		return routing.Timing{}, false, err
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	limited := t.active >= t.policy.MaxConcurrent || t.atLimit(t.used[id], m.spec.AudioIn.Rate)
	return t.latencies[tr.timingKey()].Current(), limited, nil
}

// 分模型、额度来源和目标语言记录最近一次交付的第一句译文耗时。
// 此处仅是模型处理时间，不含收发链路，不存语句 ID、身份或正文。
type timingKey struct {
	modelKey
	language string
}

func (tr Translation) timingKey() timingKey {
	return timingKey{modelKey{tr.Profile, tr.Payment}, tr.Language}
}

func (t *Translator) observe(tr Translation, previous *timing.Sample, at time.Time, elapsed routing.Timing) *timing.Sample {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.latencies.Record(tr.timingKey(), previous, at, elapsed)
}
