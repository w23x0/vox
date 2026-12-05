import { useEffect, useRef, useState } from "react";
import { Events } from "@wailsio/runtime";
import { VoxService } from "../bindings/github.com/w23x0/Vox/app";
import type { OverlayConfig } from "../bindings/github.com/w23x0/Vox/app";
import { Kind } from "../bindings/github.com/w23x0/Vox/app/pipeline/models";
import * as AppEvents from "../bindings/events";
import { CaptionView, useCues } from "./caption";

// 悬浮字幕窗的页面。窗口本身透明、点穿、置顶、铺满屏幕（Go 侧用 layer-shell 设好），
// 这里只是共享字幕模块的一个承载方：从 Wails 事件拿设置和字幕快照，交给 caption 模块去画。
export default function Overlay() {
  const [cfg, setCfg] = useState<OverlayConfig | null>(null);
  const style = cfg?.style?.version ? cfg.style : null; // 主窗口还没把设置推过来时什么都不画
  const { cues, push, drop } = useCues(style);
  const includeSpeak = useRef(false);
  includeSpeak.current = !!cfg?.includeSpeak;

  useEffect(() => {
    VoxService.OverlayConfig().then((c) => setCfg((cur) => cur ?? c));
    const offCfg = Events.On(AppEvents.Overlay, (ev) => setCfg(ev.data));
    const offCap = Events.On(AppEvents.Caption, (ev) => {
      const c = ev.data;
      if (c.kind === Kind.Speak && !includeSpeak.current) return;
      push({ stream: c.kind, role: c.role, id: c.id, ref: c.ref, text: c.text, final: c.final });
    });
    return () => {
      offCfg();
      offCap();
    };
  }, [push]);

  useEffect(() => {
    if (!cfg?.includeSpeak) drop(Kind.Speak);
  }, [cfg?.includeSpeak, drop]);

  if (!style) return null;
  // 「说出去」的条目加来源标签，和听进来的区分开。
  return <CaptionView style={style} cues={cues} label={(c) => (c.stream === Kind.Speak ? "我：" : undefined)} />;
}
