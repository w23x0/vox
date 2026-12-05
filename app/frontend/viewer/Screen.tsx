import { useLayoutEffect, useMemo, useRef, type CSSProperties, type ReactNode, type RefObject } from "react";
import { styleToCss, type Style } from "../src/caption";
import { doneAt, releaseTimes, sideAt, visibleFrom, type Recording, type Side, type Utt } from "./recording";
import type { Reveal, Variant, Zone } from "./variants";

// 按一个显示策略变体，把录制在 now 时刻的画面画在 1920×1080 的画布上。
// 一切动画都由 now 算出来（不用 CSS 过渡/墙钟），所以拖进度、变速、暂停、循环都准确；
// 唯一要测量布局的是「上浮/滚动」的平滑位移（useFlip / useGlide），它们同样按 now 缓动，跳进度时直接到位。
// 外观（字号、颜色、底板、描边）全部来自通用样式 captionstyle.Style，经共享模块的 styleToCss 转成 CSS。

export const CANVAS_W = 1920;
export const CANVAS_H = 1080;
const ACCENT = "#ffd166"; // 发光、定稿闪亮
const SPEAK_COLOR = "#9fd3ff"; // 「说出去」的标签和染色

type SideRef = { role: "source" | "target"; side: Side; rels: number[][]; done: number };
type Item = { u: Utt; sides: SideRef[]; appear: number; done: number; exitStart: number; exitMs: number; seg: number };
type Built = { items: Item[]; segEnd: number[] };

const clamp01 = (x: number) => Math.min(1, Math.max(0, x));
const easeOut = (p: number) => 1 - Math.pow(1 - clamp01(p), 3);
const hasText = (s: Side) => s.revs.some((r) => r.text.trim());

// 与 now 无关的部分预先算好：每句的放出时刻、出现/说完/退场时刻、滚动分段。
function buildZone(rec: Recording, v: Variant, z: Zone): Built {
  const pace = z.pace ?? v.pace;
  const items: Item[] = [];
  for (const u of rec.utts) {
    if (z.streams && !z.streams.includes(u.stream)) continue;
    const sides: SideRef[] = [];
    for (const role of ["source", "target"] as const) {
      if ((role === "source" && z.roles === "target") || (role === "target" && z.roles === "source")) continue;
      const side = role === "source" ? u.src : u.tgt;
      if (!hasText(side)) continue;
      const rels = releaseTimes(side, pace);
      sides.push({ role, side, rels, done: doneAt(side, rels) });
    }
    if (!sides.length) continue;
    const appear = Math.min(...sides.map((s) => visibleFrom(s.side, s.rels)));
    if (appear === Infinity) continue;
    items.push({ u, sides, appear, done: Math.max(...sides.map((s) => s.done)), exitStart: Infinity, exitMs: v.exit.ms, seg: 0 });
  }
  items.sort((a, b) => a.appear - b.appear);

  const hold = v.exit.hold * 1000;
  const max = z.unit === "page" ? 1 : (z.max ?? 2);
  items.forEach((it, i) => {
    it.exitStart = hold > 0 ? it.done + hold : Infinity;
    const pusher = items[i + max];
    if (pusher && pusher.appear < it.exitStart) {
      it.exitStart = pusher.appear;
      if (z.unit === "page") it.exitMs = 0; // 翻页：被下一句直接替换
    }
  });

  // 连续段落（roll / ticker）：停顿超过 hold 就整块退场，下一句开新的一段。
  const segEnd: number[] = [];
  let seg = -1;
  let last = -Infinity;
  for (const it of items) {
    if (seg < 0 || (hold > 0 && it.appear > last + hold)) {
      seg++;
      last = -Infinity;
    }
    it.seg = seg;
    last = Math.max(last, it.done);
    segEnd[seg] = hold > 0 ? last + hold : Infinity;
  }
  return { items, segEnd };
}

// —— 文字 ——

function charStyle(r: Reveal, p: number, base: string): CSSProperties {
  const e = easeOut(p);
  switch (r) {
    case "fade":
      return { opacity: e };
    case "rise":
      return { opacity: e, position: "relative", top: `${(1 - e) * 0.6}em` };
    case "blur":
      return { opacity: 0.25 + 0.75 * e, filter: `blur(${(1 - e) * 8}px)` };
    case "glow":
      return { color: `color-mix(in srgb, ${ACCENT} ${Math.round((1 - clamp01(p)) * 100)}%, ${base})` };
    default:
      return {};
  }
}

