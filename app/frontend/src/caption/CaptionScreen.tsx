import { useLayoutEffect, useMemo, useRef, type CSSProperties, type ReactNode, type RefObject } from "react";
import { lookCss, type Motion, type Style, type Zone } from "./style";
import { doneAt, releaseTimes, sideAt, visibleFrom, type Recording, type Side, type Utt } from "./timeline";

// 显示引擎：按样式（外观 + 区域 + 动态）把时间线在 now 时刻的画面画出来，铺满所在容器。
// 一切动画都由 now 算出来（不用 CSS 过渡/墙钟），所以回放时拖进度、变速、暂停、循环都准确，
// 实时显示时 now 就是现在；唯一要测量布局的是「上浮/滚动」的平滑位移（useFlip / useGlide），它们同样按 now 缓动，跳进度时直接到位。
// height：画布高度（像素），用来限制句块区域最多占半屏。

type SideRef = { role: "source" | "target"; side: Side; rels: number[][]; done: number };
type Item = { u: Utt; sides: SideRef[]; appear: number; done: number; exitStart: number; exitMs: number; seg: number };
type Built = { items: Item[]; segEnd: number[] };

const clamp01 = (x: number) => Math.min(1, Math.max(0, x));
const easeOut = (p: number) => 1 - Math.pow(1 - clamp01(p), 3);
const hasText = (s: Side) => s.revs.some((r) => r.text.trim());

