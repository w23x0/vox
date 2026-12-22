import { useEffect, useRef, useState } from "react";
import { errorMessage, useAppState } from "@/framework/app-state";
import { SandboxFrame } from "@/framework/SandboxFrame";
import { Samples } from "@/views/Feed";
import type { ViewBundle, ViewData, ViewInfo, ViewSpec } from "@/types";

/** 插件自己的一页，占满右边。没有自带页面的，把它给的数据和接入的内容照样显示。 */
export function PluginPage({ spec, view }: { spec: ViewSpec; view: ViewInfo }) {
  const { viewBundle, viewData, viewEvent } = useAppState();
  const ref = useRef({ id: view.id, instance: view.instance, view: view.view }).current;
  const [bundle, setBundle] = useState<ViewBundle | null>(null);
  const [data, setData] = useState<ViewData | null>(null);
  const [error, setError] = useState("");

  useEffect(() => {
    if (!spec.html) return;
    let active = true;
    viewBundle(ref).then(
      (b) => active && setBundle(b),
      (err) => active && setError(errorMessage(err)),
    );
    return () => {
      active = false;
    };
  }, [ref, spec.html, viewBundle]);

  useEffect(() => {
    let active = true;
    viewData(ref).then(
      (d) => active && setData((old) => (old && old.revision > d.revision ? old : d)),
      // 刚停用或重启时取不到，外面会跟着换掉这一页。
      () => undefined,
    );
    return () => {
      active = false;
    };
  }, [ref, view.revision, viewData]);

  return (
    <div className="flex min-h-0 flex-1 flex-col">
      {error ? <p className="wrap-anywhere shrink-0 border-b px-4 py-2 text-destructive-foreground text-sm">{error}</p> : null}
      {spec.html ? (
        bundle ? (
          <SandboxFrame
            bundle={bundle}
            data={data}
            onError={setError}
            onSend={(value) => viewEvent(ref, value)}
            refKey={`${ref.id}/${ref.instance}/${ref.view}`}
          />
        ) : null
      ) : data ? (
        <div className="min-h-0 flex-1 overflow-y-auto">
          <div className="mx-auto flex w-full max-w-3xl flex-col gap-8 px-6 py-6">
            {data.value === null ? null : (
              <pre className="wrap-anywhere whitespace-pre-wrap text-sm">
                {typeof data.value === "string" ? data.value : JSON.stringify(data.value, null, 2)}
              </pre>
            )}
            {data.streams.map((s) => (
              <Samples key={s.id} stream={s} />
            ))}
          </div>
        </div>
      ) : null}
    </div>
  );
}
