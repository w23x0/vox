import { ChevronDownIcon } from "lucide-react";
import { useState } from "react";
import {
  AlertDialog,
  AlertDialogClose,
  AlertDialogFooter,
  AlertDialogHeader,
  AlertDialogPopup,
  AlertDialogTitle,
} from "@/components/ui/alert-dialog";
import { Button } from "@/components/ui/button";
import { Dialog, DialogClose, DialogFooter, DialogHeader, DialogPanel, DialogPopup, DialogTitle } from "@/components/ui/dialog";
import { Field, FieldLabel } from "@/components/ui/field";
import { Input } from "@/components/ui/input";
import { Menu, MenuItem, MenuPopup, MenuTrigger } from "@/components/ui/menu";
import { Select, SelectItem, SelectPopup, SelectTrigger, SelectValue } from "@/components/ui/select";
import { toastManager } from "@/components/ui/toast";
import { errorMessage, useAppState } from "@/framework/app-state";
import { cn } from "@/lib/utils";
import { LanguageSelect } from "@/views/controls";
import type { PluginState, Setting } from "@/types";

/** 插件的名字，点开是平时用不到的那几样。 */
export function PluginMenu({ plugin, large }: { plugin: PluginState; large?: boolean }) {
  const { callWorkspace } = useAppState();
  const { manifest, source } = plugin;
  const [open, setOpen] = useState<"" | "options" | "remove">("");

  const update = async () => {
    const work = callWorkspace("installPluginRelease", { repo: source?.repo }).then(
      (w) => w?.plugins.find((p) => p.manifest.id === manifest.id)?.source?.tag ?? "",
    );
    await toastManager
      .promise(work, {
        loading: `正在更新 ${manifest.name}`,
        success: (tag: string) => (tag === source?.tag ? "已经是最新版本" : `已更新到 ${tag}`),
        error: (err: unknown) => errorMessage(err),
      })
      .catch(() => undefined);
  };

  return (
    <>
      <Menu>
        <MenuTrigger
          className={cn(
            "inline-flex min-w-0 max-w-full cursor-pointer items-center rounded-lg outline-none hover:bg-accent focus-visible:ring-2 focus-visible:ring-ring data-popup-open:bg-accent",
            large ? "gap-2 px-3 py-1 text-2xl tracking-tight" : "h-7 gap-1 px-2 font-medium text-sm",
          )}
        >
          <span className="truncate">{manifest.name}</span>
          <ChevronDownIcon className={cn("shrink-0 text-muted-foreground", large ? "size-4.5" : "size-3.5")} />
        </MenuTrigger>
        <MenuPopup align={large ? "center" : "start"}>
          {manifest.settings?.length ? <MenuItem onClick={() => setOpen("options")}>选项</MenuItem> : null}
          {source?.repo ? <MenuItem onClick={() => void update()}>更新</MenuItem> : null}
          <MenuItem onClick={() => setOpen("remove")} variant="destructive">
            移除
          </MenuItem>
        </MenuPopup>
      </Menu>
      <Dialog onOpenChange={(v) => setOpen(v ? "options" : "")} open={open === "options"}>
        <DialogPopup closeProps={{ "aria-label": "关闭" }}>
          <Options onDone={() => setOpen("")} plugin={plugin} />
        </DialogPopup>
      </Dialog>
      <AlertDialog onOpenChange={(v) => setOpen(v ? "remove" : "")} open={open === "remove"}>
        <AlertDialogPopup className="max-w-sm">
          <AlertDialogHeader>
            <AlertDialogTitle className="font-medium text-base leading-normal">移除{` ${manifest.name} `}和它的选项？</AlertDialogTitle>
          </AlertDialogHeader>
          <AlertDialogFooter variant="bare">
            <AlertDialogClose render={<Button variant="ghost" />}>取消</AlertDialogClose>
            <Button
              onClick={() => {
                callWorkspace("removePlugin", { id: manifest.id }).catch((err) =>
                  toastManager.add({ type: "error", title: errorMessage(err) }),
                );
              }}
              variant="destructive"
            >
              移除
            </Button>
          </AlertDialogFooter>
        </AlertDialogPopup>
      </AlertDialog>
    </>
  );
}

function Options({ plugin, onDone }: { plugin: PluginState; onDone: () => void }) {
  const { callWorkspace } = useAppState();
  const [values, setValues] = useState(plugin.settings);
  const [error, setError] = useState("");
  const [saving, setSaving] = useState(false);
  const settings = plugin.manifest.settings ?? [];

  const save = async () => {
    setSaving(true);
    try {
      await callWorkspace("configurePlugin", { id: plugin.manifest.id, settings: values });
      onDone();
    } catch (err) {
      setError(errorMessage(err));
      setSaving(false);
    }
  };

  return (
    <form
      className="contents"
      onSubmit={(e) => {
        e.preventDefault();
        void save();
      }}
    >
      <DialogHeader>
        <DialogTitle className="font-medium text-base">{plugin.manifest.name}</DialogTitle>
      </DialogHeader>
      <DialogPanel className="flex flex-col gap-4">
        {settings.map((s) => (
          <Field key={s.id}>
            <FieldLabel>{s.label}</FieldLabel>
            <OptionInput onChange={(v) => setValues((old) => ({ ...old, [s.id]: v }))} setting={s} value={values[s.id] ?? ""} />
          </Field>
        ))}
        {error ? <p className="wrap-anywhere text-destructive-foreground text-sm">{error}</p> : null}
      </DialogPanel>
      <DialogFooter variant="bare">
        <DialogClose render={<Button variant="ghost" />}>取消</DialogClose>
        <Button loading={saving} type="submit">
          保存
        </Button>
      </DialogFooter>
    </form>
  );
}

function OptionInput({ setting, value, onChange }: { setting: Setting; value: string; onChange: (value: string) => void }) {
  const { state } = useAppState();
  if (setting.kind === "language") {
    return <LanguageSelect empty={setting.required ? undefined : setting.hint || "不指定"} onChange={onChange} value={value} />;
  }
  if (setting.kind === "model") {
    const items = (setting.models ?? []).map((m) => ({
      value: m,
      label: state?.models.find((x) => x.model === m)?.title || m,
    }));
    return (
      <Select items={items} onValueChange={(v) => onChange(String(v))} value={value}>
        <SelectTrigger>
          <SelectValue />
        </SelectTrigger>
        <SelectPopup alignItemWithTrigger={false}>
          {items.map((i) => (
            <SelectItem key={i.value} value={i.value}>
              {i.label}
            </SelectItem>
          ))}
        </SelectPopup>
      </Select>
    );
  }
  return (
    <Input nativeInput onChange={(e) => onChange(e.target.value)} placeholder={setting.hint} spellCheck={false} value={value} />
  );
}
