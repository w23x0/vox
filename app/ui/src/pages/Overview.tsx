import type { Page as Target } from "@/App";
import { Button } from "@/components/ui/button";
import { useAppState } from "@/framework/app-state";
import { useAction } from "@/lib/use-action";
import { Page, Problem, Row, Section } from "@/parts/layout";
import { LanguagePick } from "@/parts/Pick";
import { RequestRow } from "@/parts/RequestRow";
import type { Workspace } from "@/types";

// 打开先看到的一页：我说什么语言，内容从哪来、到哪去。
export function Overview({ workspace, go }: { workspace: Workspace; go: (page: Target) => void }) {
  const { callWorkspace } = useAppState();
  const { busy, error, run } = useAction();
  const failed = workspace.plugins.filter((item) => item.enabled && item.problem);
  const requests = workspace.plugins.flatMap((plugin) => plugin.requests.map((request) => ({ plugin, request })));
  return (
    <Page title="总览">
      <Problem text={workspace.problem} />
      <Section>
        <Row title="我的语言" note="别人说的话会翻成这种语言给你。" below={<Problem text={error} />}>
          <LanguagePick
            label="我的语言"
            value={workspace.personalLanguage ?? ""}
            disabled={busy}
            onChange={(language) => void run(() => callWorkspace("setPersonalLanguage", { language }))}
          />
        </Row>
      </Section>
      {workspace.plugins.length === 0 ? (
        <Section title="插件">
          <Row title="还没有插件" note="Vox 靠插件接入聊天、游戏等应用。">
            <Button onClick={() => go({ name: "add" })}>添加插件</Button>
          </Row>
        </Section>
      ) : (
        <Section title="内容去向" note="插件要的内容，各自从哪里来。">
          {failed.map((plugin) => (
            <Row key={plugin.manifest.id} title={plugin.manifest.name} below={<Problem text={plugin.problem} />}>
              <Button variant="outline" onClick={() => go({ name: "plugin", id: plugin.manifest.id })}>
                查看
              </Button>
            </Row>
          ))}
          {requests.map(({ plugin, request }) => (
            <RequestRow key={`${plugin.manifest.id}/${request.port.id}`} plugin={plugin} request={request} named />
          ))}
          {failed.length + requests.length === 0 ? (
            <Row title={<span className="text-muted-foreground">启用的插件现在没有要选来源的内容</span>} />
          ) : null}
        </Section>
      )}
    </Page>
  );
}
