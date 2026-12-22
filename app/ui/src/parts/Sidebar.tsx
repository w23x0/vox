import { HouseIcon, PauseIcon, PlayIcon, PlusIcon, SettingsIcon } from "lucide-react";
import type { ReactNode } from "react";
import type { Page } from "@/App";
import { Button } from "@/components/ui/button";
import { useAppState } from "@/framework/app-state";
import { useAction } from "@/lib/use-action";
import { cn } from "@/lib/utils";
import { Problem } from "@/parts/layout";
import type { PluginState, Workspace } from "@/types";

export function Sidebar({ page, go }: { page: Page; go: (page: Page) => void }) {
  const { workspace, connection } = useAppState();
  return (
    <nav className="flex w-64 shrink-0 flex-col border-r bg-sidebar text-sidebar-foreground">
      <div className="vox-drag vox-brand flex h-13 shrink-0 items-center px-4.5 font-semibold text-sm">Vox</div>
      <div className="flex min-h-0 flex-1 flex-col gap-0.5 overflow-y-auto px-2">
        <Entry active={page.name === "overview"} icon={<HouseIcon />} onClick={() => go({ name: "overview" })}>
          总览
        </Entry>
        <div className="mt-5 mb-1 flex h-7 items-center ps-2.5 pe-1 text-muted-foreground text-xs">
          <span className="flex-1">插件</span>
          <Button
            aria-label="添加插件"
            className={page.name === "add" ? "bg-sidebar-accent text-sidebar-accent-foreground" : undefined}
            size="icon-xs"
            title="添加插件"
            variant="ghost"
            onClick={() => go({ name: "add" })}
          >
            <PlusIcon />
          </Button>
        </div>
        {workspace?.plugins.map((item) => (
          <Entry
            key={item.manifest.id}
            active={page.name === "plugin" && page.id === item.manifest.id}
            dim={!item.enabled}
            icon={<Mark plugin={item} />}
            onClick={() => go({ name: "plugin", id: item.manifest.id })}
          >
            {item.manifest.name}
          </Entry>
        ))}
      </div>
      <div className="flex flex-col gap-0.5 p-2">
        {workspace && connection === "connected" ? <Sending workspace={workspace} /> : null}
        <Entry active={page.name === "settings"} icon={<SettingsIcon />} onClick={() => go({ name: "settings" })}>
          设置
        </Entry>
      </div>
    </nav>
  );
}

function Entry({
  active,
  dim,
  icon,
  children,
  onClick,
}: {
  active: boolean;
  dim?: boolean;
  icon: ReactNode;
  children: ReactNode;
  onClick: () => void;
}) {
  return (
    <button
      type="button"
      aria-current={active ? "page" : undefined}
      className={cn(
        "flex h-8 w-full shrink-0 cursor-pointer items-center gap-2.5 rounded-lg px-2.5 text-left text-sm outline-none ring-ring focus-visible:ring-2 focus-visible:ring-inset [&>svg]:size-4 [&>svg]:shrink-0",
        active
          ? "bg-sidebar-accent text-sidebar-accent-foreground"
          : "text-sidebar-foreground/75 hover:bg-sidebar-hover hover:text-sidebar-foreground",
        dim && !active && "text-muted-foreground/75",
      )}
      onClick={onClick}
    >
      {icon}
      <span className="min-w-0 flex-1 truncate">{children}</span>
    </button>
  );
}

// 插件开没开、有没有问题，占图标的位置。
function Mark({ plugin }: { plugin: PluginState }) {
  const bad = plugin.problem || plugin.requests.some((item) => item.problem);
  const [color, title] = !plugin.enabled
    ? ["border border-muted-foreground/50", "已停用"]
    : bad
      ? ["bg-destructive", "有问题"]
      : plugin.ready
        ? ["bg-success", "已启用"]
        : ["bg-warning", "启动中"];
  return (
    <span className="flex size-4 shrink-0 items-center justify-center">
      <span role="img" aria-label={title} title={title} className={cn("size-2 rounded-full", color)} />
    </span>
  );
}

// 暂停经 Vox 发给别人的内容。具体发给谁在总览里。
function Sending({ workspace }: { workspace: Workspace }) {
  const { callWorkspace } = useAppState();
  const { error, run } = useAction();
  const { paused } = workspace;
  return (
    <>
      <Problem className="px-2.5" text={error} />
      <Entry
        active={false}
        icon={paused ? <PlayIcon className="text-warning" /> : <PauseIcon />}
        onClick={() => void run(() => callWorkspace("pauseSending", { paused: !paused }))}
      >
        {paused ? <span className="text-warning-foreground">恢复发送</span> : "暂停发送"}
      </Entry>
    </>
  );
}
