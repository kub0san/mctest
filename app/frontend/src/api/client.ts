// Typed daemon client: exactly one method per route in the plan's ownership
// matrix. Screens must not invent ad hoc fetches; every call goes through here.
// The bearer token is supplied by the bootstrap layer, never hardcoded.

import type * as T from "./types";
import { apiURL, wsURL, type Query } from "./url";

/** ApiError is the daemon's error envelope as a thrown Error (plan §6.2). */
export class ApiError extends Error {
  readonly code: string;
  readonly status: number;
  readonly retryable: boolean;
  readonly diagnostics?: string;

  constructor(init: {
    code: string;
    message: string;
    status: number;
    retryable?: boolean;
    diagnostics?: string;
  }) {
    super(init.message);
    this.name = "ApiError";
    this.code = init.code;
    this.status = init.status;
    this.retryable = init.retryable ?? false;
    this.diagnostics = init.diagnostics;
  }
}

/** PollOptions tunes pollOperation; intervalMs keeps tests timer-driven. */
export interface PollOptions {
  intervalMs?: number;
  signal?: AbortSignal;
  /** onProgress sees every polled snapshot, including the terminal one. */
  onProgress?: (op: T.Operation) => void;
}

const CODE_BY_STATUS: Record<number, string> = {
  400: "INVALID_REQUEST",
  401: "UNAUTHORIZED",
  403: "FORBIDDEN",
  404: "NOT_FOUND",
  409: "CONFLICT",
  413: "TOO_LARGE",
  429: "QUOTA_EXCEEDED",
  500: "INTERNAL",
  502: "BAD_GATEWAY",
  504: "TIMEOUT",
};

async function apiErrorFrom(resp: Response): Promise<ApiError> {
  const text = await resp.text();
  let payload: Partial<T.ApiErrorPayload> = {};
  try {
    const parsed: unknown = JSON.parse(text);
    if (parsed && typeof parsed === "object") payload = parsed as Partial<T.ApiErrorPayload>;
  } catch {
    // The daemon's handlers currently write plain "CODE: message" text.
    const [code, ...rest] = text.split(":");
    payload = { code: code.trim(), message: rest.join(":").trim() };
  }
  // Some handlers (hub ensure) write {"error": "..."} instead of the envelope.
  const errorField = (payload as { error?: unknown }).error;
  return new ApiError({
    code: payload.code || CODE_BY_STATUS[resp.status] || `HTTP_${resp.status}`,
    message:
      payload.message ||
      (typeof errorField === "string" ? errorField : "") ||
      text.trim() ||
      `HTTP ${resp.status}`,
    status: resp.status,
    retryable: payload.retryable,
    diagnostics: payload.diagnostics,
  });
}

const enc = encodeURIComponent;

/** pollBackoff is the wait between polls; abortable so screens can unmount. */
function delay(ms: number, signal?: AbortSignal): Promise<void> {
  return new Promise((resolve, reject) => {
    if (signal?.aborted) {
      reject(abortError());
      return;
    }
    const onAbort = () => {
      clearTimeout(timer);
      reject(abortError());
    };
    const timer = setTimeout(() => {
      signal?.removeEventListener("abort", onAbort);
      resolve();
    }, ms);
    signal?.addEventListener("abort", onAbort, { once: true });
  });
}

function abortError(): Error {
  return typeof DOMException === "function"
    ? new DOMException("The operation was aborted", "AbortError")
    : new Error("aborted");
}

/** isTerminalOperation mirrors instance.Operation.Terminal on the Go side. */
export function isTerminalOperation(op: T.Operation): boolean {
  return op.State === "succeeded" || op.State === "failed";
}

/** operationError is a failed operation's daemon code and message, else null. */
export function operationError(op: T.Operation): string | null {
  if (op.State !== "failed") return null;
  return op.Error ? `${op.Error.Code}: ${op.Error.Message}` : `operation ${op.ID} failed`;
}

