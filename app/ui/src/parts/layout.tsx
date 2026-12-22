import type { ReactNode } from "react";
import { cn } from "@/lib/utils";

// 右侧一页的骨架：顶栏（也是窗口拖动区）加内容。full 让内容占满，给插件自己的页面用。
export function Page({
  title,
  tabs,
  action,
  full,
  children,
}: {
  title: string;
  tabs?: ReactNode;
  action?: ReactNode;
  full?: boolean;
  children: ReactNode;
}) {
  return (
    <main className="flex min-w-0 flex-1 flex-col">
      <header className="vox-drag vox-titlebar flex h-13 shrink-0 items-center gap-4 px-5">
        <h1 className="truncate font-medium text-sm">{title}</h1>
        <div className="vox-no-drag min-w-0">{tabs}</div>
        <div className="flex-1" />
        <div className="vox-no-drag flex items-center">{action}</div>
      </header>
      {full ? (
        <div className="flex min-h-0 flex-1 flex-col">{children}</div>
      ) : (
        <div className="min-h-0 flex-1 overflow-y-auto [scrollbar-gutter:stable_both-edges]">
          <div className="mx-auto flex w-full max-w-184 flex-col gap-8 px-5 pt-4 pb-12">{children}</div>
        </div>
      )}
    </main>
  );
}

// 一组相关的行，标题在外面。
export function Section({
  title,
  note,
  action,
  children,
}: {
  title?: string;
  note?: string;
  action?: ReactNode;
  children: ReactNode;
}) {
  return (
    <section className="flex flex-col gap-2.5">
      {title ? (
        <div className="flex min-h-7 items-end gap-4 px-4">
          <div className="min-w-0 flex-1">
            <h2 className="font-medium text-sm">{title}</h2>
            {note ? <p className="mt-1 text-muted-foreground text-xs leading-relaxed">{note}</p> : null}
          </div>
          {action}
        </div>
      ) : null}
      <div className="rounded-xl border bg-card/40 *:not-first:border-t">{children}</div>
    </section>
  );
}

// 一行：左边说明是什么，右边是能操作的东西，出错的原因写在下面。
export function Row({
  title,
  note,
  below,
  children,
}: {
  title: ReactNode;
  note?: ReactNode;
  below?: ReactNode;
  children?: ReactNode;
}) {
  return (
    <div className="flex flex-col gap-2 px-4 py-3">
      <div className="flex min-h-8 items-center gap-6">
        <div className="min-w-0 flex-1">
          <div className="text-sm">{title}</div>
          {note ? <div className="mt-0.5 text-muted-foreground text-xs leading-relaxed">{note}</div> : null}
        </div>
        {children ? <div className="flex shrink-0 items-center gap-2">{children}</div> : null}
      </div>
      {below}
    </div>
  );
}

// 出了什么问题，能处理的话后面跟着下一步。
export function Problem({
  text,
  action,
  onAction,
  className,
}: {
  text: string | undefined;
  action?: string;
  onAction?: () => void;
  className?: string;
}) {
  if (!text) return null;
  return (
    <p role="alert" className={cn("text-destructive-foreground text-xs leading-relaxed wrap-anywhere", className)}>
      {text}
      {action ? (
        <button type="button" className="ms-2 cursor-pointer text-foreground underline underline-offset-3" onClick={onAction}>
          {action}
        </button>
      ) : null}
    </p>
  );
}
