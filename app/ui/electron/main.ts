import path from "node:path";
import { app, BrowserWindow, dialog, ipcMain, Menu, nativeTheme, shell } from "electron";
import { callVoxd, ensureVoxd, VoxdEvents } from "./voxd";

// 窗口只是 Vox 后台的界面：按需打开，关掉即退出；不驻留托盘。
app.setName("Vox");

let mainWindow: BrowserWindow | null = null;
let events: VoxdEvents | null = null;

function installApplicationMenu(): void {
  // 不保留 Electron 默认的 File/Edit/View/Window 开发菜单。
  if (process.platform !== "darwin") {
    Menu.setApplicationMenu(null);
    return;
  }
  // macOS 需要应用菜单提供隐藏、退出和输入框编辑快捷键；只放 Vox 自己的项。
  Menu.setApplicationMenu(
    Menu.buildFromTemplate([
      {
        label: "Vox",
        submenu: [
          { role: "about", label: "关于 Vox" },
          { type: "separator" },
          { role: "hide", label: "隐藏 Vox" },
          { role: "hideOthers", label: "隐藏其他" },
          { role: "unhide", label: "全部显示" },
          { type: "separator" },
          { role: "quit", label: "退出 Vox" },
        ],
      },
      {
        label: "编辑",
        submenu: [
          { role: "undo", label: "撤销" },
          { role: "redo", label: "重做" },
          { type: "separator" },
          { role: "cut", label: "剪切" },
          { role: "copy", label: "复制" },
          { role: "paste", label: "粘贴" },
          { role: "selectAll", label: "全选" },
        ],
      },
      {
        label: "窗口",
        submenu: [
          { role: "minimize", label: "最小化" },
          { role: "zoom", label: "缩放" },
          { type: "separator" },
          { role: "front", label: "前置全部窗口" },
        ],
      },
    ]),
  );
}

function titleBarOverlay(dark: boolean): { color: string; symbolColor: string; height: number } {
  return dark
    ? { color: "#000000", symbolColor: "#f5f5f5", height: 52 }
    : { color: "#fcfcfc", symbolColor: "#18181b", height: 52 };
}

function createWindow(): void {
  const isMac = process.platform === "darwin";
  const win = new BrowserWindow({
    width: 1180,
    height: 760,
    minWidth: 820,
    minHeight: 540,
    title: "Vox",
    show: false,
    autoHideMenuBar: true,
    backgroundColor: nativeTheme.shouldUseDarkColors ? "#000000" : "#fcfcfc",
    // Linux/Windows 用标题栏控件叠加在我们的顶栏里；macOS 保留系统红绿灯。
    titleBarStyle: isMac ? "hiddenInset" : "hidden",
    trafficLightPosition: isMac ? { x: 18, y: 18 } : undefined,
    titleBarOverlay: isMac ? undefined : titleBarOverlay(nativeTheme.shouldUseDarkColors),
    webPreferences: {
      preload: path.join(__dirname, "preload.js"),
      contextIsolation: true,
      nodeIntegration: false,
      sandbox: true,
      webSecurity: true,
      allowRunningInsecureContent: false,
    },
  });
  mainWindow = win;
  win.setMenuBarVisibility(false);

  // 等第一帧画好再显示，免得闪白。Wayland 上藏着的窗口有时等不到 ready-to-show，页面加载完也显示。
  const reveal = () => {
    if (!win.isDestroyed() && !win.isVisible()) win.show();
  };
  win.once("ready-to-show", reveal);
  win.webContents.once("did-finish-load", reveal);
  win.on("closed", () => {
    if (mainWindow === win) mainWindow = null;
  });

  // 窗口只显示 Vox 自己的页面；外部链接交给系统浏览器。
  win.webContents.setWindowOpenHandler(({ url }) => {
    if (url.startsWith("https://") || url.startsWith("http://")) {
      void shell.openExternal(url);
    }
    return { action: "deny" };
  });
  win.webContents.on("will-navigate", (event, url) => {
    const devUrl = process.env.VOX_UI_DEV_URL;
    const allowed = devUrl ? url.startsWith(devUrl) : url.startsWith("file://");
    if (!allowed) {
      event.preventDefault();
      if (url.startsWith("https://") || url.startsWith("http://")) {
        void shell.openExternal(url);
      }
    }
  });

  const devUrl = process.env.VOX_UI_DEV_URL;
  if (devUrl) {
    void win.loadURL(devUrl);
  } else {
    void win.loadFile(path.join(__dirname, "..", "dist", "index.html"));
  }
}

const gotLock = app.requestSingleInstanceLock();
if (!gotLock) {
  app.quit();
} else {
  app.on("second-instance", () => {
    if (mainWindow) {
      if (mainWindow.isMinimized()) mainWindow.restore();
      mainWindow.focus();
    }
  });

  app.whenReady().then(() => {
    installApplicationMenu();

    ipcMain.handle("vox:call", async (_event, method: unknown, params: unknown) => {
      if (typeof method !== "string" || method === "") {
        return { ok: false, error: "缺少后台方法名" };
      }
      try {
        const value = await callVoxd(method, params);
        return { ok: true, value };
      } catch (err) {
        return { ok: false, error: err instanceof Error ? err.message : String(err) };
      }
    });

    // 后台断开后由用户点了才再启动，连接会自己接上。
    ipcMain.handle("vox:start-backend", () => ensureVoxd());

    ipcMain.on("vox:events-start", (event) => {
      if (events) {
        // 渲染层热重载后重新订阅：连接还在就把 ready 补发给新的订阅者。
        if (events.connected) event.sender.send("vox:event", { event: "ready", data: null });
        return;
      }
      events = new VoxdEvents((payload) => {
        const target = mainWindow?.webContents;
        if (target && !target.isDestroyed()) target.send("vox:event", payload);
      });
      events.start();
    });

    ipcMain.on("vox:window-theme", (event, colors: unknown) => {
      const win = mainWindow;
      if (!win || event.sender !== win.webContents) return;
      const value = colors as { background?: unknown; foreground?: unknown } | null;
      if (
        typeof value?.background !== "string" ||
        typeof value?.foreground !== "string" ||
        value.background.length > 80 ||
        value.foreground.length > 80
      ) {
        return;
      }
      try {
        win.setBackgroundColor(value.background);
        if (process.platform !== "darwin") {
          win.setTitleBarOverlay({
            color: value.background,
            symbolColor: value.foreground,
            height: 52,
          });
        }
      } catch {
        // 标题栏颜色更新失败不影响页面
      }
    });

    ipcMain.handle("vox:pick-directory", async () => {
      const win = mainWindow;
      const options: Electron.OpenDialogOptions = {
        title: "选择插件目录",
        properties: ["openDirectory"],
      };
      const result = win
        ? await dialog.showOpenDialog(win, options)
        : await dialog.showOpenDialog(options);
      return {
        path: result.canceled || result.filePaths.length === 0 ? null : result.filePaths[0],
      };
    });

    void ensureVoxd();
    createWindow();
  });

  app.on("window-all-closed", () => {
    events?.stop();
    events = null;
    app.quit();
  });

  app.on("before-quit", () => {
    events?.stop();
    events = null;
  });
}