// 与 now 无关的部分预先算好：每句的放出时刻、出现/说完/退场时刻、滚动分段。
function buildZone(rec: Recording, m: Motion, z: Zone): Built {
  const pace = z.pace ?? m.pace;
  const items: Item[] = [];
  for (const u of rec.utts) {
    if (z.streams?.length && !z.streams.includes(u.stream)) continue;
    const sides: SideRef[] = [];
    for (const role of ["source", "target"] as const) {
      if ((role === "source" && z.show === "target") || (role === "target" && z.show === "source")) continue;
      const side = role === "source" ? u.src : u.tgt;
      if (!hasText(side)) continue;
      const rels = releaseTimes(side, pace);
      sides.push({ role, side, rels, done: doneAt(side, rels) });
    }
    if (!sides.length) continue;
    const appear = Math.min(...sides.map((s) => visibleFrom(s.side, s.rels)));
    if (appear === Infinity) continue;
    items.push({ u, sides, appear, done: Math.max(...sides.map((s) => s.done)), exitStart: Infinity, exitMs: m.exit.ms, seg: 0 });
  }
  items.sort((a, b) => a.appear - b.appear);

  const hold = m.exit.hold * 1000;
  const max = z.unit === "page" ? 1 : z.max || 2;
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

// 最后一条快照之后，画面还会动多久（毫秒）：放完积压的字、停留、退场。实时显示用它决定什么时候停掉动画循环。
export function lingerMs(s: Style): number {
  const paces = [s.motion.pace, ...(s.zones ?? []).map((z) => z.pace).filter((p) => !!p)];
  const lag = Math.max(0, ...paces.map((p) => (p!.mode === "smooth" ? p!.maxLag : p!.mode === "delay" ? p!.delay + 3000 : 0)));
  return lag + s.motion.revealMs + s.motion.liftMs + s.motion.exit.hold * 1000 + s.motion.exit.ms + 1500;
}

// —— 文字 ——

function charStyle(r: string, p: number, base: string, accent: string): CSSProperties {
  const e = easeOut(p);
  switch (r) {
    case "fade":
      return { opacity: e };
    case "rise":
      return { opacity: e, position: "relative", top: `${(1 - e) * 0.6}em` };
    case "blur":
      return { opacity: 0.25 + 0.75 * e, filter: `blur(${(1 - e) * 8}px)` };
    case "glow":
      return { color: `color-mix(in srgb, ${accent} ${Math.round((1 - clamp01(p)) * 100)}%, ${base})` };
    default:
      return {};
  }
}

type TextCtx = { m: Motion; reveal: string; accent: string };

// text[from, to) 中还在入场动画里的字按放出时刻分组包 span，其余是纯文本。
function revealNodes(text: string, rel: number[], from: number, to: number, now: number, c: TextCtx, base: string): ReactNode[] {
  const ms = c.m.revealMs;
  let j = to;
  if (ms > 0 && c.reveal !== "instant" && c.reveal !== "type") while (j > from && now - rel[j - 1] < ms) j--;
  const out: ReactNode[] = [text.slice(from, j)];
  while (j < to) {
    let k = j + 1;
    while (k < to && rel[k] === rel[j]) k++;
    out.push(
      <span key={j} style={charStyle(c.reveal, (now - rel[j]) / ms, base, c.accent)}>
        {text.slice(j, k)}
      </span>,
    );
    j = k;
  }
  return out;
}

function SideText({ s, now, c, color, label }: { s: SideRef; now: number; c: TextCtx; color: string; label?: ReactNode }) {
  const sv = sideAt(s.side, s.rels, now);
  if (!sv || sv.n === 0 || !sv.rev.text.slice(0, sv.n).trim()) return null;
  const { rev, rel, n } = sv;
  const pending = now < s.done;
  let nodes: ReactNode[];
  if (c.m.revise === "strike" && rev.prev && now - rev.t < 800 && n >= rev.stable) {
    const p = (now - rev.t) / 800;
    nodes = [
      ...revealNodes(rev.text, rel, 0, rev.stable, now, c, color),
      <s key="old" style={{ opacity: 0.8 * (1 - p), textDecorationThickness: 3 }}>
        {rev.prev.slice(rev.stable)}
      </s>,
      ...revealNodes(rev.text, rel, rev.stable, n, now, c, color),
    ];
  } else nodes = revealNodes(rev.text, rel, 0, n, now, c, color);

  const st: CSSProperties = { color };
  if (c.m.revise === "dim") st.opacity = pending ? 0.55 : 0.55 + 0.45 * easeOut((now - s.done) / 400);
  if (c.m.revise === "confirm") {
    if (pending) {
      st.fontStyle = "italic";
      st.opacity = 0.7;
    } else if (now - s.done < 700) st.color = `color-mix(in srgb, ${c.accent} ${Math.round((1 - (now - s.done) / 700) * 100)}%, ${color})`;
  }
  return (
    <span style={st}>
      {label}
      {nodes}
      {c.reveal === "type" && pending && <span style={{ opacity: Math.floor(now / 450) % 2 ? 0.15 : 1, marginLeft: 2 }}>▍</span>}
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

type Look = ReturnType<typeof lookCss>;

function ZoneView({ z, s, built, now, look, height }: { z: Zone; s: Style; built: Built; now: number; look: Look; height: number }) {
  const m = s.motion;
  const flipRef = useRef<HTMLDivElement>(null);
  const glideRef = useRef<HTMLDivElement>(null);
  const continuous = z.unit === "roll" || z.unit === "ticker";
  useFlip(flipRef, now, m.liftMs, m.lift === "slide" && !continuous);
  useGlide(glideRef, now, m.liftMs, z.unit === "ticker" ? "x" : "y", m.lift === "slide" && continuous);

  const scale = z.scale || 1;
  const c: TextCtx = { m, reveal: z.reveal || m.reveal, accent: s.accent };
  const tStyle: CSSProperties = { ...look.translation, fontSize: s.translation.fontSize * scale };
  const oStyle: CSSProperties = { ...look.original, fontSize: s.original.fontSize * scale };
  const panel = look.panel;
  const align = (z.h || "center") as "left" | "center" | "right";
  const tColor = (sd: SideRef, u: Utt) => z.tints?.[u.stream] ?? ((sd.role === "source" ? oStyle.color : tStyle.color) as string);
  // 句首标签：样式里给这一路写了标签就用它；否则有说话人名字时标名字；外壳以外的来源（插件推来的路）标路名。
  const label = (u: Utt) => {
    const l = z.labels?.[u.stream] ?? (u.speaker ? `${u.speaker}：` : SHELL_STREAMS.includes(u.stream) ? "" : `${u.stream}：`);
    return l ? <span style={{ color: z.tints?.[u.stream] ?? s.accent, fontWeight: 700 }}>{l}</span> : undefined;
  };

  const box: CSSProperties = {
    position: "absolute",
    ...(z.v === "middle" ? { top: "50%", transform: "translateY(-50%)" } : { [z.v === "top" ? "top" : "bottom"]: z.offset || s.marginV }),
    width: `${z.width}%`,
    display: "flex",
    flexDirection: "column",
    alignItems: align === "left" ? "flex-start" : align === "right" ? "flex-end" : "center",
    ...(align === "left" ? { left: s.marginH } : align === "right" ? { right: s.marginH } : { left: `${(100 - z.width) / 2}%` }),
    ...look.edge,
  };

  if (continuous) {
    const cur = built.items.filter((it) => it.appear <= now);
    const seg = cur.length ? cur[cur.length - 1].seg : -1;
    const end = seg >= 0 ? built.segEnd[seg] : -Infinity;
    const op = seg < 0 ? 0 : m.exit.ms ? 1 - clamp01((now - end) / m.exit.ms) : now < end ? 1 : 0;
    const shown = op > 0 ? cur.filter((it) => it.seg === seg) : [];
    const ts = z.show === "source" ? oStyle : tStyle;
    const lineH = (ts.fontSize as number) * s.lineHeight;
    const ticker = z.unit === "ticker";
    return (
      <div style={box}>
        <div style={{ ...panel, width: "100%", boxSizing: "border-box", opacity: shown.length ? op : 0 }}>
          <div
            style={{
              position: "relative",
              height: lineH * (ticker ? 1 : z.lines || 2),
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
                  {it.sides.map((sd) => (
                    <SideText key={sd.role} s={sd} now={now} c={c} color={tColor(sd, it.u)} label={label(it.u)} />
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
    if (m.exit.style === "slideUp") transform = `translateY(${-clamp01(exitP) * 60}px)`;
    if (m.exit.style === "cut" && exitP > 0) opacity = 0;
    if (m.exit.style === "age") {
      let rank = 0;
      for (const o of built.items) if (o.appear > it.appear && o.appear <= now) rank += clamp01((now - o.appear) / (m.liftMs || 300));
      transform = `scale(${Math.max(0.6, 1 - 0.1 * rank)})`;
      opacity *= Math.max(0.15, 1 - 0.22 * rank);
    }
    const side = z.sides?.[it.u.stream];
    const parts = it.sides.map((sd) => (
      <div key={sd.role} style={sd.role === "source" ? oStyle : tStyle}>
        <SideText s={sd} now={now} c={c} color={tColor(sd, it.u)} label={sd.role === "target" || it.sides.length === 1 ? label(it.u) : undefined} />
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
      ? {
          ...panel,
          borderRadius: Math.max(s.window.radius, 18),
          padding: `${Math.max(6, s.window.padding * 0.8)}px ${Math.max(10, s.window.padding * 1.5)}px`,
          maxWidth: "85%",
          transform: `${transform} scale(${0.92 + 0.08 * easeOut((now - it.appear) / 200)})`,
        }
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
          background: z.bubbles || !blocks.length ? "transparent" : panel.background,
          opacity: z.bubbles ? 1 : winOpacity > 0 ? 1 : 0,
          maxWidth: "100%",
          width: z.bubbles || z.arrange === "columns" ? "100%" : undefined,
          boxSizing: "border-box",
          display: "flex",
          flexDirection: "column",
          gap: Math.round(s.translation.fontSize * scale * 0.3),
          maxHeight: height * 0.5,
          overflow: "hidden",
          justifyContent: "flex-end",
        }}
      >
        {blocks.map((b) => b.el)}
      </div>
    </div>
  );
}

// 外壳自己的两路（流水线「听懂别人」「让别人听懂我」），不默认加来源标签。
const SHELL_STREAMS = ["listen", "speak"];

export default function CaptionScreen({ style, rec, now, height }: { style: Style; rec: Recording; now: number; height: number }) {
  const zones = style.zones ?? [];
  const built = useMemo(() => zones.map((z) => buildZone(rec, style.motion, z)), [rec, zones, style.motion]);
  const look = useMemo(() => lookCss(style), [style]);
  return (
    <div data-canvas="1" style={{ position: "absolute", inset: 0, overflow: "hidden", opacity: style.opacity, pointerEvents: "none" }}>
      {zones.map((z, i) => (
        <ZoneView key={i} z={z} s={style} built={built[i]} now={now} look={look} height={height} />
      ))}
    </div>
  );
}
