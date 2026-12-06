package gateway

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
)

// 自家网关协议（httpgw、wsgw、rtcgw：/v1/unary、/v1/stream、/v1/ws、/v1/rtc/offer……）的版本号。
//
// 兼容接口（compatgw）和字幕快照格式（captionfeed）不归这个版本管：前者跟着 OpenAI / Anthropic 的格式走，
// 后者有自己的 v。这两样承诺稳定；自家协议在 0.x 期间是试验性的，做中继时还会改。
//
// 规则（照 semver 对 0.x 的约定）：
//
//   - 0.x 期间，次版本号变了就可能不兼容（改帧格式、改控制帧语义、改路由参数……）；
//     只加可选字段、新控制帧（老客户端忽略即可）不改版本号。
//   - 到 1.0 才承诺稳定，之后只有主版本号变才不兼容。
//
// 服务端在自家协议的每个响应（含 WebSocket 握手）上带 X-Vox-Protocol 头；GET /v1/protocol 回 JSON
// （浏览器读不到 WebSocket 握手的响应头，用它）。客户端可以在请求里声明自己按哪个版本写的
// （X-Vox-Protocol 头，或浏览器 WebSocket 用的 ?vox_protocol= 参数），不兼容时服务端直接回 400，
// 而不是让客户端拿着对不上的帧格式往下跑。不声明就不检查，老客户端照常能用。
const (
	ProtocolVersion   = "0.1"
	ProtocolStability = "experimental" // 1.0 之后是 "stable"

	ProtocolHeader = "X-Vox-Protocol"
	ProtocolQuery  = "vox_protocol"
)

// ProtocolInfo 是 GET /v1/protocol 的响应体。
type ProtocolInfo struct {
	Version   string `json:"version"`
	Stability string `json:"stability"`
	// BinaryFrame 是 WebSocket / DataChannel 二进制帧头里的版本字节（见 EncodeBinary），客户端解帧时核对。
	BinaryFrame int `json:"binary_frame"`
}

// Protocol 返回本服务端的协议信息。
func Protocol() ProtocolInfo {
	return ProtocolInfo{Version: ProtocolVersion, Stability: ProtocolStability, BinaryFrame: binVersion}
}

// CompatibleProtocol 报告按版本 v 写的客户端能不能连本服务端：0.x 要求主、次版本都相同，1.0 起只看主版本。
// 修订号（如 0.1.3 的 3）不影响兼容，忽略。
func CompatibleProtocol(v string) bool {
	cMaj, cMin, ok := majorMinor(v)
	sMaj, sMin, _ := majorMinor(ProtocolVersion)
	if !ok || cMaj != sMaj {
		return false
	}
	return sMaj != "0" || cMin == sMin
}

func majorMinor(v string) (major, minor string, ok bool) {
	parts := strings.Split(strings.TrimPrefix(strings.TrimSpace(v), "v"), ".")
	if len(parts) < 2 || parts[0] == "" || parts[1] == "" {
		return "", "", false
	}
	return parts[0], parts[1], true
}

// WithProtocol 给自家协议的 handler 套上版本标识：每个响应带 X-Vox-Protocol 头；
// 客户端声明了不兼容的版本时回 400 {"error":…, "protocol":…}，不进 next。
func WithProtocol(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(ProtocolHeader, ProtocolVersion)
		want := r.Header.Get(ProtocolHeader)
		if want == "" {
			want = r.URL.Query().Get(ProtocolQuery)
		}
		if want != "" && !CompatibleProtocol(want) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			b, _ := json.Marshal(map[string]any{
				"error":    fmt.Sprintf("client speaks vox protocol %q, server speaks %s (%s)", want, ProtocolVersion, ProtocolStability),
				"protocol": Protocol(),
			})
			w.Write(append(b, '\n'))
			return
		}
		next.ServeHTTP(w, r)
	})
}
