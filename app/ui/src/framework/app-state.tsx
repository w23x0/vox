import {
  createContext,
  useCallback,
  useContext,
  useEffect,
  useMemo,
  useRef,
  useState,
  type ReactNode,
} from "react";
import type {
  ConnectionState,
  ProgramInfo,
  State,
  ViewBundle,
  ViewData,
  ViewRef,
  ViewStream,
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
  /** 等后台走到某一步。读到的总是最新状态，过了时限给 null。 */
  until<T>(pick: (workspace: Workspace) => T | null, ms: number): Promise<T | null>;
  /** 此刻最新的状态，给跨越多次调用的流程用，不受这次渲染的旧值影响。 */
  current: () => { workspace: Workspace | null; state: State | null };
  call<T = unknown>(method: string, params?: unknown): Promise<T>;
  callWorkspace(method: string, params?: unknown): Promise<Workspace | null>;
  refreshWorkspace: () => Promise<Workspace | null>;
  refreshState: () => Promise<State | null>;
  viewBundle: (ref: ViewRef) => Promise<ViewBundle>;
  viewData: (ref: ViewRef) => Promise<ViewData>;
  viewEvent: (ref: ViewRef, value: unknown) => Promise<void>;
  viewSource: (ref: ViewRef, stream: number, enabled: boolean) => Promise<void>;
  routeData: (id: string, port: string) => Promise<ViewStream | null>;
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
  const latest = useRef<{ workspace: Workspace | null; state: State | null }>({ workspace: null, state: null });
  const watchers = useRef(new Set<() => void>());

  // 调用的回复和事件走不同的连接，旧的可能后到，不能盖掉新的。
  const accept = useCallback((next: Workspace) => {
    const old = latest.current.workspace;
    if (old && next.revision < old.revision) return;
    latest.current.workspace = next;
    setWorkspace(next);
    for (const check of [...watchers.current]) check();
  }, []);

  const current = useCallback(() => latest.current, []);

  const until = useCallback(<T,>(pick: (workspace: Workspace) => T | null, ms: number): Promise<T | null> => {
    return new Promise((resolve) => {
      const finish = (value: T | null) => {
        clearTimeout(timer);
        watchers.current.delete(check);
        resolve(value);
      };
      const check = () => {
        const found = latest.current.workspace && pick(latest.current.workspace);
        if (found) finish(found);
      };
      const timer = setTimeout(() => finish(null), ms);
      watchers.current.add(check);
      check();
    });
  }, []);

  const call = useCallback(async <T,>(method: string, params?: unknown): Promise<T> => {
    return (await window.voxHost.call(method, params)) as T;
  }, []);

  const callWorkspace = useCallback(
    async (method: string, params?: unknown): Promise<Workspace | null> => {
      const result = await call(method, params);
      if (!isWorkspace(result)) return null;
      accept(result);
      return result;
    },
    [call, accept],
  );

  const refreshWorkspace = useCallback(async (): Promise<Workspace | null> => {
    const result = await call<Workspace>("workspace", {});
    accept(result);
    return result;
  }, [call, accept]);

  const refreshState = useCallback(async (): Promise<State | null> => {
    const result = await call<State>("state", {});
    latest.current.state = result;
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
  const routeData = useCallback(async (id: string, port: string) => call<ViewStream | null>("routeData", { id, port }), [call]);

  useEffect(() => {
    let active = true;
    const refreshAll = async () => {
      try {
        await Promise.all([refreshWorkspace(), refreshState()]);
        if (active) setConnectionMessage("");
      } catch (err) {
        if (active) setConnectionMessage(messageOf(err));
      }
    };
    const off = window.voxHost.onEvent((payload) => {
      if (!active) return;
      switch (payload.event) {
        case "ready":
          // 后台可能是重新启动的，编号从头算。
          latest.current.workspace = null;
          setConnection("connected");
          setConnectionMessage("");
          void refreshAll();
          break;
        case "__disconnect": {
          const data = payload.data as { message?: string } | null;
          setConnection("disconnected");
          setConnectionMessage(data?.message ?? "后台连接已断开");
          break;
        }
        case "workspace":
          if (isWorkspace(payload.data)) {
            accept(payload.data);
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
        default:
          break;
      }
    });
    window.voxHost.startEvents();
    return () => {
      active = false;
      off();
    };
  }, [accept, refreshState, refreshWorkspace]);

  const value = useMemo<AppStateValue>(
    () => ({
      connection,
      connectionMessage,
      workspace,
      state,
      programs,
      programsError,
      loadPrograms,
      until,
      current,
      call,
      callWorkspace,
      refreshWorkspace,
      refreshState,
      viewBundle,
      viewData,
      viewEvent,
      viewSource,
      routeData,
    }),
    [
      connection,
      connectionMessage,
      workspace,
      state,
      programs,
      programsError,
      loadPrograms,
      until,
      current,
      call,
      callWorkspace,
      refreshWorkspace,
      refreshState,
      viewBundle,
      viewData,
      viewEvent,
      viewSource,
      routeData,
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
