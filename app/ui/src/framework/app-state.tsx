import {
  createContext,
  useCallback,
  useContext,
  useEffect,
  useMemo,
  useState,
  type ReactNode,
} from "react";
import type {
  ConnectionState,
  PluginRelease,
  ProgramInfo,
  State,
  ViewBundle,
  ViewData,
  ViewRef,
  Workspace,
} from "@/types";

type AppStateValue = {
  connection: ConnectionState;
  connectionMessage: string;
  workspace: Workspace | null;
  state: State | null;
  programs: ProgramInfo[];
  programsError: string;
  loadPrograms: () => Promise<void>;
  workspaceError: string;
  clearWorkspaceError: () => void;
  call<T = unknown>(method: string, params?: unknown): Promise<T>;
  callWorkspace(method: string, params?: unknown): Promise<Workspace | null>;
  refreshWorkspace: () => Promise<Workspace | null>;
  refreshState: () => Promise<State | null>;
  viewBundle: (ref: ViewRef) => Promise<ViewBundle>;
  viewData: (ref: ViewRef) => Promise<ViewData>;
  viewEvent: (ref: ViewRef, value: unknown) => Promise<void>;
  viewSource: (ref: ViewRef, stream: number, enabled: boolean) => Promise<void>;
  pluginReleases: (repo: string) => Promise<PluginRelease[]>;
};

const AppStateContext = createContext<AppStateValue | null>(null);

function isWorkspace(value: unknown): value is Workspace {
  if (!value || typeof value !== "object") return false;
  const candidate = value as Partial<Workspace>;
  return (
    typeof candidate.revision === "number" &&
    typeof candidate.paused === "boolean" &&
    Array.isArray(candidate.plugins) &&
    Array.isArray(candidate.streams)
  );
}

function messageOf(err: unknown): string {
  return err instanceof Error ? err.message : String(err);
}

export function AppStateProvider({ children }: { children: ReactNode }) {
  const [connection, setConnection] = useState<ConnectionState>("connecting");
  const [connectionMessage, setConnectionMessage] = useState("");
  const [workspace, setWorkspace] = useState<Workspace | null>(null);
  const [state, setState] = useState<State | null>(null);
  const [programs, setPrograms] = useState<ProgramInfo[]>([]);
  const [programsError, setProgramsError] = useState("");
  const [workspaceError, setWorkspaceError] = useState("");

  const call = useCallback(async <T,>(method: string, params?: unknown): Promise<T> => {
    return (await window.voxHost.call(method, params)) as T;
  }, []);

  const callWorkspace = useCallback(
    async (method: string, params?: unknown): Promise<Workspace | null> => {
      try {
        const result = await call(method, params);
        if (isWorkspace(result)) {
          setWorkspace(result);
          setWorkspaceError("");
          return result;
        }
        return null;
      } catch (err) {
        setWorkspaceError(messageOf(err));
        throw err;
      }
    },
    [call],
  );

  const refreshWorkspace = useCallback(async (): Promise<Workspace | null> => {
    const result = await call<Workspace>("workspace", {});
    setWorkspace(result);
    return result;
  }, [call]);

  const refreshState = useCallback(async (): Promise<State | null> => {
    const result = await call<State>("state", {});
    setState(result);
    return result;
  }, [call]);

  const loadPrograms = useCallback(async () => {
    try {
      const list = await call<ProgramInfo[]>("programs", {});
      setPrograms(Array.isArray(list) ? list : []);
      setProgramsError("");
    } catch (err) {
      setPrograms([]);
      setProgramsError(messageOf(err));
    }
  }, [call]);

  const viewBundle = useCallback(async (ref: ViewRef) => call<ViewBundle>("viewBundle", ref), [call]);
  const viewData = useCallback(async (ref: ViewRef) => call<ViewData>("viewData", ref), [call]);
  const viewEvent = useCallback(async (ref: ViewRef, value: unknown) => {
    await callWorkspace("viewEvent", { ...ref, value });
  }, [callWorkspace]);
  const viewSource = useCallback(async (ref: ViewRef, stream: number, enabled: boolean) => {
    await callWorkspace("viewSource", { ...ref, stream, enabled });
  }, [callWorkspace]);
  const pluginReleases = useCallback(async (repo: string) => call<PluginRelease[]>("pluginReleases", { repo }), [call]);

  useEffect(() => {
    let active = true;
    const refreshAll = async () => {
      try {
        await Promise.all([refreshWorkspace(), refreshState()]);
        if (active) setConnectionMessage("");
      } catch (err) {
        if (active) setWorkspaceError(messageOf(err));
      }
    };
    const off = window.voxHost.onEvent((payload) => {
      if (!active) return;
      switch (payload.event) {
        case "ready":
          setConnection("connected");
          setConnectionMessage("");
          void refreshAll();
          break;
        case "__disconnect": {
          const data = payload.data as { message?: string } | null;
          setConnection("disconnected");
          setConnectionMessage(data?.message ?? "voxd 连接已断开");
          break;
        }
        case "workspace":
          if (isWorkspace(payload.data)) {
            setWorkspace(payload.data);
            setConnection("connected");
          } else {
            void refreshWorkspace().catch(() => undefined);
          }
          break;
        case "changed":
          setConnection("connected");
          void refreshState().catch(() => undefined);
          void refreshWorkspace().catch(() => undefined);
          break;
        case "listening":
        case "history":
        case "dictation":
          // 第一版基础框架不直接消费这些事件；需要时由页面或后续模块单独订阅。
          break;
        default:
          break;
      }
    });
    window.voxHost.startEvents();
    return () => {
      active = false;
      off();
    };
  }, [refreshState, refreshWorkspace]);

  const value = useMemo<AppStateValue>(
    () => ({
      connection,
      connectionMessage,
      workspace,
      state,
      programs,
      programsError,
      loadPrograms,
      workspaceError,
      clearWorkspaceError: () => setWorkspaceError(""),
      call,
      callWorkspace,
      refreshWorkspace,
      refreshState,
      viewBundle,
      viewData,
      viewEvent,
      viewSource,
      pluginReleases,
    }),
    [
      connection,
      connectionMessage,
      workspace,
      state,
      programs,
      programsError,
      loadPrograms,
      workspaceError,
      call,
      callWorkspace,
      refreshWorkspace,
      refreshState,
      viewBundle,
      viewData,
      viewEvent,
      viewSource,
      pluginReleases,
    ],
  );

  return <AppStateContext.Provider value={value}>{children}</AppStateContext.Provider>;
}

export function useAppState(): AppStateValue {
  const value = useContext(AppStateContext);
  if (!value) throw new Error("useAppState 必须在 AppStateProvider 内使用");
  return value;
}

export function errorMessage(err: unknown): string {
  return messageOf(err);
}
