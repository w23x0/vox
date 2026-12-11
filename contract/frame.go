// Package contract 是 Vox 内核的统一契约：帧、交互、Driver。
//
// 它只放类型和接口，零外部依赖（连本仓库的其他包也不 import）。
// 核心、driver、gateway 都依赖它，而它谁也不依赖——这就是"接口倒置"：
// 高层（engine）和低层（各家厂商 driver）都朝这个中间契约看齐，彼此互不认识。
package contract

import "fmt"

// Kind 是帧的大类。内核只按 Kind 做路由和排队策略，不解析载荷。
type Kind uint8

const (
	KindAudio Kind = iota + 1
	KindText
	KindImage
	KindControl
)

var kindNames = [...]string{KindAudio: "audio", KindText: "text", KindImage: "image", KindControl: "control"}

func (k Kind) String() string {
	if int(k) < len(kindNames) && kindNames[k] != "" {
		return kindNames[k]
	}
	return "unknown"
}

// MarshalText 让 Kind 在 JSON 里显示为名字（Spec.Input / Output）。帧的二进制编码不受影响。
func (k Kind) MarshalText() ([]byte, error) { return []byte(k.String()), nil }

// UnmarshalText 是 MarshalText 的逆操作（Spec 要跨节点传）。
func (k *Kind) UnmarshalText(b []byte) error {
	v, ok := ParseKind(string(b))
	if !ok {
		return fmt.Errorf("contract: unknown kind %q", b)
	}
	*k = v
	return nil
}

// ParseKind 是 String 的逆操作。
func ParseKind(s string) (Kind, bool) {
	for k, n := range kindNames {
		if n != "" && n == s {
			return Kind(k), true
		}
	}
	return 0, false
}

// 常用 codec 名。内核对 codec 不透明：只透传、不转码，谁产生谁负责标对。
const (
	CodecOpus  = "opus"
	CodecPCM16 = "pcm16" // 16-bit little-endian PCM
	CodecText  = "text"  // UTF-8
	CodecPNG   = "png"   // KindImage：一帧一张完整的 PNG 文件
	CodecJPEG  = "jpeg"  // KindImage：一帧一张完整的 JPEG 文件
	CodecWebP  = "webp"  // KindImage：一帧一张完整的 WebP 文件
	CodecJSON  = "json"
	// CodecCaption：KindText 帧，Data 是 Caption 的 JSON。
	CodecCaption = "caption"
	// CodecMessage：KindText 帧，Data 是一条对话消息（Message）的 JSON。见 message.go。
	CodecMessage = "message"
)

// 控制帧名。控制帧没有"编码"可言，所以 Codec 字段在控制帧里承载控制名，
// 省掉一个只对控制帧有意义的字段。
const (
	// CtlInterrupt：输入方 → 模型，打断当前输出（Duplex 下用户插话）。
	CtlInterrupt = "interrupt"
	// CtlError：内核 → 订阅者，会话因错误结束，Data 是错误文本。
	CtlError = "error"
	// CtlReady：模型 → 订阅者，上游连接已就绪（会话配置已被厂商确认）。
	// 只对需要握手的 Duplex 模型有意义；调用方可据此把状态从"连接中"切到"运行中"。
	CtlReady = "ready"
	// CtlThread：模型 → 调用方，Data 是新的续接句柄（见 Call.Thread）。
	// 调用方下次带上它，就只需要送新增的消息。第一版没有任何组件产生它。
	CtlThread = "thread"
	// CtlTurnEnd（"turn_end"）：模型 → 订阅者，这一轮输出结束及原因。见 turn.go。
)

// Frame 是内核里流动的唯一数据单元。
//
// Seq 在"同一来源的同一 Kind"内单调递增：接收方看到跳号就是丢了，看到回退就是乱序。
// 之所以按 Kind 分开计数，是因为音频和文本走不同的队列、可能被分别丢弃，
// 混在一个序号空间里会让文本帧在音频序号上制造假"丢包"。
//
// 内核给会话输出编号时从 1 开始，0 表示"未编号"（和 TS 的 0 同理）。
//
// TS 是媒体时间（微秒），起点由流的来源定义（通常第一帧为 0）；0 视为"未设置"。
//
// Data 一旦交出即视为只读：一对多分发时同一份切片会零拷贝地交给多个订阅者。
type Frame struct {
	Kind  Kind
	Seq   uint64
	TS    int64
	Codec string
	Data  []byte
}

// Text 构造一个文本帧。
func Text(s string) Frame { return Frame{Kind: KindText, Codec: CodecText, Data: []byte(s)} }

// Control 构造一个控制帧。
func Control(name string, payload []byte) Frame {
	return Frame{Kind: KindControl, Codec: name, Data: payload}
}

// IsControl 报告 f 是不是名为 name 的控制帧。
func (f Frame) IsControl(name string) bool { return f.Kind == KindControl && f.Codec == name }
