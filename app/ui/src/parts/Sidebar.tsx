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
            icon={<Monogram name={item.manifest.name} />}
            mark={<Mark plugin={item} />}
            onClick={() => go({ name: "plugin", id: item.manifest.id })}
          >
            {item.manifest.name}
          </Entry>
        ))}
      </div>
      <div className="flex flex-col gap-1 p-2">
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
  mark,
  children,
  onClick,
}: {
  active: boolean;
  dim?: boolean;
  icon: ReactNode;
  mark?: ReactNode;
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
      {mark}
    </button>
  );
}

function Monogram({ name }: { name: string }) {
  return (
    <span
      aria-hidden
      className="-mx-0.5 flex size-5 shrink-0 items-center justify-center rounded-md bg-foreground/8 text-[0.6875rem] leading-none"
    >
      {[...name][0]?.toUpperCase()}
    </span>
  );
}

function Mark({ plugin }: { plugin: PluginState }) {
  if (!plugin.enabled) return null;
  const bad = plugin.problem || plugin.requests.some((item) => item.problem);
  const [color, title] = bad
    ? ["bg-destructive", "有问题"]
    : plugin.ready
      ? ["bg-success", "已启用"]
      : ["bg-warning", "启动中"];
  return <span role="img" aria-label={title} title={title} className={cn("size-1.5 shrink-0 rounded-full", color)} />;
}

// 经 Vox 发给别人的内容去了哪里，随时能暂停。
function Sending({ workspace }: { workspace: Workspace }) {
  const { callWorkspace } = useAppState();
  const { busy, error, run } = useAction();
  const targets = workspace.plugins.flatMap((plugin) =>
    plugin.requests
      .filter((item) => item.port.scope !== "local" && item.stream > 0)
      .map((item) => ({ key: `${plugin.manifest.id}/${item.port.id}`, name: item.target || item.port.name })),
  );
  const { paused } = workspace;
  const live = targets.length > 0 && !paused;
  return (
    <div
      className="rounded-lg border px-2.5 py-2"
      title="只管经 Vox 交出去的内容。插件自己联网发送的，以及发给模型厂商的，不受这里控制。"
    >
      <div className="flex items-center gap-2.5">
        <span
          className={cn(
            "mx-1 size-2 shrink-0 rounded-full",
            paused ? "bg-warning" : live ? "bg-success" : "bg-muted-foreground/40",
          )}
        />
        <span className="min-w-0 flex-1 truncate text-xs">{paused ? "已暂停发送" : live ? "正在发给" : "没有内容发出"}</span>
        <Button
          aria-label={paused ? "恢复发送" : "暂停发送"}
          size="icon-xs"
          title={paused ? "恢复发送" : "暂停发送"}
          variant="ghost"
          disabled={busy}
          onClick={() => void run(() => callWorkspace("pauseSending", { paused: !paused }))}
        >
          {paused ? <PlayIcon /> : <PauseIcon />}
        </Button>
      </div>
      {live ? (
        <ul className="ms-6.5 space-y-0.5 text-muted-foreground text-xs">
          {targets.slice(0, 3).map((item) => (
            <li key={item.key} className="truncate">
              {item.name}
            </li>
          ))}
          {targets.length > 3 ? <li>另有 {targets.length - 3} 处</li> : null}
        </ul>
      ) : null}
      <Problem text={error} />
    </div>
  );
}
