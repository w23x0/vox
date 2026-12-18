import { useEffect, useMemo, useState, type FormEvent } from "react";
import { ChevronDown, Download, FolderOpen, Puzzle, Trash2 } from "lucide-react";
import { errorMessage, useAppState } from "@/framework/app-state";
import { formatTime, manifestNeedsProcess, capabilityLabels } from "@/lib/workspace";
import { PageHeader } from "@/components/PageHeader";
import type { PluginRelease, PluginState } from "@/types";
import { Alert, AlertDescription, AlertTitle } from "@/components/ui/alert";
import {
  AlertDialog,
  AlertDialogClose,
  AlertDialogContent,
  AlertDialogDescription,
  AlertDialogFooter,
  AlertDialogHeader,
  AlertDialogTitle,
} from "@/components/ui/alert-dialog";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import {
  Card,
  CardContent,
  CardDescription,
  CardHeader,
  CardTitle,
} from "@/components/ui/card";
import { Checkbox } from "@/components/ui/checkbox";
import { Collapsible, CollapsibleContent, CollapsibleTrigger } from "@/components/ui/collapsible";
import { Field, FieldDescription, FieldLabel } from "@/components/ui/field";
import { Input } from "@/components/ui/input";
import { Select, SelectContent, SelectItem, SelectTrigger, SelectValue } from "@/components/ui/select";
import { Separator } from "@/components/ui/separator";
import { Spinner } from "@/components/ui/spinner";
import { Switch } from "@/components/ui/switch";