// text[from, to) 中还在入场动画里的字按放出时刻分组包 span，其余是纯文本。
function revealNodes(text: string, rel: number[], from: number, to: number, now: number, r: Reveal, ms: number, base: string): ReactNode[] {
  let j = to;
  if (ms > 0 && r !== "instant" && r !== "type") while (j > from && now - rel[j - 1] < ms) j--;
  const out: ReactNode[] = [text.slice(from, j)];
  while (j < to) {
    let k = j + 1;
    while (k < to && rel[k] === rel[j]) k++;
    out.push(
      <span key={j} style={charStyle(r, (now - rel[j]) / ms, base)}>
        {text.slice(j, k)}
      </span>,
    );
    j = k;
  }
  return out;
}

function SideText({ s, now, v, reveal, color, label }: { s: SideRef; now: number; v: Variant; reveal: Reveal; color: string; label?: ReactNode }) {
  const sv = sideAt(s.side, s.rels, now);
  if (!sv || sv.n === 0 || !sv.rev.text.slice(0, sv.n).trim()) return null;
  const { rev, rel, n } = sv;
  const pending = now < s.done;
  const ms = v.revealMs;
  let nodes: ReactNode[];
  if (v.revise === "strike" && rev.prev && now - rev.t < 800 && n >= rev.stable) {
    const p = (now - rev.t) / 800;
    nodes = [
      ...revealNodes(rev.text, rel, 0, rev.stable, now, reveal, ms, color),
      <s key="old" style={{ opacity: 0.8 * (1 - p), textDecorationThickness: 3 }}>
        {rev.prev.slice(rev.stable)}
      </s>,
      ...revealNodes(rev.text, rel, rev.stable, n, now, reveal, ms, color),
    ];
  } else nodes = revealNodes(rev.text, rel, 0, n, now, reveal, ms, color);

  const st: CSSProperties = { color };
  if (v.revise === "dim") st.opacity = pending ? 0.55 : 0.55 + 0.45 * easeOut((now - s.done) / 400);
  if (v.revise === "confirm") {
    if (pending) {
      st.fontStyle = "italic";
      st.opacity = 0.7;
    } else if (now - s.done < 700) st.color = `color-mix(in srgb, ${ACCENT} ${Math.round((1 - (now - s.done) / 700) * 100)}%, ${color})`;
  }
  return (
    <span style={st}>
      {label}
      {nodes}
      {reveal === "type" && pending && <span style={{ opacity: Math.floor(now / 450) % 2 ? 0.15 : 1, marginLeft: 2 }}>▍</span>}
    </span>
  );
}

// —— 平滑位移 ——

// 元素相对画布的位置（全用布局值，不受缩放和 transform 影响）。
function absPos(el: HTMLElement, axis: "x" | "y"): number {
  let p = 0;
  let e: HTMLElement | null = el;
  while (e && !e.dataset.canvas) {
    p += axis === "y" ? e.offsetTop : e.offsetLeft;
    e = e.offsetParent as HTMLElement | null;
  }
  return p;
}

type Anim = { from: number; start: number };
const animVal = (a: Anim, now: number, ms: number) => (ms > 0 ? a.from * (1 - easeOut((now - a.start) / ms)) : 0);
const jumped = (last: number, now: number) => now < last || now - last > 500;

// 句块上浮：每个 [data-flip] 元素位置变了，就从旧位置缓动到新位置。
function useFlip(ref: RefObject<HTMLDivElement | null>, now: number, ms: number, on: boolean) {
  const st = useRef({ m: new Map<string, Anim & { pos: number }>(), last: -1e9 });
  useLayoutEffect(() => {
    const box = ref.current;
    if (!box) return;
    const s = st.current;
    const reset = jumped(s.last, now) || !on;
    s.last = now;
    const m = new Map<string, Anim & { pos: number }>();
    for (const el of box.querySelectorAll<HTMLElement>("[data-flip]")) {
      const k = el.dataset.flip!;
      const pos = absPos(el, "y");
      const old = s.m.get(k);
      let e = old ?? { pos, from: 0, start: -1e9 };
      if (reset) e = { pos, from: 0, start: -1e9 };
      else if (old && pos !== old.pos) e = { pos, from: animVal(old, now, ms) + old.pos - pos, start: now };
      m.set(k, e);
      const o = animVal(e, now, ms);
      el.style.transform = o ? `translateY(${o}px)` : "";
    }
    s.m = m;
  });
}

