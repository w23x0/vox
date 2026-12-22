package desktop

import (
	"context"
	"errors"
	"net"
	"strings"

	"github.com/w23x0/Vox/contract"
	"github.com/w23x0/Vox/engine"
)

// explainModelError 把模型调用的错误换成用户能照着处理的话，其他错误原样返回。
func explainModelError(err error) string {
	var ue *contract.UpstreamError
	var netErr net.Error
	switch {
	case errors.Is(err, context.Canceled):
		return "已取消"
	case errors.Is(err, engine.ErrUnknownProfile):
		return "模型已经不可用（渠道配置改过了），请重新选择"
	case errors.As(err, &ue):
		detail := strings.TrimSpace(ue.Code + " " + ue.Message)
		switch ue.Class {
		case contract.UpstreamAuth:
			return "服务商不认这把密钥，请更换渠道密钥（" + detail + "）"
		case contract.UpstreamPermission:
			return "账号没有权限或欠费，请到服务商控制台处理（" + detail + "）"
		case contract.UpstreamNotFound:
			return "服务商那里没有这个模型，请检查模型名（" + detail + "）"
		case contract.UpstreamRateLimit:
			return "被服务商限流或额度用完，稍后再试（" + detail + "）"
		case contract.UpstreamBadRequest:
			return "服务商不接受这次请求（" + detail + "）"
		}
		return "服务商出错：" + ue.Error()
	case errors.As(err, &netErr):
		return "连不上模型服务（检查网络和渠道地址）：" + err.Error()
	}
	return err.Error()
}
