import { AppStateProvider } from "@/framework/app-state";
import { ThemeProvider } from "@/framework/theme";

// 界面从头做，见 issue #11。这里只留和后台、主题的连接，还没有任何页面。
export function App() {
  return (
    <ThemeProvider>
      <AppStateProvider>
        <div className="vox-drag h-full" />
      </AppStateProvider>
    </ThemeProvider>
  );
}
