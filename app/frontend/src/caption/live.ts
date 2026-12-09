import { useCallback, useEffect, useRef, useState } from "react";
import { lingerMs } from "./CaptionScreen";
import type { Style } from "./style";
import { Timeline, type Recording } from "./timeline";

// 实时字幕：把收到的快照按到达时刻喂进时间线，用 requestAnimationFrame 推进 now。
// 画面和回放用同一个引擎（CaptionScreen），所以观看平台上看到的就是实时的样子。
// 没有新快照、动画也都放完之后停掉循环，不空转。

// CaptionInput 是一条字幕快照（不带时间：到达时刻由这里打上）。
export type CaptionInput = {
  stream: string; // 哪一路（比如 "listen" / "speak"）
  role: "source" | "target" | string; // 原文 / 译文
  id: string; // 同一句话的所有快照共享 ID
  ref?: string; // 译文所对应原文的 ID
  text: string; // 到目前为止的完整文本
  final: boolean;
  speaker?: string; // 说话人名字（可选）
};

const KEEP = 60; // 时间线最多保留最近多少句
const MIN_FRAME_MS = 1000 / 60 - 2; // 帧间隔下限；留 2ms 余量，60Hz 屏上 rAF 的抖动不会被误跳

export function useLiveCaptions(style: Style | null) {
  const t0 = useRef(performance.now());
  const tl = useRef(new Timeline(undefined, KEEP));
  const [rec, setRec] = useState<Recording>(() => tl.current.recording());
  const [now, setNow] = useState(0);
  const last = useRef(-Infinity); // 最后一条快照的时刻
  const raf = useRef(0);
  const linger = useRef(5000);
  linger.current = style ? lingerMs(style) : 5000;

  const drawn = useRef(-Infinity); // 上一次推进 now 的时刻

  const run = useCallback(() => {
    if (raf.current) return;
    const tick = () => {
      const t = performance.now() - t0.current;
      // 最多 60 帧：字幕不需要更高，高刷屏或 WebKit 不跟显示器同步时（沙盒里关掉合成模式实测 113 帧）只是白烧 CPU。
      if (t - drawn.current >= MIN_FRAME_MS) {
        drawn.current = t;
        setNow(t);
      }
      raf.current = t - last.current < linger.current ? requestAnimationFrame(tick) : 0;
    };
    raf.current = requestAnimationFrame(tick);
  }, []);

  const push = useCallback(
    (c: CaptionInput) => {
      const t = performance.now() - t0.current;
      last.current = t;
      tl.current.push({ t, stream: c.stream, id: c.id, role: c.role, ref: c.ref, text: c.text, final: c.final, speaker: c.speaker });
      setRec(tl.current.recording());
      run();
    },
    [run],
  );

  const drop = useCallback(
    (stream: string) => {
      tl.current.drop(stream);
      setRec(tl.current.recording());
      run();
    },
    [run],
  );

  // 样式变了（换预设、调参数）：重画一阵，让变化立刻可见。
  useEffect(() => {
    last.current = Math.max(last.current, performance.now() - t0.current - linger.current + 1000);
    run();
  }, [style, run]);

  useEffect(() => () => cancelAnimationFrame(raf.current), []);

  return { rec, now, push, drop };
}
