// 两套外壳（Wails、Electron）共用的界面。界面只认一个调用：call(方法名, 参数)，
// 方法由 Go 桌面核心（app/desktop 的 Core.Call）实现；"quit" 由外壳自己处理（退出整个 Vox）。
//   - Electron：preload 挂上 window.voxElectron，经 IPC 转给 Go 子进程 voxdesktop；
//   - Wails：调进程内绑定的 Go 方法 main.Bridge.Call（运行时脚本由 Wails 自己在 /wails/runtime.js 提供）。

interface Bridge {
  call(method: string, params?: unknown): Promise<unknown>;
}

interface State {
  shell: string;
  pid: number;
  started: string;
  tray: boolean;
  autostart: { enabled: boolean; shell?: string; exec?: string; error?: string };
  channels: {
    dir: string;
    fresh: boolean;
    error?: string;
    list: { name: string; driver: string; endpoint?: string; models: number; key: boolean }[];
  };
}

const shellNames: Record<string, string> = { wails: "Wails", electron: "Electron" };

async function connect(): Promise<Bridge> {
  const electron = (window as unknown as { voxElectron?: Bridge }).voxElectron;
  if (electron) return electron;
  const url = "/wails/runtime.js"; // 写成变量，TypeScript 不去解析这个运行时才有的模块
  const rt = await import(url);
  return { call: (method, params) => rt.Call.ByName("main.Bridge.Call", method, params ?? {}) };
}

const $ = (id: string) => document.getElementById(id)!;

function showError(e: unknown) {
  const el = $("error");
  el.textContent = e instanceof Error ? e.message : String(e);
  el.hidden = false;
}

function render(s: State) {
  $("error").hidden = true;
  $("shell").textContent = `${shellNames[s.shell] ?? s.shell} 外壳 · 进程 ${s.pid}`;
  $("tray").textContent = s.tray ? "可用：关掉窗口后 Vox 留在托盘" : "没有可用的托盘：关掉窗口即退出 Vox";
  $("since").textContent = new Date(s.started).toLocaleString("zh-CN");

  const box = $("autostart") as HTMLInputElement;
  box.checked = s.autostart.enabled;
  box.disabled = false;
  const note = $("autostart-note");
  if (s.autostart.error) {
    note.textContent = "读不出自启项：" + s.autostart.error;
  } else if (s.autostart.enabled && s.autostart.shell && s.autostart.shell !== s.shell) {
    note.textContent = `自启项现在指向 ${shellNames[s.autostart.shell] ?? s.autostart.shell} 外壳；关掉再打开会改成当前外壳。`;
  } else {
    note.textContent = "";
  }

  const ch = s.channels;
  $("channels-note").textContent = ch.error
    ? "配置读不出来：" + ch.error
    : (ch.fresh ? "还没有保存过渠道，下面是内置默认；" : "") + `配置目录 ${ch.dir}`;
  const list = $("channels");
  list.replaceChildren(
    ...ch.list.map((c) => {
      const li = document.createElement("li");
      const parts = [c.driver, `${c.models} 个模型`, c.key ? "已填密钥" : "未填密钥"];
      if (c.endpoint) parts.push(c.endpoint);
      li.append(c.name + "  ");
      const meta = document.createElement("span");
      meta.className = "muted";
      meta.textContent = parts.join(" · ");
      li.append(meta);
      return li;
    }),
  );
}

async function main() {
  let bridge: Bridge;
  try {
    bridge = await connect();
  } catch (e) {
    showError(e);
    return;
  }
  const refresh = () =>
    bridge.call("state").then((s) => render(s as State), showError);

  const box = $("autostart") as HTMLInputElement;
  box.addEventListener("change", () => {
    const enabled = box.checked;
    box.disabled = true;
    bridge
      .call("setAutostart", { enabled })
      .then((s) => render(s as State))
      .catch((e) => {
        box.checked = !enabled;
        box.disabled = false;
        showError(e);
      });
  });
  $("quit").addEventListener("click", () => bridge.call("quit").catch(showError));
  // 窗口重新拿到焦点时刷新：自启项、渠道配置可能在别处改过。
  window.addEventListener("focus", refresh);
  await refresh();
}

main();
