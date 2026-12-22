import { useEffect, useMemo, useState } from "react";
import { Button } from "@/components/ui/button";
import { Dialog, DialogHeader, DialogPanel, DialogPopup, DialogTitle } from "@/components/ui/dialog";
import { SidebarInset, SidebarProvider } from "@/components/ui/sidebar";
import { ToastProvider } from "@/components/ui/toast";
import { AppStateProvider, useAppState } from "@/framework/app-state";
import { ThemeProvider } from "@/framework/theme";
import { UseProvider, usePluginUse } from "@/framework/use";
import { AddPlugin } from "@/views/AddPlugin";
import { AppSidebar } from "@/views/AppSidebar";
import { PluginPane } from "@/views/PluginPane";
import { Settings } from "@/views/Settings";

export function App() {
  return (
    <ThemeProvider>
      <AppStateProvider>
        <UseProvider>
          <ToastProvider>
            <Shell />
          </ToastProvider>
        </UseProvider>
      </AppStateProvider>
    </ThemeProvider>
  );
}

function Shell() {
  const { workspace, connection } = useAppState();
  const { look, used } = usePluginUse();
  const [selected, setSelected] = useState("");
  const [dialog, setDialog] = useState<"" | "add" | "settings">("");
  const lost = useLost(connection !== "connected");

  // 最近用的排在前面。只在打开时排一次，用着用着不跳位置。
  const [order] = useState(used);
  const plugins = useMemo(
    () =>
      [...(workspace?.plugins ?? [])].sort(
        (a, b) => (order[b.manifest.id] ?? 0) - (order[a.manifest.id] ?? 0) || a.manifest.name.localeCompare(b.manifest.name, undefined, { numeric: true }),
      ),
    [workspace?.plugins, order],
  );
  // 打开就停在正在用的，没有就停在上次用的。
  const plugin = plugins.find((p) => p.manifest.id === selected) ?? plugins.find((p) => look(p).live) ?? plugins[0];
  const id = plugin?.manifest.id ?? "";
  useEffect(() => {
    if (id && id !== selected) setSelected(id);
  }, [id, selected]);

  if (lost) return <Offline />;
  if (!workspace) return <div className="vox-drag h-full" />;

  const added = (id: string) => {
    setDialog("");
    if (id) setSelected(id);
  };

  return (
    <SidebarProvider className="h-full min-h-0">
      <AppSidebar
        onAdd={() => setDialog("add")}
        onSelect={setSelected}
        onSettings={() => setDialog("settings")}
        plugins={plugins}
        selected={id}
        workspace={workspace}
      />
      <SidebarInset className="min-h-0 min-w-0 overflow-hidden">
        {plugin ? (
          <PluginPane key={id} plugin={plugin} />
        ) : (
          <>
            <div className="vox-drag h-13 shrink-0" />
            <div className="mx-auto flex w-full max-w-md flex-col items-center gap-6 px-8 pt-[26vh]">
              {workspace.problem ? (
                <p className="text-center text-sm">{workspace.problem}</p>
              ) : (
                <>
                  <h1 className="text-2xl tracking-tight">添加插件</h1>
                  <AddPlugin onAdded={added} />
                </>
              )}
            </div>
          </>
        )}
      </SidebarInset>
      <Dialog onOpenChange={(open) => !open && setDialog("")} open={dialog === "settings"}>
        <DialogPopup closeProps={{ "aria-label": "关闭" }}>
          <Settings />
        </DialogPopup>
      </Dialog>
      <Dialog onOpenChange={(open) => !open && setDialog("")} open={dialog === "add"}>
        <DialogPopup closeProps={{ "aria-label": "关闭" }}>
          <DialogHeader>
            <DialogTitle className="font-medium text-base">添加插件</DialogTitle>
          </DialogHeader>
          <DialogPanel>
            <AddPlugin onAdded={added} />
          </DialogPanel>
        </DialogPopup>
      </Dialog>
    </SidebarProvider>
  );
}

/** 后台不在时什么都做不了，只剩启动它这一件事。 */
function Offline() {
  const { connectionMessage } = useAppState();
  const [busy, setBusy] = useState(false);
  return (
    <div className="vox-drag flex h-full flex-col items-center justify-center gap-4 p-8">
      <p className="wrap-anywhere max-w-md text-center text-sm">{connectionMessage}</p>
      <Button
        className="vox-no-drag"
        loading={busy}
        onClick={() => {
          setBusy(true);
          void window.voxHost.startBackend().finally(() => setTimeout(() => setBusy(false), 2000));
        }}
      >
        启动
      </Button>
    </div>
  );
}

/** 刚打开和短暂断开时后台马上会接上，先不打扰。 */
function useLost(missing: boolean): boolean {
  const [lost, setLost] = useState(false);
  useEffect(() => {
    if (!missing) {
      setLost(false);
      return;
    }
    const timer = setTimeout(() => setLost(true), 2500);
    return () => clearTimeout(timer);
  }, [missing]);
  return lost;
}