function PluginCard({ plugin }: { plugin: PluginState }) {
  const { callWorkspace } = useAppState();
  const manifest = plugin.manifest;
  const [enabledBusy, setEnabledBusy] = useState(false);
  const [removeOpen, setRemoveOpen] = useState(false);
  const [removeBusy, setRemoveBusy] = useState(false);
  const [localError, setLocalError] = useState("");
  const [localMessage, setLocalMessage] = useState("");
  const [settingsDraft, setSettingsDraft] = useState<Record<string, string>>(plugin.settings ?? {});
  const [settingsBusy, setSettingsBusy] = useState(false);
  const [capsDraft, setCapsDraft] = useState<string[]>(plugin.grantedCapabilities ?? []);
  const [capsBusy, setCapsBusy] = useState(false);

  const settingsKey = JSON.stringify(plugin.settings ?? {});
  const capsKey = (plugin.grantedCapabilities ?? []).join(",");
  useEffect(() => {
    setSettingsDraft(plugin.settings ?? {});
  }, [settingsKey, plugin.settings]);
  useEffect(() => {
    setCapsDraft(plugin.grantedCapabilities ?? []);
  }, [capsKey, plugin.grantedCapabilities]);

  const dirtySettings = JSON.stringify(settingsDraft) !== settingsKey;
  const orderedCaps = manifest.capabilities ?? [];
  const dirtyCaps = orderedCaps.filter((cap) => capsDraft.includes(cap)).join(",") !== capsKey;
  const hasEntry = manifestNeedsProcess(manifest);
  const settings = manifest.settings ?? [];

  const toggleEnabled = async (checked: boolean) => {
    if (enabledBusy) return;
    setEnabledBusy(true);
    setLocalError("");
    setLocalMessage("");
    try {
      await callWorkspace("enablePlugin", { id: manifest.id, enabled: checked });
    } catch (err) {
      setLocalError(errorMessage(err));
    } finally {
      setEnabledBusy(false);
    }
  };

  const saveSettings = async () => {
    if (settingsBusy) return;
    setSettingsBusy(true);
    setLocalError("");
    setLocalMessage("");
    try {
      const complete: Record<string, string> = {};
      for (const setting of settings) complete[setting.id] = settingsDraft[setting.id] ?? "";
      await callWorkspace("configurePlugin", { id: manifest.id, settings: complete });
      setLocalMessage(hasEntry ? "设置已保存；进程插件会重启以应用新设置。" : "设置已保存。");
    } catch (err) {
      setLocalError(errorMessage(err));
    } finally {
      setSettingsBusy(false);
    }
  };

  const saveCapabilities = async () => {
    if (capsBusy) return;
    setCapsBusy(true);
    setLocalError("");
    setLocalMessage("");
    try {
      const complete = orderedCaps.filter((cap) => capsDraft.includes(cap));
      await callWorkspace("setPluginCapabilities", { id: manifest.id, capabilities: complete });
      setLocalMessage("能力授权已保存；插件进程按新授权重启，旧的内容授权会被撤销。");
    } catch (err) {
      setLocalError(errorMessage(err));
    } finally {
      setCapsBusy(false);
    }
  };

  const remove = async () => {
    if (removeBusy) return;
    setRemoveBusy(true);
    setLocalError("");
    try {
      await callWorkspace("removePlugin", { id: manifest.id });
      setRemoveOpen(false);
    } catch (err) {
      setLocalError(errorMessage(err));
      setRemoveOpen(false);
    } finally {
      setRemoveBusy(false);
    }
  };

  return (
    <Card data-plugin-id={manifest.id}>
      <CardHeader>
        <div className="flex flex-wrap items-start justify-between gap-3">
          <div className="min-w-0">
            <div className="flex flex-wrap items-center gap-2">
              <CardTitle>{manifest.name}</CardTitle>
              <Badge size="sm" variant="outline" className="font-mono">
                {manifest.id}
              </Badge>
              <Badge size="sm" variant={plugin.enabled ? "success" : "secondary"}>
                {plugin.enabled ? "已启用" : "已停用"}
              </Badge>
              {plugin.enabled ? (
                <Badge size="sm" variant={plugin.ready ? "info" : plugin.problem ? "error" : "warning"}>
                  {plugin.ready ? "已就绪" : plugin.problem ? "有问题" : "启动中"}
                </Badge>
              ) : null}
              {plugin.requests.length > 0 ? (
                <Badge size="sm" variant="secondary">
                  请求 {plugin.requests.length}
                </Badge>
              ) : null}
            </div>
            {manifest.description ? <CardDescription className="mt-2">{manifest.description}</CardDescription> : null}
            <p className="mt-2 text-muted-foreground text-xs">
              {plugin.source?.repo
                ? `来源：GitHub ${plugin.source.repo}${plugin.source.tag ? ` @ ${plugin.source.tag}` : ""}`
                : "来源：本地开发目录或未记录来源"}
              {plugin.source?.installedAt ? ` · 安装于 ${formatTime(plugin.source.installedAt)}` : ""}
            </p>
            {plugin.status ? <p className="mt-1 text-muted-foreground text-xs">插件状态：{plugin.status}</p> : null}
          </div>
          <div className="flex shrink-0 items-center gap-2">
            <div className="flex items-center gap-2">
              <Switch
                aria-label={`启用 ${manifest.name}`}
                checked={plugin.enabled}
                disabled={enabledBusy}
                onCheckedChange={(checked) => void toggleEnabled(Boolean(checked))}
              />
              <span className="text-muted-foreground text-sm">{plugin.enabled ? "启用" : "停用"}</span>
            </div>
            <AlertDialog open={removeOpen} onOpenChange={setRemoveOpen}>
              <Button
                onClick={() => setRemoveOpen(true)}
                size="sm"
                variant="destructive-outline"
              >
                <Trash2 />
                移除
              </Button>
              <AlertDialogContent>
                <AlertDialogHeader>
                  <AlertDialogTitle>移除 {manifest.name}？</AlertDialogTitle>
                  <AlertDialogDescription>
                    会停止插件进程并删除已安装文件和设置；可以重新从 Release 或开发目录安装。
                  </AlertDialogDescription>
                </AlertDialogHeader>
                <AlertDialogFooter>
                  <AlertDialogClose render={<Button variant="outline" />}>取消</AlertDialogClose>
                  <Button
                    loading={removeBusy}
                    onClick={() => void remove()}
                    variant="destructive"
                  >
                    移除插件
                  </Button>
                </AlertDialogFooter>
              </AlertDialogContent>
            </AlertDialog>
          </div>
        </div>
      </CardHeader>
      <CardContent className="flex flex-col gap-4">
        {plugin.problem ? (
          <Alert variant="error">
            <AlertTitle>插件有问题</AlertTitle>
            <AlertDescription>{plugin.problem}</AlertDescription>
          </Alert>
        ) : null}
        {localError ? (
          <Alert variant="error">
            <AlertTitle>操作没有完成</AlertTitle>
            <AlertDescription>{localError}</AlertDescription>
          </Alert>
        ) : null}
        {localMessage ? (
          <Alert variant="success">
            <AlertDescription>{localMessage}</AlertDescription>
          </Alert>
        ) : null}

        {settings.length > 0 ? (
          <>
            <div className="flex flex-col gap-3">
              <div>
                <h3 className="font-medium text-sm">设置</h3>
                <p className="text-muted-foreground text-xs">
                  {hasEntry ? "设置更新后进程插件会重启。" : "这个插件没有独立进程，设置更新会通知已打开的视图。"}
                </p>
              </div>
              {settings.map((setting) => {
                const inputId = `${manifest.id}-setting-${setting.id}`;
                return (
                  <Field key={setting.id}>
                    <FieldLabel htmlFor={inputId}>{setting.label}</FieldLabel>
                    <Input
                      id={inputId}
                      placeholder={setting.kind === "language" ? "语种代码，如 zh、en；留空自动识别" : setting.default ?? ""}
                      value={settingsDraft[setting.id] ?? ""}
                      onChange={(event) =>
                        setSettingsDraft((current) => ({
                          ...current,
                          [setting.id]: event.target.value,
                        }))
                      }
                    />
                    {setting.hint ? <FieldDescription>{setting.hint}</FieldDescription> : null}
                  </Field>
                );
              })}
              <div>
                <Button
                  disabled={!dirtySettings || !plugin.enabled && false}
                  loading={settingsBusy}
                  onClick={() => void saveSettings()}
                  size="sm"
                  variant={dirtySettings ? "default" : "outline"}
                >
                  保存设置
                </Button>
              </div>
            </div>
            {orderedCaps.length > 0 ? <Separator /> : null}
          </>
        ) : null}

        {orderedCaps.length > 0 ? (
          <>
            <div className="flex flex-col gap-3">
              <div>
                <h3 className="font-medium text-sm">能力授权</h3>
                <p className="text-muted-foreground text-xs">
                  清单里声明了不等于获准。逐项决定是否授权；撤销会重启插件进程，正在使用的麦克风、热键和识别会话随之清理。
                </p>
              </div>
              <div className="flex flex-col gap-2">
                {orderedCaps.map((cap) => {
                  const label = capabilityLabels[cap] ?? { title: cap, description: "插件声明的宿主能力。" };
                  const checked = capsDraft.includes(cap);
                  return (
                    <label
                      className="flex cursor-pointer items-start gap-2 rounded-md p-2 hover:bg-accent"
                      key={cap}
                    >
                      <Checkbox
                        checked={checked}
                        onCheckedChange={(next) =>
                          setCapsDraft((current) =>
                            next ? [...new Set([...current, cap])] : current.filter((item) => item !== cap),
                          )
                        }
                      />
                      <span className="min-w-0">
                        <span className="flex items-center gap-2 text-sm">
                          {label.title}
                          <Badge size="sm" className="font-mono" variant="outline">
                            {cap}
                          </Badge>
                        </span>
                        <span className="mt-0.5 block text-muted-foreground text-xs">{label.description}</span>
                      </span>
                    </label>
                  );
                })}
              </div>
              <div>
                <Button
                  disabled={!dirtyCaps}
                  loading={capsBusy}
                  onClick={() => void saveCapabilities()}
                  size="sm"
                  variant={dirtyCaps ? "default" : "outline"}
                >
                  保存能力授权
                </Button>
              </div>
            </div>
            {settings.length > 0 ? null : null}
          </>
        ) : null}

        {settings.length === 0 && orderedCaps.length === 0 ? (
          <p className="text-muted-foreground text-sm">这个插件没有声明设置项或需要授权的宿主能力。</p>
        ) : null}
      </CardContent>
    </Card>
  );
}

