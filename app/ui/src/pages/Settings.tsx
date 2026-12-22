import { ChevronRightIcon, PlusIcon, XIcon } from "lucide-react";
import { useState } from "react";
import { Button } from "@/components/ui/button";
import { Collapsible, CollapsiblePanel, CollapsibleTrigger } from "@/components/ui/collapsible";
import { Input } from "@/components/ui/input";
import { Menu, MenuItem, MenuPopup, MenuTrigger } from "@/components/ui/menu";
import { Switch } from "@/components/ui/switch";
import { useAppState } from "@/framework/app-state";
import { useAction } from "@/lib/use-action";
import { Confirm } from "@/parts/Confirm";
import { Page, Problem, Row, Section } from "@/parts/layout";
import { Pick } from "@/parts/Pick";
import { TextSetting } from "@/parts/TextSetting";
import type { ChannelInfo, ProtocolInfo, State } from "@/types";

// 改完后台就生效，再把最新状态读回来。
function useSettingsAction() {
  const { call, refreshState } = useAppState();
  const action = useAction();
  const act = (method: string, params?: unknown) =>
    action.run(async () => {
      await call(method, params);
      await refreshState();
    });
  return { ...action, act };
}

export function Settings({ state, model }: { state: State; model?: string }) {
  const channels = state.channels.list;
  // 为某个模型而来时展开它的渠道；一把密钥都没填时展开第一个，让人知道从哪开始。
  const wanted = channels.find((item) => item.models.some((m) => m.id === model));
  const first = channels.some((item) => item.key) ? undefined : channels[0];
  const open = (wanted ?? first)?.id;
  return (
    <Page title="设置">
      <div className="flex flex-col gap-2">
        <Section
          title="渠道和密钥"
          note="所有插件共用。插件只按模型名调用，看不到密钥。"
          action={<NewChannel protocols={state.protocols} channels={channels} />}
        >
          {channels.map((item) => (
            <Channel
              key={item.id}
              channel={item}
              protocol={state.protocols.find((p) => p.driver === item.driver)}
              defaultOpen={item.id === open}
            />
          ))}
          {channels.length === 0 ? <Row title="还没有渠道" /> : null}
        </Section>
        <Problem className="px-4" text={state.channels.error} />
      </div>
      <General state={state} />
    </Page>
  );
}

function General({ state }: { state: State }) {
  const { call } = useAppState();
  const { busy, error, run, act } = useSettingsAction();
  return (
    <Section title="Vox">
      <Row title="登录时自动启动" below={<Problem text={error || state.autostart.error} />}>
        <Switch
          aria-label="登录时自动启动"
          checked={state.autostart.enabled}
          disabled={busy}
          onCheckedChange={(enabled) => void act("setAutostart", { enabled })}
        />
      </Row>
      <Row title="退出 Vox" note="只关掉这个界面，Vox 仍在后台运行。退出后所有插件都会停下。">
        <Confirm
          trigger={<Button variant="outline" disabled={busy} />}
          title="退出 Vox？"
          text="所有插件都会停下，正在进行的收发也会中断。"
          action="退出"
          onConfirm={() =>
            void run(async () => {
              await call("quit");
              window.close();
            })
          }
        />
      </Row>
    </Section>
  );
}

function Channel({
  channel,
  protocol,
  defaultOpen,
}: {
  channel: ChannelInfo;
  protocol: ProtocolInfo | undefined;
  defaultOpen: boolean;
}) {
  const { busy, error, act } = useSettingsAction();
  const [key, setKey] = useState("");
  const save = (change: Partial<ChannelInfo>) => {
    const next = { ...channel, ...change };
    return act("saveChannel", {
      channel: {
        id: next.id,
        name: next.name,
        driver: next.driver,
        endpoint: next.endpoint ?? "",
        models: next.models.map(({ id, title, api }) => ({ id, title, api })),
      },
    });
  };
  return (
    <Collapsible defaultOpen={defaultOpen}>
      <CollapsibleTrigger className="group flex w-full cursor-pointer items-center gap-3 rounded-xl px-4 py-3 text-left text-sm outline-none ring-ring focus-visible:ring-2 focus-visible:ring-inset">
        <ChevronRightIcon className="size-4 shrink-0 text-muted-foreground transition-transform group-data-panel-open:rotate-90" />
        <span className="min-w-0 flex-1 truncate">{channel.name}</span>
        <span className="text-muted-foreground text-xs">
          {channel.key ? `已填密钥 · ${channel.models.length} 个模型` : "未填密钥"}
        </span>
      </CollapsibleTrigger>
      <CollapsiblePanel>
        <div className="border-t ps-7 *:not-first:border-t">
          <Row title="密钥" note={channel.key ? "已保存，不会再显示出来。" : undefined} below={<Problem text={error} />}>
            <form
              className="flex gap-2"
              onSubmit={(event) => {
                event.preventDefault();
                void act("setKey", { id: channel.id, key }).then((ok) => ok && setKey(""));
              }}
            >
              <Input
                aria-label={`${channel.name} 的密钥`}
                autoComplete="off"
                className="w-72"
                placeholder={channel.key ? "填新的来更换" : "粘贴密钥"}
                type="password"
                value={key}
                onChange={(event) => setKey(event.currentTarget.value)}
              />
              {channel.key && key.trim() === "" ? (
                <Button variant="outline" disabled={busy} onClick={() => void act("clearKey", { id: channel.id })}>
                  清除
                </Button>
              ) : (
                <Button type="submit" disabled={busy || key.trim() === ""}>
                  保存
                </Button>
              )}
            </form>
          </Row>
          <Row title="名字">
            <TextSetting
              label={`${channel.name} 的名字`}
              value={channel.name}
              disabled={busy}
              onSave={(name) => void save({ name })}
            />
          </Row>
          <Row title="地址" note="留空用官方地址。">
            <TextSetting
              label={`${channel.name} 的地址`}
              value={channel.endpoint ?? ""}
              placeholder={protocol?.endpoint}
              disabled={busy}
              onSave={(endpoint) => void save({ endpoint })}
            />
          </Row>
          <Models channel={channel} protocol={protocol} busy={busy} onSave={(models) => save({ models })} />
          <Row title="删除渠道" note="连同它的模型和密钥。">
            <Confirm
              trigger={<Button variant="destructive-outline" disabled={busy} />}
              title={`删除 ${channel.name}？`}
              text="渠道、它的模型和密钥都会删掉。"
              action="删除"
              onConfirm={() => void act("deleteChannel", { id: channel.id })}
            />
          </Row>
        </div>
      </CollapsiblePanel>
    </Collapsible>
  );
}

