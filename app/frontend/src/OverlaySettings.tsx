import { useEffect, useRef, useState, type ReactNode } from "react";
import { VoxService } from "../bindings/github.com/w23x0/Vox/app";
import type { OverlayConfig, OverlaySupport } from "../bindings/github.com/w23x0/Vox/app";
import { CaptionScreen, parseRecording, withPreset, type Motion, type Pace, type Preset, type Style, type Text, type Zone } from "./caption";
import sample from "../../recordings/samples/game-night.jsonl?raw";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Card, CardAction, CardContent, CardDescription, CardHeader, CardTitle } from "@/components/ui/card";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { Slider } from "@/components/ui/slider";
import { Switch } from "@/components/ui/switch";
import { Choice, type Option } from "@/components/choice";
import { cn } from "@/lib/utils";

// 悬浮字幕设置页：开关、内容过滤；选一个显示预设起步，再逐项微调显示行为和外观。
// 上方的预览用和悬浮窗同一个显示引擎，循环回放一段内置的真实录制（game-night），改动立刻可见。
// 改动经 Go 校正后实时推给悬浮窗。

type Props = {
  support: OverlaySupport | null;
  cfg: OverlayConfig | null;
  error: string;
  change: (c: OverlayConfig) => void;
};

export default function OverlaySettings({ support, cfg, error, change }: Props) {
  const off = !support?.supported;
  const [presets, setPresets] = useState<Preset[]>([]);
  useEffect(() => {
    VoxService.CaptionPresets().then((p) => setPresets(p ?? []));
  }, []);
  return (
    <div className="flex flex-col gap-3 pb-2">
      <Card size="sm">
        <CardHeader>
          <CardTitle>悬浮字幕</CardTitle>
          <CardDescription>
            {support && !support.supported ? support.reason : "把字幕叠在所有窗口上面（包括全屏视频和游戏），鼠标点穿、不抢焦点"}
          </CardDescription>
          <CardAction className="flex items-center gap-5">
            <Toggle label="显示" checked={!!cfg?.enabled && !off} disabled={off || !cfg} onChange={(v) => cfg && change({ ...cfg, enabled: v })} />
            <Toggle
              label="包含「说出去」"
              checked={!!cfg?.includeSpeak}
              disabled={off || !cfg}
              onChange={(v) => cfg && change({ ...cfg, includeSpeak: v })}
            />
          </CardAction>
        </CardHeader>
        {error && <CardContent className="text-sm text-destructive">{error}</CardContent>}
      </Card>
      {cfg && !off && cfg.style?.version > 0 && (
        <StyleEditor
          style={cfg.style}
          presets={presets}
          onChange={(style) => change({ ...cfg, style })}
          onReset={() => VoxService.DefaultCaptionStyle().then((style) => change({ ...cfg, style }))}
        />
      )}
    </div>
  );
}

// —— 小控件 ——

function Toggle({ label, checked, disabled, onChange }: { label: string; checked: boolean; disabled?: boolean; onChange: (v: boolean) => void }) {
  return (
    <Label className={cn("gap-2 text-sm font-normal", disabled && "opacity-50")}>
      <Switch checked={checked} disabled={disabled} onCheckedChange={onChange} />
      {label}
    </Label>
  );
}

// 一行：左边标签，右边控件。
function Row({ label, children }: { label: string; children: ReactNode }) {
  return (
    <div className="flex min-h-8 items-center justify-between gap-3">
      <span className="text-sm text-muted-foreground">{label}</span>
      <div className="flex items-center gap-2">{children}</div>
    </div>
  );
}

function Num({ value, onChange, step = 1, min = 0, max, unit }: { value: number; onChange: (v: number) => void; step?: number; min?: number; max?: number; unit?: string }) {
  return (
    <>
      <Input
        type="number"
        className="h-8 w-20"
        value={value}
        step={step}
        min={min}
        max={max}
        onChange={(e) => e.target.value !== "" && onChange(Number(e.target.value))}
      />
      {unit && <span className="w-6 text-xs text-muted-foreground">{unit}</span>}
    </>
  );
}

