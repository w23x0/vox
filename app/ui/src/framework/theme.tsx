import { createContext, useContext, useEffect, useLayoutEffect, useMemo, useState, type ReactNode } from "react";

export type ThemeMode = "system" | "light" | "dark";
export type ResolvedTheme = "light" | "dark";

const STORAGE_KEY = "vox.ui.theme";

type ThemeContextValue = {
  mode: ThemeMode;
  resolved: ResolvedTheme;
  setMode: (mode: ThemeMode) => void;
  toggle: () => void;
};

const ThemeContext = createContext<ThemeContextValue | null>(null);

function readMode(): ThemeMode {
  try {
    const stored = localStorage.getItem(STORAGE_KEY);
    if (stored === "light" || stored === "dark" || stored === "system") return stored;
  } catch {
    // 存储不可用时按系统主题走
  }
  return "system";
}

function systemTheme(): ResolvedTheme {
  return window.matchMedia?.("(prefers-color-scheme: dark)").matches ? "dark" : "light";
}

export function ThemeProvider({ children }: { children: ReactNode }) {
  const [mode, setModeState] = useState<ThemeMode>(readMode);
  const [system, setSystem] = useState<ResolvedTheme>(systemTheme);
  const resolved: ResolvedTheme = mode === "system" ? system : mode;

  useEffect(() => {
    const media = window.matchMedia?.("(prefers-color-scheme: dark)");
    if (!media) return;
    const onChange = () => setSystem(media.matches ? "dark" : "light");
    media.addEventListener("change", onChange);
    return () => media.removeEventListener("change", onChange);
  }, []);

  // 用 layout effect：在子组件的 passive effect 读取主题变量之前先把 .dark 类落到 <html>。
  useLayoutEffect(() => {
    document.documentElement.classList.toggle("dark", resolved === "dark");
    document.documentElement.dataset.theme = resolved;
  }, [resolved]);

  const value = useMemo<ThemeContextValue>(() => {
    const setMode = (next: ThemeMode) => {
      setModeState(next);
      try {
        localStorage.setItem(STORAGE_KEY, next);
      } catch {
        // 只是记不住选择，不影响当前窗口
      }
    };
    return {
      mode,
      resolved,
      setMode,
      toggle: () => setMode(resolved === "dark" ? "light" : "dark"),
    };
  }, [mode, resolved]);

  return <ThemeContext.Provider value={value}>{children}</ThemeContext.Provider>;
}

export function useTheme(): ThemeContextValue {
  const value = useContext(ThemeContext);
  if (!value) throw new Error("useTheme 必须在 ThemeProvider 内使用");
  return value;
}

const VOX_VARIABLES = [
  "--vox-background",
  "--vox-foreground",
  "--vox-card",
  "--vox-card-foreground",
  "--vox-muted",
  "--vox-muted-foreground",
  "--vox-accent",
  "--vox-accent-foreground",
  "--vox-primary",
  "--vox-primary-foreground",
  "--vox-border",
  "--vox-input",
  "--vox-ring",
  "--vox-danger",
  "--vox-danger-foreground",
  "--vox-success",
  "--vox-warning",
  "--vox-info",
  "--vox-live",
  "--vox-radius",
  "--vox-font-sans",
  "--vox-font-mono",
] as const;

function cssValue(value: string): string {
  return value.trim();
}

// 插件页面是不同源的沙盒，拿不到宿主样式表；打开和切换主题时把当前计算值送进去。
export function pluginThemeCSS(): string {
  const style = getComputedStyle(document.documentElement);
  const lines = VOX_VARIABLES.map((name) => {
    const value = cssValue(style.getPropertyValue(name));
    return value ? `  ${name}: ${value};` : "";
  }).filter(Boolean);
  return `:root {\n${lines.join("\n")}\n}`;
}