function InstallCard() {
  const { callWorkspace, pluginReleases } = useAppState();
  const [repo, setRepo] = useState("");
  const [releases, setReleases] = useState<PluginRelease[] | null>(null);
  const [loadedRepo, setLoadedRepo] = useState("");
  const [selectedTag, setSelectedTag] = useState("");
  const [loadingReleases, setLoadingReleases] = useState(false);
  const [installing, setInstalling] = useState(false);
  const [error, setError] = useState("");
  const [message, setMessage] = useState("");
  const [devBusy, setDevBusy] = useState(false);
  const [devOpen, setDevOpen] = useState(false);

  const releaseItems = useMemo(() => {
    const items: Record<string, string> = {};
    for (const release of releases ?? []) {
      const when = release.publishedAt ? ` · ${formatTime(release.publishedAt)}` : "";
      items[release.tag] = `${release.tag}${release.name ? ` · ${release.name}` : ""}${release.prerelease ? " · 预发布" : ""}${when}`;
    }
    return items;
  }, [releases]);

  const selectedRelease = releases?.find((release) => release.tag === selectedTag);

  const loadReleases = async (event: FormEvent) => {
    event.preventDefault();
    const value = repo.trim();
    if (!value || loadingReleases) return;
    setLoadingReleases(true);
    setError("");
    setMessage("");
    try {
      const list = await pluginReleases(value);
      setReleases(list);
      setLoadedRepo(value);
      setSelectedTag(list[0]?.tag ?? "");
    } catch (err) {
      setReleases(null);
      setLoadedRepo("");
      setSelectedTag("");
      setError(errorMessage(err));
    } finally {
      setLoadingReleases(false);
    }
  };

  const installRelease = async () => {
    if (!loadedRepo || !selectedTag || installing) return;
    setInstalling(true);
    setError("");
    setMessage("");
    try {
      await callWorkspace("installPluginRelease", { repo: loadedRepo, tag: selectedTag });
      setMessage(`已安装或更新 ${loadedRepo} @ ${selectedTag}。安装后默认停用，请启用并逐项授权能力。`);
    } catch (err) {
      setError(errorMessage(err));
    } finally {
      setInstalling(false);
    }
  };

  const pickLocal = async () => {
    if (devBusy) return;
    setDevBusy(true);
    setError("");
    setMessage("");
    try {
      const path = await window.voxHost.pickDirectory();
      if (!path) return;
      await callWorkspace("installPlugin", { path });
      setMessage(`已从本地开发目录安装：${path}。安装后默认停用。`);
    } catch (err) {
      setError(errorMessage(err));
    } finally {
      setDevBusy(false);
    }
  };

  return (
    <Card>
      <CardHeader>
        <CardTitle>安装插件</CardTitle>
        <CardDescription>
          普通安装从 GitHub 仓库的 Release 选择当前系统对应的包；Vox 会核对附件摘要，不 clone 默认分支。同一仓库的新版本会保留原有设置和能力授权。
        </CardDescription>
      </CardHeader>
      <CardContent className="flex flex-col gap-4">
        <form className="flex flex-col gap-3" onSubmit={(event) => void loadReleases(event)}>
          <Field>
            <FieldLabel htmlFor="plugin-repo">GitHub 仓库</FieldLabel>
            <div className="flex w-full flex-col gap-2 sm:flex-row">
              <Input
                id="plugin-repo"
                autoComplete="off"
                placeholder="owner/repo 或 https://github.com/owner/repo"
                value={repo}
                onChange={(event) => setRepo(event.target.value)}
              />
              <Button disabled={!repo.trim() || loadingReleases} loading={loadingReleases} type="submit">
                读取发布
              </Button>
            </div>
            <FieldDescription>通过 voxd 的 GitHub API 读取这个仓库的发布版本和附件。</FieldDescription>
          </Field>
        </form>

        {releases && releases.length > 0 ? (
          <div className="flex flex-col gap-3 rounded-xl border p-4">
            <Field>
              <FieldLabel htmlFor="plugin-release">选择发布版本</FieldLabel>
              <Select
                items={releaseItems}
                onValueChange={(next) => {
                  if (typeof next === "string") setSelectedTag(next);
                }}
                value={selectedTag}
              >
                <SelectTrigger className="w-full" id="plugin-release">
                  <SelectValue placeholder="选择发布版本" />
                </SelectTrigger>
                <SelectContent>
                  {releases.map((release) => (
                    <SelectItem key={release.tag} value={release.tag}>
                      {releaseItems[release.tag]}
                    </SelectItem>
                  ))}
                </SelectContent>
              </Select>
            </Field>
            {selectedRelease ? (
              <div className="flex flex-col gap-2 text-xs">
                <div className="flex flex-wrap gap-1.5">
                  {selectedRelease.prerelease ? <Badge size="sm" variant="warning">预发布</Badge> : null}
                  {selectedRelease.assets?.length ? (
                    selectedRelease.assets.map((asset) => (
                      <Badge key={asset.name} size="sm" variant="outline">
                        {asset.name} · {Math.max(1, Math.round(asset.size / 1024))} KiB
                      </Badge>
                    ))
                  ) : (
                    <span className="text-muted-foreground">这个发布没有附件。</span>
                  )}
                </div>
                {selectedRelease.body ? (
                  <p className="max-h-32 overflow-auto whitespace-pre-wrap text-muted-foreground">
                    {selectedRelease.body}
                  </p>
                ) : null}
              </div>
            ) : null}
            <div>
              <Button
                disabled={!selectedTag}
                loading={installing}
                onClick={() => void installRelease()}
              >
                <Download />
                安装所选 Release
              </Button>
            </div>
          </div>
        ) : releases && releases.length === 0 ? (
          <p className="text-muted-foreground text-sm">这个仓库还没有发布版本。</p>
        ) : null}

        <Collapsible onOpenChange={setDevOpen} open={devOpen}>
          <CollapsibleTrigger render={<Button size="sm" variant="ghost" />}>
            <ChevronDown className={devOpen ? "rotate-180 transition-transform" : "transition-transform"} />
            <FolderOpen />
            开发安装：从本地目录加载
          </CollapsibleTrigger>
          <CollapsibleContent>
            <div className="flex flex-col items-start gap-3 p-3">
              <p className="text-muted-foreground text-xs">
                仅用于开发插件时加载本机目录，不作为普通安装入口；只复制清单、入口程序和页面文件，本地安装没有 Release 来源记录。
              </p>
              <Button loading={devBusy} onClick={() => void pickLocal()} size="sm" variant="outline">
                选择本地插件目录…
              </Button>
            </div>
          </CollapsibleContent>
        </Collapsible>

        {error ? (
          <Alert variant="error">
            <AlertTitle>安装没有完成</AlertTitle>
            <AlertDescription>{error}</AlertDescription>
          </Alert>
        ) : null}
        {message ? (
          <Alert variant="success">
            <AlertDescription>{message}</AlertDescription>
          </Alert>
        ) : null}
      </CardContent>
    </Card>
  );
}

