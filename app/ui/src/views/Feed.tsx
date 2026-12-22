import { useEffect, useState } from "react";
import { useAppState } from "@/framework/app-state";
import { cn } from "@/lib/utils";
import type { ViewStream } from "@/types";

/** 没有页面的插件正在收到什么。回来看一眼对不对，看的就是这个。 */
export function Feed({ id, port, stream }: { id: string; port: string; stream: number }) {
  const { routeData } = useAppState();
  const [data, setData] = useState<ViewStream | null>(null);

  useEffect(() => {
    setData(null);
    if (!stream) return;
    let active = true;
    let timer = 0;
    // 正文不随状态广播，只在看着的时候取。
    const load = async () => {
      const next = await routeData(id, port).catch(() => null);
      if (!active) return;
      setData(next);
      timer = window.setTimeout(load, 400);
    };
    void load();
    return () => {
      active = false;
      clearTimeout(timer);
    };
  }, [id, port, stream, routeData]);

  return data ? <Samples stream={data} /> : null;
}

type Line = { role?: string; id?: string; text?: string; speaker?: string; final?: boolean };

export function Samples({ stream }: { stream: ViewStream }) {
  if (!stream.samples.length) return null;
  return (
    <div className="flex flex-col gap-2 text-sm leading-relaxed">
      {stream.samples.map(({ order, value }, i) => {
        if (stream.kind === "image" && typeof value === "string") {
          return <img alt="" className="max-h-96 max-w-full self-start rounded-lg border" key={order} src={`data:image/png;base64,${value}`} />;
        }
        if (stream.kind === "captions" && value && typeof value === "object") {
          const line = value as Line;
          return (
            <p className={cn("wrap-anywhere", !line.final && "text-muted-foreground")} key={`${line.role}/${line.id}/${i}`}>
              {line.speaker ? <span className="me-3 text-muted-foreground">{line.speaker}</span> : null}
              {line.text}
            </p>
          );
        }
        // 声音没有可看的，来源本身已经写在上面。
        return typeof value === "string" && stream.kind === "text" ? (
          <p className="wrap-anywhere" key={order}>
            {value}
          </p>
        ) : null;
      })}
    </div>
  );
}
