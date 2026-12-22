import { useState } from "react";
import { Button } from "@/components/ui/button";
import { AppStateProvider, useAppState } from "@/framework/app-state";
import { ThemeProvider } from "@/framework/theme";
import { useAction } from "@/lib/use-action";
import { AddPlugin } from "@/pages/AddPlugin";
import { Overview } from "@/pages/Overview";
import { PluginPage } from "@/pages/PluginPage";
import { Settings } from "@/pages/Settings";
import { Problem } from "@/parts/Problem";
import type { PluginState, Workspace } from "@/types";

export type Page = { name: "overview" } | { name: "plugin"; id: string } | { name: "add" } | { name: "settings" };

export function App() {
  return (
    <ThemeProvider>
      <AppStateProvider>
        <Shell />
      </AppStateProvider>
    </ThemeProvider>
  );
}

// 左边是入口（总览、每个插件、设置），顶上始终能看到并暂停对外发送，右边是选中的那一页。
function Shell() {
  const { workspace, connection, connectionMessage, workspaceError } = useAppState();
  const [page, go] = useState<Page>({ name: "overview" });
  const plugin = page.name === "plugin" ? workspace?.plugins.find((item) => item.manifest.id === page.id) : undefined;
  // 插件被移除后没有页面可看，回到总览。
  const shown = page.name === "plugin" && !plugin ? "overview" : page.name;
  const offline = connection !== "connected";
  return (
    <div className="flex h-full flex-col">
      <header className="vox-drag vox-titlebar flex h-12 shrink-0 items-center gap-4 border-b">
        <span className="w-56 px-4 font-medium">Vox</span>
        {workspace && !offline ? <Sending workspace={workspace} /> : null}
      </header>
      <div className="flex min-h-0 flex-1">
        <nav className="flex w-56 shrink-0 flex-col gap-1 border-r p-2">
          <Entry active={shown === "overview"} onClick={() => go({ name: "overview" })} label="总览" />
          <div className="my-1 flex min-h-0 flex-1 flex-col gap-1 overflow-auto border-y py-2">
            {workspace?.plugins.map((item) => (
              <Entry
                key={item.manifest.id}
                active={plugin === item}
                onClick={() => go({ name: "plugin", id: item.manifest.id })}
                label={item.manifest.name}
                note={pluginNote(item)}
              />
            ))}
            <Entry active={shown === "add"} onClick={() => go({ name: "add" })} label="添加插件" />
          </div>
          <Entry active={shown === "settings"} onClick={() => go({ name: "settings" })} label="设置" />
        </nav>
        <main className="flex min-w-0 flex-1 flex-col gap-4 overflow-auto p-6">
          {offline ? (
            <Problem text={connection === "connecting" ? "" : connectionMessage || "Vox 后台没有在运行"} />
          ) : (
            <>
              {workspace?.problem || !workspace ? <Problem text={workspace?.problem || workspaceError} /> : null}
              {shown === "overview" ? <Overview go={go} /> : null}
              {plugin ? <PluginPage key={plugin.manifest.id} plugin={plugin} go={go} /> : null}
              {shown === "add" ? <AddPlugin go={go} /> : null}
              {shown === "settings" ? <Settings /> : null}
            </>
          )}
        </main>
      </div>
    </div>
  );
}

function pluginNote(plugin: PluginState): string {
  if (!plugin.enabled) return "关";
  if (plugin.problem || plugin.requests.some((item) => item.problem)) return "有问题";
  return plugin.ready ? "开" : "启动中";
}

function Entry({ label, note, active, onClick }: { label: string; note?: string; active: boolean; onClick: () => void }) {
  return (
    <Button
      className="w-full justify-start"
      variant={active ? "secondary" : "ghost"}
      aria-current={active ? "page" : undefined}
      onClick={onClick}
    >
      <span className="flex-1 truncate text-left">{label}</span>
      {note ? <span className="text-muted-foreground text-xs">{note}</span> : null}
    </Button>
  );
}

function Sending({ workspace }: { workspace: Workspace }) {
  const { callWorkspace } = useAppState();
  const { busy, error, run } = useAction();
  const targets = workspace.plugins.flatMap((plugin) =>
    plugin.requests
      .filter((item) => item.port.scope !== "local" && item.stream > 0)
      .map((item) => `${plugin.manifest.name}（${item.target || item.port.name}）`),
  );
  const text = workspace.paused
    ? "已暂停，内容不会经 Vox 发出去"
    : targets.length > 0
      ? `正在发到 ${targets.join("、")}`
      : "现在没有内容发出去";
  return (
    <div className="flex min-w-0 flex-1 items-center gap-3 pr-4 pl-2 text-sm">
      <span className="min-w-0 flex-1 truncate" title="插件自己联网发送的内容不受这里控制">
        {error || text}
      </span>
      <Button
        className="vox-no-drag"
        size="sm"
        variant={workspace.paused ? "default" : "outline"}
        disabled={busy}
        onClick={() => void run(() => callWorkspace("pauseSending", { paused: !workspace.paused }))}
      >
        {workspace.paused ? "恢复发送" : "暂停发送"}
      </Button>
    </div>
  );
}
