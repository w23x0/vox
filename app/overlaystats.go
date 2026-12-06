package main

import "log"

// OverlayStats 是悬浮窗页面每隔几秒报一次的帧统计（开发参数 -overlay-stats）。
// 用来在真机上看 webview 悬浮窗画字幕时跟不跟得上：帧间隔看实际帧率，渲染耗时看页面脚本（显示引擎 + React）占多少。
// 页面只量得到脚本这一侧；合成、栅格化在 WebKit 自己的线程里，要看 CPU 占用。
type OverlayStats struct {
	Seconds  float64 `json:"seconds"`  // 这段统计覆盖的时长
	Frames   int     `json:"frames"`   // 这段时间里画了几帧
	AvgMs    float64 `json:"avgMs"`    // 平均帧间隔
	P95Ms    float64 `json:"p95Ms"`    // 帧间隔 95 分位
	MaxMs    float64 `json:"maxMs"`    // 最长帧间隔
	Over33   int     `json:"over33"`   // 帧间隔超过 33ms（低于 30 帧）的次数
	RenderMs float64 `json:"renderMs"` // 每帧脚本耗时（算画面 + React 提交）平均
	RenderMx float64 `json:"renderMx"` // 每帧脚本耗时最大
}

// OverlayStatsEnabled 告诉悬浮窗页面要不要统计帧（只有带 -overlay-stats 启动时才统计，平时零开销）。
func (s *VoxService) OverlayStatsEnabled() bool { return s.ovStats }

// ReportOverlayStats 由悬浮窗页面调用，把统计写进日志。
func (s *VoxService) ReportOverlayStats(st OverlayStats) {
	if !s.ovStats {
		return
	}
	fps := 0.0 // 按帧间隔算：中间停过循环（没有新字也没有动画）的时间不算进去
	if st.AvgMs > 0 {
		fps = 1000 / st.AvgMs
	}
	log.Printf("悬浮窗帧统计：%.1f 秒 %d 帧（%.1f fps），帧间隔 平均 %.1fms / p95 %.1fms / 最长 %.1fms，>33ms %d 次；脚本 平均 %.2fms / 最长 %.2fms",
		st.Seconds, st.Frames, fps, st.AvgMs, st.P95Ms, st.MaxMs, st.Over33, st.RenderMs, st.RenderMx)
}
