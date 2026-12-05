import type { ReactNode } from "react";
import { VoxService } from "../bindings/github.com/w23x0/Vox/app";
import type { OverlayConfig, OverlaySupport } from "../bindings/github.com/w23x0/Vox/app";
import type { Style, Text } from "./caption";
import { Button } from "@/components/ui/button";
import { Card, CardAction, CardContent, CardDescription, CardHeader, CardTitle } from "@/components/ui/card";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { Slider } from "@/components/ui/slider";
import { Switch } from "@/components/ui/switch";
import { Choice } from "@/components/choice";
import { cn } from "@/lib/utils";

// 悬浮字幕设置页：开关、内容过滤，以及把字幕样式（captionstyle.Style）的字段逐个做成控件。
// 不做预设主题；改动经 Go 校正后实时推给悬浮窗。

type Props = {
  support: OverlaySupport | null;
  cfg: OverlayConfig | null;
  error: string;
  change: (c: OverlayConfig) => void;
};

export default function OverlaySettings({ support, cfg, error, change }: Props) {
  const off = !support?.supported;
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
      {cfg && !off && (
        <StyleEditor
          style={cfg.style}
          onChange={(style) => change({ ...cfg, style })}
          onReset={() => VoxService.DefaultCaptionStyle().then((style) => change({ ...cfg, style }))}
        />
      )}
    </div>
  );
}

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

// 颜色 + 不透明度（样式数据里两者分开存）。
function ColorOpacity({ color, opacity, onColor, onOpacity }: { color: string; opacity: number; onColor: (v: string) => void; onOpacity: (v: number) => void }) {
  return (
    <>
      {/* 原生取色器外观在各 WebView 里不一致：画一个色块，把原生控件透明地盖在上面 */}
      <label className="relative size-8 cursor-pointer rounded-md border shadow-xs" style={{ background: color }}>
        <input type="color" value={color} onChange={(e) => onColor(e.target.value)} className="absolute inset-0 size-full cursor-pointer opacity-0" />
      </label>
      <Opacity value={opacity} onChange={onOpacity} />
    </>
  );
}

function Section({ title, children }: { title: string; children: ReactNode }) {
  return (
    <Card size="sm">
      <CardHeader>
        <CardTitle className="text-sm">{title}</CardTitle>
      </CardHeader>
      <CardContent className="flex flex-col gap-1">{children}</CardContent>
    </Card>
  );
}

const weights = [300, 400, 500, 600, 700, 800, 900].map((w) => ({ value: w, label: String(w) }));
// ASS 九宫格，按小键盘布局排：第一行 7 8 9，最后一行 1 2 3。
const grid = [7, 8, 9, 4, 5, 6, 1, 2, 3];

function StyleEditor({ style: s, onChange, onReset }: { style: Style; onChange: (s: Style) => void; onReset: () => void }) {
  const set = (patch: Partial<Style>) => onChange({ ...s, ...patch });
  const text = (key: "translation" | "original", title: string) => {
    const t = s[key];
    const setT = (patch: Partial<Text>) => set({ [key]: { ...t, ...patch } });
    return (
      <Section title={title}>
        <Row label="字体">
          <Input className="h-8 w-44" value={t.fontFamily} onChange={(e) => setT({ fontFamily: e.target.value })} />
        </Row>
        <Row label="字号">
          <Num value={t.fontSize} min={8} onChange={(v) => setT({ fontSize: v })} unit="px" />
        </Row>
        <Row label="字重">
          <Choice className="h-8 w-28" value={t.weight} options={weights} onChange={(v) => setT({ weight: v })} />
        </Row>
        <Row label="颜色">
          <ColorOpacity color={t.color} opacity={t.opacity} onColor={(v) => setT({ color: v })} onOpacity={(v) => setT({ opacity: v })} />
        </Row>
      </Section>
    );
  };

  return (
    <div className="grid grid-cols-1 gap-3 md:grid-cols-2 xl:grid-cols-3">
      <Section title="排版">
        <Row label="位置">
          <div className="grid grid-cols-3 gap-1">
            {grid.map((a) => (
              <Button
                key={a}
                size="icon-xs"
                variant={s.alignment === a ? "default" : "outline"}
                onClick={() => set({ alignment: a })}
                title={`九宫格 ${a}`}
              >
                <span className="size-1.5 rounded-full bg-current" />
              </Button>
            ))}
          </div>
        </Row>
        <Row label="左右边距">
          <Num value={s.marginH} onChange={(v) => set({ marginH: v })} unit="px" />
        </Row>
        <Row label="上下边距">
          <Num value={s.marginV} onChange={(v) => set({ marginV: v })} unit="px" />
        </Row>
        <Row label="最大宽度">
          <Num value={s.maxWidth} min={1} max={100} onChange={(v) => set({ maxWidth: v })} unit="%" />
        </Row>
        <Row label="最多显示条数">
          <Num value={s.maxCues} min={1} max={20} onChange={(v) => set({ maxCues: v })} />
        </Row>
        <Row label="行高">
          <Num value={s.lineHeight} step={0.05} min={0.8} onChange={(v) => set({ lineHeight: v })} unit="倍" />
        </Row>
        <Row label="显示原文">
          <Switch checked={s.showOriginal} onCheckedChange={(v) => set({ showOriginal: v })} />
        </Row>
      </Section>
      {text("translation", "译文")}
      {text("original", "原文")}
      <Section title="底板">
        <Row label="颜色">
          <ColorOpacity
            color={s.window.color}
            opacity={s.window.opacity}
            onColor={(v) => set({ window: { ...s.window, color: v } })}
            onOpacity={(v) => set({ window: { ...s.window, opacity: v } })}
          />
        </Row>
        <Row label="圆角">
          <Num value={s.window.radius} onChange={(v) => set({ window: { ...s.window, radius: v } })} unit="px" />
        </Row>
        <Row label="内边距">
          <Num value={s.window.padding} onChange={(v) => set({ window: { ...s.window, padding: v } })} unit="px" />
        </Row>
      </Section>
      <Section title="描边 / 阴影">
        <Row label="效果">
          <Choice
            className="h-8 w-28"
            value={s.edge.type}
            options={[
              { value: "none", label: "无" },
              { value: "outline", label: "描边" },
              { value: "dropShadow", label: "投影" },
            ]}
            onChange={(v) => set({ edge: { ...s.edge, type: v } })}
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
      </Section>
      <Section title="动态">
        <Row label="淡入">
          <Num value={s.fadeIn} step={50} onChange={(v) => set({ fadeIn: v })} unit="ms" />
        </Row>
        <Row label="淡出">
          <Num value={s.fadeOut} step={50} onChange={(v) => set({ fadeOut: v })} unit="ms" />
        </Row>
        <Row label="文字增长时">
          <Choice
            className="h-8 w-28"
            value={s.incremental}
            options={[
              { value: "replace", label: "直接替换" },
              { value: "smooth", label: "平滑" },
            ]}
            onChange={(v) => set({ incremental: v })}
          />
        </Row>
        <Row label="结束后隐藏（0 不隐藏）">
          <Num value={s.hideAfter} onChange={(v) => set({ hideAfter: v })} unit="秒" />
        </Row>
        <Row label="整体不透明度">
          <Opacity value={s.opacity} onChange={(v) => set({ opacity: v })} />
        </Row>
        <div className="flex justify-end pt-1">
          <Button size="sm" variant="outline" onClick={onReset}>
            恢复默认样式
          </Button>
        </div>
      </Section>
    </div>
  );
}
