import { useEffect, useLayoutEffect, useRef, useState } from "react";
import { Events } from "@wailsio/runtime";
import { VoxService } from "../bindings/github.com/w23x0/Vox/app";
import * as AppEvents from "../bindings/events";
import { CaptionScreen, useCaptionFeed, type Display, type Feed } from "./caption";

// 悬浮字幕窗的页面。窗口本身透明、点穿、置顶、铺满屏幕（Go 侧用 layer-shell 设好），
// 这里只是共享显示引擎的一个承载方：和本机字幕页、插件读同一份字幕和显示设置（外壳的字幕总线 app/captionbus），
// 只是经 Wails 事件接过来，不依赖本机接口开没开。样式里的区域、标签、染色按路名（stream）匹配。
const wailsFeed: Feed = (onDisplay, onCaption) => {
  let got = false;
  const offDisplay = Events.On(AppEvents.Display, (ev) => {
    got = true;
    onDisplay(ev.data as unknown as Display);
  });
  VoxService.CaptionDisplay().then((d) => {
    if (!got) onDisplay(d as unknown as Display);
  });
  const offCap = Events.On(AppEvents.Caption, (ev) => onCaption(ev.data));
  return () => {
    offDisplay();
    offCap();
  };
};

export default function Overlay() {
  const { style, rec, now } = useCaptionFeed(wailsFeed);
  const [height, setHeight] = useState(window.innerHeight);

  useEffect(() => {
    const onResize = () => setHeight(window.innerHeight);
    window.addEventListener("resize", onResize);
    return () => window.removeEventListener("resize", onResize);
  }, []);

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