// 连续段落滚动：盯住上一帧就在的最新一句，它被挤动了多少，整段就从那里缓动回来。
function useGlide(ref: RefObject<HTMLDivElement | null>, now: number, ms: number, axis: "x" | "y", on: boolean) {
  const st = useRef({ pos: new Map<string, number>(), a: { from: 0, start: -1e9 } as Anim, last: -1e9 });
  useLayoutEffect(() => {
    const content = ref.current;
    if (!content) return;
    const s = st.current;
    const reset = jumped(s.last, now) || !on;
    s.last = now;
    const spans = [...content.querySelectorAll<HTMLElement>("[data-glide]")];
    const pos = new Map(spans.map((el) => [el.dataset.glide!, absPos(el, axis)]));
    let delta = 0;
    for (let i = spans.length - 1; i >= 0; i--) {
      const k = spans[i].dataset.glide!;
      const p = s.pos.get(k);
      if (p !== undefined) {
        delta = pos.get(k)! - p;
        break;
      }
    }
    if (reset) s.a = { from: 0, start: -1e9 };
    else if (delta) s.a = { from: animVal(s.a, now, ms) - delta, start: now };
    s.pos = pos;
    const o = animVal(s.a, now, ms);
    content.style.transform = o ? (axis === "y" ? `translateY(${o}px)` : `translateX(${o}px)`) : "";
  });
}

// —— 区域 ——

type Css = ReturnType<typeof styleToCss>;