function Opacity({ value, onChange }: { value: number; onChange: (v: number) => void }) {
  return (
    <>
      {/* shadcn 的 Slider 按数组取值（单值也要包成数组，否则会画出两个滑块），宽度由外层决定 */}
      <div className="w-28">
        <Slider min={0} max={1} step={0.05} value={[value]} onValueChange={(v) => onChange(Array.isArray(v) ? v[0] : v)} />
      </div>
      <span className="w-9 text-right text-xs text-muted-foreground tabular-nums">{Math.round(value * 100)}%</span>
    </>
  );
}

function Swatch({ color, onColor }: { color: string; onColor: (v: string) => void }) {
  return (
    // 原生取色器外观在各 WebView 里不一致：画一个色块，把原生控件透明地盖在上面
    <label className="relative size-8 cursor-pointer rounded-md border shadow-xs" style={{ background: color }}>
      <input type="color" value={color} onChange={(e) => onColor(e.target.value)} className="absolute inset-0 size-full cursor-pointer opacity-0" />
    </label>
  );
}

// 颜色 + 不透明度（样式数据里两者分开存）。
function ColorOpacity({ color, opacity, onColor, onOpacity }: { color: string; opacity: number; onColor: (v: string) => void; onOpacity: (v: number) => void }) {
  return (
    <>
      <Swatch color={color} onColor={onColor} />
      <Opacity value={opacity} onChange={onOpacity} />
    </>
  );
}

function Pick<T extends string>({ value, options, onChange, className = "w-36" }: { value: T; options: Option<T>[]; onChange: (v: T) => void; className?: string }) {
  return <Choice className={cn("h-8", className)} value={value} options={options} onChange={onChange} />;
}

function Section({ title, action, children, className }: { title: string; action?: ReactNode; children: ReactNode; className?: string }) {
  return (
    <Card size="sm" className={className}>
      <CardHeader>
        <CardTitle className="text-sm">{title}</CardTitle>
        {action && <CardAction>{action}</CardAction>}
      </CardHeader>
      <CardContent className="flex flex-col gap-1">{children}</CardContent>
    </Card>
  );
}

// —— 取值的中文名（取值本身见 captionstyle） ——

const opts = <T extends string>(m: Record<T, string>): Option<T>[] => (Object.keys(m) as T[]).map((value) => ({ value, label: m[value] }));
const PACES = opts({ raw: "到了就显示", smooth: "匀速放出", delay: "固定延迟后匀速", chunk: "攒到标点整段", sentence: "整句定稿才显示" });
const REVEALS = opts({ instant: "直接出现", type: "打字机 + 光标", fade: "淡入", rise: "上浮淡入", blur: "模糊→清晰", glow: "强调色褪色" });
const REVISES = opts({ none: "不区分", dim: "未定稿灰显", confirm: "未定稿斜体，定稿闪一下", strike: "改写处划掉淡出" });
const LIFTS = opts({ jump: "瞬移", slide: "平滑移动" });
const EXITS = opts({ fade: "淡出", slideUp: "上滑淡出", age: "越旧越小越淡", cut: "直接消失" });
const SHOWS = opts({ both: "原文 + 译文", target: "只有译文", source: "只有原文" });
const ARRANGES = opts({ stack: "原文在上", under: "原文在下", columns: "左右两栏" });
const UNITS = opts({ cues: "句块叠放", page: "一次一句", roll: "段落上滚", ticker: "单行横向滚动" });
const VS = opts({ bottom: "底部", middle: "中间", top: "顶部" });
const HS = opts({ center: "居中", left: "靠左", right: "靠右" });
const STREAMS = [
  { id: "listen", name: "听进来" },
  { id: "speak", name: "说出去" },
];
const weights = [300, 400, 500, 600, 700, 800, 900].map((w) => ({ value: w, label: String(w) }));

// 当前显示行为是否和起步的预设一致（不一致 = 已微调）。
const tuned = (s: Style, p?: Preset) => !!p && JSON.stringify([s.zones, s.motion]) !== JSON.stringify([withPreset(s, p).zones, withPreset(s, p).motion]);

// —— 预览 ——

