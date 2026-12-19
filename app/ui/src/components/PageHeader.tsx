import type { ReactNode } from "react";

export function PageHeader({
  title,
  actions,
  children,
}: {
  title: string;
  actions?: ReactNode;
  children?: ReactNode;
}) {
  return (
    <div className="shrink-0 border-b px-5 py-3">
      <div className="flex min-h-7 items-center justify-between gap-3">
        <h1 className="truncate font-heading font-semibold text-base">{title}</h1>
        {actions ? <div className="flex shrink-0 items-center gap-2">{actions}</div> : null}
      </div>
      {children ? <div className="mt-2">{children}</div> : null}
    </div>
  );
}
