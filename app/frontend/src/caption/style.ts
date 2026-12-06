import type { CSSProperties } from "react";
import type { Motion, Pace, Preset, Style, Text, Zone } from "../../bindings/github.com/w23x0/Vox/app/captionstyle/models";

// 样式数据（Go 的 captionstyle.Style，JSON）的外观部分 → CSS。纯函数，不依赖页面的全局样式：
// 任何承载方（悬浮窗、观看平台、以后的 OBS 浏览器源）拿同一份 JSON 都能画出同样的字幕。
export type { Motion, Pace, Preset, Style, Text, Zone };

export const rgba = (hex: string, a: number) => {
  const n = parseInt(hex.slice(1), 16);
  return `rgba(${(n >> 16) & 255}, ${(n >> 8) & 255}, ${n & 255}, ${a})`;
};

export function lookCss(s: Style) {
  const edge: CSSProperties =
    s.edge.type === "outline" && s.edge.size > 0
      ? // 描边画在字形外侧（paint-order），不吃掉笔画本身
        { WebkitTextStroke: `${s.edge.size}px ${rgba(s.edge.color, s.edge.opacity)}`, paintOrder: "stroke fill" }
      : s.edge.type === "dropShadow" && s.edge.size > 0
        ? { textShadow: `${s.edge.size}px ${s.edge.size}px ${s.edge.size * 1.5}px ${rgba(s.edge.color, s.edge.opacity)}` }
        : {};
  const text = (t: Text): CSSProperties => ({
    fontFamily: t.fontFamily,
    fontSize: t.fontSize,
    fontWeight: t.weight,
    color: rgba(t.color, t.opacity),
    lineHeight: s.lineHeight,
    overflowWrap: "anywhere",
  });
  return {
    edge,
    translation: text(s.translation),
    original: text(s.original),
    // 底板（句块整块一个，或每个气泡一个）
    panel: {
      background: s.window.opacity > 0 ? rgba(s.window.color, s.window.opacity) : "transparent",
      borderRadius: s.window.radius,
      padding: s.window.padding,
    } satisfies CSSProperties,
  };
}

// 换上预设的显示行为，外观不变（与 Go 的 Style.WithPreset 一致）。
export const withPreset = (s: Style, p: Preset): Style => ({ ...s, preset: p.id, zones: structuredClone(p.zones ?? []), motion: structuredClone(p.motion) });