const PREVIEW_W = 1920;
const PREVIEW_H = 1080;
const sampleRec = parseRecording(sample);

function Preview({ style }: { style: Style }) {
  const box = useRef<HTMLDivElement>(null);
  const [w, setW] = useState(0);
  const [now, setNow] = useState(0);
  useEffect(() => {
    const el = box.current;
    if (!el) return;
    const ro = new ResizeObserver(() => setW(el.clientWidth));
    ro.observe(el);
    const t0 = performance.now();
    const loop = sampleRec.end + 4000;
    let raf = 0;
    const tick = () => {
      setNow((performance.now() - t0) % loop);
      raf = requestAnimationFrame(tick);
    };
    raf = requestAnimationFrame(tick);
    return () => {
      ro.disconnect();
      cancelAnimationFrame(raf);
    };
  }, []);
  const k = w / PREVIEW_W;
  return (
    <div
      ref={box}
      className="relative overflow-hidden rounded-md border"
      style={{ height: PREVIEW_H * k, background: "radial-gradient(ellipse at 30% 20%, #3a4b6b 0%, #141a26 55%, #07090d 100%)" }}
    >
      {w > 0 && (
        <div style={{ width: PREVIEW_W, height: PREVIEW_H, transform: `scale(${k})`, transformOrigin: "0 0", position: "absolute" }}>
          <CaptionScreen style={style} rec={sampleRec} now={now} height={PREVIEW_H} />
        </div>
      )}
    </div>
  );
}

// —— 编辑器 ——

function StyleEditor({ style: s, presets, onChange, onReset }: { style: Style; presets: Preset[]; onChange: (s: Style) => void; onReset: () => void }) {
  const set = (patch: Partial<Style>) => onChange({ ...s, ...patch });
  const cur = presets.find((p) => p.id === s.preset);
  const isTuned = tuned(s, cur);

  return (
    <div className="flex flex-col gap-3">
      <Section
        title="显示预设"
        action={
          <span className="flex items-center gap-2">
            {isTuned && <Badge variant="secondary">已微调</Badge>}
            {cur && isTuned && (
              <Button size="xs" variant="outline" onClick={() => onChange(withPreset(s, cur))}>
                还原「{cur.name}」
              </Button>
            )}
          </span>
        }
      >
        <p className="pb-2 text-xs text-muted-foreground">预设只换显示行为（怎么排、怎么动），字体颜色等外观保持不变。选好后可以在下面逐项微调。</p>
        <div className="grid grid-cols-1 gap-3 lg:grid-cols-[minmax(0,1fr)_minmax(0,1.3fr)]">
          <div className="grid grid-cols-1 gap-1.5 sm:grid-cols-2">
            {presets.map((p) => (
              <button
                key={p.id}
                onClick={() => onChange(withPreset(s, p))}
                className={cn(
                  "rounded-md border px-2.5 py-1.5 text-left transition-colors hover:bg-accent",
                  p.id === s.preset && "border-primary bg-accent",
                )}
                title={p.summary}
              >
                <div className="text-sm font-medium">{p.name}</div>
                <div className="text-xs text-muted-foreground">{p.scene}</div>
              </button>
            ))}
          </div>
          <div className="flex flex-col gap-1">
            <Preview style={s} />
            <p className="text-xs text-muted-foreground">{cur ? cur.summary : "自定义"}（预览循环播放一段内置录制）</p>
          </div>
        </div>
      </Section>

      <div className="grid grid-cols-1 gap-3 md:grid-cols-2 xl:grid-cols-3">
        <MotionEditor m={s.motion} onChange={(motion) => set({ motion })} />
        <ZonesEditor zones={s.zones ?? []} onChange={(zones) => set({ zones })} />
        <LookEditor s={s} set={set} onReset={onReset} />
      </div>
    </div>
  );
}

