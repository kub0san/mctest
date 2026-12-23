// @vitest-environment jsdom
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { act, cleanup, fireEvent, render, renderHook, screen, waitFor } from "@testing-library/react";
import { ApiError, type Client, type PollOptions } from "../api/client";
import type { Instance, Operation } from "../api/types";
import { useEventStream } from "../ui/events";
import { Instances } from "./Instances";

const BASE = "http://127.0.0.1:24817";
const TOKEN = "ui-token";
const TICKET = "t-1";

function instance(over: Partial<Instance> = {}): Instance {
  return {
    ID: "i-1",
    State: "READY",
    Category: "temporary",
    Owner: "agent:alice",
    CleanupPolicy: "timeout",
    TTLHours: 2,
    ExpiresAt: "2026-12-17T10:00:00Z",
    LastActivity: new Date(Date.now() - 90 * 60_000).toISOString(),
    Dir: "C:\\data\\i-1",
    HeapMB: 2048,
    Slot: { Index: 1, InstanceID: "i-1", Game: 25565, DevMCP: 25575, PaperWS: 8123 },
    CredentialID: "c-1",
    SessionID: "s-1",
    TerminalIntent: "",
    ProtectedPersistent: false,
    ...over,
  };
}

function clientWith(list: () => Promise<Instance[]>): Client {
  return { instances: { list: vi.fn(list) } } as unknown as Client;
}

function operation(over: Partial<Operation> = {}): Operation {
  return {
    ID: "op-1",
    Kind: "start",
    InstanceID: "i-1",
    State: "queued",
    Progress: 0,
    Error: null,
    TerminalIntent: "",
    ...over,
  };
}

function lifecycleClient(
  list: () => Promise<Instance[]>,
  starter: () => Promise<Operation>,
  poll: (id: string, opts?: PollOptions) => Promise<Operation>,
): Client {
  return {
    instances: { list: vi.fn(list) },
    lifecycle: { start: vi.fn(starter), stop: vi.fn(starter), restart: vi.fn(starter) },
    operations: { poll: vi.fn(poll) },
  } as unknown as Client;
}

describe("Instances", () => {
  afterEach(cleanup);

  it("renders an instance row with state, owner, ports, heap and uptime", async () => {
    render(<Instances client={clientWith(async () => [instance()])} />);

    expect((await screen.findByTestId("instance-state")).textContent).toBe("Ready");
    expect(screen.getByText("agent:alice")).toBeTruthy();
    expect(screen.getByTestId("instance-ports").textContent).toContain("25565");
    expect(screen.getByTestId("instance-ports").textContent).toContain("25575");
    expect(screen.getByTestId("instance-ports").textContent).toContain("8123");
    expect(screen.getByTestId("instance-heap").textContent).toBe("2048 MB");
    expect(screen.getByTestId("instance-uptime").textContent).not.toBe("");
  });

  it("shows loading while the list is in flight", () => {
    render(<Instances client={clientWith(() => new Promise<Instance[]>(() => {}))} />);
    expect(screen.getByText(/Loading instances/)).toBeTruthy();
  });

  it("shows the empty state when there are no instances", async () => {
    render(<Instances client={clientWith(async () => [])} />);
    expect(await screen.findByText(/No instances/)).toBeTruthy();
  });

  it("shows a denial for an auth refusal", async () => {
    render(
      <Instances
        client={clientWith(() => Promise.reject(new ApiError({ code: "FORBIDDEN", message: "no", status: 403 })))}
      />,
    );
    expect(await screen.findByText(/Access denied: no/)).toBeTruthy();
  });

  it("shows a disconnect for a network failure", async () => {
    render(<Instances client={clientWith(() => Promise.reject(new TypeError("fetch failed")))} />);
    expect(await screen.findByText(/Disconnected: fetch failed/)).toBeTruthy();
  });

  it("shows the stale banner from the events stream", () => {
    render(<Instances client={clientWith(async () => [])} stale="Events stream disconnected; reconnecting" />);
    expect(screen.getByRole("alert").textContent).toContain("Events stream disconnected");
  });

  it("filters the list by state", async () => {
    render(
      <Instances
        client={clientWith(async () => [
          instance({ ID: "i-1", State: "READY" }),
          instance({ ID: "i-2", State: "STOPPED", Owner: "agent:bob" }),
        ])}
      />,
    );
    await screen.findAllByTestId("instance-card");
    expect(screen.getAllByTestId("instance-state")).toHaveLength(2);

    fireEvent.change(screen.getByLabelText(/filter by state/i), { target: { value: "STOPPED" } });

    const states = screen.getAllByTestId("instance-state").map((el) => el.textContent);
    expect(states).toEqual(["Stopped"]);
  });

  it("searches by instance id or owner", async () => {
    render(
      <Instances
        client={clientWith(async () => [
          instance({ ID: "i-1", Owner: "agent:alice" }),
          instance({ ID: "i-2", Owner: "agent:bob" }),
        ])}
      />,
    );
    await screen.findAllByTestId("instance-card");

    fireEvent.change(screen.getByLabelText(/search instances/i), { target: { value: "bob" } });
    expect(screen.getAllByTestId("instance-card")).toHaveLength(1);
    expect(screen.getByText("i-2")).toBeTruthy();
  });

  it("runs a lifecycle action through the operation poller and refetches the list", async () => {
    const list = vi.fn(async () => [instance({ State: "STOPPED" })]);
    const startOp = vi.fn(async () => operation());
    const poll = vi.fn(async (_id: string, opts?: PollOptions) => {
      opts?.onProgress?.(operation({ State: "running", Progress: 40 }));
      return operation({ State: "succeeded", Progress: 100 });
    });
    render(<Instances client={lifecycleClient(list, startOp, poll)} />);

    fireEvent.click(await screen.findByRole("button", { name: "Start" }));

    await waitFor(() => expect(startOp).toHaveBeenCalledTimes(1));
    expect(poll).toHaveBeenCalledWith(
      "op-1",
      expect.objectContaining({ onProgress: expect.any(Function) }),
    );
    await waitFor(() => expect(list).toHaveBeenCalledTimes(2));
    const run = await screen.findByTestId("operation-run");
    expect(run.textContent).toContain("succeeded");
    expect(run.textContent).toContain("100%");
  });

  it("surfaces a failed lifecycle operation and still refetches", async () => {
    const list = vi.fn(async () => [instance({ State: "READY" })]);
    const stopOp = vi.fn(async () => operation({ Kind: "stop" }));
    const poll = vi.fn(async () =>
      operation({
        Kind: "stop",
        State: "failed",
        Progress: 60,
        Error: {
          Code: "INVALID_STATE",
          Message: "cannot stop",
          Retryable: false,
          Diagnostics: "",
        },
      }),
    );
    render(<Instances client={lifecycleClient(list, stopOp, poll)} />);

    fireEvent.click(await screen.findByRole("button", { name: "Stop" }));

    expect((await screen.findByText(/INVALID_STATE/)).textContent).toContain("cannot stop");
    await waitFor(() => expect(list).toHaveBeenCalledTimes(2));
  });
});

