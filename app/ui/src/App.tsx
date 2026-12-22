import { AppStateProvider } from "@/framework/app-state";
import { ThemeProvider } from "@/framework/theme";

export function App() {
  return (
    <ThemeProvider>
      <AppStateProvider>
        <div className="vox-drag h-full" />
      </AppStateProvider>
    </ThemeProvider>
  );
}