function PaceRows({ p, onChange }: { p: Pace; onChange: (p: Pace) => void }) {
  return (
    <>
      {(p.mode === "smooth" || p.mode === "delay") && (
        <Row label="放出速度">
          <Num value={p.cps} min={1} onChange={(v) => onChange({ ...p, cps: v })} unit="字/秒" />
        </Row>
      )}
      {p.mode === "smooth" && (
        <Row label="最多落后">
          <Num value={p.maxLag} step={100} min={100} onChange={(v) => onChange({ ...p, maxLag: v })} unit="ms" />
        </Row>
      )}
      {p.mode === "delay" && (
        <Row label="固定延迟">
          <Num value={p.delay} step={100} onChange={(v) => onChange({ ...p, delay: v })} unit="ms" />
        </Row>
      )}
    </>
  );
}

function MotionEditor({ m, onChange }: { m: Motion; onChange: (m: Motion) => void }) {
  const set = (patch: Partial<Motion>) => onChange({ ...m, ...patch });
  return (
    <Section title="动态">
      <Row label="突发吐字">
        <Pick value={m.pace.mode} options={PACES} onChange={(mode) => set({ pace: { ...m.pace, mode } })} />
      </Row>
      <PaceRows p={m.pace} onChange={(pace) => set({ pace })} />
      <Row label="新字出现">
        <Pick value={m.reveal} options={REVEALS} onChange={(reveal) => set({ reveal })} />
      </Row>
      {m.reveal !== "instant" && m.reveal !== "type" && (
        <Row label="入场时长">
          <Num value={m.revealMs} step={50} onChange={(v) => set({ revealMs: v })} unit="ms" />
        </Row>
      )}
      <Row label="改口过渡">
        <Pick value={m.revise} options={REVISES} onChange={(revise) => set({ revise })} className="w-44" />
      </Row>
      <Row label="旧句上移">
        <Pick value={m.lift} options={LIFTS} onChange={(lift) => set({ lift })} />
      </Row>
      {m.lift === "slide" && (
        <Row label="移动时长">
          <Num value={m.liftMs} step={50} onChange={(v) => set({ liftMs: v })} unit="ms" />
        </Row>
      )}
      <Row label="退场">
        <Pick value={m.exit.style} options={EXITS} onChange={(style) => set({ exit: { ...m.exit, style } })} />
      </Row>
      <Row label="说完后停留（0 不退场）">
        <Num value={m.exit.hold} step={0.5} onChange={(v) => set({ exit: { ...m.exit, hold: v } })} unit="秒" />
      </Row>
      <Row label="退场时长">
        <Num value={m.exit.ms} step={50} onChange={(v) => set({ exit: { ...m.exit, ms: v } })} unit="ms" />
      </Row>
    </Section>
  );
}

const newZone = (): Zone => ({ show: "both", arrange: "stack", unit: "cues", max: 2, lines: 2, v: "bottom", h: "center", offset: 0, width: 80, scale: 1, bubbles: false });

