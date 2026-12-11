package contract

import "encoding/json"

// Message 是对话里的一条消息，放在 KindText 帧里（Codec = CodecMessage，Data = JSON）：
//
//	{"role":"user","content":[{"type":"text","text":"你好"}]}
//
// 多轮对话的约定：调用方按顺序送完整历史，一条消息一帧，送完关闭 In。
// 历史由调用方持有，内核和 driver 都不记状态——同一段历史重放多少次结果都一样，
// 换一台机器、换一个服务器上的节点也能接着聊。要省流量用 Call.Thread，那只是提速手段。
//
// 纯 CodecText 帧依旧有效，视为一条 user 消息的内容（连续多个文本帧拼成同一条），
// 这样只想"问一句"的调用方不必构造 JSON。
type Message struct {
	Role    string `json:"role"`
	Content []Part `json:"content"`
}

// 消息角色。
const (
	RoleSystem    = "system"
	RoleUser      = "user"
	RoleAssistant = "assistant"
	RoleTool      = "tool" // 工具调用的结果；要等 tool_result 片段落地后才真正可用
)

// Part 是消息内容的一个片段。用片段数组而不是一个字符串，是为了让图文混排、
// 工具调用这类内容以后能加进来而不改消息结构。
//
// 目前只有 PartText。以后会加：
//   - image：图片（内联数据或 URL），给多模态模型；
//   - tool_call：assistant 发起的工具调用（名字 + JSON 参数 + 调用 ID）；
//   - tool_result：tool 角色送回的调用结果（对应的调用 ID + 内容）。
//
// 不认识的片段类型，driver 应当返回 ErrBadInput，而不是悄悄丢掉——丢掉内容会让模型答非所问。
type Part struct {
	Type string `json:"type"`
	Text string `json:"text,omitempty"`
}

// PartText 是纯文本片段。
const PartText = "text"

// TextMessage 构造一条只含一个文本片段的消息。
func TextMessage(role, text string) Message {
	return Message{Role: role, Content: []Part{{Type: PartText, Text: text}}}
}

// Frame 把消息装进一个 KindText 帧。
func (m Message) Frame() Frame {
	b, _ := json.Marshal(m) // 只有字符串字段，不会失败
	return Frame{Kind: KindText, Codec: CodecMessage, Data: b}
}
