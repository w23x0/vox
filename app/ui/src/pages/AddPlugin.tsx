import { Button } from "@/components/ui/button";
import { useAppState } from "@/framework/app-state";
import { useAction } from "@/lib/use-action";
import { Problem } from "@/parts/Problem";
import { Releases } from "@/parts/Releases";
import type { Workspace } from "@/types";
import type { Page } from "@/App";

export function AddPlugin({ go }: { go: (page: Page) => void }) {
  const { workspace, callWorkspace } = useAppState();
  const { busy, error, run } = useAction();
  const openNew = (next: Workspace) => {
    const old = new Set(workspace?.plugins.map((item) => item.manifest.id));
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
    <div className="flex flex-col gap-8">
      <section className="flex flex-col gap-3">
        <h2 className="font-medium">添加插件</h2>
        <p className="text-muted-foreground text-sm">
          只安装你信任的插件：启用后它能用你的模型（会产生费用）、麦克风和热键，也能访问你的文件和网络。
        </p>
        <Releases onInstalled={openNew} />
      </section>
      <section className="flex flex-col items-start gap-3">
        <h2 className="font-medium">开发插件</h2>
        <Button variant="outline" disabled={busy} onClick={loadLocal}>
          从本机目录加载
        </Button>
        <Problem text={error} />
      </section>
    </div>
  );
}
