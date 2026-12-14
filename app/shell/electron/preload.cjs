// 给共用界面挂上和 Wails 外壳相同的调用入口：window.voxElectron.call(方法名, 参数)，
// 以及核心推的事件：window.voxElectron.onEvent(回调)。
const { contextBridge, ipcRenderer } = require("electron");

contextBridge.exposeInMainWorld("voxElectron", {
  /** @param {string} method @param {unknown} [params] */
  call: (method, params) => ipcRenderer.invoke("vox:call", method, params),
  /** @param {(ev: {name: string, data: unknown}) => void} cb */
  onEvent: (cb) => {
    ipcRenderer.on("vox:event", (_e, ev) => cb(ev));
  },
});