function ZonesEditor({ zones, onChange }: { zones: Zone[]; onChange: (z: Zone[]) => void }) {
  const [i, setI] = useState(0);
  const k = Math.min(i, zones.length - 1);
  const z = zones[k];
  const setZ = (patch: Partial<Zone>) => onChange(zones.map((x, j) => (j === k ? { ...x, ...patch } : x)));
  // 按路的设置（标签、染色、气泡靠边）存成 {路: 值}，空值从表里删掉。
  const setMap = (key: "labels" | "tints" | "sides", stream: string, v: string | undefined) => {
    const m = { ...(z[key] ?? {}) };
    if (v) m[stream] = v;
    else delete m[stream];
    setZ({ [key]: m });
  };
  const streamSel = !z?.streams?.length ? "all" : z.streams.join(",");

  return (
    <Section
      title="区域"
      action={
        <span className="flex items-center gap-1">
          {zones.map((_, j) => (
            <Button key={j} size="xs" variant={j === k ? "default" : "outline"} onClick={() => setI(j)}>
              {j + 1}
            </Button>
          ))}
          <Button size="xs" variant="ghost" onClick={() => (onChange([...zones, newZone()]), setI(zones.length))} disabled={zones.length >= 8} title="加一个区域">
            ＋
          </Button>
          <Button size="xs" variant="ghost" onClick={() => onChange(zones.filter((_, j) => j !== k))} disabled={zones.length <= 1} title="删掉这个区域">
            －
          </Button>
        </span>
      }
    >
      {z && (
        <>
          <Row label="放哪几路">
            <Pick
              value={streamSel}
              options={[{ value: "all", label: "全部" }, ...STREAMS.map((s) => ({ value: s.id, label: `只有${s.name}` }))]}
              onChange={(v) => setZ({ streams: v === "all" ? [] : v.split(",") })}
            />
          </Row>
          <Row label="显示">
            <Pick value={z.show} options={SHOWS} onChange={(show) => setZ({ show })} />
          </Row>
          {z.show === "both" && (
            <Row label="原文译文摆法">
              <Pick value={z.arrange} options={ARRANGES} onChange={(arrange) => setZ({ arrange })} />
            </Row>
          )}
          <Row label="单位">
            <Pick value={z.unit} options={UNITS} onChange={(unit) => setZ({ unit })} />
          </Row>
          {z.unit === "cues" && (
            <Row label="最多几句">
              <Num value={z.max} min={1} max={20} onChange={(v) => setZ({ max: v })} />
            </Row>
          )}
          {z.unit === "roll" && (
            <Row label="固定几行">
              <Num value={z.lines} min={1} max={10} onChange={(v) => setZ({ lines: v })} />
            </Row>
          )}
          <Row label="位置">
            <Pick value={z.v} options={VS} onChange={(v) => setZ({ v })} className="w-20" />
            <Pick value={z.h} options={HS} onChange={(h) => setZ({ h })} className="w-20" />
          </Row>
          {z.v !== "middle" && (
            <Row label="离边距离（0 用上下边距）">
              <Num value={z.offset} onChange={(v) => setZ({ offset: v })} unit="px" />
            </Row>
          )}
          <Row label="宽度">
            <Num value={z.width} min={1} max={100} onChange={(v) => setZ({ width: v })} unit="%" />
          </Row>
          <Row label="字号倍数">
            <Num value={z.scale} step={0.05} min={0.2} onChange={(v) => setZ({ scale: v })} unit="倍" />
          </Row>
          {z.unit === "cues" && (
            <Row label="每句一个气泡">
              <Switch checked={z.bubbles} onCheckedChange={(bubbles) => setZ({ bubbles })} />
            </Row>
          )}
          <Row label="本区域吐字">
            <Pick
              value={z.pace?.mode ?? "inherit"}
              options={[{ value: "inherit", label: "跟随动态设置" }, ...PACES]}
              onChange={(mode) => setZ({ pace: mode === "inherit" ? null : { cps: 12, maxLag: 1500, delay: 0, ...(z.pace ?? {}), mode } })}
            />
          </Row>
          {z.pace && <PaceRows p={z.pace} onChange={(pace) => setZ({ pace })} />}
          <Row label="本区域新字出现">
            <Pick value={z.reveal || "inherit"} options={[{ value: "inherit", label: "跟随动态设置" }, ...REVEALS]} onChange={(r) => setZ({ reveal: r === "inherit" ? "" : r })} />
          </Row>
          {STREAMS.map((st) => (
            <div key={st.id} className="flex flex-col gap-1 border-t pt-1">
              <span className="text-xs font-medium text-muted-foreground">{st.name}</span>
              <Row label="句首标签">
                <Input className="h-8 w-24" value={z.labels?.[st.id] ?? ""} placeholder="无" onChange={(e) => setMap("labels", st.id, e.target.value)} />
              </Row>
              <Row label="文字染色">
                <Switch checked={!!z.tints?.[st.id]} onCheckedChange={(on) => setMap("tints", st.id, on ? "#9fd3ff" : undefined)} />
                {z.tints?.[st.id] && <Swatch color={z.tints[st.id]!} onColor={(c) => setMap("tints", st.id, c)} />}
              </Row>
              {z.bubbles && (
                <Row label="气泡靠边">
                  <Pick
                    value={z.sides?.[st.id] ?? "none"}
                    options={[
                      { value: "none", label: "铺满" },
                      { value: "left", label: "靠左" },
                      { value: "right", label: "靠右" },
                    ]}
                    onChange={(v) => setMap("sides", st.id, v === "none" ? undefined : v)}
                    className="w-20"
                  />
                </Row>
              )}
            </div>
          ))}
        </>
      )}
    </Section>
  );
}

