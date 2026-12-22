import { createContext, useContext, useEffect, useLayoutEffect, useState, type ReactNode } from "react";

export type Theme = "light" | "dark";

const ThemeContext = createContext<Theme>("light");

const systemDark = () => window.matchMedia("(prefers-color-scheme: dark)");

// 深浅色只跟随系统，不另设选项。
export function ThemeProvider({ children }: { children: ReactNode }) {
  const [theme, setTheme] = useState<Theme>(() => (systemDark().matches ? "dark" : "light"));

  useEffect(() => {
    const media = systemDark();
    const onChange = () => setTheme(media.matches ? "dark" : "light");
    media.addEventListener("change", onChange);
    return () => media.removeEventListener("change", onChange);
  }, []);

  // 用 layout effect：在子组件的 passive effect 读取主题变量之前先把 .dark 类落到 <html>。
  useLayoutEffect(() => {
    document.documentElement.classList.toggle("dark", theme === "dark");
    window.voxHost.setWindowTheme(TITLEBAR[theme]);
  }, [theme]);

  return <ThemeContext.Provider value={theme}>{children}</ThemeContext.Provider>;
}

export function useTheme(): Theme {
  return useContext(ThemeContext);
}

// 原生标题栏按钮只稳定接受普通颜色值，和 index.css 的 --background、--foreground 对应。
const TITLEBAR: Record<Theme, { background: string; foreground: string }> = {
  light: { background: "#fcfcfc", foreground: "#18181b" },
  dark: { background: "#000000", foreground: "#f5f5f5" },
};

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

// 插件页面是不同源的沙盒，拿不到宿主样式表；打开和切换主题时把当前计算值送进去。
export function pluginThemeCSS(): string {
  const style = getComputedStyle(document.documentElement);
  const lines = VOX_VARIABLES.map((name) => {
    const value = style.getPropertyValue(name).trim();
    return value ? `  ${name}: ${value};` : "";
  }).filter(Boolean);
  return `:root {\n${lines.join("\n")}\n}`;
}