/**
 * createClient builds the typed client for the daemon at baseURL.
 * token is the ui.token bearer; it is sent on every route except /health.
 */
export function createClient(baseURL: string, token: string) {
  interface RequestOptions {
    query?: Query;
    body?: unknown;
    /** auth defaults to true; only /health opts out. */
    auth?: boolean;
  }

  async function request<T>(
    method: string,
    path: string,
    opts: RequestOptions = {},
  ): Promise<T> {
    const headers: Record<string, string> = { Accept: "application/json" };
    if (opts.auth !== false) headers.Authorization = `Bearer ${token}`;
    let body: string | undefined;
    if (opts.body !== undefined) {
      headers["Content-Type"] = "application/json";
      body = JSON.stringify(opts.body);
    }
    const resp = await fetch(apiURL(baseURL, path, opts.query), { method, headers, body });
    if (!resp.ok) throw await apiErrorFrom(resp);
    if (resp.status === 204 || resp.status === 205) return undefined as T;
    return (await resp.json()) as T;
  }

  const getOperation = (id: string) => request<T.Operation>("GET", `/operations/${enc(id)}`);

  async function pollOperation(id: string, opts: PollOptions = {}): Promise<T.Operation> {
    const intervalMs = opts.intervalMs ?? 500;
    for (;;) {
      const op = await getOperation(id);
      opts.onProgress?.(op);
      if (isTerminalOperation(op)) return op;
      await delay(intervalMs, opts.signal);
    }
  }

  return {
    health: () => request<T.Health>("GET", "/health", { auth: false }),
    systemInfo: () => request<T.SystemInfo>("GET", "/system/info"),
    wsTicket: (scope: string) => request<T.WsTicket>("POST", "/ws-ticket", { body: { scope } }),
    /** events is WS /events; mint a ticket with wsTicket and send it first. */
    events: (cursor?: number) => wsURL(baseURL, "/events", cursor),

    console: {
      /** stream is WS /instances/{id}/console/stream. */
      stream: (id: string, cursor?: number) =>
        wsURL(baseURL, `/instances/${enc(id)}/console/stream`, cursor),
      exec: (id: string, command: string) =>
        request<T.ConsoleReply>("POST", `/instances/${enc(id)}/console`, { body: { command } }),
    },

    logs: (id: string, opts: { cursor?: number; limit?: number } = {}) =>
      request<T.LogChunk>("GET", `/instances/${enc(id)}/logs`, { query: opts }),

    files: {
      list: (id: string, opts: { path?: string; limit?: number } = {}) =>
        request<T.FileList>("GET", `/instances/${enc(id)}/files`, { query: opts }),
      content: (id: string, opts: { path: string; max_bytes?: number }) =>
        request<T.FileContent>("GET", `/instances/${enc(id)}/files/content`, { query: opts }),
    },

    activity: (opts: { cursor?: number; limit?: number } = {}) =>
      request<T.ActivityPage>("GET", "/activity", { query: opts }),

    settings: {
      get: () => request<T.Settings>("GET", "/settings"),
      patch: (patch: T.SettingsPatch) => request<T.Settings>("PATCH", "/settings", { body: patch }),
    },

    auth: {
      credentials: () => request<T.CredentialsPage>("GET", "/auth/credentials"),
      createAgent: (req: T.AgentRequest) =>
        request<T.CredentialMinted>("POST", "/auth/agents", { body: req }),
      revoke: (id: string) => request<void>("DELETE", `/auth/credentials/${enc(id)}`),
      rotate: (id: string) =>
        request<T.CredentialMinted>("POST", `/auth/credentials/${enc(id)}/rotate`),
    },

    sessions: {
      list: () => request<T.Session[]>("GET", "/sessions"),
      register: (req: T.SessionRequest = {}) =>
        request<T.Session>("POST", "/sessions", { body: req }),
      close: (id: string) => request<void>("POST", `/sessions/${enc(id)}/close`),
    },

    instances: {
      list: (filter?: string) => request<T.Instance[]>("GET", "/instances", { query: { filter } }),
      create: (req: T.CreateRequest) => request<T.Operation>("POST", "/instances", { body: req }),
      get: (id: string) => request<T.Instance>("GET", `/instances/${enc(id)}`),
      destroy: (id: string) => request<T.Operation>("DELETE", `/instances/${enc(id)}`),
    },

    lifecycle: {
      start: (id: string) => request<T.Operation>("POST", `/instances/${enc(id)}/start`),
      stop: (id: string) => request<T.Operation>("POST", `/instances/${enc(id)}/stop`),
      restart: (id: string) => request<T.Operation>("POST", `/instances/${enc(id)}/restart`),
    },

    operations: {
      get: getOperation,
      wait: (id: string, timeoutMs?: number) =>
        request<T.Operation>("POST", `/operations/${enc(id)}/wait`, {
          body: { timeout_ms: timeoutMs } satisfies T.WaitRequest,
        }),
      poll: pollOperation,
    },

    plugins: (id: string) => request<T.PluginStatus[]>("GET", `/instances/${enc(id)}/plugins`),
    players: (id: string) => request<T.Player[]>("GET", `/instances/${enc(id)}/players`),

    snapshots: {
      snapshot: (id: string, kind: string) =>
        request<T.Operation>("POST", `/instances/${enc(id)}/snapshot`, {
          body: { kind } satisfies T.SnapshotRequest,
        }),
      reset: (id: string, req: T.ResetRequest) =>
        request<T.ResetSummary>("POST", `/instances/${enc(id)}/reset`, { body: req }),
    },

    provisioning: {
      providers: () => request<T.Provider[]>("GET", "/provisioning/providers"),
      versions: (provider: string) =>
        request<T.Version[]>("GET", `/provisioning/${enc(provider)}/versions`),
      builds: (provider: string, version: string, channel?: string) =>
        request<T.Build[]>("GET", `/provisioning/${enc(provider)}/versions/${enc(version)}/builds`, {
          query: { channel },
        }),
    },

    java: {
      list: () => request<T.JavaList>("GET", "/java"),
      install: (major: number) => request<T.JavaRuntime>("POST", "/java/install", { body: { major } }),
    },

    baselines: {
      /** The daemon currently ignores the instance query; pages filter rows. */
      list: (instanceId?: string) =>
        request<T.Baseline[]>("GET", "/baselines", { query: { instance: instanceId } }),
      create: (req: T.BaselineRequest) => request<T.Operation>("POST", "/baselines", { body: req }),
      get: (id: string) => request<T.Baseline>("GET", `/baselines/${enc(id)}`),
      restore: (id: string, req: T.RestoreRequest) =>
        request<T.Operation>("POST", `/baselines/${enc(id)}/restore`, { body: req }),
    },

    projects: {
      list: () => request<T.ProjectsPage>("GET", "/projects"),
      build: (id: string) => request<T.BuildArtifact>("POST", `/projects/${enc(id)}/build`),
      // Deploy is synchronous on the daemon and answers 204: nothing to poll.
      deploy: (instanceId: string, jarPath: string) =>
        request<void>("POST", `/instances/${enc(instanceId)}/deploy`, {
          body: { jar_path: jarPath },
        }),
    },

    hub: {
      status: () => request<T.HubStatus>("GET", "/hub"),
      ensure: () => request<T.HubStatus>("POST", "/hub/ensure"),
    },

    eula: {
      status: () => request<T.EulaStatus>("GET", "/eula"),
      accept: () => request<T.EulaAcceptance>("POST", "/eula/accept"),
    },

    recovery: {
      get: () => request<T.RecoveryReport>("GET", "/recovery"),
      confirm: (reportId: string) =>
        request<T.RecoveryReport>("POST", "/recovery/confirm", { body: { report_id: reportId } }),
    },
  };
}

/** Client is the typed daemon client. */
export type Client = ReturnType<typeof createClient>;
