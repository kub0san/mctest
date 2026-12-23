// useToast: the minimal local toast state (no store). The caller renders
// <Toast message={toast.message} tone={toast.tone} onDismiss={dismiss} />.

import { useCallback, useState } from "react";
import type { ToastTone } from "./Toast";

export interface ToastState {
  message: string;
  tone: ToastTone;
}

export function useToast() {
  const [toast, setToast] = useState<ToastState | null>(null);
  const notify = useCallback((message: string, tone: ToastTone = "info") => {
    setToast({ message, tone });
  }, []);
  const dismiss = useCallback(() => setToast(null), []);
  return { toast, notify, dismiss };
}
