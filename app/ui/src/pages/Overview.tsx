import { Button } from "@/components/ui/button";
import { useAppState } from "@/framework/app-state";
import { useAction } from "@/lib/use-action";
import { LanguagePick } from "@/parts/LanguagePick";
import { Problem } from "@/parts/Problem";
import { RequestRow } from "@/parts/RequestRow";
import type { Page } from "@/App";

// 打开前端先看到的一页：我说什么语言，每个插件在收发什么。
export function Overview({ go }: { go: (page: Page) => void }) {
  const { workspace, callWorkspace } = useAppState();
  const { busy, error, run } = useAction();
  if (!workspace) return null;
  const enabled = workspace.plugins.filter((item) => item.enabled);
  return (
    <div className="flex flex-col gap-8">
      <section className="flex flex-col gap-2">
        <h2 className="font-medium">我的语言</h2>
        <p className="text-muted-foreground text-sm">别人说的话会翻成这种语言给你看或听。</p>
        <div className="w-64">
          <LanguagePick
            label="我的语言"
            value={workspace.personalLanguage ?? ""}
            disabled={busy}
            onChange={(language) => void run(() => callWorkspace("setPersonalLanguage", { language }))}
          />
        </div>
        <Problem text={error} />
      </section>
      <section className="flex flex-col gap-4">
        <h2 className="font-medium">正在用的插件</h2>
        {workspace.plugins.length === 0 ? (
          <div className="flex items-center gap-3 text-sm">
            还没有插件。
            <Button size="sm" onClick={() => go({ name: "add" })}>
              添加插件
            </Button>
          </div>
        ) : null}
        {workspace.plugins.length > 0 && enabled.length === 0 ? (
          <p className="text-sm">插件都关着。在左边选一个打开。</p>
        ) : null}
        {enabled.map((plugin) => (
          <div key={plugin.manifest.id} className="rounded-lg border px-4 py-3">
            <div className="flex items-center gap-3">
              <span className="flex-1 font-medium">{plugin.manifest.name}</span>
              <span className="text-muted-foreground text-sm">
                {plugin.ready ? plugin.status : plugin.problem ? "" : "启动中"}
              </span>
              <Button size="sm" variant="outline" onClick={() => go({ name: "plugin", id: plugin.manifest.id })}>
                打开
              </Button>
            </div>
            <Problem text={plugin.problem} />
            {plugin.requests.map((request) => (
              <RequestRow key={request.port.id} plugin={plugin.manifest.id} request={request} />
            ))}
          </div>
        ))}
      </section>
    </div>
  );
}
