import { useEffect, useState } from "react";
import { Browser, Events } from "@wailsio/runtime";
import { VoxService } from "../bindings/github.com/w23x0/Vox/app";
import type { PluginsView, PluginView } from "../bindings/github.com/w23x0/Vox/app";
import type { Setting } from "../bindings/github.com/w23x0/Vox/app/pluginhost/models";
import * as AppEvents from "../bindings/events";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Card, CardAction, CardContent, CardDescription, CardHeader, CardTitle } from "@/components/ui/card";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { Switch } from "@/components/ui/switch";

// 「插件」设置页：装好的独立插件（随 App 附带的和自己装的），启用 / 停用、按清单填设置、看运行状态；
// 从本地文件夹或一个地址安装。插件的启停和崩溃状态由后端推（plugins 事件）。

const errMsg = (e: unknown) => (e instanceof Error ? e.message : String(e));

const stateText: Record<string, string> = { running: "运行中", stopped: "未运行", crashed: "已退出", broken: "启动不了" };

export default function PluginSettings() {
  const [view, setView] = useState<PluginsView | null>(null);
  const [error, setError] = useState("");
  const [source, setSource] = useState("");
  const [busy, setBusy] = useState(false);

  useEffect(() => {
    const off = Events.On(AppEvents.Plugins, (ev) => setView(ev.data));
    VoxService.Plugins().then(setView);
    return off;
  }, []);

  const run = (p: Promise<PluginsView>) => {
    setError("");
    setBusy(true);
    p.then(setView)
      .catch((e) => {
        setError(errMsg(e));
        VoxService.Plugins().then(setView);
      })
      .finally(() => setBusy(false));
  };

  return (
    <div className="flex flex-col gap-3 pb-2">
      <Card size="sm">
        <CardHeader>
          <CardTitle>插件</CardTitle>
          <CardDescription>
            对接别的软件（VRChat、Discord、OBS……）的都是插件。这里管的是独立运行的插件：Vox 负责启动、停止和设置；
            寄生在别的软件里的插件（比如 Discord 的 Vencord 插件、OBS 浏览器源）在那边装，自己连本机接口。
          </CardDescription>
        </CardHeader>
        {view?.apiError && <CardContent className="text-sm text-destructive">{view.apiError}（在「接口」页打开）</CardContent>}
        {error && <CardContent className="text-sm break-words text-destructive">{error}</CardContent>}
      </Card>

      {(view?.plugins ?? []).map((p) => (
        <PluginCard
          key={p.id}
          p={p}
          busy={busy}
          onEnabled={(on) => run(VoxService.SetPluginEnabled(p.id, on))}
          onSave={(values) => run(VoxService.SetPluginSettings(p.id, values))}
          onRestart={() => run(VoxService.RestartPlugin(p.id))}
          onRemove={() => run(VoxService.RemovePlugin(p.id))}
        />
      ))}
      {view && !view.plugins?.length && <p className="px-1 text-sm text-muted-foreground">还没有装任何插件。</p>}

      {(view?.problems ?? []).map((pr) => (
        <Card size="sm" key={pr.dir}>
          <CardHeader>
            <CardTitle className="text-sm">读不出来的插件</CardTitle>
            <CardDescription className="break-all">{pr.dir}</CardDescription>
          </CardHeader>
          <CardContent className="text-sm break-words text-destructive">{pr.error}</CardContent>
        </Card>
      ))}

      <Card size="sm">
        <CardHeader>
          <CardTitle className="text-sm">安装插件</CardTitle>
          <CardDescription>
            填插件文件夹的完整路径（根上要有 plugin.json），或一个 .zip / .tar.gz 的下载地址。同名插件会被替换成新版本。装到 {view?.userDir || "用户插件目录"}。
          </CardDescription>
        </CardHeader>
        <CardContent className="flex gap-2">
          <Input
            className="h-8 flex-1"
            value={source}
            placeholder="~/my-plugin 或 https://…/plugin.zip"
            onChange={(e) => setSource(e.target.value)}
            onKeyDown={(e) => e.key === "Enter" && source.trim() && run(VoxService.InstallPlugin(source))}
          />
          <Button size="sm" disabled={busy || !source.trim()} onClick={() => run(VoxService.InstallPlugin(source))}>
            安装
          </Button>
        </CardContent>
      </Card>
    </div>
  );
}

type Values = Record<string, unknown>;

