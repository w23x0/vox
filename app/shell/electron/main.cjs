// Vox 桌面客户端的 Electron 外壳。和 Wails 外壳行为一致，业务都在 Go 桌面核心里：
// 这里起一个 Go 子进程 voxdesktop（app/cmd/voxdesktop），经它的标准输入输出（一行一个 JSON）调用核心，
// 不开网络端口，也不需要用户另外启动 vox。
//
// 窗口策略照核心给的做：有托盘时关窗销毁窗口（渲染进程随之退出、释放内存），进程留在托盘；
// 没有托盘时关窗即退出；--background（开机自启）且有托盘时启动不开窗口。
// 单实例锁在子进程里，和 Wails 外壳共用：已有 Vox 常驻时子进程叫它开窗口并报 running，本进程随即退出。
const { app, BrowserWindow, Tray, Menu, ipcMain, nativeImage, nativeTheme } = require("electron");
const { spawn } = require("node:child_process");
const path = require("node:path");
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
host.on("exit", (code, signal) => {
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
function open() {
  if (win) {
    if (win.isMinimized()) win.restore();
    win.show();
    win.focus();
    return;
  }
  const w = new BrowserWindow({
    title: "Vox",
    width: 520,
    height: 600,
    minWidth: 380,
    minHeight: 360,
    // 直接显示，背景色和界面一致以免闪白。不用 show:false + ready-to-show：在 Wayland 上隐藏的窗口
    // 有时不绘制，ready-to-show 永远不来，窗口就出不来了（隔离测试里实测到过）。
    backgroundColor: nativeTheme.shouldUseDarkColors ? "#1c1c1e" : "#f6f6f4",
    icon: path.join(frontend, "icon.png"),
    autoHideMenuBar: true,
    webPreferences: { preload: path.join(__dirname, "preload.cjs"), sandbox: true, contextIsolation: true },
  });
  w.setMenu(null);
  w.on("close", () => {
    if (!quitting && trayAvailable === false) quit();
  });
  w.on("closed", () => {
    if (win === w) win = null;
  });
  w.loadFile(path.join(frontend, "index.html"));
  win = w;
}

function quit() {
  quitting = true;
  app.quit();
}

ipcMain.handle("vox:call", (_event, method, params) => {
  if (method === "quit") {
    setImmediate(quit);
    return null;
  }
  return call(String(method), params);
});

// 关掉最后一个窗口不退出：是否退出由上面 close 里的策略决定。
app.on("window-all-closed", () => {});
app.on("before-quit", () => {
  quitting = true;
});
app.on("will-quit", () => {
  host.stdin.end(); // 子进程读到 EOF 放开单实例锁退出
});
process.on("exit", () => host.kill());
for (const sig of /** @type {const} */ (["SIGTERM", "SIGINT", "SIGHUP"])) process.on(sig, quit);

function createTray() {
  if (tray) tray.destroy();
  tray = new Tray(nativeImage.createFromPath(path.join(frontend, "icon.png")));
  tray.setToolTip("Vox");
  tray.setContextMenu(
    Menu.buildFromTemplate([
      { label: "打开 Vox", click: open },
      { label: "退出", click: quit },
    ]),
  );
  tray.on("click", open);
}

Promise.all([app.whenReady(), ready]).then(([, msg]) => {
  createTray();
  if (msg.show) open();

  // 只给隔离测试（app/shell/test）用：从标准输入读「js <代码>」在窗口里执行，借此点界面上真实的控件。
  if (process.env.VOX_DESKTOP_E2E === "1") {
    readline.createInterface({ input: process.stdin }).on("line", (line) => {
      if (line.startsWith("js ") && win) win.webContents.executeJavaScript(line.slice(3)).catch(() => {});
    });
  }
});
