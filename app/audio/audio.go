// Package audio 是桌面 App 的平台音频层：列出麦克风与正在发声的程序、采集、播放、虚拟麦克风。
//
// 对外的类型与 System 的方法和平台无关；实现按平台放在 *_linux.go 里（以后的 Windows 实现放 *_windows.go，
// 导出同样的 System 方法）。全程只用 16-bit 小端单声道 PCM，采样率由调用方按模型声明给出，
// 重采样交给音频服务器做——它本来就要做，没必要在 Go 里再写一遍。
package audio

import "sync"

// Device 是一个输入设备（麦克风）。
type Device struct {
	ID      string `json:"id"`      // 系统内部名，用于选择
	Name    string `json:"name"`    // 给人看的名字
	Default bool   `json:"default"` // 是否为系统默认输入
}

// Program 是一个正在（或刚刚）发声的程序。同一程序可能同时有多路播放流，这里按程序归并。
type Program struct {
	ID     string `json:"id"`     // 程序标识（可执行文件名，取不到时用应用名），流断开重连后仍然不变
	Name   string `json:"name"`   // 应用名
	Detail string `json:"detail"` // 当前播放内容的描述（如网页标题）
}

// Buffer 是播放侧的抖动缓冲：网络侧一阵一阵地写入，声卡侧匀速读出，读空了就补静音。
//
// 为什么需要它：模型出的声音是突发到达的（可能比实时更快），而声卡按固定节奏取数据。
// 中间若直接用有界队列，要么丢掉声音，要么把突发反压回网络读循环；用一块按字节计的缓冲最简单。
type Buffer struct {
	mu   sync.Mutex
	data []byte
	max  int
}

// NewBuffer 创建上限为 maxBytes 的缓冲。超过上限时丢最旧的数据，防止延迟无限累积。
func NewBuffer(maxBytes int) *Buffer { return &Buffer{max: maxBytes} }

// Write 追加 PCM。
func (b *Buffer) Write(p []byte) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.data = append(b.data, p...)
	if over := len(b.data) - b.max; over > 0 {
		b.data = b.data[over+over%2:] // 按 2 字节对齐丢弃，不把 16-bit 样本劈成两半
	}
}

// Read 总是填满 p：有数据给数据，不够的部分补零（静音）。
// 播放回调绝不能"读到 0 字节"——那会让上游以为没数据而忙等。
func (b *Buffer) Read(p []byte) (int, error) {
	b.mu.Lock()
	n := copy(p, b.data)
	b.data = b.data[n:]
	if len(b.data) == 0 {
		b.data = b.data[:0:0] // 读空后放掉底层数组，避免长期持有一次突发撑大的内存
	}
	b.mu.Unlock()
	clear(p[n:])
	return len(p), nil
}

// Clear 丢弃尚未播放的数据。
func (b *Buffer) Clear() {
	b.mu.Lock()
	b.data = nil
	b.mu.Unlock()
}
