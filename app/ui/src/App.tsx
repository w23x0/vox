import { AppStateProvider } from "@/framework/app-state";
import { NavigationProvider } from "@/framework/navigation";
import { ThemeProvider } from "@/framework/theme";
import { AppShell } from "@/components/AppShell";
import { CommandPalette } from "@/components/CommandPalette";

export function App() {
  return (
    <ThemeProvider>
      <AppStateProvider>
        <NavigationProvider>
          <AppShell />
          <CommandPalette />
        </NavigationProvider>
      </AppStateProvider>
    </ThemeProvider>
  );
}