function LookEditor({ s, set, onReset }: { s: Style; set: (p: Partial<Style>) => void; onReset: () => void }) {
  const text = (key: "translation" | "original", title: string) => {
    const t = s[key];
    const setT = (patch: Partial<Text>) => set({ [key]: { ...t, ...patch } });
    return (
      <div className="flex flex-col gap-1 border-t pt-1">
        <span className="text-xs font-medium text-muted-foreground">{title}</span>
        <Row label="字体">
          <Input className="h-8 w-44" value={t.fontFamily} onChange={(e) => setT({ fontFamily: e.target.value })} />
        </Row>
        <Row label="字号 / 字重">
          <Num value={t.fontSize} min={8} onChange={(v) => setT({ fontSize: v })} />
          <Choice className="h-8 w-20" value={t.weight} options={weights} onChange={(v) => setT({ weight: v })} />
        </Row>
        <Row label="颜色">
          <ColorOpacity color={t.color} opacity={t.opacity} onColor={(v) => setT({ color: v })} onOpacity={(v) => setT({ opacity: v })} />
        </Row>
      </div>
    );
  };
  return (
    <Section title="外观">
      {text("translation", "译文")}
      {text("original", "原文")}
      <div className="flex flex-col gap-1 border-t pt-1">
        <span className="text-xs font-medium text-muted-foreground">底板</span>
        <Row label="颜色">
          <ColorOpacity
            color={s.window.color}
            opacity={s.window.opacity}
            onColor={(v) => set({ window: { ...s.window, color: v } })}
            onOpacity={(v) => set({ window: { ...s.window, opacity: v } })}
          />
        </Row>
        <Row label="圆角 / 内边距">
          <Num value={s.window.radius} onChange={(v) => set({ window: { ...s.window, radius: v } })} />
          <Num value={s.window.padding} onChange={(v) => set({ window: { ...s.window, padding: v } })} unit="px" />
        </Row>
      </div>
      <div className="flex flex-col gap-1 border-t pt-1">
        <span className="text-xs font-medium text-muted-foreground">描边 / 阴影</span>
        <Row label="效果">
          <Pick
            value={s.edge.type}
            options={[
              { value: "none", label: "无" },
              { value: "outline", label: "描边" },
              { value: "dropShadow", label: "投影" },
            ]}
            onChange={(v) => set({ edge: { ...s.edge, type: v } })}
            className="w-28"
          />
        </Row>
        <Row label="颜色">
          <ColorOpacity
            color={s.edge.color}
            opacity={s.edge.opacity}
            onColor={(v) => set({ edge: { ...s.edge, color: v } })}
            onOpacity={(v) => set({ edge: { ...s.edge, opacity: v } })}
          />
        </Row>
        <Row label={s.edge.type === "outline" ? "粗细" : "大小"}>
          <Num value={s.edge.size} step={0.5} onChange={(v) => set({ edge: { ...s.edge, size: v } })} unit="px" />
        </Row>
      </div>
      <div className="flex flex-col gap-1 border-t pt-1">
        <span className="text-xs font-medium text-muted-foreground">其他</span>
        <Row label="左右 / 上下边距">
          <Num value={s.marginH} onChange={(v) => set({ marginH: v })} />
          <Num value={s.marginV} onChange={(v) => set({ marginV: v })} unit="px" />
        </Row>
        <Row label="行高">
          <Num value={s.lineHeight} step={0.05} min={0.8} onChange={(v) => set({ lineHeight: v })} unit="倍" />
        </Row>
        <Row label="强调色（发光、定稿闪亮）">
          <Swatch color={s.accent} onColor={(accent) => set({ accent })} />
        </Row>
        <Row label="整体不透明度">
          <Opacity value={s.opacity} onChange={(v) => set({ opacity: v })} />
        </Row>
      </div>
      <div className="flex justify-end pt-1">
        <Button size="sm" variant="outline" onClick={onReset}>
          全部恢复默认
        </Button>
      </div>
    </Section>
  );
}
