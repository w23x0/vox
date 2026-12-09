import { useEffect, useRef, useState } from "react";
import type { Style } from "./style";
import { useLiveCaptions } from "./live";
import type { Snapshot } from "./timeline";

// 字幕订阅：外壳的字幕总线（app/captionbus）推来的两种消息——显示设置和字幕快照。
// 悬浮窗（经 Wails 事件）和本机字幕页（经插件接口的 WebSocket）是同一份数据的两种接法，画面逻辑共用这里。

// Display 是显示设置：样式 + 外壳当前不显示的路。
export type Display = { style: Style; hidden?: string[] | null };

// Feed 是一种接法：订阅后不断回调，返回取消订阅的函数。
export type Feed = (onDisplay: (d: Display) => void, onCaption: (s: Snapshot) => void) => () => void;

// useCaptionFeed 接上一种 Feed，按显示设置过滤，交给实时显示引擎。还没拿到显示设置时 style 为 null（什么都不画）。
export function useCaptionFeed(feed: Feed) {
  const [display, setDisplay] = useState<Display | null>(null);
  const style = display?.style?.version ? display.style : null;
  const { rec, now, push, drop } = useLiveCaptions(style);
  const hidden = useRef<string[]>([]);

  useEffect(
    () =>
      feed(
        (d) => {
          const next = d.hidden ?? [];
          for (const s of next) if (!hidden.current.includes(s)) drop(s); // 新藏起来的路：已上屏的撤掉
          hidden.current = next;
          setDisplay(d);
        },
        (s) => {
          if (!hidden.current.includes(s.stream)) push(s);
        },
      ),
    [feed, push, drop],
  );
  return { style, rec, now };
}

// pluginFeed 经本机插件接口订阅（/v1/plugin/captions），断了每 2 秒重连。base 是网关地址（如 http://127.0.0.1:8080）。
export function pluginFeed(base: string, token: string): Feed {
  return (onDisplay, onCaption) => {
    let ws: WebSocket | null = null;
    let timer = 0;
    let closed = false;
    const connect = () => {
      const url = new URL("/v1/plugin/captions", base);
      url.protocol = url.protocol === "https:" ? "wss:" : "ws:";
      url.searchParams.set("token", token);
      ws = new WebSocket(url);
      ws.onmessage = (e) => {
        const m = JSON.parse(e.data);
        if (m.type === "display") onDisplay(m);
        else if (m.type === "caption") onCaption(m);
      };
      ws.onclose = () => {
        if (!closed) timer = window.setTimeout(connect, 2000);
      };
    };
    connect();
    return () => {
      closed = true;
      clearTimeout(timer);
      ws?.close();
    };
  };
}
