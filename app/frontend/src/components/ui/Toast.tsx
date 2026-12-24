// Toast: one transient notification. The caller owns visibility and timing;
// this primitive only renders the message and an optional dismiss control.

import { X } from "lucide-react";
import type { ReactNode } from "react";

export type ToastTone = "info" | "success" | "warning" | "danger";

export interface ToastProps {
  message: ReactNode;
  tone?: ToastTone;
  onDismiss?: () => void;
}

export function Toast({ message, tone = "info", onDismiss }: ToastProps) {
  return (
    <div className={`toast toast-${tone}`} role="status" aria-live="polite">
      <span className="toast-message">{message}</span>
      {onDismiss && (
        <button
          type="button"
          className="toast-dismiss"
          onClick={onDismiss}
          aria-label="Dismiss notification"
        >
          <X size={14} aria-hidden="true" />
        </button>
      )}
    </div>
  );
}
