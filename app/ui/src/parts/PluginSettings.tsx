import { useState } from "react";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { useAppState } from "@/framework/app-state";
import { useAction } from "@/lib/use-action";
import { LanguagePick } from "@/parts/LanguagePick";
import { Pick } from "@/parts/Pick";
import { Problem } from "@/parts/Problem";
import type { PluginState, Setting, State } from "@/types";

function modelProblem(state: State | null, model: string): string {
  if (!state || !model) return "";
  const found = state.models.find((item) => item.model === model);
  if (!found) return `还没有渠道配了 ${model}`;
  return found.unavailable ? `${model} 现在用不了：${found.unavailable}` : "";
}

// 插件在清单里声明的选项，由 Vox 画出来。
export function PluginSettings({ plugin, openSettings }: { plugin: PluginState; openSettings: () => void }) {
  const { state, callWorkspace } = useAppState();
  const { busy, error, run } = useAction();
  const [draft, setDraft] = useState<Record<string, string>>({});
  const settings = plugin.manifest.settings ?? [];
  if (settings.length === 0) return <p className="text-muted-foreground text-sm">这个插件没有选项。</p>;

  const valueOf = (item: Setting) => draft[item.id] ?? plugin.settings[item.id] ?? "";
  const changed = settings.some((item) => valueOf(item) !== (plugin.settings[item.id] ?? ""));
  const change = (id: string, value: string) => setDraft((old) => ({ ...old, [id]: value }));
  const save = () =>
    void run(async () => {
      const values = Object.fromEntries(settings.map((item) => [item.id, valueOf(item)]));
      await callWorkspace("configurePlugin", { id: plugin.manifest.id, settings: values });
      setDraft({});
    });

  const field = (item: Setting) => {
    const value = valueOf(item);
    if (item.kind === "language") {
      return <LanguagePick label={item.label} value={value} disabled={busy} onChange={(next) => change(item.id, next)} />;
    }
    if (item.kind === "model") {
      const options = (item.models ?? []).map((id) => ({
        value: id,
        label: state?.models.find((model) => model.model === id)?.title || id,
      }));
      return (
        <Pick label={item.label} value={value} options={options} disabled={busy} onChange={(next) => change(item.id, next)} />
      );
    }
    return (
      <Input
        aria-label={item.label}
        value={value}
        disabled={busy}
        onChange={(event) => change(item.id, event.currentTarget.value)}
      />
    );
  };

  return (
    <div className="flex max-w-xl flex-col gap-4">
      {settings.map((item) => (
        <div key={item.id} className="flex flex-col gap-1.5">
          <span className="text-sm">{item.label}</span>
          {field(item)}
          {item.hint ? <span className="text-muted-foreground text-xs">{item.hint}</span> : null}
          {item.kind === "model" ? (
            <Problem
              text={modelProblem(state, valueOf(item))}
              action={
                <Button size="xs" variant="outline" onClick={openSettings}>
                  去配置
                </Button>
              }
            />
          ) : null}
        </div>
      ))}
      <Problem text={error} />
      <div className="flex items-center gap-3">
        <Button disabled={!changed || busy} onClick={save}>
          保存
        </Button>
        {changed && plugin.running ? (
          <span className="text-muted-foreground text-sm">保存后插件会重启，来源要重新选</span>
        ) : null}
      </div>
    </div>
  );
}
