// Shared screen states: every view is loading, empty, ready, or blocked by a
// denial, a lost connection or a stale daemon. Screens map their fetches into
// this union instead of each inventing their own flags.

import { ApiError } from "../api/client";

export type ViewState<T> =
  | { kind: "loading" }
  | { kind: "empty" }
  | { kind: "ready"; data: T }
  | { kind: "denied"; message: string }
  | { kind: "disconnected"; message: string }
  | { kind: "stale"; message: string };

export const loading = (): ViewState<never> => ({ kind: "loading" });
export const empty = (): ViewState<never> => ({ kind: "empty" });
export const denied = (message: string): ViewState<never> => ({ kind: "denied", message });
export const disconnected = (message: string): ViewState<never> => ({
  kind: "disconnected",
  message,
});
export const stale = (message: string): ViewState<never> => ({ kind: "stale", message });

/** fromData turns a payload into ready, or empty when it holds nothing. */
export function fromData<T>(data: T | null | undefined): ViewState<T> {
  if (data === null || data === undefined) return empty();
  if (Array.isArray(data) && data.length === 0) return empty();
  return { kind: "ready", data };
}

/**
 * classifyError maps a thrown value onto the shared states: stale daemon,
 * denied (auth or a refused 4xx), disconnected (network or 5xx).
 */
export function classifyError(err: unknown): ViewState<never> {
  const message = err instanceof Error ? err.message : String(err);
  if (err instanceof ApiError) {
    if (err.code === "STALE_DAEMON" || err.code === "VERSION_MISMATCH") return stale(message);
    if (err.status === 401 || err.status === 403) return denied(message);
    if (err.status >= 400 && err.status < 500) return denied(message);
    return disconnected(message);
  }
  if (message.includes("STALE_DAEMON")) return stale(message);
  return disconnected(message);
}
