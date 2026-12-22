import { useState } from "react";
import { Button } from "@/components/ui/button";
import { Switch } from "@/components/ui/switch";
import { Tabs, TabsList, TabsTab } from "@/components/ui/tabs";
import { useAppState } from "@/framework/app-state";
import { useAction } from "@/lib/use-action";
import { Confirm } from "@/parts/Confirm";
import { PluginSettings } from "@/parts/PluginSettings";
import { PluginView } from "@/parts/PluginView";
import { Problem } from "@/parts/Problem";
import { Releases } from "@/parts/Releases";
import { RequestRow } from "@/parts/RequestRow";
import type { PluginState } from "@/types";
import type { Page } from "@/App";

const MANAGE = "manage:";

// 一个插件的全部东西都在这里：开关、来源、它自己的页面、选项、更新和移除。
export function PluginPage({ plugin, go }: { plugin: PluginState; go: (page: Page) => void }) {
  const { callWorkspace } = useAppState();
  const { busy, error, run } = useAction();
  const [picked, setPicked] = useState("");
  const { manifest } = plugin;
  const views = plugin.ready ? (manifest.views ?? []) : [];
  const tab = picked === MANAGE || views.some((item) => item.id === picked) ? picked : (views[0]?.id ?? MANAGE);
  const spec = views.find((item) => item.id === tab);
  const info = plugin.views.find((item) => item.view === tab);
  return (
    <div className="flex min-h-full flex-1 flex-col gap-4">
      <div className="flex items-start gap-4">
        <div className="flex-1">
          <h2 className="font-medium">{manifest.name}</h2>
          <p className="text-muted-foreground text-sm">{manifest.description}</p>
        </div>
        <label className="flex items-center gap-2 text-sm">
          {plugin.enabled ? "已启用" : "已停用"}
          <Switch
            checked={plugin.enabled}
            disabled={busy}
            onCheckedChange={(enabled) => void run(() => callWorkspace("enablePlugin", { id: manifest.id, enabled }))}
          />
        </label>
      </div>
      <Problem text={error || plugin.problem} />
      {plugin.ready && plugin.status ? <p className="text-sm">{plugin.status}</p> : null}
      {plugin.requests.length > 0 ? (
        <div className="rounded-lg border px-4">
          {plugin.requests.map((request) => (
            <RequestRow key={request.port.id} plugin={manifest.id} request={request} />
          ))}
        </div>
      ) : null}
      {views.length > 0 ? (
        <Tabs value={tab} onValueChange={(value) => setPicked(String(value))}>
          <TabsList>
            {views.map((item) => (
              <TabsTab key={item.id} value={item.id}>
                {item.name}
              </TabsTab>
            ))}
            <TabsTab value={MANAGE}>选项</TabsTab>
          </TabsList>
        </Tabs>
      ) : null}
      {spec && info ? (
        <PluginView key={`${info.id}/${info.instance}/${info.view}`} spec={spec} info={info} />
      ) : null}
      {tab === MANAGE ? (
        <div className="flex flex-col gap-8">
          <PluginSettings plugin={plugin} openSettings={() => go({ name: "settings" })} />
          {plugin.source?.repo ? <Releases fixedRepo={plugin.source.repo} current={plugin.source.tag} /> : null}
          <div>
            <Confirm
              trigger={<Button variant="destructive-outline" disabled={busy} />}
              title={`移除 ${manifest.name}？`}
              text="插件和它的选项会从 Vox 删掉。"
              action="移除插件"
              onConfirm={() => void run(() => callWorkspace("removePlugin", { id: manifest.id }))}
            />
          </div>
        </div>
      ) : null}
    </div>
  );
}
