package contract

import "encoding/json"

// TranslationTarget 是部署者允许受限用户令牌调用的固定厂商模型。
// 连接地址只取服务端配置。发送端对照自己签出的令牌核验这份声明。
type TranslationTarget struct {
	Driver     string `json:"driver"`
	Model      string `json:"model"`
	Endpoint   string `json:"endpoint"`
	APIVersion string `json:"api_version"`
}

// TranslationDelegator 仅由支持厂商限制的 driver 显式实现。要求单次连接、短期有效、
// 厂商限定模型、只可访问翻译接口。一般的临时 API Key 可能继承全部权限，不自动适用。
// Export 只提取厂商签发的短令牌。Import 不接受远端指定地址、参数或密钥来源。
type TranslationDelegator interface {
	TranslationSpec(TranslationTarget) (Spec, error)
	ExportTranslationToken(TranslationTarget, json.RawMessage) (string, error)
	ImportTranslationToken(TranslationTarget, string) (Model, error)
}

func (t TranslationTarget) Delegator() (TranslationDelegator, error) {
	d, ok := Lookup(t.Driver)
	if !ok {
		return nil, ErrNoToken
	}
	td, ok := d.(TranslationDelegator)
	if !ok {
		return nil, ErrNoToken
	}
	return td, nil
}
