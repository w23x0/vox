package dashscope

import (
	"errors"
	"strings"
	"sync"

	"github.com/w23x0/Vox/contract"
)

// 地域自动识别。百炼的北京站和国际站（新加坡）是两套账号体系：一把密钥只在开通它的那个地域有效，
// 拿到另一个地域会被当成无效密钥（401）。用户只管填密钥，不该还要知道自己开的是哪个站，
// 所以 endpoint 写 "auto" 时两边都试：先北京，被拒绝（鉴权失败）再试国际站；试通了就记住，之后只用那边。
//
// 「试通」包括上游认了密钥但因为别的原因拒绝（欠费、没开通模型……）：这些说明密钥属于这个地域，换地域没用。
// 网络错误不记，下次重新试。
//
// **未真测**：手上只有北京站的密钥，而且账号欠费。另一个地域的密钥被拒时返回 401（InvalidApiKey）
// 是按官方错误码文档推断的，没有实际拿错地域的密钥试过。

const (
	endpointAuto = "auto"
	intlEndpoint = "https://dashscope-intl.aliyuncs.com"
)

// region 是一个模型实例用的地域。固定 endpoint 时只有一个候选。
type region struct {
	mu    sync.Mutex
	cands []string // 根地址（https://host[/path]）
	found string   // 已确认的根地址；空 = 还没试出来
}

func fixedRegion(endpoint string) *region { return &region{cands: []string{endpoint}, found: endpoint} }

func autoRegion() *region { return &region{cands: []string{defaultEndpoint, intlEndpoint}} }

// current 返回眼下该用的根地址：试出来的，或还没试时的第一个候选。只用于展示（目录查价）。
func (r *region) current() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.found != "" {
		return r.found
	}
	return r.cands[0]
}

// try 用根地址调 f；地域还没确定时，f 返回鉴权失败就换下一个地域再调。
// f 必须在读调用方的任何输入之前就能判断出鉴权结果（建连 / 握手 / 一次完整请求）。
func (r *region) try(f func(endpoint string) error) error {
	r.mu.Lock()
	found := r.found
	r.mu.Unlock()
	if found != "" {
		return f(found)
	}
	var err error
	for _, ep := range r.cands {
		err = f(ep)
		if isAuthError(err) {
			continue
		}
		if err == nil || isUpstreamError(err) {
			r.mu.Lock()
			r.found = ep
			r.mu.Unlock()
		}
		return err
	}
	return err
}

func isAuthError(err error) bool {
	var ue *contract.UpstreamError
	return errors.As(err, &ue) && ue.Class == contract.UpstreamAuth
}

func isUpstreamError(err error) bool {
	var ue *contract.UpstreamError
	return errors.As(err, &ue)
}

// upstreamOf 返回模型目录里的引用。国际站（新加坡，dashscope-intl）和北京站在目录里是两家服务商：
// 在售模型和价格都不一样。工作区专属地址按北京站算。
func upstreamOf(endpoint, model string) string {
	provider := "alibaba-cn"
	if strings.Contains(endpoint, "-intl.") {
		provider = "alibaba"
	}
	return provider + "/" + model
}
