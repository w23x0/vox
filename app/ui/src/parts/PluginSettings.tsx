import { useAppState } from "@/framework/app-state";
import { useAction } from "@/lib/use-action";
import { Problem, Row, Section } from "@/parts/layout";
import { LanguagePick, Pick } from "@/parts/Pick";
import { TextSetting } from "@/parts/TextSetting";
import type { PluginState, Setting, State } from "@/types";

function modelProblem(state: State | null, model: string): string {
  if (!state || !model) return "";
  const found = state.models.find((item) => item.model === model);
  if (!found) return "还没有渠道配了这个模型";
  return found.unavailable ?? "";
}

// 插件在清单里声明的选项，由 Vox 画出来，改了就生效。
export function PluginSettings({ plugin, openModel }: { plugin: PluginState; openModel: (model: string) => void }) {
  const { state, callWorkspace } = useAppState();
  const { busy, error, run } = useAction();
  const settings = plugin.manifest.settings ?? [];
  if (settings.length === 0) return null;

  const control = (item: Setting) => {
    const value = plugin.settings[item.id] ?? "";
    const save = (next: string) =>
      void run(() =>
        callWorkspace("configurePlugin", {
          id: plugin.manifest.id,
          settings: { ...Object.fromEntries(settings.map((s) => [s.id, plugin.settings[s.id] ?? ""])), [item.id]: next },
        }),
      );
    if (item.kind === "language") return <LanguagePick label={item.label} value={value} disabled={busy} onChange={save} />;
    if (item.kind === "model") {
      const options = (item.models ?? []).map((id) => ({
        value: id,
        label: state?.models.find((model) => model.model === id)?.title || id,
      }));
      return <Pick label={item.label} value={value} options={options} disabled={busy} onChange={save} />;
    }
    return <TextSetting label={item.label} value={value} disabled={busy} onSave={save} />;
  };

  return (
    <div className="flex flex-col gap-2">
      <Section title="选项" note={plugin.running ? "改动后插件会重启，来源要重新选。" : undefined}>
        {settings.map((item) => {
          const model = item.kind === "model" ? (plugin.settings[item.id] ?? "") : "";
          return (
            <Row
              key={item.id}
              title={item.label}
              note={item.hint}
              below={<Problem text={modelProblem(state, model)} action="去配置" onAction={() => openModel(model)} />}
            >
              {control(item)}
            </Row>
          );
        })}
      </Section>
      <Problem className="px-4" text={error} />
    </div>
  );
}
