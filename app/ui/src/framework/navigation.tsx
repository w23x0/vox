import {
  createContext,
  useCallback,
  useContext,
  useEffect,
  useMemo,
  useState,
  type ReactNode,
} from "react";
import { buildPages, type PageDescriptor } from "@/framework/pages";
import { useAppState } from "@/framework/app-state";
import { DICTATE_PLUGIN_ID, DICTATE_PAGE_ID } from "@/framework/pages";

type NavigationContextValue = {
  pages: PageDescriptor[];
  activeId: string;
  activePage: PageDescriptor;
  navigate: (pageId: string) => void;
  paletteOpen: boolean;
  setPaletteOpen: (open: boolean) => void;
  handleShortcut: (key: string) => void;
};

const NavigationContext = createContext<NavigationContextValue | null>(null);

export function NavigationProvider({ children }: { children: ReactNode }) {
  const { workspace } = useAppState();
  const [activeId, setActiveId] = useState("overview");
  const [paletteOpen, setPaletteOpen] = useState(false);
  const pages = useMemo(() => buildPages(workspace), [workspace]);

  const activePage = useMemo(() => {
    const found = pages.find((page) => page.id === activeId);
    if (found) return found;
    return pages[0];
  }, [activeId, pages]);

  useEffect(() => {
    if (!pages.some((page) => page.id === activeId)) {
      setActiveId("overview");
    }
  }, [activeId, pages]);

  const navigate = useCallback((pageId: string) => {
    setActiveId(pageId);
    setPaletteOpen(false);
  }, []);

  const handleShortcut = useCallback(
    (key: string) => {
      if (key === "k") setPaletteOpen(true);
      else if (key === ",") setActiveId("settings");
    },
    [],
  );

  useEffect(() => {
    const onKeyDown = (event: KeyboardEvent) => {
      if (!(event.ctrlKey || event.metaKey) || event.altKey) return;
      const key = event.key.toLowerCase();
      if (key !== "k" && key !== ",") return;
      if (event.defaultPrevented) return;
      event.preventDefault();
      if (key === "k" && !event.shiftKey) {
        setPaletteOpen((open) => !open);
      } else if (key === ",") {
        setActiveId("settings");
      }
    };
    window.addEventListener("keydown", onKeyDown);
    return () => window.removeEventListener("keydown", onKeyDown);
  }, []);

  const value = useMemo<NavigationContextValue>(
    () => ({
      pages,
      activeId: activePage?.id ?? "overview",
      activePage,
      navigate,
      paletteOpen,
      setPaletteOpen,
      handleShortcut,
    }),
    [pages, activePage, navigate, paletteOpen, handleShortcut],
  );

  return <NavigationContext.Provider value={value}>{children}</NavigationContext.Provider>;
}

export function useNavigation(): NavigationContextValue {
  const value = useContext(NavigationContext);
  if (!value) throw new Error("useNavigation 必须在 NavigationProvider 内使用");
  return value;
}

export function isBuiltinDictate(page: PageDescriptor | undefined): boolean {
  return page?.kind === "dictate" && page.pluginId === DICTATE_PLUGIN_ID && page.id === DICTATE_PAGE_ID;
}
