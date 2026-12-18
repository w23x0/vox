import path from "node:path";
import { app, BrowserWindow, dialog, ipcMain, shell } from "electron";
import { callVoxd, VoxdEvents } from "./voxd";

// 窗口只是 voxd 的界面：按需打开，关掉即退出；不驻留托盘。
app.setName("Vox");

let mainWindow: BrowserWindow | null = null;
let events: VoxdEvents | null = null;

function createWindow(): void {
  const win = new BrowserWindow({
    width: 1180,
    height: 760,
    minWidth: 820,
    minHeight: 540,
    title: "Vox",
    show: false,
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

  win.once("ready-to-show", () => {
    win.show();
  });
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
    ipcMain.handle("vox:call", async (_event, method: unknown, params: unknown) => {
      if (typeof method !== "string" || method === "") {
        return { ok: false, error: "缺少 voxd 方法名" };
      }
      try {
        const value = await callVoxd(method, params);
        return { ok: true, value };
      } catch (err) {
        return { ok: false, error: err instanceof Error ? err.message : String(err) };
      }
    });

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

    ipcMain.handle("vox:pick-directory", async () => {
      const win = mainWindow;
      const options: Electron.OpenDialogOptions = {
        title: "选择本机插件目录（开发用）",
        properties: ["openDirectory"],
      };
      const result = win
        ? await dialog.showOpenDialog(win, options)
        : await dialog.showOpenDialog(options);
      return { path: result.canceled || result.filePaths.length === 0 ? null : result.filePaths[0] };
    });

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
