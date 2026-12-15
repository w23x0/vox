// Vox 桌面客户端的 Electron 外壳。和 Wails 外壳行为一致，业务都在 Go 桌面核心里：
// 这里起一个 Go 子进程 voxdesktop（app/cmd/voxdesktop），经它的标准输入输出（一行一个 JSON）调用核心，
// 不开网络端口，也不需要用户另外启动 vox。
//
// 核心推的事件（语音输入状态、配置变化）转给界面（"vox:event"），语音输入状态同时改托盘图标、提示文字和托盘菜单
// （开始录音 / 结束并识别 / 取消，按状态启用，和 Wails 外壳一样；窗口关着也能用）。
// 窗口策略照核心给的做：有托盘时关窗销毁窗口（渲染进程随之退出、释放内存），进程留在托盘；
// 没有托盘时关窗即退出；--background（开机自启）且有托盘时启动不开窗口。
// 单实例锁在子进程里，和 Wails 外壳共用：已有 Vox 常驻时子进程叫它开窗口并报 running，本进程随即退出。
const { app, BrowserWindow, Tray, Menu, ipcMain, dialog, nativeImage, nativeTheme } = require("electron");
const { spawn } = require("node:child_process");
const path = require("node:path");
const { pathToFileURL } = require("node:url");
const os = require("node:os");
const readline = require("node:readline");

const root = path.join(__dirname, "..");
const frontend = path.join(root, "frontend", "dist");
const hostPath = process.env.VOX_DESKTOP_HOST || path.join(root, "bin", "voxdesktop");
const background = process.argv.includes("--background");

// Chromium 的缓存和本地存储放进缓存目录，不在 ~/.config 下建目录（普通运行不改用户配置）。
const cacheHome = process.env.XDG_CACHE_HOME || path.join(os.homedir(), ".cache");
app.setPath("userData", path.join(cacheHome, "vox", "electron"));

/** @type {BrowserWindow | null} */
let win = null;
/** @type {Tray | null} */
let tray = null;
let trayAvailable = false;
let quitting = false;

// ---- Go 子进程 ----
// 开机自启的命令：当前的 electron 可执行文件 + 应用目录（打包后只有可执行文件本身）。
const execArgv = app.isPackaged ? [process.execPath] : [process.execPath, app.getAppPath()];
const host = spawn(hostPath, ["-shell", "electron", "-exec", JSON.stringify(execArgv), ...(background ? ["-background"] : [])], {
  stdio: ["pipe", "pipe", "inherit"],
});
let nextID = 1;
/** @type {Map<number, {resolve: (v: unknown) => void, reject: (e: Error) => void}>} */
const pending = new Map();
/** @type {(msg: any) => void} */
let onReady = () => {};
const ready = new Promise((resolve) => (onReady = resolve));

host.on("error", (err) => {
  console.error("voxdesktop 起不来：", err.message);
  app.exit(1);
});
// 等输出管道读完，避免把已经发出 running 的第二个实例当作异常退出。
host.on("close", (code, signal) => {
  if (!quitting) {
    console.error(`voxdesktop 意外退出（${code ?? signal}），Vox 退出`);
    app.exit(1);
  }
});
readline.createInterface({ input: host.stdout }).on("line", (line) => {
  /** @type {any} */
  let msg;
  try {
    msg = JSON.parse(line);
  } catch {
    console.error("voxdesktop 输出不是 JSON：", line);
    return;
  }
  if (msg.id !== undefined) {
    const p = pending.get(msg.id);
    pending.delete(msg.id);
    if (p) msg.error !== undefined ? p.reject(new Error(msg.error)) : p.resolve(msg.result);
    return;
  }
  switch (msg.event) {
    case "running":
      quitting = true;
      console.log("Vox 已经在运行，已打开它的窗口");
      app.exit(0);
      break;
    case "ready":
      trayAvailable = msg.tray;
      onReady(msg);
      break;
    case "activate":
      app.whenReady().then(open);
      break;
    case "tray":
      trayAvailable = msg.available;
      // 面板比 Vox 晚起（登录自启时常见）：Chromium 只在建 Tray 时登记一次图标，面板出现后重建一次。
      if (msg.available && tray) createTray();
      break;
    case "core":
      if (msg.name === "dictation") updateTray(msg.data);
      if (msg.name === "listening" && listening !== msg.data.active) {
        listening = msg.data.active;
        if (tray) tray.setContextMenu(trayMenu());
      }
      if (msg.name === "workspace") {
        const mic = msg.data.streams.some(/** @param {{provider?:string,kind:string}} s */(s)=>!s.provider && s.kind==="voice");
        if (mic !== microphone) {
          microphone = mic;
          if (tray) tray.setContextMenu(trayMenu());
        }
        syncWindows(msg.data);
      }
      if (win && !win.isDestroyed()) win.webContents.send("vox:event", { name: msg.name, data: msg.data });
      break;
  }
});

