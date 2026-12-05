// 共享的字幕显示模块：样式数据 → CSS、条目增删、渲染。不依赖 Wails 运行时和页面全局样式，
// 悬浮字幕窗和以后的 OBS 浏览器源页面都直接用它；各承载方只负责把字幕快照交给 useCues().push。
export { default as CaptionView } from "./CaptionView";
export { useCues, type CaptionInput, type Cue } from "./cues";
export { styleToCss, alignment, rgba, type Style, type Text } from "./style";
