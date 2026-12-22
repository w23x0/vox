import { contextBridge, ipcRenderer } from "electron";

type Envelope = { ok: true; value: unknown } | { ok: false; error: string };

const voxHost = {
  platform: process.platform,
  call: async (method: string, params?: unknown): Promise<unknown> => {
    const reply = (await ipcRenderer.invoke("vox:call", method, params)) as Envelope;
    if (!reply.ok) throw new Error(reply.error);
    return reply.value;
  },
  startBackend: async (): Promise<void> => {
    await ipcRenderer.invoke("vox:start-backend");
  },
  startEvents: (): void => {
    ipcRenderer.send("vox:events-start");
  },
  onEvent: (listener: (event: { event: string; data?: unknown }) => void): (() => void) => {
    const handler = (_event: unknown, payload: { event: string; data?: unknown }) => {
      listener(payload);
    };
    ipcRenderer.on("vox:event", handler);
    return () => {
      ipcRenderer.removeListener("vox:event", handler);
    };
  },
  pickDirectory: async (): Promise<string | null> => {
    const result = (await ipcRenderer.invoke("vox:pick-directory")) as { path: string | null };
    return result.path;
  },
  setWindowTheme: (colors: { background: string; foreground: string }): void => {
    ipcRenderer.send("vox:window-theme", colors);
  },
};

contextBridge.exposeInMainWorld("voxHost", voxHost);
