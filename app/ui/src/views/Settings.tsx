import { ChevronDownIcon, PlusIcon } from "lucide-react";
import { useState, type ReactNode } from "react";
import { Button } from "@/components/ui/button";
import { Collapsible, CollapsiblePanel, CollapsibleTrigger } from "@/components/ui/collapsible";
import { DialogHeader, DialogPanel, DialogTitle } from "@/components/ui/dialog";
import { Field, FieldLabel } from "@/components/ui/field";
import { Input } from "@/components/ui/input";
import { Menu, MenuItem, MenuPopup, MenuTrigger } from "@/components/ui/menu";
import { Switch } from "@/components/ui/switch";
import { Textarea } from "@/components/ui/textarea";
import { toastManager } from "@/components/ui/toast";
import { errorMessage, useAppState } from "@/framework/app-state";
import { LanguageSelect } from "@/views/controls";
import type { ChannelInfo, ScreenState, State } from "@/types";

const fail = (err: unknown) => toastManager.add({ type: "error", title: errorMessage(err) });

/** 不属于哪个插件的那几样：我的语言、模型服务的密钥、开机启动、全部停掉。 */
export function Settings() {
  const { workspace, state, call, callWorkspace, refreshState } = useAppState();
  const [draft, setDraft] = useState<ChannelInfo | null>(null);
  if (!workspace || !state) return null;
  const channels = [...state.channels.list, ...(draft ? [draft] : [])];

  return (
    <>
      <DialogHeader>
        <DialogTitle className="font-medium text-base">设置</DialogTitle>
      </DialogHeader>
      <DialogPanel className="flex flex-col gap-6">
        <div className="divide-y rounded-xl border">
          <Row label="我的语言">
            <LanguageSelect
              className="w-44"
              onChange={(language) => void callWorkspace("setPersonalLanguage", { language }).catch(fail)}
              value={workspace.personalLanguage ?? ""}
            />
          </Row>
          <Row label="登录时启动">
            <Switch
              aria-label="登录时启动"
              checked={state.autostart.enabled}
              onCheckedChange={(enabled) => void call("setAutostart", { enabled }).then(refreshState).catch(fail)}
            />
          </Row>
          <ScreenRows screen={state.screen} />
        </div>

        <section className="flex flex-col gap-2">
          <div className="flex h-7 items-center justify-between">
            <h3 className="text-muted-foreground text-sm">模型服务</h3>
            <Menu>
              <MenuTrigger render={<Button aria-label="添加模型服务" size="icon-sm" title="添加模型服务" variant="ghost" />}>
                <PlusIcon />
              </MenuTrigger>
              <MenuPopup align="end">
                {state.protocols.map((p) => (
                  <MenuItem
                    key={p.driver}
                    onClick={() =>
                      setDraft({ id: "", name: p.name, driver: p.driver, key: false, models: p.models ?? [] })
                    }
                  >
                    {p.name}
                  </MenuItem>
                ))}
              </MenuPopup>
            </Menu>
          </div>
          {state.channels.error ? <p className="wrap-anywhere text-destructive-foreground text-sm">{state.channels.error}</p> : null}
          <div className="divide-y rounded-xl border">
            {channels.map((c) => (
              <Channel channel={c} key={c.id || "new"} onClose={() => setDraft(null)} />
            ))}
          </div>
        </section>

        <Button
          className="self-start"
          onClick={() => {
            // 只关窗口，插件还会继续；这个才是都停下。
            void call("quit")
              .catch(() => undefined)
              .then(() => window.close());
          }}
          size="sm"
          variant="destructive-outline"
        >
          停止全部插件并退出
        </Button>
      </DialogPanel>
    </>
  );
}

/** 屏幕字幕平时点得穿。要拖动、往回翻，在这里或用热键切换。 */
function ScreenRows({ screen }: { screen: ScreenState }) {
  const { call, refreshState } = useAppState();
  const set = (method: string, on: boolean) => void call(method, { on }).then(refreshState).catch(fail);
  const { hotkey } = screen;
  return (
    <>
      <Row label="屏幕字幕" note={screen.problem}>
        <Button onClick={() => set("setScreenGrab", !screen.grab)} size="sm" variant="outline">
          {screen.grab ? "完成" : "移动"}
        </Button>
      </Row>
      {hotkey.supported ? (
        <Row label="移动字幕的热键" note={hotkey.error}>
          {hotkey.trigger ? <span className="text-muted-foreground text-sm">{hotkey.trigger}</span> : null}
          <Switch
            aria-label="移动字幕的热键"
            checked={hotkey.active || hotkey.binding}
            onCheckedChange={(on) => set("setScreenHotkey", on)}
          />
        </Row>
      ) : null}
    </>
  );
}

