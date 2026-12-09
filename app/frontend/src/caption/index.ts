// 共享的字幕显示引擎：样式数据（外观 + 区域 + 动态）→ 画面。不依赖 Wails 运行时和页面全局样式，
// 悬浮字幕窗、观看平台（以后还有 OBS 浏览器源页面）都直接用它。
//   - 实时：useLiveCaptions().push(快照)，把 rec / now 交给 CaptionScreen；
//   - 回放：parseRecording(录制文件) 得到 rec，now 由播放器控制。
export { default as CaptionScreen, lingerMs } from "./CaptionScreen";
export { useLiveCaptions, type CaptionInput } from "./live";
export { lookCss, rgba, withPreset, type Motion, type Pace, type Preset, type Style, type Text, type Zone } from "./style";
export * from "./timeline";
export { pluginFeed, useCaptionFeed, type Display, type Feed } from "./feed";
