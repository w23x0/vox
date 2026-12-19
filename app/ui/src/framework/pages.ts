import { pagesForPlugin, viewInfoFor } from "@/lib/workspace";
import type { Workspace } from "@/types";

export type PageKind = "overview" | "dictate" | "plugin" | "plugins" | "settings";
export type PageGroup = "core" | "pluginPages" | "system";
export type PageIcon = "home" | "mic" | "plugin" | "puzzle" | "settings";

export type PageDescriptor = {
  id: string;
  kind: PageKind;
  title: string;
  navLabel: string;
  group: PageGroup;
  order: number;
  icon: PageIcon;
  pluginId?: string;
};

// dictate 是固定的内置页面名；只有 vox.dictate 的视图真正就绪时才登记出来。
export const DICTATE_PLUGIN_ID = "vox.dictate";
export const DICTATE_PAGE_ID = "dictate";

const CORE_PAGES: PageDescriptor[] = [
  { id: "overview", kind: "overview", title: "信息流", navLabel: "信息流", group: "core", order: 0, icon: "home" },
  { id: "plugins", kind: "plugins", title: "插件", navLabel: "插件", group: "system", order: 100, icon: "puzzle" },
  { id: "settings", kind: "settings", title: "设置", navLabel: "设置", group: "system", order: 110, icon: "settings" },
];

export function buildPages(workspace: Workspace | null): PageDescriptor[] {
  const dynamicCore: PageDescriptor[] = [];
  const pluginPages: PageDescriptor[] = [];
  let index = 0;

  for (const plugin of workspace?.plugins ?? []) {
    if (!plugin.enabled || !plugin.ready) continue;
    const specs = pagesForPlugin(plugin).filter((spec) => viewInfoFor(plugin, spec.id));
    if (specs.length === 0) continue;

    if (plugin.manifest.id === DICTATE_PLUGIN_ID) {
      dynamicCore.push({
        id: DICTATE_PAGE_ID,
        kind: "dictate",
        title: "dictate",
        navLabel: "dictate",
        group: "core",
        order: 10,
        icon: "mic",
        pluginId: plugin.manifest.id,
      });
      continue;
    }

    pluginPages.push({
      id: `plugin:${plugin.manifest.id}`,
      kind: "plugin",
      title: plugin.manifest.name,
      navLabel: plugin.manifest.name,
      group: "pluginPages",
      order: 20 + index++,
      icon: "plugin",
      pluginId: plugin.manifest.id,
    });
  }

  const system = CORE_PAGES.filter((page) => page.group === "system");
  const overview = CORE_PAGES.filter((page) => page.kind === "overview");
  return [...overview, ...dynamicCore, ...pluginPages, ...system];
}

export const PAGE_GROUPS: { id: PageGroup; label: string }[] = [
  { id: "core", label: "" },
  { id: "pluginPages", label: "插件页面" },
  { id: "system", label: "" },
];
