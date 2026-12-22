import { useState } from "react";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { useAppState } from "@/framework/app-state";
import { useAction } from "@/lib/use-action";
import { Problem } from "@/parts/Problem";
import type { PluginRelease, Workspace } from "@/types";

// 从 GitHub 仓库的发布版本安装或更新。fixedRepo 是已安装插件的来源仓库。
export function Releases({
  fixedRepo,
  current,
  onInstalled,
}: {
  fixedRepo?: string;
  current?: string;
  onInstalled?: (workspace: Workspace) => void;
}) {
  const { pluginReleases, callWorkspace } = useAppState();
  const { busy, error, run } = useAction();
  const [repo, setRepo] = useState(fixedRepo ?? "");
  const [found, setFound] = useState<{ repo: string; list: PluginRelease[] } | null>(null);
  const look = () => void run(async () => setFound({ repo, list: await pluginReleases(repo) }));
  const install = (from: string, tag: string) =>
    void run(async () => {
      const next = await callWorkspace("installPluginRelease", { repo: from, tag });
      if (next) onInstalled?.(next);
    });
  return (
    <div className="flex max-w-xl flex-col gap-3">
      <form
        className="flex gap-2"
        onSubmit={(event) => {
          event.preventDefault();
          look();
        }}
      >
        {fixedRepo ? (
          <span className="flex-1 self-center text-sm">{fixedRepo}</span>
        ) : (
          <Input
            aria-label="GitHub 仓库"
            placeholder="GitHub 仓库，如 owner/repo"
            value={repo}
            onChange={(event) => setRepo(event.currentTarget.value)}
          />
        )}
        <Button type="submit" variant="outline" disabled={busy || repo.trim() === ""}>
          {fixedRepo ? "检查更新" : "查看版本"}
        </Button>
      </form>
      <Problem text={error} />
      {found?.list.length === 0 ? <p className="text-sm">这个仓库还没有发布版本。</p> : null}
      {found?.list.map((item) => (
        <div key={item.tag} className="flex items-center gap-3 border-b py-2 text-sm">
          <span className="flex-1">
            {item.name || item.tag}
            {item.prerelease ? "（预览版）" : ""}
          </span>
          {item.tag === current ? (
            <span className="text-muted-foreground">正在用</span>
          ) : (
            <Button size="sm" variant="outline" disabled={busy} onClick={() => install(found.repo, item.tag)}>
              {fixedRepo ? "换成这一版" : "安装"}
            </Button>
          )}
        </div>
      ))}
    </div>
  );
}