/** @param {string} method @param {unknown} params */
function call(method, params) {
  return new Promise((resolve, reject) => {
    const id = nextID++;
    pending.set(id, { resolve, reject });
    host.stdin.write(JSON.stringify({ id, method, params: params ?? {} }) + "\n");
  });
}

// ---- 窗口和托盘 ----
let microphone = false;
let listening = false;
/** @type {Map<number, BrowserWindow>} */
const pages = new Map();
let revision = -1;

/** @param {BrowserWindow} w */
function protect(w) {
  w.setMenu(null);
  w.webContents.setWindowOpenHandler(() => ({action: "deny"}));
  w.webContents.on("will-navigate", event => event.preventDefault());
  w.webContents.on("will-frame-navigate", event => {
    if (event.isMainFrame || event.url !== pathToFileURL(path.join(frontend, "frame.html")).href) event.preventDefault();
  });
}

/** @param {any} state */
function syncWindows(state) {
  if (quitting || state.revision <= revision) return;
  revision = state.revision;
  const keep = new Set();
  for (const p of state.plugins) for (const v of p.views) {
    const number = v.window;
    if (!number) continue;
    keep.add(number);
    let w = pages.get(number);
    if (!w) {
      const spec = p.manifest.views.find(/** @param {{id:string}} x */x => x.id === v.view);
      const page = new BrowserWindow({
        title: p.manifest.name + " · " + spec.name,
        width: Math.max(300, spec.width || 560), height: Math.max(160, spec.height || 400),
        minWidth: 260, minHeight: 140,
        backgroundColor: nativeTheme.shouldUseDarkColors ? "#1c1c1e" : "#f6f6f4",
        webPreferences: { preload: path.join(__dirname, "preload.cjs"), sandbox: true, contextIsolation: true },
      });
      protect(page);
      pages.set(number, page);
      page.on("closed", () => {
        if (pages.get(number) !== page) return;
        pages.delete(number);
        if (!quitting) void call("viewWindow", {
          id:v.id, instance:v.instance, view:v.view, open:false, window:number
        }).catch(()=>{});
      });
      void page.loadFile(path.join(frontend,"window.html"), { query: {window:String(number)} });
      w = page;
    }
    if (!w.isDestroyed()) w.webContents.send("vox:event", {name:"workspace",data:state});
  }
  for (const [id,page] of pages) {
    if (keep.has(id)) continue;
    pages.delete(id);
    if (!page.isDestroyed()) page.destroy();
  }
}

function open() {
  if (win) {
    if (win.isMinimized()) win.restore();
    win.show();
    win.focus();
    return;
  }
  const w = new BrowserWindow({
    title: "Vox",
    width: 560,
    height: 680,
    minWidth: 400,
    minHeight: 420,
    // 直接显示，背景色和界面一致以免闪白。不用 show:false + ready-to-show：在 Wayland 上隐藏的窗口
    // 有时不绘制，ready-to-show 永远不来，窗口就出不来了（隔离测试里实测到过）。
    backgroundColor: nativeTheme.shouldUseDarkColors ? "#1c1c1e" : "#f6f6f4",
    icon: path.join(frontend, "icon.png"),
    autoHideMenuBar: true,
    webPreferences: { preload: path.join(__dirname, "preload.cjs"), sandbox: true, contextIsolation: true },
  });
  protect(w);
  w.on("closed", () => {
    if (win === w) {
      win = null;
      call("windowOpen", { open: false }).catch(() => {});
      if (!quitting && !trayAvailable && pages.size) quit();
    }
  });
  call("windowOpen", { open: true }).catch(() => {});
  w.loadFile(path.join(frontend, "index.html"));
  win = w;
}

function quit() {
  quitting = true;
  app.quit();
}

