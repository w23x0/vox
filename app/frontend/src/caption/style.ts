import type { CSSProperties } from "react";
import type { Style, Text } from "../../bindings/github.com/w23x0/Vox/app/captionstyle/models";

// 样式数据（Go 的 captionstyle.Style，JSON）→ CSS。纯函数，不依赖页面的全局样式：
// 任何承载方（悬浮窗、以后的 OBS 浏览器源）拿同一份 JSON 都能画出同样的字幕。
export type { Style, Text };

export const rgba = (hex: string, a: number) => {
  const n = parseInt(hex.slice(1), 16);
  return `rgba(${(n >> 16) & 255}, ${(n >> 8) & 255}, ${n & 255}, ${a})`;
};

// ASS 九宫格（小键盘布局）→ 行（上/中/下）与列（左/中/右）。
export function alignment(a: number) {
  const row: "top" | "middle" | "bottom" = a >= 7 ? "top" : a >= 4 ? "middle" : "bottom";
  const col = (["left", "center", "right"] as const)[(a - 1) % 3];
  return { row, col };
}

const flexOf = { top: "flex-start", middle: "center", bottom: "flex-end", left: "flex-start", center: "center", right: "flex-end" } as const;

export function styleToCss(s: Style) {
  const { row, col } = alignment(s.alignment);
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
    // 整块画布：按九宫格把字幕块放到角落/边上，边距按 ASS 的 MarginL/R/V。
    frame: {
      position: "absolute",
      inset: 0,
      boxSizing: "border-box",
      paddingLeft: s.marginH,
      paddingRight: s.marginH,
      paddingTop: row === "top" ? s.marginV : 0,
      paddingBottom: row === "bottom" ? s.marginV : 0,
      display: "flex",
      flexDirection: "column",
      justifyContent: flexOf[row],
      alignItems: flexOf[col],
      pointerEvents: "none",
    } satisfies CSSProperties,
    // 字幕块（底板）：最多占画面高度，超出时裁掉旧的一侧。
    window: {
      boxSizing: "border-box",
      maxWidth: `${s.maxWidth}%`,
      maxHeight: "100%",
      padding: s.window.padding,
      borderRadius: s.window.radius,
      background: s.window.opacity > 0 ? rgba(s.window.color, s.window.opacity) : "transparent",
      textAlign: col,
      display: "flex",
      flexDirection: "column",
      justifyContent: "flex-end", // 内容溢出时从上（旧）边裁掉
      overflow: "hidden",
      gap: Math.round(s.translation.fontSize * 0.25),
      ...edge,
    } satisfies CSSProperties,
    translation: text(s.translation),
    original: text(s.original),
  };
}
