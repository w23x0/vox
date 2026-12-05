package contract

import (
	"context"
	"encoding/json"
	"errors"
)

// Mode 是交互形态。三种形态共用同一个 Model.Run——区别只在调用方怎么喂输入、怎么读输出：
//
//	Unary        送一组输入后关闭 In，读到 Out 结束，通常只有一帧输出（生图、一次性文本）。
//	ServerStream 同上，但输出是多帧增量（流式文本）。
//	Duplex       In 和 Out 同时长时间开着（实时语音），In 里可以随时插入 CtlInterrupt。
//
// Mode 主要是给 driver 的提示（比如 HTTP 类厂商据此选择是否开 stream），
// 不支持的形态直接返回 ErrUnsupported。
type Mode uint8

const (
	Unary Mode = iota + 1
	ServerStream
	Duplex
)

var modeNames = [...]string{Unary: "unary", ServerStream: "stream", Duplex: "duplex"}

func (m Mode) String() string {
	if int(m) < len(modeNames) && modeNames[m] != "" {
		return modeNames[m]
	}
	return "unknown"
}

// MarshalText 让 Mode 在 JSON 里显示为名字而不是数字。
func (m Mode) MarshalText() ([]byte, error) { return []byte(m.String()), nil }

// ParseMode 是 String 的逆操作。
func ParseMode(s string) (Mode, bool) {
	for m, n := range modeNames {
		if n != "" && n == s {
			return Mode(m), true
		}
	}
	return 0, false
}

// Sink 是"往里放帧"的一端。队列、hub、会话输出都实现它，所以 driver 不需要知道
// 输出最终去了一个订阅者还是一千个。
type Sink interface {
	// Put 交出一帧。可能阻塞（背压），必须可被 ctx 取消。
	Put(ctx context.Context, f Frame) error
}

// Usage 是 driver 上报的用量，供计费/配额钩子使用。
type Usage struct {
	InputTokens  int64
	OutputTokens int64
}

// Call 是一次交互的全部输入输出。
type Call struct {
	Mode   Mode
	Params json.RawMessage // 本次调用的透传参数，只有 driver 自己解释

	// Thread 是可选的续接句柄（来自之前某次调用输出的 CtlThread 帧）。
	// 为空时 In 里是完整的对话历史；有值时 In 里只有句柄之后新增的消息。
	//
	// 正确性不依赖它，它只用来提速（省掉重复上传长历史）：句柄失效、过期、不认识时
	// 一律返回 ErrThreadNotFound，调用方用完整历史重放即可。
	// 句柄必须绑定租户和 profile——拿 A 租户的句柄在 B 租户、或换个 profile 用，都视为找不到，
	// 否则句柄就成了读取别人对话的钥匙。以后由 driver 转成厂商自己的续接参数
	// （如 previous_response_id），或者由中继做短期缓存；第一版没有任何组件产生句柄。
	Thread string

	// In 是调用方送来的帧；调用方输入结束时关闭。driver 只读不关。
	In <-chan Frame
	// Out 接收模型输出。不可并发调用（和 io.Writer 惯例一样，driver 自己串行化），
	// Seq 由内核统一编号，driver 不用管；TS 由 driver 设置，留 0 则内核按墙钟补。
	Out Sink
	// Report 上报用量，可多次调用（增量）。永不为 nil。
	Report func(Usage)
}

// Model 是一个配置好的模型实例（driver + profile 配置），可被多个会话并发使用。
type Model interface {
	// Run 执行一次交互，返回即交互结束（内核随后关闭输出）。
	// ctx 取消时必须尽快返回并释放上游连接——这是"网关断开 → 上游关闭"级联的最后一环。
	Run(ctx context.Context, call Call) error
}

// Driver 把一段 profile 配置变成 Model。配置是透传 JSON，只有 driver 自己解释。
type Driver interface {
	Open(config json.RawMessage) (Model, error)
}

var (
	// ErrUnsupported：该模型不支持请求的交互形态。
	ErrUnsupported = errors.New("contract: mode not supported by this model")
	// ErrBadInput：调用方的输入有误（空输入、消息格式不对、用了还不支持的内容类型……）。
	// 和上游故障区分开，网关据此回 400 而不是 502：重试同样的请求没有意义，得改请求。
	// driver 用 fmt.Errorf("%w: …", ErrBadInput) 带上具体原因。
	ErrBadInput = errors.New("contract: bad input")
	// ErrThreadNotFound：Call.Thread 指向的续接句柄不可用，请用完整历史重放。
	ErrThreadNotFound = errors.New("contract: thread not found, replay with full history")
)
