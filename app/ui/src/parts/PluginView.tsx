import { useEffect, useRef, useState } from "react";
import { Switch } from "@/components/ui/switch";
import { errorMessage, useAppState } from "@/framework/app-state";
import { SandboxFrame } from "@/framework/SandboxFrame";
import { kindName } from "@/lib/names";
import { useAction } from "@/lib/use-action";
import { Problem } from "@/parts/Problem";
import type { ViewBundle, ViewData, ViewInfo, ViewSpec } from "@/types";

// 插件的一页：自带网页就装进沙盒，没有就把它提交的数据列出来。
export function PluginView({ spec, info }: { spec: ViewSpec; info: ViewInfo }) {
  const { viewBundle, viewData, viewEvent, viewSource, workspace } = useAppState();
  const { busy, error, run } = useAction();
  const [bundle, setBundle] = useState<ViewBundle | null>(null);
  const [data, setData] = useState<ViewData | null>(null);
  const [problem, setProblem] = useState("");
  const wanted = useRef(0);
  const loading = useRef(false);
  const alive = useRef(true);
  const ref = { id: info.id, instance: info.instance, view: info.view };

  useEffect(() => {
    alive.current = true;
    if (spec.html) {
      viewBundle(ref).then(
        (value) => alive.current && setBundle(value),
        (err) => alive.current && setProblem(errorMessage(err)),
      );
    }
    return () => {
      alive.current = false;
    };
    // 调用方用 key 区分插件实例和页面，换了就重新装载。
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, []);

  // 更新很密时不排队：读完一次再看有没有更新的版本。
  useEffect(() => {
    wanted.current = info.revision;
    if (loading.current) return;
    loading.current = true;
    void (async () => {
      try {
        let got = -1;
        while (alive.current && got < wanted.current) {
          const target = wanted.current;
          const value = await viewData(ref);
          got = Math.max(target, value.revision);
          if (alive.current) setData(value);
        }
      } catch (err) {
        if (alive.current) setProblem(errorMessage(err));
      } finally {
        loading.current = false;
      }
    })();
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [info.revision]);

  const accepts = spec.accepts ?? [];
  const streams = (workspace?.streams ?? []).filter((item) => accepts.includes(item.kind));
  return (
    <div className="flex min-h-0 flex-1 flex-col gap-3">
      <Problem text={problem || error} />
      {accepts.length > 0 && workspace ? (
        <div className="flex flex-wrap items-center gap-4 text-sm">
          <span className="text-muted-foreground">这一页显示：</span>
          {streams.length === 0 ? <span>现在没有可以接入的内容</span> : null}
          {streams.map((item) => (
            <label key={item.id} className="flex items-center gap-2">
              <Switch
                checked={info.streams.includes(item.id)}
                disabled={busy}
                onCheckedChange={(on) => void run(() => viewSource(ref, item.id, on))}
              />
              {[item.name, item.speaker].filter(Boolean).join(" · ")}（
              {kindName(item.kind)}）
            </label>
          ))}
        </div>
      ) : null}
      {spec.html ? (
        bundle ? (
          <div className="flex min-h-0 flex-1 overflow-hidden rounded-lg border">
            <SandboxFrame
              bundle={bundle}
              data={data}
              refKey={`${info.id}/${info.instance}/${info.view}`}
              onSend={(value) => viewEvent(ref, value)}
              onError={setProblem}
            />
          </div>
        ) : null
      ) : (
        <DataList data={data} />
      )}
    </div>
  );
}

function sampleText(value: unknown): string {
  if (typeof value === "string") return value;
  const text = (value as { text?: unknown } | null)?.text;
  return typeof text === "string" ? text : JSON.stringify(value);
}

function DataList({ data }: { data: ViewData | null }) {
  if (!data) return null;
  const samples = data.streams
    .flatMap((stream) =>
      stream.samples.map((sample) => ({
        order: sample.order,
        text: stream.kind === "voice" || stream.kind === "image" ? `[${kindName(stream.kind)}]` : sampleText(sample.value),
        speaker: stream.speaker,
      })),
    )
    .sort((a, b) => a.order - b.order);
  return (
    <div className="min-h-0 flex-1 overflow-auto text-sm">
      {data.value != null ? <pre className="whitespace-pre-wrap">{JSON.stringify(data.value, null, 2)}</pre> : null}
      {samples.map((item) => (
        <p key={item.order}>
          {item.speaker ? `${item.speaker}：` : ""}
          {item.text}
        </p>
      ))}
    </div>
  );
}