// --- events stream: disconnect/reconnect and resync -------------------------

class FakeWebSocket {
  static instances: FakeWebSocket[] = [];
  readonly url: string;
  closed = false;
  onopen: (() => void) | null = null;
  onmessage: ((event: { data: string }) => void) | null = null;
  onerror: ((event: unknown) => void) | null = null;
  onclose: (() => void) | null = null;

  constructor(url: string) {
    this.url = url;
    FakeWebSocket.instances.push(this);
  }

  send(): void {}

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
}

describe("useEventStream", () => {
  beforeEach(() => {
    FakeWebSocket.instances = [];
    vi.stubGlobal("WebSocket", FakeWebSocket);
    vi.stubGlobal(
      "fetch",
      vi.fn(
        async () =>
          new Response(JSON.stringify({ ticket: TICKET, scope: "events", expires_at: "x" }), {
            status: 200,
            headers: { "Content-Type": "application/json" },
          }),
      ),
    );
  });

  afterEach(() => {
    cleanup();
    vi.unstubAllGlobals();
  });

  it("raises the stale banner and reconnects from the last event seq", async () => {
    const { result } = renderHook(() => useEventStream(BASE, TOKEN));
    await waitFor(() => expect(FakeWebSocket.instances).toHaveLength(1));
    const first = FakeWebSocket.instances[0];
    act(() => first.open());
    act(() => first.message({ seq: 7, type: "activity" }));

    act(() => first.close());

    await waitFor(() => expect(FakeWebSocket.instances).toHaveLength(2));
    expect(FakeWebSocket.instances[1].url).toContain("?cursor=7");
    expect(result.current.stale).toMatch(/disconnected/i);
  });

  it("clears the cursor and asks screens to refetch on a resync frame", async () => {
    const { result } = renderHook(() => useEventStream(BASE, TOKEN));
    await waitFor(() => expect(FakeWebSocket.instances).toHaveLength(1));
    const first = FakeWebSocket.instances[0];
    act(() => first.open());
    act(() => first.message({ seq: 9, type: "activity" }));

    act(() => first.message({ type: "resync" }));
    expect(result.current.resyncCount).toBe(1);

    act(() => first.close());
    await waitFor(() => expect(FakeWebSocket.instances).toHaveLength(2));
    expect(FakeWebSocket.instances[1].url).not.toContain("cursor");
  });
});
