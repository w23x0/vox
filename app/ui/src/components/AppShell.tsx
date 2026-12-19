import { useState } from "react";
import { AudioLines, Pause, Play } from "lucide-react";
import { useAppState } from "@/framework/app-state";
import { useNavigation } from "@/framework/navigation";
import { PAGE_GROUPS } from "@/framework/pages";
import {
  SHELL_SLOTS,
  Slot,
  SlotProvider,
  useRegisterSlot,
  useSlotEntries,
} from "@/framework/slots";
import { pageIcon } from "@/components/page-icons";
import { sendingSummary } from "@/lib/workspace";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import {
  Sidebar,
  SidebarContent,
  SidebarGroup,
  SidebarGroupContent,
  SidebarGroupLabel,
  SidebarHeader,
  SidebarInset,
  SidebarMenu,
  SidebarMenuButton,
  SidebarMenuItem,
  SidebarProvider,
  SidebarTrigger,
} from "@/components/ui/sidebar";
import { OverviewPage } from "@/pages/OverviewPage";
import { PluginsPage } from "@/pages/PluginsPage";
import { PluginPage } from "@/pages/PluginPage";
import { SettingsPage } from "@/pages/SettingsPage";

function ConnectionBadge() {
  const { connection, connectionMessage } = useAppState();
  const variant =
    connection === "connected" ? "success" : connection === "disconnected" ? "error" : "outline";
  const label =
    connection === "connected"
      ? "后台已连接"
      : connection === "disconnected"
        ? "后台未运行"
        : "正在连接后台";
  return (
    <Badge size="sm" title={connectionMessage || label} variant={variant}>
      <span aria-hidden="true" className="size-1.5 rounded-full bg-current" />
      {label}
    </Badge>
  );
}

function HeaderStart() {
  return (
    <div className="vox-no-drag flex items-center gap-2">
      <SidebarTrigger aria-label="切换侧栏" />
      <ConnectionBadge />
    </div>
  );
}

function SendingControl() {
  const { workspace, connection, callWorkspace } = useAppState();
  const [busy, setBusy] = useState(false);
  const paused = workspace?.paused ?? false;
  const ready = Boolean(workspace) && connection === "connected";
  const summary = sendingSummary(workspace);

  const toggle = async () => {
    if (!ready || busy) return;
    setBusy(true);
    try {
      await callWorkspace("pauseSending", { paused: !paused });
    } catch {
      // 错误在对应页面的提示里展示
    } finally {
      setBusy(false);
    }
  };

  return (
    <div className="flex items-center gap-2">
      {ready ? (
        <Badge size="sm" title={summary.detail} variant={summary.variant}>
          {summary.label}
        </Badge>
      ) : null}
      <Button
        disabled={!ready}
        loading={busy}
        onClick={() => void toggle()}
        size="sm"
        title="暂停只停对外发送，本机接收和查看继续"
        variant={paused ? "default" : "outline"}
      >
        {paused ? <Play /> : <Pause />}
        {paused ? "恢复发送" : "暂停发送"}
      </Button>
    </div>
  );
}

function HeaderEnd() {
  return (
    <div className="vox-no-drag flex items-center gap-2">
      <SendingControl />
    </div>
  );
}

function SidebarBrand() {
  return (
    <div className="flex h-8 items-center gap-2 px-2">
      <span className="flex size-7 shrink-0 items-center justify-center rounded-lg bg-sidebar-primary text-sidebar-primary-foreground">
        <AudioLines className="size-4" aria-hidden="true" />
      </span>
      <span className="truncate font-semibold text-sm group-data-[collapsible=icon]:hidden">Vox</span>
    </div>
  );
}

