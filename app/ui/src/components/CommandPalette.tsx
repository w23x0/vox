import { useEffect, useMemo, useState } from "react";
import { Search } from "lucide-react";
import { useNavigation } from "@/framework/navigation";
import { pageIcon } from "@/components/page-icons";
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogHeader,
  DialogPanel,
  DialogTitle,
} from "@/components/ui/dialog";
import { Input } from "@/components/ui/input";
import { Button } from "@/components/ui/button";

export function CommandPalette() {
  const { pages, paletteOpen, setPaletteOpen, navigate } = useNavigation();
  const [query, setQuery] = useState("");

  useEffect(() => {
    if (paletteOpen) setQuery("");
  }, [paletteOpen]);

  const matches = useMemo(() => {
    const q = query.trim().toLowerCase();
    if (!q) return pages;
    return pages.filter(
      (page) => page.title.toLowerCase().includes(q) || page.navLabel.toLowerCase().includes(q),
    );
  }, [pages, query]);

  return (
    <Dialog open={paletteOpen} onOpenChange={setPaletteOpen}>
      <DialogContent className="max-w-md p-0" showCloseButton={false}>
        <DialogHeader className="pb-3">
          <DialogTitle>跳转页面</DialogTitle>
          <DialogDescription>选择要打开的页面，或继续输入筛选。</DialogDescription>
        </DialogHeader>
        <DialogPanel className="p-4 pt-0">
          <div className="flex items-center gap-2">
            <Search className="size-4 shrink-0 text-muted-foreground" aria-hidden="true" />
            <Input
              aria-label="搜索页面"
              autoFocus
              placeholder="搜索页面"
              value={query}
              onChange={(event) => setQuery(event.target.value)}
            />
          </div>
          <div className="mt-2 flex flex-col gap-0.5">
            {matches.length === 0 ? (
              <p className="px-2 py-6 text-center text-sm text-muted-foreground">没有匹配的页面</p>
            ) : (
              matches.map((page) => {
                const Icon = pageIcon(page.icon);
                return (
                  <Button
                    key={page.id}
                    className="justify-start font-normal"
                    variant="ghost"
                    onClick={() => navigate(page.id)}
                  >
                    <Icon />
                    <span className="truncate">{page.navLabel}</span>
                  </Button>
                );
              })
            )}
          </div>
        </DialogPanel>
      </DialogContent>
    </Dialog>
  );
}