function PluginCard(props: {
  p: PluginView;
  busy: boolean;
  onEnabled: (on: boolean) => void;
  onSave: (v: Values) => void;
  onRestart: () => void;
  onRemove: () => void;
}) {
  const { p, busy } = props;
  // 设置先在本地改，点「保存」才交给后端（插件在跑会被重启）。
  const [draft, setDraft] = useState<Values>({});
  const saved = (p.values ?? {}) as Values;
  useEffect(() => setDraft(saved), [JSON.stringify(saved)]);
  const dirty = JSON.stringify(draft) !== JSON.stringify(saved);
  const st = p.state;
  const bad = st.state === "crashed" || st.state === "broken";

  return (
    <Card size="sm">
      <CardHeader>
        <CardTitle className="flex flex-wrap items-center gap-2 text-sm">
          {p.name}
          <span className="font-normal text-muted-foreground">{p.version}</span>
          {p.bundled && <Badge variant="secondary">随 App 附带</Badge>}
          <Badge variant={bad ? "destructive" : st.state === "running" ? "default" : "outline"}>{stateText[st.state] ?? st.state}</Badge>
        </CardTitle>
        {p.description && <CardDescription>{p.description}</CardDescription>}
        <CardAction>
          <Label className="gap-2 text-sm font-normal">
            <Switch checked={p.enabled} disabled={busy} onCheckedChange={props.onEnabled} />
            启用
          </Label>
        </CardAction>
      </CardHeader>
      {(p.settings?.length ?? 0) > 0 && (
        <CardContent className="flex flex-col gap-2">
          {p.settings!.map((s) => (
            <SettingField key={s.key} s={s} value={draft[s.key]} onChange={(v) => setDraft({ ...draft, [s.key]: v })} />
          ))}
          <div className="flex gap-2">
            <Button size="sm" disabled={busy || !dirty} onClick={() => props.onSave(draft)}>
              保存{p.enabled ? "并重启插件" : ""}
            </Button>
            {dirty && (
              <Button size="sm" variant="ghost" onClick={() => setDraft(saved)}>
                撤销
              </Button>
            )}
          </div>
        </CardContent>
      )}
      {st.page && (
        <CardContent className="flex flex-col gap-2">
          {/* 插件自带的设置页（清单里的 page，插件进程在本机提供）：表单渲染不了的界面靠它。 */}
          <iframe src={st.page} title={`${p.name} 设置`} className="h-[28rem] w-full rounded border bg-background" />
          <div>
            <Button size="sm" variant="ghost" onClick={() => Browser.OpenURL(st.page!)}>
              在浏览器里打开
            </Button>
          </div>
        </CardContent>
      )}
      {(bad || (st.logs?.length ?? 0) > 0 || !p.bundled) && (
        <CardContent className="flex flex-col gap-2">
          {st.detail && <div className="text-sm text-destructive">{st.detail}</div>}
          {(st.logs?.length ?? 0) > 0 && (
            <details>
              <summary className="cursor-pointer text-xs text-muted-foreground">最近的输出</summary>
              <pre className="mt-1 max-h-40 overflow-auto rounded bg-muted p-2 text-xs whitespace-pre-wrap">{st.logs!.join("\n")}</pre>
            </details>
          )}
          <div className="flex gap-2">
            {bad && p.enabled && (
              <Button size="sm" variant="outline" disabled={busy} onClick={props.onRestart}>
                重新启动
              </Button>
            )}
            {!p.bundled && (
              <Button size="sm" variant="ghost" className="text-destructive" disabled={busy} onClick={props.onRemove}>
                卸载
              </Button>
            )}
          </div>
        </CardContent>
      )}
    </Card>
  );
}

// SettingField 按清单里的类型渲染一个设置项：文字 / 数字用输入框，开关用 Switch。
function SettingField({ s, value, onChange }: { s: Setting; value: unknown; onChange: (v: unknown) => void }) {
  if (s.type === "bool") {
    return (
      <div>
        <Label className="gap-2 text-sm font-normal">
          <Switch checked={!!value} onCheckedChange={onChange} />
          {s.label}
        </Label>
        {s.help && <div className="pl-10 text-xs text-muted-foreground">{s.help}</div>}
      </div>
    );
  }
  return (
    <div className="flex flex-col gap-1">
      <Label className="text-sm font-normal">{s.label}</Label>
      <Input
        className="h-8 max-w-72"
        type={s.type === "number" ? "number" : "text"}
        value={value === undefined || value === null ? "" : String(value)}
        onChange={(e) => {
          if (s.type !== "number") return onChange(e.target.value);
          const n = Number(e.target.value);
          onChange(e.target.value === "" || !Number.isFinite(n) ? 0 : n);
        }}
      />
      {s.help && <div className="text-xs text-muted-foreground">{s.help}</div>}
    </div>
  );
}
