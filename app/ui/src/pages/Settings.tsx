import { useState } from "react";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { Switch } from "@/components/ui/switch";
import { useAppState } from "@/framework/app-state";
import { useAction } from "@/lib/use-action";
import { Confirm } from "@/parts/Confirm";
import { Pick } from "@/parts/Pick";
import { Problem } from "@/parts/Problem";
import type { ChannelInfo, ProtocolInfo } from "@/types";

export function Settings() {
  const { state, call, refreshState } = useAppState();
  const { busy, error, run } = useAction();
  if (!state) return null;
  return (
    <div className="flex flex-col gap-8">
      <section className="flex flex-col gap-3">
        <h2 className="font-medium">渠道和密钥</h2>
        <p className="text-muted-foreground text-sm">所有插件共用。插件只能按模型名调用，看不到密钥。</p>
        <Problem text={state.channels.error} />
        {state.channels.list.map((item) => (
          <Channel key={item.id} channel={item} protocol={state.protocols.find((p) => p.driver === item.driver)} />
        ))}
        <NewChannel protocols={state.protocols} />
      </section>
      <section className="flex flex-col gap-3">
        <h2 className="font-medium">Vox</h2>
        <label className="flex items-center gap-3 text-sm">
          <Switch
            checked={state.autostart.enabled}
            disabled={busy}
            onCheckedChange={(enabled) =>
              void run(async () => {
                await call("setAutostart", { enabled });
                await refreshState();
              })
            }
          />
          登录时自动启动
        </label>
        <Problem text={error || state.autostart.error} />
        <p className="text-muted-foreground text-sm">关掉这个界面后，Vox 仍在后台运行，插件照常工作。</p>
        <div>
          <Confirm
            trigger={<Button variant="outline" disabled={busy} />}
            title="退出 Vox？"
            text="所有插件都会停下，正在进行的收发也会中断。"
            action="退出 Vox"
            onConfirm={() =>
              void run(async () => {
                await call("quit");
                window.close();
              })
            }
          />
        </div>
      </section>
    </div>
  );
}