export function PluginsPage() {
  const { workspace, connection, connectionMessage } = useAppState();
  const plugins = workspace?.plugins ?? [];

  return (
    <>
      <PageHeader
        description="插件在独立进程里工作，可以声明选项、自带页面或没有界面。启停插件和逐项授权宿主能力都由用户决定。"
        title="插件"
      />
      <div className="min-h-0 flex-1 overflow-auto p-6">
        <div className="mx-auto flex w-full max-w-4xl flex-col gap-6">
          {connection === "disconnected" ? (
            <Alert variant="warning">
              <AlertTitle>voxd 未连接</AlertTitle>
              <AlertDescription>{connectionMessage || "启动 voxd 后窗口会自动重连。"}</AlertDescription>
            </Alert>
          ) : null}
          {workspace?.problem ? (
            <Alert variant="error">
              <AlertTitle>插件配置无法读取</AlertTitle>
              <AlertDescription>{workspace.problem}</AlertDescription>
            </Alert>
          ) : null}

          <InstallCard />

          <div className="flex flex-col gap-3">
            <div className="flex items-center justify-between">
              <h2 className="font-heading font-semibold text-base">已安装插件</h2>
              <Badge variant="secondary">{plugins.length}</Badge>
            </div>
            {plugins.length === 0 ? (
              <Card>
                <CardContent className="flex flex-col items-center gap-2 py-12 text-center">
                  <span className="flex size-9 items-center justify-center rounded-md border bg-card">
                    <Puzzle className="size-4 text-muted-foreground" />
                  </span>
                  <p className="font-medium text-sm">还没有安装插件</p>
                  <p className="max-w-md text-muted-foreground text-sm">
                    先从上面的 GitHub 仓库 Release 安装，或者在开发时从本地目录加载。
                  </p>
                </CardContent>
              </Card>
            ) : (
              plugins.map((plugin) => <PluginCard key={plugin.manifest.id} plugin={plugin} />)
            )}
          </div>
          {connection === "connecting" && !workspace ? (
            <div className="flex items-center gap-2 text-muted-foreground text-sm">
              <Spinner />
              正在从 voxd 读取插件状态…
            </div>
          ) : null}
        </div>
      </div>
    </>
  );
}
