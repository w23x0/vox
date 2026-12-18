import {
  createContext,
  useCallback,
  useContext,
  useLayoutEffect,
  useMemo,
  useState,
  type ComponentType,
  type ReactNode,
} from "react";

export type SlotEntry = {
  id: string;
  component: ComponentType;
  order: number;
};

type SlotContextValue = {
  entries: Record<string, SlotEntry[]>;
  register: (name: string, entry: SlotEntry) => void;
  unregister: (name: string, id: string) => void;
};

const SlotContext = createContext<SlotContextValue | null>(null);

export const SHELL_SLOTS = {
  headerStart: "shell.header.start",
  headerCenter: "shell.header.center",
  headerEnd: "shell.header.end",
  sidebarTop: "shell.sidebar.top",
  sidebarNavigation: "shell.sidebar.navigation",
  sidebarBottom: "shell.sidebar.bottom",
  aside: "shell.aside",
  footer: "shell.footer",
} as const;

export function SlotProvider({ children }: { children: ReactNode }) {
  const [entries, setEntries] = useState<Record<string, SlotEntry[]>>({});
  const register = useCallback((name: string, entry: SlotEntry) => {
    setEntries((current) => {
      const next = { ...current, [name]: [...(current[name] ?? []).filter((item) => item.id !== entry.id), entry] };
      next[name].sort((a, b) => a.order - b.order || a.id.localeCompare(b.id));
      return next;
    });
  }, []);
  const unregister = useCallback((name: string, id: string) => {
    setEntries((current) => {
      const list = current[name];
      if (!list) return current;
      return { ...current, [name]: list.filter((item) => item.id !== id) };
    });
  }, []);
  const value = useMemo<SlotContextValue>(
    () => ({ entries, register, unregister }),
    [entries, register, unregister],
  );
  return <SlotContext.Provider value={value}>{children}</SlotContext.Provider>;
}

function useSlotContext(): SlotContextValue {
  const value = useContext(SlotContext);
  if (!value) throw new Error("Slot 必须在 SlotProvider 内使用");
  return value;
}

export function useRegisterSlot(name: string, id: string, component: ComponentType, order = 0): void {
  const { register, unregister } = useSlotContext();
  useLayoutEffect(() => {
    register(name, { id, component, order });
    return () => unregister(name, id);
  }, [component, id, name, order, register, unregister]);
}

export function useSlotEntries(name: string): SlotEntry[] {
  const { entries } = useSlotContext();
  return entries[name] ?? [];
}

export function Slot({ name }: { name: string }): ReactNode {
  const list = useSlotEntries(name);
  return (
    <>
      {list.map((entry) => {
        const Component = entry.component;
        return <Component key={entry.id} />;
      })}
    </>
  );
}
