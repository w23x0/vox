import type { Page as Target } from "@/App";
import { Button } from "@/components/ui/button";
import { useAppState } from "@/framework/app-state";
import { useAction } from "@/lib/use-action";
import { Page, Problem, Row, Section } from "@/parts/layout";
import { Releases } from "@/parts/Releases";
import type { Workspace } from "@/types";

export function AddPlugin({ workspace, go }: { workspace: Workspace; go: (page: Target) => void }) {
  const { callWorkspace } = useAppState();
  const { busy, error, run } = useAction();
  const openNew = (next: Workspace) => {
    const old = new Set(workspace.plugins.map((item) => item.manifest.id));
    const added = next.plugins.find((item) => !old.has(item.manifest.id));
    if (added) go({ name: "plugin", id: added.manifest.id });
  };
  const loadLocal = () =>
    void run(async () => {
      const path = await window.voxHost.pickDirectory();
      if (!path) return;
      const next = await callWorkspace("installPlugin", { path });
      if (next) openNew(next);
    });
  return (
    <Page title="添加插件">
      <Releases onInstalled={openNew} />
      <Section title="开发">
        <Row title="从本机目录加载" note="选包含 plugin.json 的目录。" below={<Problem text={error} />}>
          <Button variant="outline" disabled={busy} onClick={loadLocal}>
            选择目录
          </Button>
        </Row>
      </Section>
    </Page>
  );
}
