import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { ApiError, createClient } from "./client";
import type { Operation } from "./types";

const BASE = "http://127.0.0.1:24817";
const TOKEN = "admin-token";

interface Call {
  url: string;
  init?: RequestInit;
}

function jsonResponse(body: unknown, status = 200): Response {
  return new Response(body === undefined ? null : JSON.stringify(body), {
    status,
    headers: { "Content-Type": "application/json" },
  });
}

function header(call: Call, name: string): string | null {
  return new Headers(call.init?.headers).get(name);
}

describe("createClient", () => {
  let calls: Call[];

  beforeEach(() => {
    calls = [];
  });

  afterEach(() => {
    vi.unstubAllGlobals();
    vi.useRealTimers();
  });

  function stubFetch(
    handler: (call: Call) => Response | Promise<Response> = () => jsonResponse({}),
  ) {
    vi.stubGlobal(
      "fetch",
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const call = { url: String(input), init };
        calls.push(call);
        return handler(call);
      }),
    );
  }

  it("sends no bearer on /health", async () => {
    stubFetch(() =>
      jsonResponse({ status: "ok", version: "dev", commit: "", uptime_seconds: 1, time: "t" }),
    );
    const client = createClient(BASE, TOKEN);

    const health = await client.health();

    expect(health.status).toBe("ok");
    expect(calls).toHaveLength(1);
    expect(calls[0].url).toBe(`${BASE}/api/v1/health`);
    expect(calls[0].init?.method).toBe("GET");
    expect(header(calls[0], "Authorization")).toBeNull();
  });

  it("sends the bearer on every other request", async () => {
    stubFetch(() => jsonResponse({ version: "dev" }));
    const client = createClient(BASE, TOKEN);

    await client.systemInfo();

    expect(calls[0].url).toBe(`${BASE}/api/v1/system/info`);
    expect(header(calls[0], "Authorization")).toBe(`Bearer ${TOKEN}`);
  });

  it("never puts the credential in a URL", async () => {
    stubFetch();
    const client = createClient(BASE, TOKEN);

    await client.health();
    await client.systemInfo();
    await client.instances.list();
    await client.instances.get("i-1");
    await client.lifecycle.start("i-1");
    await client.files.list("i-1", { path: "plugins/x.jar", limit: 10 });
    await client.activity({ cursor: 3, limit: 5 });

    expect(calls.length).toBeGreaterThan(0);
    for (const call of calls) {
      expect(call.url).not.toContain(TOKEN);
    }
  });

  it("sends JSON bodies on writes", async () => {
    stubFetch(() => jsonResponse({ output: "ok" }));
    const client = createClient(BASE, TOKEN);

    await client.console.exec("i-1", "list");

    expect(calls[0].url).toBe(`${BASE}/api/v1/instances/i-1/console`);
    expect(calls[0].init?.method).toBe("POST");
    expect(JSON.parse(String(calls[0].init?.body))).toEqual({ command: "list" });
    expect(header(calls[0], "Content-Type")).toBe("application/json");
  });

  it("encodes path segments and query parameters", async () => {
    stubFetch(() => jsonResponse({ path: "", entries: [] }));
    const client = createClient(BASE, TOKEN);

    await client.files.list("i 1/../x", { path: "a b.txt", limit: 5 });

    const url = new URL(calls[0].url);
    expect(url.pathname).toBe("/api/v1/instances/i%201%2F..%2Fx/files");
    expect(url.searchParams.get("path")).toBe("a b.txt");
    expect(url.searchParams.get("limit")).toBe("5");
  });

  it("parses the typed error envelope into ApiError", async () => {
    stubFetch(() =>
      jsonResponse(
        {
          code: "FORBIDDEN_SCOPE",
          message: "agent may not build",
          retryable: false,
          diagnostics: "credential 7",
        },
        403,
      ),
    );
    const client = createClient(BASE, TOKEN);

    const err = (await client.projects.build("p1").catch((e: unknown) => e)) as ApiError;

    expect(err).toBeInstanceOf(ApiError);
    expect(err).toBeInstanceOf(Error);
    expect(err.code).toBe("FORBIDDEN_SCOPE");
    expect(err.message).toBe("agent may not build");
    expect(err.retryable).toBe(false);
    expect(err.diagnostics).toBe("credential 7");
    expect(err.status).toBe(403);
  });

  it("marks retryable errors from the envelope", async () => {
    stubFetch(() =>
      jsonResponse({ code: "PORT_UNAVAILABLE", message: "port busy", retryable: true }, 409),
    );
    const client = createClient(BASE, TOKEN);

    const err = (await client.lifecycle.start("i-1").catch((e: unknown) => e)) as ApiError;

    expect(err.retryable).toBe(true);
    expect(err.code).toBe("PORT_UNAVAILABLE");
  });

  it("falls back to the plain-text error the daemon writes today", async () => {
    stubFetch(() => new Response("NOT_FOUND: instance gone", { status: 404 }));
    const client = createClient(BASE, TOKEN);

    const err = (await client.instances.get("gone").catch((e: unknown) => e)) as ApiError;

    expect(err).toBeInstanceOf(ApiError);
    expect(err.code).toBe("NOT_FOUND");
    expect(err.message).toBe("instance gone");
    expect(err.status).toBe(404);
  });

  it("returns undefined for 204 responses", async () => {
    stubFetch(() => new Response(null, { status: 204 }));
    const client = createClient(BASE, TOKEN);

    await expect(client.sessions.close("s-1")).resolves.toBeUndefined();
  });

  it("polls an operation until it reaches a terminal state", async () => {
    const states: Array<Pick<Operation, "ID" | "State">> = [
      { ID: "op-1", State: "queued" },
      { ID: "op-1", State: "running" },
      { ID: "op-1", State: "succeeded" },
      { ID: "op-1", State: "failed" },
    ];
    let polls = 0;
    stubFetch(() => jsonResponse(states[Math.min(polls++, states.length - 1)]));
    vi.useFakeTimers();
    const client = createClient(BASE, TOKEN);

    const pending = client.operations.poll("op-1", { intervalMs: 100 });
    await vi.advanceTimersByTimeAsync(1000);
    const op = await pending;

    expect(op.State).toBe("succeeded");
    expect(polls).toBe(3);
    expect(calls.every((c) => c.url === `${BASE}/api/v1/operations/op-1`)).toBe(true);
    expect(header(calls[0], "Authorization")).toBe(`Bearer ${TOKEN}`);
  });
});