function SidebarNav() {
  const { pages, activeId, navigate } = useNavigation();
  return (
    <div className="flex flex-col gap-3">
      {PAGE_GROUPS.map((group) => {
        const groupPages = pages.filter((page) => page.group === group.id);
        if (groupPages.length === 0) return null;
        return (
          <SidebarGroup key={group.id}>
            {group.label ? <SidebarGroupLabel>{group.label}</SidebarGroupLabel> : null}
            <SidebarGroupContent>
              <SidebarMenu>
                {groupPages.map((page) => {
                  const Icon = pageIcon(page.icon);
                  return (
                    <SidebarMenuItem key={page.id}>
                      <SidebarMenuButton
                        isActive={page.id === activeId}
                        onClick={() => navigate(page.id)}
                        tooltip={page.navLabel}
                        type="button"
                      >
                        <Icon aria-hidden="true" />
                        <span>{page.navLabel}</span>
                      </SidebarMenuButton>
                    </SidebarMenuItem>
                  );
                })}
              </SidebarMenu>
            </SidebarGroupContent>
          </SidebarGroup>
        );
      })}
    </div>
  );
}

function ShellSlots() {
  useRegisterSlot(SHELL_SLOTS.headerStart, "vox.header.start", HeaderStart, 0);
  useRegisterSlot(SHELL_SLOTS.headerEnd, "vox.pause", HeaderEnd, 0);
  useRegisterSlot(SHELL_SLOTS.sidebarTop, "vox.sidebar.brand", SidebarBrand, 0);
  useRegisterSlot(SHELL_SLOTS.sidebarNavigation, "vox.sidebar.navigation", SidebarNav, 0);
  return null;
}

function PageHost() {
  const { activePage } = useNavigation();
  switch (activePage.kind) {
    case "overview":
      return <OverviewPage />;
    case "dictate":
      return <PluginPage key={activePage.id} page={activePage} />;
    case "plugin":
      return <PluginPage key={activePage.id} page={activePage} />;
    case "plugins":
      return <PluginsPage />;
    case "settings":
      return <SettingsPage />;
    default:
      return <OverviewPage />;
  }
}

function OptionalAside() {
  const entries = useSlotEntries(SHELL_SLOTS.aside);
  if (entries.length === 0) return null;
  return (
    <aside className="hidden w-80 shrink-0 overflow-auto border-l bg-background p-4 lg:block">
      <Slot name={SHELL_SLOTS.aside} />
    </aside>
  );
}

function OptionalFooter() {
  const entries = useSlotEntries(SHELL_SLOTS.footer);
  if (entries.length === 0) return null;
  return (
    <footer className="flex h-8 shrink-0 items-center gap-3 border-t px-3 text-muted-foreground text-xs">
      <Slot name={SHELL_SLOTS.footer} />
    </footer>
  );
}

export function AppShell() {
  return (
    <SlotProvider>
      <SidebarProvider className="h-svh min-h-0 overflow-hidden">
        <ShellSlots />
        <Sidebar collapsible="icon" variant="inset">
          <SidebarHeader className="vox-drag vox-sidebar-top">
            <Slot name={SHELL_SLOTS.sidebarTop} />
          </SidebarHeader>
          <SidebarContent className="vox-no-drag">
            <Slot name={SHELL_SLOTS.sidebarNavigation} />
            <Slot name={SHELL_SLOTS.sidebarBottom} />
          </SidebarContent>
        </Sidebar>
        <SidebarInset className="vox-shell-inset min-h-0 overflow-hidden">
          <header className="vox-titlebar flex h-12 shrink-0 items-center gap-2 border-b bg-background px-3">
            <Slot name={SHELL_SLOTS.headerStart} />
            <div className="vox-no-drag flex min-w-0 flex-1 items-center gap-2 overflow-hidden">
              <Slot name={SHELL_SLOTS.headerCenter} />
            </div>
            <div className="vox-no-drag flex shrink-0 items-center gap-2">
              <Slot name={SHELL_SLOTS.headerEnd} />
            </div>
          </header>
          <div className="flex min-h-0 flex-1 overflow-hidden">
            <main className="flex min-h-0 min-w-0 flex-1 flex-col overflow-hidden">
              <PageHost />
            </main>
            <OptionalAside />
          </div>
          <OptionalFooter />
        </SidebarInset>
      </SidebarProvider>
    </SlotProvider>
  );
}
