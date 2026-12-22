import { PauseIcon, PlayIcon, PlusIcon, SettingsIcon } from "lucide-react";
import { Button } from "@/components/ui/button";
import {
  Sidebar,
  SidebarContent,
  SidebarFooter,
  SidebarGroup,
  SidebarMenu,
  SidebarMenuButton,
  SidebarMenuItem,
} from "@/components/ui/sidebar";
import { toastManager } from "@/components/ui/toast";
import { errorMessage, useAppState } from "@/framework/app-state";
import { isSending } from "@/framework/sources";
import { cn } from "@/lib/utils";
import { usePluginUse } from "@/framework/use";
import type { PluginState, Workspace } from "@/types";

export function AppSidebar({
  workspace,
  plugins,
  selected,
  onSelect,
  onAdd,
  onSettings,
}: {
  workspace: Workspace;
  plugins: PluginState[];
  selected: string;
  onSelect: (id: string) => void;
  onAdd: () => void;
  onSettings: () => void;
}) {
  const { callWorkspace } = useAppState();
  const { paused } = workspace;

  return (
    <Sidebar className="shrink-0 border-e border-sidebar-border" collapsible="none">
      <header className="vox-drag vox-brand flex h-13 shrink-0 items-center justify-between ps-4 pe-2">
        <span className="font-medium text-sm">Vox</span>
        <Button aria-label="添加插件" className="vox-no-drag" onClick={onAdd} size="icon-sm" title="添加插件" variant="ghost">
          <PlusIcon />
        </Button>
      </header>
      <SidebarContent>
        <SidebarGroup className="pt-0">
          <SidebarMenu className="gap-0.5">
            {plugins.map((p) => (
              <SidebarMenuItem key={p.manifest.id}>
                <SidebarMenuButton
                  className="cursor-pointer data-[active=true]:bg-foreground/7 dark:data-[active=true]:bg-sidebar-accent"
                  isActive={p.manifest.id === selected}
                  onClick={() => onSelect(p.manifest.id)}
                >
                  <span className="min-w-0 flex-1 truncate">{p.manifest.name}</span>
                  <Mark paused={paused} plugin={p} />
                </SidebarMenuButton>
              </SidebarMenuItem>
            ))}
          </SidebarMenu>
        </SidebarGroup>
      </SidebarContent>
      <SidebarFooter>
        {isSending(workspace) ? (
          <Button
            className={cn("w-full", paused && "text-warning-foreground")}
            onClick={() => {
              callWorkspace("pauseSending", { paused: !paused }).catch((err) =>
                toastManager.add({ type: "error", title: errorMessage(err) }),
              );
            }}
            variant="outline"
          >
            {paused ? <PlayIcon /> : <PauseIcon />}
            {paused ? "继续发送" : "暂停发送"}
          </Button>
        ) : null}
        <Button aria-label="设置" className="text-muted-foreground" onClick={onSettings} size="icon" title="设置" variant="ghost">
          <SettingsIcon />
        </Button>
      </SidebarFooter>
    </Sidebar>
  );
}

/** 绿点是在用，黄点是有事等你选，暂停时没在发的标出来。 */
function Mark({ plugin, paused }: { plugin: PluginState; paused: boolean }) {
  const { look } = usePluginUse();
  const use = look(plugin);
  if (!use.live) return null;
  if (use.rows.length) return <Dot className="bg-warning" label="等你选择" />;
  if (paused && plugin.requests.some((r) => r.port.scope !== "local" && r.stream !== 0)) {
    return <PauseIcon aria-label="已暂停发送" className="size-3.5 text-warning-foreground" />;
  }
  return <Dot className="bg-success" label="正在用" />;
}

function Dot({ className, label }: { className: string; label: string }) {
  return (
    <span className="flex size-3.5 shrink-0 items-center justify-center" title={label}>
      <span aria-label={label} className={`size-2 rounded-full ${className}`} role="img" />
    </span>
  );
}