function ZoneView({ z, v, built, now, style, css }: { z: Zone; v: Variant; built: Built; now: number; style: Style; css: Css }) {
  const flipRef = useRef<HTMLDivElement>(null);
  const glideRef = useRef<HTMLDivElement>(null);
  const continuous = z.unit === "roll" || z.unit === "ticker";
  useFlip(flipRef, now, v.liftMs, v.lift === "slide" && !continuous);
  useGlide(glideRef, now, v.liftMs, z.unit === "ticker" ? "x" : "y", v.lift === "slide" && continuous);

  const scale = z.scale ?? 1;
  const reveal = z.reveal ?? v.reveal;
  const w = css.window as CSSProperties & Record<string, unknown>;
  const edge: CSSProperties = { textShadow: w.textShadow as string, WebkitTextStroke: w.WebkitTextStroke as string, paintOrder: w.paintOrder as string };
  const tStyle: CSSProperties = { ...css.translation, fontSize: style.translation.fontSize * scale };
  const oStyle: CSSProperties = { ...css.original, fontSize: style.original.fontSize * scale };
  const panel: CSSProperties = { background: w.background as string, borderRadius: style.window.radius, padding: style.window.padding };
  const align = z.h ?? "center";
  const tColor = (s: SideRef, u: Utt) => (z.tint && u.stream === "speak" ? SPEAK_COLOR : ((s.role === "source" ? oStyle.color : tStyle.color) as string));
  const label = (u: Utt) =>
    z.label && u.stream === "speak" ? <span style={{ color: SPEAK_COLOR, fontWeight: 700 }}>我：</span> : undefined;

  const off = z.offset ?? style.marginV;
  const box: CSSProperties = {
    position: "absolute",
    [z.v]: off,
    width: `${z.width}%`,
    display: "flex",
    flexDirection: "column",
    alignItems: align === "left" ? "flex-start" : align === "right" ? "flex-end" : "center",
    ...(align === "left" ? { left: style.marginH } : align === "right" ? { right: style.marginH } : { left: `${(100 - z.width) / 2}%` }),
    ...edge,
  };

  if (continuous) {
    const cur = built.items.filter((it) => it.appear <= now);
    const seg = cur.length ? cur[cur.length - 1].seg : -1;
    const end = seg >= 0 ? built.segEnd[seg] : -Infinity;
    const op = seg < 0 ? 0 : 1 - clamp01((now - end) / v.exit.ms);
    const shown = op > 0 ? cur.filter((it) => it.seg === seg) : [];
    const ts = z.roles === "source" ? oStyle : tStyle;
    const lineH = (ts.fontSize as number) * style.lineHeight;
    const ticker = z.unit === "ticker";
    return (
      <div style={box}>
        <div style={{ ...panel, width: "100%", boxSizing: "border-box", opacity: shown.length ? op : 0 }}>
          <div
            style={{
              position: "relative",
              height: lineH * (ticker ? 1 : (z.lines ?? 2)),
              overflow: "hidden",
              ...(ticker ? { maskImage: "linear-gradient(to right, transparent, black 10%)" } : {}),
            }}
          >
            <div
              ref={glideRef}
              style={{
                ...ts,
                position: "absolute",
                bottom: 0,
                ...(ticker ? { right: 0, whiteSpace: "nowrap" } : { left: 0, right: 0, textAlign: align }),
              }}
            >
              {shown.map((it) => (
                <span key={it.u.key} data-glide={it.u.key}>
                  {it.sides.map((s) => (
                    <SideText key={s.role} s={s} now={now} v={v} reveal={reveal} color={tColor(s, it.u)} label={label(it.u)} />
                  ))}
                  {ticker ? "　　" : " "}
                </span>
              ))}
            </div>
          </div>
        </div>
      </div>
    );
  }

  // 句块（cues / page）
  const live = built.items.filter((it) => it.appear <= now && now < it.exitStart + it.exitMs);
  const blocks = live.map((it) => {
    const exitP = now < it.exitStart ? 0 : it.exitMs ? (now - it.exitStart) / it.exitMs : 1;
    let opacity = 1 - clamp01(exitP);
    let transform = "";
    if (v.exit.style === "slideUp") transform = `translateY(${-clamp01(exitP) * 60}px)`;
    if (v.exit.style === "age") {
      let rank = 0;
      for (const o of built.items) if (o.appear > it.appear && o.appear <= now) rank += clamp01((now - o.appear) / (v.liftMs || 300));
      transform = `scale(${Math.max(0.6, 1 - 0.1 * rank)})`;
      opacity *= Math.max(0.15, 1 - 0.22 * rank);
    }
    const side = z.sides?.[it.u.stream];
    const parts = it.sides.map((s) => (
      <div key={s.role} style={s.role === "source" ? oStyle : tStyle}>
        <SideText s={s} now={now} v={v} reveal={reveal} color={tColor(s, it.u)} label={s.role === "target" || it.sides.length === 1 ? label(it.u) : undefined} />
      </div>
    ));
    if (z.arrange === "under") parts.reverse();
    const content =
      z.arrange === "columns" && parts.length === 2 ? (
        <div style={{ display: "grid", gridTemplateColumns: "2fr 3fr", gap: 32, textAlign: "left", alignItems: "end" }}>{parts}</div>
      ) : (
        parts
      );
    const bubble: CSSProperties = z.bubbles
      ? { ...panel, borderRadius: 22, padding: "10px 18px", maxWidth: "85%", transform: `scale(${0.92 + 0.08 * easeOut((now - it.appear) / 200)})` }
      : {};
    return {
      opacity,
      el: (
        <div
          key={it.u.key}
          data-flip={it.u.key}
          style={{ display: "flex", flexDirection: "column", alignItems: side === "left" ? "flex-start" : side === "right" ? "flex-end" : "stretch", width: "100%" }}
        >
          <div
            style={{
              opacity,
              transform,
              transformOrigin: side === "right" ? "right bottom" : side === "left" ? "left bottom" : "center bottom",
              textAlign: z.bubbles ? "left" : align,
              ...bubble,
            }}
          >
            {content}
          </div>
        </div>
      ),
    };
  });
  const winOpacity = z.bubbles ? 0 : Math.max(0, ...blocks.map((b) => b.opacity));
  return (
    <div style={box}>
      <div
        ref={flipRef}
        style={{
          ...(z.bubbles ? {} : panel),
          background: z.bubbles || !blocks.length ? "transparent" : (panel.background as string),
          boxShadow: "none",
          opacity: z.bubbles ? 1 : winOpacity > 0 ? 1 : 0,
          maxWidth: "100%",
          width: z.bubbles || z.arrange === "columns" ? "100%" : undefined,
          boxSizing: "border-box",
          display: "flex",
          flexDirection: "column",
          gap: Math.round(style.translation.fontSize * scale * 0.3),
          maxHeight: CANVAS_H * 0.5,
          overflow: "hidden",
          justifyContent: "flex-end",
        }}
      >
        {blocks.map((b) => b.el)}
      </div>
    </div>
  );
}

export default function Screen({ v, rec, style, now }: { v: Variant; rec: Recording; style: Style; now: number }) {
  const built = useMemo(() => v.zones.map((z) => buildZone(rec, v, z)), [rec, v]);
  const css = useMemo(() => styleToCss(style), [style]);
  return (
    <div data-canvas="1" style={{ position: "absolute", inset: 0, width: CANVAS_W, height: CANVAS_H, overflow: "hidden" }}>
      {v.zones.map((z, i) => (
        <ZoneView key={i} z={z} v={v} built={built[i]} now={now} style={style} css={css} />
      ))}
    </div>
  );
}
