import { useEffect, useMemo, useState } from "react";
import { PlugZap } from "lucide-react";
import { useAppState } from "@/framework/app-state";
import { useNavigation } from "@/framework/navigation";
import type { PageDescriptor } from "@/framework/pages";
import { findPlugin, hasViewHtml, pagesForPlugin, viewInfoFor } from "@/lib/workspace";
import { PageHeader } from "@/components/PageHeader";
import { PageSourcesPopover } from "@/components/PageSources";
import { PluginView } from "@/components/PluginView";
import { Alert, AlertDescription, AlertTitle } from "@/components/ui/alert";
import { Button } from "@/components/ui/button";
import { Empty, EmptyContent, EmptyDescription, EmptyHeader, EmptyMedia, EmptyTitle } from "@/components/ui/empty";
import { Spinner } from "@/components/ui/spinner";
import { Tabs, TabsList, TabsTrigger } from "@/components/ui/tabs";

export function PluginPage({ page }: { page: PageDescriptor }) {
  const { workspace } = useAppState();
  const { navigate, handleShortcut } = useNavigation();
  const plugin = findPlugin(workspace, page.pluginId ?? "");
  const views = useMemo(() => pagesForPlugin(plugin), [plugin]);
  const [selectedViewId, setSelectedViewId] = useState("");
  const activeSpec = views.find((view) => view.id === selectedViewId) ?? views[0];
  const found = activeSpec ? viewInfoFor(plugin, activeSpec.id) : undefined;

  useEffect(() => {
    if (views.length > 0 && !views.some((view) => view.id === selectedViewId)) {
      setSelectedViewId(views[0].id);
    }
  }, [selectedViewId, views]);

  const title = page.kind === "dictate" ? "dictate" : (plugin?.manifest.name ?? page.title);
  const description =
    page.kind === "dictate"
      ? "内置页面名为 dictate，由 vox.dictate 插件自带，通过普通插件页面接口装进窗口。"
      : (plugin?.manifest.description ?? "插件页面通过宿主提供的沙盒接口装载。");

  if (!plugin) {
    return (
      <>
        <PageHeader description={description} title={title} />
        <div className="min-h-0 flex-1 overflow-auto p-6">
          <Empty>
            <EmptyHeader>
              <EmptyMedia variant="icon">
                <PlugZap />
              </EmptyMedia>
              <EmptyTitle>还没有安装 {page.kind === "dictate" ? "dictate 插件" : "这个插件"}</EmptyTitle>
              <EmptyDescription>
                {page.kind === "dictate"
                  ? "dictate 是固定页面名，实现由 vox.dictate 插件提供。普通安装从 GitHub 仓库的 Release 安装，并逐项授权插件能力。"
                  : "安装并启用插件后，它的页面会出现在这里。"}
              </EmptyDescription>
            </EmptyHeader>
            <EmptyContent>
              <Button onClick={() => navigate("plugins")} variant="outline">
                打开插件管理
              </Button>
            </EmptyContent>
          </Empty>
        </div>
      </>
    );
  }

  if (!plugin.enabled) {
    return (
      <>
        <PageHeader description={description} title={title} />
        <div className="min-h-0 flex-1 overflow-auto p-6">
          <Empty>
            <EmptyHeader>
              <EmptyMedia variant="icon">
                <PlugZap />
              </EmptyMedia>
              <EmptyTitle>插件还没有启用</EmptyTitle>
              <EmptyDescription>
                在插件管理里启用 {plugin.manifest.name}，插件启停和授权都由用户控制。
              </EmptyDescription>
            </EmptyHeader>
            <EmptyContent>
              <Button onClick={() => navigate("plugins")} variant="outline">
                打开插件管理
              </Button>
            </EmptyContent>
          </Empty>
        </div>
      </>
    );
  }

  if (!plugin.ready) {
    return (
      <>
        <PageHeader description={description} title={title} />
        <div className="min-h-0 flex-1 overflow-auto p-6">
          {plugin.problem ? (
            <Alert variant="error">
              <AlertTitle>插件没有就绪</AlertTitle>
              <AlertDescription>{plugin.problem}</AlertDescription>
            </Alert>
          ) : (
            <div className="flex items-center gap-2 text-muted-foreground text-sm">
              <Spinner />
              插件正在启动，等它完成握手后就会显示页面。
            </div>
          )}
        </div>
      </>
    );
  }

  if (!activeSpec) {
    return (
      <>
        <PageHeader description={description} title={title} />
        <div className="min-h-0 flex-1 overflow-auto p-6">
          <Alert variant="warning">
            <AlertTitle>这个插件没有可显示的页面</AlertTitle>
            <AlertDescription>没有声明自带页面或可接收内容的数据视图。</AlertDescription>
          </Alert>
        </div>
      </>
    );
  }

  return (
    <>
      <PageHeader
        actions={
          found && hasViewHtml(activeSpec) && (activeSpec.accepts?.length ?? 0) > 0 ? (
            <PageSourcesPopover info={found.info} plugin={plugin} spec={activeSpec} />
          ) : undefined
        }
        description={description}
        title={title}
      >
        {views.length > 1 ? (
          <Tabs onValueChange={(value) => setSelectedViewId(String(value))} value={activeSpec.id}>
            <TabsList variant="underline">
              {views.map((view) => (
                <TabsTrigger key={view.id} value={view.id}>
                  {view.name}
                </TabsTrigger>
              ))}
            </TabsList>
          </Tabs>
        ) : null}
      </PageHeader>
      {found ? (
        <PluginView
          info={found.info}
          key={`${found.info.id}:${found.info.instance}:${found.info.view}`}
          onShortcut={handleShortcut}
          plugin={plugin}
          spec={found.spec}
        />
      ) : (
        <div className="min-h-0 flex-1 overflow-auto p-6">
          <Alert variant="warning">
            <AlertTitle>视图暂时不可用</AlertTitle>
            <AlertDescription>
              {plugin.problem || "插件正在准备这个视图，或它刚刚被重新启动。请稍候或重新启用插件。"}
            </AlertDescription>
          </Alert>
        </div>
      )}
    </>
  );
}
