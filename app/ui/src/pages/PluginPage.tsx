import { useState } from "react";
import type { Page as Target } from "@/App";
import { Button } from "@/components/ui/button";
import { Switch } from "@/components/ui/switch";
import { Tabs, TabsList, TabsTab } from "@/components/ui/tabs";
import { useAppState } from "@/framework/app-state";
import { useAction } from "@/lib/use-action";
import { Confirm } from "@/parts/Confirm";
import { Page, Problem, Row, Section } from "@/parts/layout";
import { PluginSettings } from "@/parts/PluginSettings";
import { PluginView } from "@/parts/PluginView";
import { Releases } from "@/parts/Releases";
import { RequestRow } from "@/parts/RequestRow";
import type { PluginState } from "@/types";

const MANAGE = "manage:"; // 插件的页面标识里没有冒号，不会撞上

// 一个插件的全部东西：开关、来源、它自己的页面、选项、版本和移除。
export function PluginPage({ plugin, go }: { plugin: PluginState; go: (page: Target) => void }) {
  const { callWorkspace } = useAppState();
  const { busy, error, run } = useAction();
  const [picked, setPicked] = useState("");
  const { manifest } = plugin;
  const views = plugin.ready ? (manifest.views ?? []) : [];
  const tab = picked === MANAGE || views.some((item) => item.id === picked) ? picked : (views[0]?.id ?? MANAGE);
  const spec = views.find((item) => item.id === tab);
  const info = plugin.views.find((item) => item.view === tab);

  const problem = <Problem className="px-4" text={error || plugin.problem} />;
  const requests =
    plugin.requests.length > 0 ? (
      <Section>
        {plugin.requests.map((request) => (
          <RequestRow key={request.port.id} plugin={plugin} request={request} />
        ))}
      </Section>
    ) : null;

  return (
    <Page
      title={manifest.name}
      full={Boolean(spec)}
      tabs={
        views.length > 0 ? (
          <Tabs value={tab} onValueChange={(value) => setPicked(String(value))}>
            <TabsList>
              {views.map((item) => (
                <TabsTab key={item.id} value={item.id}>
                  {/* 只有一页时它就是插件本身，不重复插件名 */}
                  {views.length === 1 ? "页面" : item.name}
                </TabsTab>
              ))}
              <TabsTab value={MANAGE}>选项</TabsTab>
            </TabsList>
          </Tabs>
        ) : null
      }
      action={
        <Switch
          aria-label={`启用${manifest.name}`}
          checked={plugin.enabled}
          disabled={busy}
          onCheckedChange={(enabled) => void run(() => callWorkspace("enablePlugin", { id: manifest.id, enabled }))}
        />
      }
    >
      {spec ? (
        <>
          {requests || error || plugin.problem ? (
            <div className="mx-auto flex w-full max-w-184 flex-col gap-2 px-5 pt-1 pb-3">
              {problem}
              {requests}
            </div>
          ) : null}
          {info ? <PluginView key={`${info.id}/${info.instance}/${info.view}`} spec={spec} info={info} /> : null}
        </>
      ) : (
        <>
          <div className="flex flex-col gap-2">
            {manifest.description ? (
              <p className="px-4 text-muted-foreground text-sm leading-relaxed">{manifest.description}</p>
            ) : null}
            {plugin.ready && plugin.status ? <p className="px-4 text-sm">{plugin.status}</p> : null}
            {problem}
          </div>
          {requests}
          <PluginSettings plugin={plugin} openModel={(model) => go({ name: "settings", model })} />
          {plugin.source?.repo ? <Releases source={{ repo: plugin.source.repo, tag: plugin.source.tag }} /> : null}
          <Section>
            <Row title="移除插件" note="插件和它的选项会从 Vox 删掉。">
              <Confirm
                trigger={<Button variant="destructive-outline" disabled={busy} />}
                title={`移除 ${manifest.name}？`}
                text="插件和它的选项会从 Vox 删掉。"
                action="移除"
                onConfirm={() => void run(() => callWorkspace("removePlugin", { id: manifest.id }))}
              />
            </Row>
          </Section>
        </>
      )}
    </Page>
  );
}
