import { pagesForPlugin, viewInfoFor } from "@/lib/workspace";
import type { Workspace } from "@/types";

export type PageKind = "overview" | "plugin" | "plugins" | "settings";
export type PageGroup = "core" | "pluginPages" | "system";
export type PageIcon = "home" | "plugin" | "puzzle" | "settings";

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

// 宿主自己的页面。插件页面（包括 dictate）全部从插件清单里已就绪的视图动态登记，前端不写死插件标识。
const CORE_PAGES: PageDescriptor[] = [
  { id: "overview", kind: "overview", title: "信息流", navLabel: "信息流", group: "core", order: 0, icon: "home" },
  { id: "plugins", kind: "plugins", title: "插件", navLabel: "插件", group: "system", order: 100, icon: "puzzle" },
  { id: "settings", kind: "settings", title: "设置", navLabel: "设置", group: "system", order: 110, icon: "settings" },
];

export function buildPages(workspace: Workspace | null): PageDescriptor[] {
  const pluginPages: PageDescriptor[] = [];
  let index = 0;

  for (const plugin of workspace?.plugins ?? []) {
    if (!plugin.enabled || !plugin.ready) continue;
    const specs = pagesForPlugin(plugin).filter((spec) => viewInfoFor(plugin, spec.id));
    if (specs.length === 0) continue;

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

  const order: PageGroup[] = ["core", "pluginPages", "system"];
  const pages = [...CORE_PAGES, ...pluginPages];
  return pages.sort((a, b) => {
    const groupDiff = order.indexOf(a.group) - order.indexOf(b.group);
    return groupDiff !== 0 ? groupDiff : a.order - b.order;
  });
}

export const PAGE_GROUPS: { id: PageGroup; label: string }[] = [
  { id: "core", label: "" },
  { id: "pluginPages", label: "插件页面" },
  { id: "system", label: "" },
];