function Channel({ channel, protocol }: { channel: ChannelInfo; protocol: ProtocolInfo | undefined }) {
  const { call, refreshState } = useAppState();
  const { busy, error, run } = useAction();
  const [key, setKey] = useState("");
  const [endpoint, setEndpoint] = useState(channel.endpoint ?? "");
  const [model, setModel] = useState("");
  const [api, setApi] = useState("");
  const act = (work: () => Promise<unknown>) =>
    run(async () => {
      await work();
      await refreshState();
    });
  const save = (change: Partial<ChannelEdit>) =>
    act(() =>
      call("saveChannel", {
        channel: {
          id: channel.id,
          name: channel.name,
          driver: channel.driver,
          endpoint: change.endpoint ?? channel.endpoint ?? "",
          models: (change.models ?? channel.models).map(({ id, title, api: kind }) => ({ id, title, api: kind })),
        },
      }),
    );
  const apis = protocol?.apis ?? [];
  return (
    <div className="flex flex-col gap-3 rounded-lg border px-4 py-3">
      <div className="flex items-center gap-3">
        <span className="flex-1 font-medium">{channel.name}</span>
        <span className="text-muted-foreground text-sm">{channel.key ? "已填密钥" : "未填密钥"}</span>
      </div>
      <form
        className="flex gap-2"
        onSubmit={(event) => {
          event.preventDefault();
          void act(() => call("setKey", { id: channel.id, key })).then((ok) => ok && setKey(""));
        }}
      >
        <Input
          aria-label={`${channel.name} 的密钥`}
          type="password"
          autoComplete="off"
          placeholder={channel.key ? "填新密钥来更换" : "填入密钥"}
          value={key}
          onChange={(event) => setKey(event.currentTarget.value)}
        />
        <Button type="submit" disabled={busy || key.trim() === ""}>
          保存密钥
        </Button>
        {channel.key ? (
          <Button variant="outline" disabled={busy} onClick={() => void act(() => call("clearKey", { id: channel.id }))}>
            清除
          </Button>
        ) : null}
      </form>
      <form
        className="flex gap-2"
        onSubmit={(event) => {
          event.preventDefault();
          void save({ endpoint: endpoint.trim() });
        }}
      >
        <Input
          aria-label={`${channel.name} 的地址`}
          placeholder={`地址，留空用官方的 ${protocol?.endpoint ?? ""}`}
          value={endpoint}
          onChange={(event) => setEndpoint(event.currentTarget.value)}
        />
        <Button type="submit" variant="outline" disabled={busy || endpoint.trim() === (channel.endpoint ?? "")}>
          保存地址
        </Button>
      </form>
      <Problem text={error} />
      <ul className="text-sm">
        {channel.models.map((item) => (
          <li key={item.id} className="flex items-center gap-3 border-b py-1.5">
            <span className="flex-1">
              {item.title ? `${item.title}（${item.id}）` : item.id}
              {/* 没填密钥已经写在渠道上，不逐个模型重复 */}
              {channel.key && item.unavailable ? (
                <span className="text-destructive-foreground"> {item.unavailable}</span>
              ) : null}
            </span>
            <Button
              size="xs"
              variant="ghost"
              disabled={busy}
              onClick={() => void save({ models: channel.models.filter((other) => other.id !== item.id) })}
            >
              移除
            </Button>
          </li>
        ))}
      </ul>
      <form
        className="flex gap-2"
        onSubmit={(event) => {
          event.preventDefault();
          const added = { id: model.trim(), api: api || undefined };
          void save({ models: [...channel.models, added] }).then((ok) => ok && setModel(""));
        }}
      >
        <Input
          aria-label={`给 ${channel.name} 加模型`}
          placeholder="模型名"
          value={model}
          onChange={(event) => setModel(event.currentTarget.value)}
        />
        {apis.length > 0 ? (
          <Pick
            label="接口类型"
            value={api}
            options={[{ value: "", label: "自动判断接口" }, ...apis.map((item) => ({ value: item.id, label: item.title }))]}
            onChange={setApi}
          />
        ) : null}
        <Button type="submit" variant="outline" disabled={busy || model.trim() === ""}>
          加模型
        </Button>
      </form>
      <div>
        <Confirm
          trigger={<Button size="sm" variant="destructive-outline" disabled={busy} />}
          title={`删除 ${channel.name}？`}
          text="渠道、它的模型和密钥都会删掉。"
          action="删除渠道"
          onConfirm={() => void act(() => call("deleteChannel", { id: channel.id }))}
        />
      </div>
    </div>
  );
}

type ChannelEdit = { endpoint: string; models: ChannelInfo["models"] };

function NewChannel({ protocols }: { protocols: ProtocolInfo[] }) {
  const { call, refreshState } = useAppState();
  const { busy, error, run } = useAction();
  const [driver, setDriver] = useState("");
  const [name, setName] = useState("");
  const protocol = protocols.find((item) => item.driver === driver);
  const create = () =>
    void run(async () => {
      if (!protocol) return;
      const models = (protocol.models ?? []).map(({ id, title }) => ({ id, title }));
      await call("saveChannel", { channel: { id: "", name: name.trim(), driver, models } });
      await refreshState();
      setDriver("");
      setName("");
    });
  return (
    <div className="flex flex-col gap-2">
      <form
        className="flex gap-2"
        onSubmit={(event) => {
          event.preventDefault();
          create();
        }}
      >
        <Pick
          label="新渠道的协议"
          value={driver}
          options={[{ value: "", label: "选择协议" }, ...protocols.map((p) => ({ value: p.driver, label: p.name }))]}
          onChange={setDriver}
        />
        <Input
          aria-label="新渠道的名字"
          placeholder="名字"
          value={name}
          onChange={(event) => setName(event.currentTarget.value)}
        />
        <Button type="submit" variant="outline" disabled={busy || !protocol || name.trim() === ""}>
          添加渠道
        </Button>
      </form>
      <Problem text={error} />
    </div>
  );
}
