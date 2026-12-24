import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { openTicketWS, wsURL } from "./ws";

const BASE = "http://127.0.0.1:24817";
const TOKEN = "admin-token";
const TICKET = "t-1";

interface Call {
  url: string;
  init?: RequestInit;
}

class FakeWebSocket {
  static instances: FakeWebSocket[] = [];
  readonly url: string;
  readonly sent: string[] = [];
  closed = false;
  onopen: (() => void) | null = null;
  onmessage: ((event: { data: unknown }) => void) | null = null;
  onerror: ((event: unknown) => void) | null = null;
  onclose: (() => void) | null = null;

  constructor(url: string) {
    this.url = url;
    FakeWebSocket.instances.push(this);
  }

  send(data: string): void {
    this.sent.push(data);
  }

  close(): void {
    this.closed = true;
    this.onclose?.();
  }

  open(): void {
    this.onopen?.();
  }

  message(event: unknown): void {
    this.onmessage?.({ data: JSON.stringify(event) });
  }

  raw(data: unknown): void {
    this.onmessage?.({ data });
  }
}

describe("ws", () => {
  let calls: Call[];

  beforeEach(() => {
    calls = [];
    FakeWebSocket.instances = [];
    vi.stubGlobal("WebSocket", FakeWebSocket);
    vi.stubGlobal(
      "fetch",
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        calls.push({ url: String(input), init });
        return new Response(
          JSON.stringify({ ticket: TICKET, scope: "events", expires_at: "2026-12-17T00:00:00Z" }),
          { status: 200, headers: { "Content-Type": "application/json" } },
        );
      }),
    );
  });

  afterEach(() => {
    vi.unstubAllGlobals();
  });

  it("builds the socket URL with an optional cursor only", () => {
    expect(wsURL(BASE, "/events")).toBe("ws://127.0.0.1:24817/api/v1/events");
    expect(wsURL(BASE, "/events", 12)).toBe("ws://127.0.0.1:24817/api/v1/events?cursor=12");
  });

  it("obtains a ticket over authenticated HTTP and sends it as the first frame", async () => {
    const socket = await openTicketWS(BASE, TOKEN, "events");

    expect(calls).toHaveLength(1);
    expect(calls[0].url).toBe(`${BASE}/api/v1/ws-ticket`);
    expect(calls[0].init?.method).toBe("POST");
    expect(new Headers(calls[0].init?.headers).get("Authorization")).toBe(`Bearer ${TOKEN}`);
    expect(JSON.parse(String(calls[0].init?.body))).toEqual({ scope: "events" });

    const ws = FakeWebSocket.instances[0];
    expect(ws.url).toBe("ws://127.0.0.1:24817/api/v1/events");
    expect(ws.sent).toHaveLength(0);

    ws.open();

    expect(ws.sent).toEqual([JSON.stringify({ type: "auth", ticket: TICKET })]);
    socket.close();
    expect(ws.closed).toBe(true);
  });

  it("reconnects with the last event cursor when asked", async () => {
    const socket = await openTicketWS(BASE, TOKEN, "events");
    FakeWebSocket.instances[0].open();
    FakeWebSocket.instances[0].message({ seq: 7, type: "activity" });

    await socket.reconnect(true);

    expect(FakeWebSocket.instances[0].closed).toBe(true);
    expect(FakeWebSocket.instances[1].url).toBe(
      "ws://127.0.0.1:24817/api/v1/events?cursor=7",
    );
    // A fresh ticket is minted for every connection.
    expect(calls).toHaveLength(2);

    await socket.reconnect(false);

    expect(FakeWebSocket.instances[2].url).toBe("ws://127.0.0.1:24817/api/v1/events");
    socket.close();
  });

  it("keeps the newest cursor and forwards events to the handler", async () => {
    const seen: number[] = [];
    const socket = await openTicketWS(BASE, TOKEN, "events", {
      onEvent: (event) => seen.push(event.seq),
    });
    const ws = FakeWebSocket.instances[0];
    ws.open();
    ws.message({ seq: 3, type: "activity" });
    ws.message({ seq: 9, type: "activity" });
    ws.message({ seq: 4, type: "activity" }); // out of order must not rewind

    await socket.reconnect(true);

    expect(seen).toEqual([3, 9, 4]);
    expect(FakeWebSocket.instances[1].url).toContain("?cursor=9");
    socket.close();
  });

  it("never puts a token or ticket in any socket URL", async () => {
    const socket = await openTicketWS(BASE, TOKEN, "events");
    FakeWebSocket.instances[0].open();
    await socket.reconnect(true);

    for (const ws of FakeWebSocket.instances) {
      expect(ws.url).not.toContain(TOKEN);
      expect(ws.url).not.toContain(TICKET);
    }
    socket.close();
  });

  it("reports a malformed frame and keeps the stream alive", async () => {
    const onError = vi.fn();
    const seen: number[] = [];
    const socket = await openTicketWS(BASE, TOKEN, "events", {
      onError,
      onEvent: (event) => seen.push(event.seq),
    });
    const ws = FakeWebSocket.instances[0];
    ws.open();

    ws.raw("not json");
    ws.raw("null");
    ws.message({ seq: 1, type: "activity" });

    expect(onError).toHaveBeenCalledTimes(2);
    expect(seen).toEqual([1]);
    socket.close();
  });

  it("ignores binary frames explicitly", async () => {
    const onError = vi.fn();
    const onFrame = vi.fn();
    const socket = await openTicketWS(BASE, TOKEN, "events", { onError, onFrame });
    const ws = FakeWebSocket.instances[0];
    ws.open();

    ws.raw(new ArrayBuffer(2));
    expect(onError).not.toHaveBeenCalled();
    expect(onFrame).not.toHaveBeenCalled();

    ws.message({ seq: 2, type: "activity" });
    expect(onFrame).toHaveBeenCalledTimes(1);
    socket.close();
  });
});