function Models({
  channel,
  protocol,
  busy,
  onSave,
}: {
  channel: ChannelInfo;
  protocol: ProtocolInfo | undefined;
  busy: boolean;
  onSave: (models: ChannelInfo["models"]) => Promise<boolean>;
}) {
  const [name, setName] = useState("");
  const [api, setApi] = useState("");
  const apis = protocol?.apis ?? [];
  return (
    <div className="flex flex-col gap-1 px-4 py-3">
      <div className="text-sm">模型</div>
      <ul>
        {channel.models.map((item) => (
          <li key={item.id} className="group/model flex min-h-8 items-center gap-3 text-xs">
            <span className="min-w-0 flex-1">
              {item.title ? <span className="me-2">{item.title}</span> : null}
              <span className="text-muted-foreground">{item.id}</span>
              {/* 没填密钥已经写在渠道上，不逐个模型重复 */}
              {channel.key ? <Problem text={item.unavailable} /> : null}
            </span>
            <Button
              aria-label={`移除 ${item.id}`}
              className="opacity-0 focus-visible:opacity-100 group-hover/model:opacity-100"
              size="icon-xs"
              title="移除"
              variant="ghost"
              disabled={busy}
              onClick={() => void onSave(channel.models.filter((other) => other.id !== item.id))}
            >
              <XIcon />
            </Button>
          </li>
        ))}
      </ul>
      <form
        className="mt-1 flex gap-2"
        onSubmit={(event) => {
          event.preventDefault();
          void onSave([...channel.models, { id: name.trim(), api: api || undefined }]).then((ok) => ok && setName(""));
        }}
      >
        <Input
          aria-label={`给 ${channel.name} 加模型`}
          placeholder="加一个模型名"
          value={name}
          onChange={(event) => setName(event.currentTarget.value)}
        />
        {apis.length > 0 ? (
          <Pick
            label="接口类型"
            value={api}
            options={[{ value: "", label: "自动判断接口" }, ...apis.map((item) => ({ value: item.id, label: item.title }))]}
            onChange={setApi}
          />
        ) : null}
        <Button type="submit" variant="outline" disabled={busy || name.trim() === ""}>
          添加
        </Button>
      </form>
    </div>
  );
}

// 选协议就建好，带上它的已知模型；名字和地址展开后再改。
function NewChannel({ protocols, channels }: { protocols: ProtocolInfo[]; channels: ChannelInfo[] }) {
  const { busy, error, act } = useSettingsAction();
  const create = (protocol: ProtocolInfo) => {
    let name = protocol.name;
    for (let i = 2; channels.some((item) => item.name === name); i++) name = `${protocol.name} ${i}`;
    const models = (protocol.models ?? []).map(({ id, title }) => ({ id, title }));
    void act("saveChannel", { channel: { id: "", name, driver: protocol.driver, models } });
  };
  return (
    <div className="flex items-center gap-3">
      <Problem text={error} />
      <Menu>
        <MenuTrigger render={<Button size="sm" variant="ghost" disabled={busy} />}>
          <PlusIcon />
          添加渠道
        </MenuTrigger>
        <MenuPopup align="end">
          {protocols.map((item) => (
            <MenuItem key={item.driver} onClick={() => create(item)}>
              {item.name}
            </MenuItem>
          ))}
        </MenuPopup>
      </Menu>
    </div>
  );
}