ipcMain.handle("vox:call", (event, method, params) => {
  const sender = BrowserWindow.fromWebContents(event.sender);
  if (!sender || event.senderFrame !== event.sender.mainFrame) throw new Error("只接受宿主页面的调用");
  if (sender !== win) {
    if (![...pages.values()].includes(sender) || !["viewBundle","viewData","workspace","viewEvent"].includes(method)) {
      throw new Error("独立页面不支持此操作");
    }
  }
  if (method === "choosePlugin") {
    return dialog.showOpenDialog({ title: "选择含有 plugin.json 的文件夹", properties: ["openDirectory"] })
      .then((result) => result.filePaths[0] ?? "");
  }
  if (method === "quit") {
    setImmediate(quit);
    return null;
  }
  return call(String(method), params);
});

// 等窗口销毁后再退出，避免在 close 事件里再次请求关闭同一个窗口。
app.on("window-all-closed", () => {
  if (!quitting && !trayAvailable) quit();
});
app.on("before-quit", () => {
  quitting = true;
});
app.on("will-quit", () => {
  host.stdin.end(); // 子进程读到 EOF 放开单实例锁退出
});
process.on("exit", () => host.kill());
for (const sig of /** @type {const} */ (["SIGTERM", "SIGINT", "SIGHUP"])) process.on(sig, quit);

/** @type {Record<string, string>} */
const trayIcons = { idle: "icon.png", recording: "icon-rec.png", transcribing: "icon-busy.png" };
let trayState = { state: "idle", tooltip: "Vox", retryable: false };

/** @param {{state: string, tooltip: string, retryable?: boolean}} st */
function updateTray(st) {
  const changed = st.state !== trayState.state;
  const menu = changed || !!st.retryable !== trayState.retryable;
  const tip = st.tooltip !== trayState.tooltip;
  trayState = { state: st.state, tooltip: st.tooltip, retryable: !!st.retryable };
  if (!tray) return;
  if (changed) tray.setImage(nativeImage.createFromPath(path.join(frontend, trayIcons[st.state] ?? "icon.png")));
  if (menu) tray.setContextMenu(trayMenu());
  if (tip) tray.setToolTip(st.tooltip);
}

/** @param {string} action */
function record(action) {
  call("record", { action, source: "tray" }).catch((e) => console.error("托盘录音：", e.message));
}

// 菜单项和启用规则与 Wails 外壳相同（desktop.TrayMenuFor）。
function trayMenu() {
  const s = trayState.state;
  return Menu.buildFromTemplate([
    { label: "打开 Vox", click: open },
    { type: "separator" },
    { label: "开始录音", enabled: s !== "recording", click: () => record("start") },
    { label: "结束并识别", enabled: s === "recording", click: () => record("stop") },
    { label: "取消录音和识别", enabled: s !== "idle", click: () => record("cancel") },
    {
      label: "重新识别上一段",
      enabled: trayState.retryable,
      // 失败原因核心已经记进状态，窗口关着时发了通知
      click: () => call("retry", { source: "tray" }).catch((e) => console.error("托盘重新识别：", e.message)),
    },
    { type: "separator" },
    { label: "隐藏所有悬浮层", click: () => call("hideLayers", {}).catch(()=>{}) },
    { label: "暂停对外发送", click: () => call("pauseSending", {paused:true}).catch(()=>{}) },
    { label: "关闭协作麦克风", enabled:microphone, click: () => call("collaborationMic", {enabled:false}).catch(()=>{}) },
    { label: "停止实时翻译", enabled:listening, click: () => call("stopListening", {}).catch(()=>{}) },
    { type:"separator" },
    { label: "退出", click: quit },
  ]);
}

function createTray() {
  if (tray) tray.destroy();
  tray = new Tray(nativeImage.createFromPath(path.join(frontend, trayIcons[trayState.state] ?? "icon.png")));
  tray.setToolTip(trayState.tooltip);
  tray.setContextMenu(trayMenu());
  tray.on("click", open);
}

Promise.all([app.whenReady(), ready]).then(([, msg]) => {
  createTray();
  // 上次留下的录音：启动后托盘就能「重新识别上一段」
  call("state", {}).then((s) => updateTray(s.dictation)).catch((e) => console.error("读状态：", e.message));
  if (msg.show) open();
});
