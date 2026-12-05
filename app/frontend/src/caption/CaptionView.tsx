import type { Cue } from "./cues";
import { styleToCss, type Style } from "./style";

// 按样式数据画字幕：铺满所在容器（整块画布），字幕块按样式定位。
// 只用内联样式和自带的一条 @keyframes，承载方不需要引入任何全局 CSS。
// label 是可选的来源标签（比如「说出去」的条目前加「我：」），由承载方决定。
export default function CaptionView({ style: s, cues, label }: { style: Style; cues: Cue[]; label?: (c: Cue) => string | undefined }) {
  const css = styleToCss(s);
  const shown = cues.filter((c) => c.target || (s.showOriginal && c.source));
  const visible = shown.some((c) => !c.leaving);

  return (
    <div style={css.frame}>
      <style>{"@keyframes vox-cap-in { from { opacity: 0 } to { opacity: 1 } }"}</style>
      <div
        style={{
          ...css.window,
          opacity: visible ? s.opacity : 0,
          transition: `opacity ${visible ? s.fadeIn : s.fadeOut}ms`,
        }}
      >
        {shown.map((c) => (
          <div
            key={c.key}
            style={{
              flexShrink: 0,
              opacity: c.leaving ? 0 : 1,
              transition: `opacity ${s.fadeOut}ms`,
              animation: s.fadeIn ? `vox-cap-in ${s.fadeIn}ms` : undefined,
            }}
          >
            {s.showOriginal && c.source && <div style={css.original}>{c.source}</div>}
            {c.target && (
              <div style={css.translation}>
                {label?.(c)}
                <Incremental text={c.target} stable={c.stable} smooth={s.incremental === "smooth" && s.fadeIn > 0} ms={s.fadeIn} />
              </div>
            )}
          </div>
        ))}
      </div>
    </div>
  );
}

// 同一条字幕变长时：直接替换整段；或「平滑」——已有的前缀不动，新增的部分淡入。
function Incremental({ text, stable, smooth, ms }: { text: string; stable: number; smooth: boolean; ms: number }) {
  if (!smooth || stable >= text.length) return <>{text}</>;
  return (
    <>
      {text.slice(0, stable)}
      <span key={text.length} style={{ animation: `vox-cap-in ${ms}ms` }}>
        {text.slice(stable)}
      </span>
    </>
  );
}
