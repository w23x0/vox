import { useEffect, useLayoutEffect, useRef, useState } from "react";
import { Events } from "@wailsio/runtime";
import { VoxService } from "../bindings/github.com/w23x0/Vox/app";
import type { OverlayConfig } from "../bindings/github.com/w23x0/Vox/app";
import { Kind } from "../bindings/github.com/w23x0/Vox/app/pipeline/models";
import * as AppEvents from "../bindings/events";
import { CaptionScreen, useLiveCaptions } from "./caption";
import { asHeard } from "./remote";

// 悬浮字幕窗的页面。窗口本身透明、点穿、置顶、铺满屏幕（Go 侧用 layer-shell 设好），
// 这里只是共享显示引擎的一个承载方：从 Wails 事件拿设置和字幕快照，交给引擎去画。
// 路名就是流水线的 Kind（"listen" 听进来 / "speak" 说出去），样式里的区域、标签、染色都按它匹配。
export default function Overlay() {
  const [cfg, setCfg] = useState<OverlayConfig | null>(null);
  const style = cfg?.style?.version ? cfg.style : null; // 主窗口还没把设置推过来时什么都不画
  const { rec, now, push, drop } = useLiveCaptions(style);
  const includeSpeak = useRef(false);
  includeSpeak.current = !!cfg?.includeSpeak;
  const [height, setHeight] = useState(window.innerHeight);

  useEffect(() => {
    VoxService.OverlayConfig().then((c) => setCfg((cur) => cur ?? c));
    const offCfg = Events.On(AppEvents.Overlay, (ev) => setCfg(ev.data));
    const offCap = Events.On(AppEvents.Caption, (ev) => {
      const c = asHeard(ev.data);
      if (c.kind === Kind.Speak && !includeSpeak.current) return;
      // 别的机器推来的字跟「听懂别人」走同一路；译文前面带上说话人。
      const text = c.from && c.role === "target" ? `${c.from}：${c.text}` : c.text;
      push({ stream: c.kind, role: c.role, id: c.id, ref: c.ref, text, final: c.final });
    });
    const onResize = () => setHeight(window.innerHeight);
    window.addEventListener("resize", onResize);
    return () => {
      offCfg();
      offCap();
      window.removeEventListener("resize", onResize);
    };
  }, [push]);

  useEffect(() => {
    if (!cfg?.includeSpeak) drop(Kind.Speak);
  }, [cfg?.includeSpeak, drop]);

  useFrameStats(now);

  if (!style) return null;
  return <CaptionScreen style={style} rec={rec} now={now} height={height} />;
}

// 开发参数 -overlay-stats：统计每帧的间隔和脚本耗时（从这次渲染开始到提交完成），每 5 秒报给 Go 写日志。
// 没开时只多一次布尔判断。只量得到脚本侧；栅格化和合成在 WebKit 自己的线程里，要看进程 CPU。
function useFrameStats(now: number) {
  const on = useRef(false);
  const st = useRef({ start: 0, last: 0, gaps: [] as number[], render: [] as number[], begin: 0 });
  useEffect(() => {
    VoxService.OverlayStatsEnabled().then((v) => (on.current = v));
  }, []);
  st.current.begin = performance.now(); // 本次渲染开始
  useLayoutEffect(() => {
    if (!on.current) return;
    const s = st.current;
    const t = performance.now();
    s.render.push(t - s.begin);
    if (s.last && t - s.last < 1000) s.gaps.push(t - s.last); // 隔了 1 秒以上说明中间停过循环，不算一帧
    if (!s.start) s.start = t;
    s.last = t;
    if (t - s.start >= 5000) {
      const g = [...s.gaps].sort((a, b) => a - b);
      const avg = (a: number[]) => (a.length ? a.reduce((x, y) => x + y, 0) / a.length : 0);
      if (g.length)
        VoxService.ReportOverlayStats({
          seconds: (t - s.start) / 1000,
          frames: g.length,
          avgMs: avg(g),
          p95Ms: g[Math.floor(g.length * 0.95)] ?? 0,
          maxMs: g[g.length - 1] ?? 0,
          over33: g.filter((x) => x > 33.4).length,
          renderMs: avg(s.render),
          renderMx: Math.max(0, ...s.render),
        });
      s.start = t;
      s.gaps = [];
      s.render = [];
    }
  }, [now]);
}
