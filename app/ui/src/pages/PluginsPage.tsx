import { useEffect, useMemo, useState, type FormEvent } from "react";
import { ChevronDown, Download, FolderOpen, Trash2 } from "lucide-react";
import { errorMessage, useAppState } from "@/framework/app-state";
import { formatTime, manifestNeedsProcess, capabilityLabels } from "@/lib/workspace";
import { PageHeader } from "@/components/PageHeader";
import type { PluginRelease, PluginState } from "@/types";
import { Alert, AlertDescription } from "@/components/ui/alert";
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
import { Switch } from "@/components/ui/switch";

function PluginCard({ plugin }: { plugin: PluginState }) {
  const { callWorkspace } = useAppState();
  const manifest = plugin.manifest;
  const settings = manifest.settings ?? [];
  const orderedCaps = manifest.capabilities ?? [];
  const hasDetails = settings.length > 0 || orderedCaps.length > 0;
  const [open, setOpen] = useState(false);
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
  const dirtyCaps = orderedCaps.filter((cap) => capsDraft.includes(cap)).join(",") !== capsKey;
  const hasEntry = manifestNeedsProcess(manifest);
  const source = plugin.source?.repo
    ? `${plugin.source.repo}${plugin.source.tag ? ` @ ${plugin.source.tag}` : ""}`
    : "本地安装";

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
      setLocalMessage(hasEntry ? "设置已保存，插件已重启。" : "设置已保存。");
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
      setLocalMessage("授权已保存，插件已重启。");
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
      <CardHeader className="p-4">
        <div className="flex flex-wrap items-start justify-between gap-3">
          <div className="min-w-0 flex-1">
            <div className="flex flex-wrap items-center gap-2">
              <CardTitle className="text-base">{manifest.name}</CardTitle>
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
            {manifest.description ? (
              <CardDescription className="mt-1 line-clamp-2 text-xs">{manifest.description}</CardDescription>
            ) : null}
            <p className="mt-1 text-muted-foreground text-xs">
              {source}
              {plugin.source?.installedAt ? ` · ${formatTime(plugin.source.installedAt)}` : ""}
              {plugin.status ? ` · ${plugin.status}` : ""}
            </p>
          </div>
          <div className="flex shrink-0 items-center gap-1.5">
            <div className="mr-1 flex items-center gap-2">
              <Switch
                aria-label={`启用 ${manifest.name}`}
                checked={plugin.enabled}
                disabled={enabledBusy}
                onCheckedChange={(checked) => void toggleEnabled(Boolean(checked))}
              />
            </div>
            {hasDetails ? (
              <Button
                aria-expanded={open}
                onClick={() => setOpen((value) => !value)}
                size="sm"
                variant="ghost"
              >
                <ChevronDown className={open ? "rotate-180 transition-transform" : "transition-transform"} />
                设置
              </Button>
            ) : null}
            <AlertDialog onOpenChange={setRemoveOpen} open={removeOpen}>
              <Button
                aria-label={`移除 ${manifest.name}`}
                onClick={() => setRemoveOpen(true)}
                size="icon-sm"
                title="移除插件"
                variant="ghost"
              >
                <Trash2 />
              </Button>
              <AlertDialogContent>
                <AlertDialogHeader>
                  <AlertDialogTitle>移除 {manifest.name}？</AlertDialogTitle>
                  <AlertDialogDescription>
                    会停止插件并删除已安装文件和设置，之后可以重新安装。
                  </AlertDialogDescription>
                </AlertDialogHeader>
                <AlertDialogFooter>
                  <AlertDialogClose render={<Button variant="outline" />}>取消</AlertDialogClose>
                  <Button loading={removeBusy} onClick={() => void remove()} variant="destructive">
                    移除插件
                  </Button>
                </AlertDialogFooter>
              </AlertDialogContent>
            </AlertDialog>
          </div>
        </div>
      </CardHeader>
      {plugin.problem || localError ? (
        <div className="px-4 pb-3">
          <Alert variant="error">
            <AlertDescription>{plugin.problem || localError}</AlertDescription>
          </Alert>
        </div>
      ) : null}
      {localMessage ? <p className="px-4 pb-3 text-success-foreground text-xs">{localMessage}</p> : null}

      {hasDetails ? (
        <Collapsible onOpenChange={setOpen} open={open}>
          <CollapsibleContent>
            <CardContent className="flex flex-col gap-4 border-t p-4">
              <p className="font-mono text-muted-foreground text-xs">{manifest.id}</p>
              {settings.length > 0 ? (
                <div className="flex flex-col gap-3">
                  <h3 className="font-medium text-sm">设置</h3>
                  <div className="grid gap-3 sm:grid-cols-2">
                    {settings.map((setting) => {
                      const inputId = `${manifest.id}-setting-${setting.id}`;
                      return (
                        <Field key={setting.id}>
                          <FieldLabel htmlFor={inputId}>{setting.label}</FieldLabel>
                          <Input
                            id={inputId}
                            placeholder={setting.kind === "language" ? "如 zh、en；留空自动识别" : setting.default ?? ""}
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
                  </div>
                  <div>
                    <Button
                      disabled={!dirtySettings}
                      loading={settingsBusy}
                      onClick={() => void saveSettings()}
                      size="sm"
                      variant={dirtySettings ? "default" : "outline"}
                    >
                      保存设置
                    </Button>
                  </div>
                </div>
              ) : null}

              {settings.length > 0 && orderedCaps.length > 0 ? <Separator /> : null}

              {orderedCaps.length > 0 ? (
                <div className="flex flex-col gap-3">
                  <div>
                    <h3 className="font-medium text-sm">能力授权</h3>
                    <p className="text-muted-foreground text-xs">逐项授权；撤销后插件会重启。</p>
                  </div>
                  <div className="grid gap-2 sm:grid-cols-2">
                    {orderedCaps.map((cap) => {
                      const label = capabilityLabels[cap] ?? { title: cap, description: "" };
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
                              <span className="font-mono text-muted-foreground text-xs">{cap}</span>
                            </span>
                            {label.description ? (
                              <span className="mt-0.5 block text-muted-foreground text-xs">
                                {label.description}
                              </span>
                            ) : null}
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
              ) : null}
            </CardContent>
          </CollapsibleContent>
        </Collapsible>
      ) : null}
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
      setMessage(`已安装 ${loadedRepo} @ ${selectedTag}，默认停用。`);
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
      setMessage("已从本地目录安装，默认停用。");
    } catch (err) {
      setError(errorMessage(err));
    } finally {
      setDevBusy(false);
    }
  };

  return (
    <Card>
      <CardHeader className="p-4 pb-3">
        <CardTitle className="text-base">从 GitHub 安装</CardTitle>
      </CardHeader>
      <CardContent className="flex flex-col gap-3 p-4 pt-0">
        <form className="flex flex-col gap-2 sm:flex-row" onSubmit={(event) => void loadReleases(event)}>
          <Input
            aria-label="GitHub 仓库"
            autoComplete="off"
            id="plugin-repo"
            placeholder="owner/repo 或 https://github.com/owner/repo"
            value={repo}
            onChange={(event) => setRepo(event.target.value)}
          />
          <Button disabled={!repo.trim() || loadingReleases} loading={loadingReleases} type="submit">
            读取发布
          </Button>
        </form>

        {releases && releases.length > 0 ? (
          <div className="flex flex-col gap-3 rounded-xl border p-3">
            <div className="flex flex-col gap-2 sm:flex-row">
              <Select
                items={releaseItems}
                onValueChange={(next) => {
                  if (typeof next === "string") setSelectedTag(next);
                }}
                value={selectedTag}
              >
                <SelectTrigger aria-label="选择发布版本" className="w-full flex-1" id="plugin-release">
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
              <Button disabled={!selectedTag} loading={installing} onClick={() => void installRelease()}>
                <Download />
                安装所选 Release
              </Button>
            </div>
            {selectedRelease ? (
              <div className="flex flex-col gap-1.5">
                <div className="flex flex-wrap gap-1.5">
                  {selectedRelease.prerelease ? (
                    <Badge size="sm" variant="warning">
                      预发布
                    </Badge>
                  ) : null}
                  {selectedRelease.assets?.length ? (
                    selectedRelease.assets.map((asset) => (
                      <Badge key={asset.name} size="sm" variant="outline">
                        {asset.name}
                      </Badge>
                    ))
                  ) : (
                    <span className="text-muted-foreground text-xs">这个发布没有附件。</span>
                  )}
                </div>
                {selectedRelease.body ? (
                  <p className="max-h-24 overflow-auto whitespace-pre-wrap text-muted-foreground text-xs">
                    {selectedRelease.body}
                  </p>
                ) : null}
              </div>
            ) : null}
          </div>
        ) : releases && releases.length === 0 ? (
          <p className="text-muted-foreground text-xs">这个仓库还没有发布版本。</p>
        ) : null}

        <Collapsible onOpenChange={setDevOpen} open={devOpen}>
          <CollapsibleTrigger render={<Button className="text-muted-foreground" size="sm" variant="ghost" />}>
            <ChevronDown className={devOpen ? "rotate-180 transition-transform" : "transition-transform"} />
            <FolderOpen />
            开发安装：选择本地目录
          </CollapsibleTrigger>
          <CollapsibleContent>
            <div className="flex flex-col items-start gap-2 p-2">
              <p className="text-muted-foreground text-xs">仅开发时加载本机插件目录。</p>
              <Button loading={devBusy} onClick={() => void pickLocal()} size="sm" variant="outline">
                选择目录…
              </Button>
            </div>
          </CollapsibleContent>
        </Collapsible>

        {error ? (
          <Alert variant="error">
            <AlertDescription>{error}</AlertDescription>
          </Alert>
        ) : null}
        {message ? <p className="text-success-foreground text-xs">{message}</p> : null}
      </CardContent>
    </Card>
  );
}

export function PluginsPage() {
  const { workspace, connection, connectionMessage } = useAppState();
  const plugins = workspace?.plugins ?? [];

  return (
    <>
      <PageHeader title="插件" />
      <div className="min-h-0 flex-1 overflow-auto px-5 py-4">
        <div className="mx-auto flex w-full max-w-4xl flex-col gap-4">
          {connection === "disconnected" ? (
            <Alert variant="warning">
              <AlertDescription>
                {connectionMessage || "Vox 后台没有运行，启动后窗口会自动重新连接。"}
              </AlertDescription>
            </Alert>
          ) : null}
          {workspace?.problem ? (
            <Alert variant="error">
              <AlertDescription>{workspace.problem}</AlertDescription>
            </Alert>
          ) : null}

          <InstallCard />

          <div className="flex flex-col gap-2">
            <div className="flex items-center gap-2">
              <h2 className="font-medium text-sm">已安装</h2>
              <Badge size="sm" variant="secondary">
                {plugins.length}
              </Badge>
            </div>
            {plugins.length === 0 ? (
              <div className="rounded-xl border border-dashed px-6 py-8 text-center text-muted-foreground text-sm">
                还没有安装插件
              </div>
            ) : (
              <div className="flex flex-col gap-2">
                {plugins.map((plugin) => (
                  <PluginCard key={plugin.manifest.id} plugin={plugin} />
                ))}
              </div>
            )}
          </div>
        </div>
      </div>
    </>
  );
}
