import type { ReactNode } from "react";
import { Alert, AlertAction, AlertDescription } from "@/components/ui/alert";

// 在出问题的地方说明原因，能处理的话旁边给出下一步。
export function Problem({ text, action }: { text: string | undefined; action?: ReactNode }) {
  if (!text) return null;
  return (
    <Alert variant="error">
      <AlertDescription>{text}</AlertDescription>
      {action ? <AlertAction>{action}</AlertAction> : null}
    </Alert>
  );
}
