import { House, Mic, Puzzle, Settings, PuzzleIcon, type LucideIcon } from "lucide-react";
import type { PageIcon } from "@/framework/pages";

const icons: Record<PageIcon, LucideIcon> = {
  home: House,
  mic: Mic,
  plugin: PuzzleIcon,
  puzzle: Puzzle,
  settings: Settings,
};

export function pageIcon(name: PageIcon): LucideIcon {
  return icons[name] ?? PuzzleIcon;
}