function Row({ label, note, children }: { label: string; note?: string; children: ReactNode }) {
  return (
    <div className="flex min-h-12 items-center gap-4 px-3 py-2">
      <div className="min-w-0 flex-1">
        <span className="text-sm">{label}</span>
        {note ? <p className="wrap-anywhere text-destructive-foreground text-sm">{note}</p> : null}
      </div>
      {children}
    </div>
  );
}

function Channel({ channel, onClose }: { channel: ChannelInfo; onClose: () => void }) {
  const { state, call, refreshState } = useAppState();
  const isNew = !channel.id;
  const protocol = state?.protocols.find((p) => p.driver === channel.driver);
  const [open, setOpen] = useState(isNew);
  const [name, setName] = useState(channel.name);
  const [endpoint, setEndpoint] = useState(channel.endpoint ?? "");
  const [models, setModels] = useState(() => channel.models.map((m) => m.id).join("\n"));
  const [key, setKey] = useState("");
  const [error, setError] = useState("");
  const [busy, setBusy] = useState(false);

  const run = async (work: () => Promise<void>) => {
    setBusy(true);
    setError("");
    try {
      await work();
      await refreshState();
      setOpen(false);
      setKey("");
      onClose();
    } catch (err) {
      setError(errorMessage(err));
    } finally {
      setBusy(false);
    }
  };

  const save = () =>
    run(async () => {
      const ids = models.split("\n").map((m) => m.trim()).filter(Boolean);
      const old = new Map(channel.models.map((m) => [m.id, m]));
      const next = {
        id: channel.id,
        name,
        driver: channel.driver,
        endpoint,
        models: ids.map((id) => ({ id, title: old.get(id)?.title, api: old.get(id)?.api })),
      };
      const saved = await call<{ id: string; state: State }>("saveChannel", { channel: next });
      if (key.trim()) await call("setKey", { id: saved.id, key: key.trim() });
    });

  return (
    <Collapsible
      onOpenChange={(v) => {
        setOpen(v);
        if (!v && isNew) onClose();
      }}
      open={open}
    >
      <CollapsibleTrigger className="group flex min-h-12 w-full cursor-pointer items-center gap-3 px-3 text-start text-sm outline-none focus-visible:ring-2 focus-visible:ring-ring">
        <span className="min-w-0 flex-1 truncate">{channel.name}</span>
        {channel.key ? null : <span className="text-muted-foreground">没有密钥</span>}
        <ChevronDownIcon className="size-4 text-muted-foreground transition-transform group-data-panel-open:rotate-180" />
      </CollapsibleTrigger>
      <CollapsiblePanel>
        <form
          className="flex flex-col gap-4 px-3 pt-1 pb-3"
          onSubmit={(e) => {
            e.preventDefault();
            void save();
          }}
        >
          <Field>
            <FieldLabel>密钥</FieldLabel>
            <Input
              autoComplete="off"
              nativeInput
              onChange={(e) => setKey(e.target.value)}
              placeholder={channel.key ? "已保存" : ""}
              type="password"
              value={key}
            />
          </Field>
          <Field>
            <FieldLabel>名称</FieldLabel>
            <Input nativeInput onChange={(e) => setName(e.target.value)} value={name} />
          </Field>
          <Field>
            <FieldLabel>地址</FieldLabel>
            <Input nativeInput onChange={(e) => setEndpoint(e.target.value)} placeholder={protocol?.endpoint} spellCheck={false} value={endpoint} />
          </Field>
          <Field>
            <FieldLabel>模型</FieldLabel>
            <Textarea className="max-h-48 *:overflow-y-auto" onChange={(e) => setModels(e.target.value)} placeholder="每行一个" spellCheck={false} value={models} />
          </Field>
          {error ? <p className="wrap-anywhere text-destructive-foreground text-sm">{error}</p> : null}
          <div className="flex justify-between">
            {isNew ? (
              <span />
            ) : (
              <Button
                disabled={busy}
                onClick={() => void run(async () => void (await call("deleteChannel", { id: channel.id })))}
                size="sm"
                variant="destructive-outline"
              >
                删除
              </Button>
            )}
            <Button loading={busy} size="sm" type="submit">
              保存
            </Button>
          </div>
        </form>
      </CollapsiblePanel>
    </Collapsible>
  );
}
