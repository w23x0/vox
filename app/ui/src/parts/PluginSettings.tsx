import { Button } from "@/components/ui/button";
import { useAppState } from "@/framework/app-state";
import { useAction } from "@/lib/use-action";
import { Problem, Row, Section } from "@/parts/layout";
import { LanguagePick, Pick } from "@/parts/Pick";
import { TextSetting } from "@/parts/TextSetting";
import type { PluginState, Setting, State } from "@/types";

// 模型用不了时，旁边给一个去设置里处理的按钮；缺密钥一看按钮就懂，其他原因才写出来。
function modelTrouble(state: State | null, model: string): { button: string; reason: string } | null {
  if (!state) return null;
  const channel = state.channels.list.find((item) => item.models.some((m) => m.id === model));
  if (!channel) return { button: "去添加", reason: "还没有渠道配了这个模型" };
  const reason = state.models.find((item) => item.model === model)?.unavailable;
  if (!reason) return null;
  return channel.key ? { button: "去设置", reason } : { button: "填密钥", reason: "" };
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
      <Section title="选项">
        {settings.map((item) => {
          const model = item.kind === "model" ? (plugin.settings[item.id] ?? "") : "";
          const trouble = model ? modelTrouble(state, model) : null;
          return (
            <Row key={item.id} title={item.label} note={item.hint} below={<Problem text={trouble?.reason} />}>
              {trouble ? (
                <Button variant="outline" onClick={() => openModel(model)}>
                  {trouble.button}
                </Button>
              ) : null}
              {control(item)}
            </Row>
          );
        })}
      </Section>
      <Problem className="px-4" text={error} />
    </div>
  );
}
