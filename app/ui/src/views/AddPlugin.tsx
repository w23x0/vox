import { useState } from "react";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { errorMessage, useAppState } from "@/framework/app-state";
import type { Workspace } from "@/types";

/** 从 GitHub 仓库装，或用本机的一个目录。 */
export function AddPlugin({ onAdded }: { onAdded: (id: string) => void }) {
  const { callWorkspace, current } = useAppState();
  const [repo, setRepo] = useState("");
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");

  const install = async (method: string, params: unknown) => {
    setBusy(true);
    setError("");
    const before = new Set(current().workspace?.plugins.map((p) => p.manifest.id));
    try {
      const after: Workspace | null = await callWorkspace(method, params);
      const added = after?.plugins.find((p) => !before.has(p.manifest.id));
      // 已经装过的会更新，也带用户过去。
      const same = after?.plugins.find((p) => p.source?.repo && repo.toLowerCase().includes(p.source.repo.toLowerCase()));
      onAdded((added ?? same)?.manifest.id ?? "");
    } catch (err) {
      setError(errorMessage(err));
    } finally {
      setBusy(false);
    }
  };

  return (
    <form
      className="flex w-full flex-col gap-3"
      onSubmit={(e) => {
        e.preventDefault();
        if (repo.trim()) void install("installPluginRelease", { repo: repo.trim() });
      }}
    >
      <div className="flex gap-2">
        <Input
          aria-label="GitHub 仓库"
          autoFocus
          nativeInput
          onChange={(e) => setRepo(e.target.value)}
          placeholder="GitHub 仓库，如 owner/repo"
          spellCheck={false}
          value={repo}
        />
        <Button disabled={!repo.trim()} loading={busy} type="submit">
          添加
        </Button>
      </div>
      {error ? <p className="wrap-anywhere text-destructive-foreground text-sm">{error}</p> : null}
      <Button
        className="self-start text-muted-foreground"
        disabled={busy}
        onClick={async () => {
          const path = await window.voxHost.pickDirectory();
          if (path) await install("installPlugin", { path });
        }}
        size="sm"
        variant="ghost"
      >
        从本机目录添加
      </Button>
    </form>
  );
}
