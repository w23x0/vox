import { useState } from "react";
import { AppStateProvider, useAppState } from "@/framework/app-state";
import { ThemeProvider } from "@/framework/theme";
import { AddPlugin } from "@/pages/AddPlugin";
import { Overview } from "@/pages/Overview";
import { PluginPage } from "@/pages/PluginPage";
import { Settings } from "@/pages/Settings";
import { Page as Frame, Problem } from "@/parts/layout";
import { Sidebar } from "@/parts/Sidebar";

export type Page =
  | { name: "overview" }
  | { name: "plugin"; id: string }
  | { name: "add" }
  | { name: "settings"; model?: string }; // model：为了配好这个模型而来，展开它所在的渠道

export function App() {
  return (
    <ThemeProvider>
      <AppStateProvider>
        <Shell />
      </AppStateProvider>
    </ThemeProvider>
  );
}

// 左边是入口，右边是选中的那一页。
function Shell() {
  const { workspace } = useAppState();
  const [picked, go] = useState<Page>({ name: "overview" });
  // 插件被移除后没有页面可看，回到总览。
  const gone = picked.name === "plugin" && !workspace?.plugins.some((item) => item.manifest.id === picked.id);
  const page: Page = gone ? { name: "overview" } : picked;
  return (
    <div className="flex h-full">
      <Sidebar page={page} go={go} />
      <Content page={page} go={go} />
    </div>
  );
}

function Content({ page, go }: { page: Page; go: (page: Page) => void }) {
  const { workspace, state, connection, connectionMessage, workspaceError } = useAppState();
  if (connection !== "connected" || !workspace || !state) {
    const text = connection === "disconnected" ? connectionMessage || "Vox 后台没有在运行" : workspaceError;
    return (
      <Frame title="">
        <Problem text={text} />
      </Frame>
    );
  }
  switch (page.name) {
    case "overview":
      return <Overview workspace={workspace} go={go} />;
    case "add":
      return <AddPlugin workspace={workspace} go={go} />;
    case "settings":
      return <Settings state={state} model={page.model} />;
    case "plugin": {
      const plugin = workspace.plugins.find((item) => item.manifest.id === page.id);
      return plugin ? <PluginPage key={page.id} plugin={plugin} go={go} /> : null;
    }
  }
}
