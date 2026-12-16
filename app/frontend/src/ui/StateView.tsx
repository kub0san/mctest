// Shared rendering of the screen states in ui/state.ts, so every page shows
// loading, empty, denied, disconnected and stale the same way.

import type { ReactNode } from "react";
import type { ViewState } from "./state";

export function StateView<T>({
  state,
  label,
  children,
}: {
  state: ViewState<T>;
  /** Plural noun for the loading/empty notices, e.g. "instances". */
  label: string;
  children: (data: T) => ReactNode;
}) {
  switch (state.kind) {
    case "loading":
      return <p role="status">Loading {label}…</p>;
    case "empty":
      return <p role="status">No {label} yet.</p>;
    case "denied":
      return <p role="alert">Access denied: {state.message}</p>;
    case "disconnected":
      return <p role="alert">Disconnected: {state.message}</p>;
    case "stale":
      return <p role="alert">Stale daemon: {state.message}</p>;
    case "ready":
      return <>{children(state.data)}</>;
  }
}
