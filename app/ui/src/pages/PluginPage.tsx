import { useEffect, useMemo, useState } from "react";
import { useAppState } from "@/framework/app-state";
import { useNavigation } from "@/framework/navigation";
import type { PageDescriptor } from "@/framework/pages";
import { findPlugin, hasViewHtml, pagesForPlugin, viewInfoFor } from "@/lib/workspace";
import { PageHeader } from "@/components/PageHeader";
import { PageSourcesPopover } from "@/components/PageSources";
import { PluginView } from "@/components/PluginView";
import { Alert, AlertDescription } from "@/components/ui/alert";
import { Button } from "@/components/ui/button";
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

  if (!plugin || !plugin.enabled) {
    return (
      <>
        <PageHeader title={title} />
        <div className="flex min-h-0 flex-1 flex-col items-center justify-center gap-3 text-center">
          <p className="text-muted-foreground text-sm">这个页面暂时不可用</p>
          <Button onClick={() => navigate("plugins")} size="sm" variant="outline">
            打开插件管理
          </Button>
        </div>
      </>
    );
  }

  if (!plugin.ready) {
    return (
      <>
        <PageHeader title={title} />
        <div className="min-h-0 flex-1 overflow-auto p-5">
          {plugin.problem ? (
            <Alert variant="error">
              <AlertDescription>{plugin.problem}</AlertDescription>
            </Alert>
          ) : (
            <div className="flex items-center gap-2 text-muted-foreground text-sm">
              <Spinner />
              正在启动插件…
            </div>
          )}
        </div>
      </>
    );
  }

  if (!activeSpec) {
    return (
      <>
        <PageHeader title={title} />
        <div className="min-h-0 flex-1 overflow-auto p-5">
          <Alert variant="warning">
            <AlertDescription>这个插件没有可显示的页面。</AlertDescription>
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
        <div className="min-h-0 flex-1 overflow-auto p-5">
          <Alert variant="warning">
            <AlertDescription>{plugin.problem || "视图还没有准备好，请稍候。"}</AlertDescription>
          </Alert>
        </div>
      )}
    </>
  );
}
