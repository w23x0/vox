import { useState } from "react";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { useAppState } from "@/framework/app-state";
import { useAction } from "@/lib/use-action";
import { Problem, Row, Section } from "@/parts/layout";
import type { PluginRelease, Workspace } from "@/types";

// 从 GitHub 仓库的发布版本安装或更新。source 是已安装插件的来源，没有就由用户填仓库。
export function Releases({
  source,
  onInstalled,
}: {
  source?: { repo: string; tag?: string };
  onInstalled?: (workspace: Workspace) => void;
}) {
  const { pluginReleases, callWorkspace } = useAppState();
  const { busy, error, run } = useAction();
  const [repo, setRepo] = useState(source?.repo ?? "");
  const [found, setFound] = useState<{ repo: string; list: PluginRelease[] } | null>(null);
  const look = () => void run(async () => setFound({ repo, list: await pluginReleases(repo) }));
  const install = (from: string, tag: string) =>
    void run(async () => {
      const next = await callWorkspace("installPluginRelease", { repo: from, tag });
      if (next) onInstalled?.(next);
    });
  const problem = <Problem text={error} />;
  return (
    <Section
      title={source ? "版本" : "从 GitHub 安装"}
      note={source ? undefined : "只装你信任的插件。启用后它能用你的模型（会产生费用）、麦克风和热键，也能访问你的文件和网络。"}
    >
      {source ? (
        <Row title={source.tag || "未知版本"} note={source.repo} below={problem}>
          <Button variant="outline" loading={busy} onClick={look}>
            检查更新
          </Button>
        </Row>
      ) : (
        <Row title="仓库" below={problem}>
          <form
            className="flex gap-2"
            onSubmit={(event) => {
              event.preventDefault();
              look();
            }}
          >
            <Input
              aria-label="GitHub 仓库"
              className="w-72"
              placeholder="owner/repo"
              value={repo}
              onChange={(event) => setRepo(event.currentTarget.value)}
            />
            <Button type="submit" loading={busy} disabled={repo.trim() === ""}>
              查找
            </Button>
          </form>
        </Row>
      )}
      {found?.list.length === 0 ? <Row title="这个仓库还没有发布版本" /> : null}
      {found?.list.map((item) => (
        <Row
          key={item.tag}
          title={item.name || item.tag}
          note={[item.prerelease ? "预览版" : "", item.publishedAt?.slice(0, 10)].filter(Boolean).join(" · ")}
        >
          {item.tag === source?.tag ? (
            <span className="text-muted-foreground text-xs">正在用</span>
          ) : (
            <Button variant="outline" disabled={busy} onClick={() => install(found.repo, item.tag)}>
              {source ? "换成这一版" : "安装"}
            </Button>
          )}
        </Row>
      ))}
    </Section>
  );
}
