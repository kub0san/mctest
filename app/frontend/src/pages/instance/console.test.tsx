// @vitest-environment jsdom
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { act, cleanup, render, screen, waitFor } from "@testing-library/react";
import type { Client } from "../../api/client";
import type { TerminalFactory, TerminalHandle, TerminalSize } from "../../components/ConsoleXterm";
import { Console } from "./Console";

const INSTANCE = "i-1";

// FakeTerminal stands in for xterm: jsdom has no canvas, so the console logic is
// tested through the same interface the real terminal implements.
class FakeTerminal implements TerminalHandle {
  written: string[] = [];
  private dataHandlers: ((input: string) => void)[] = [];
  private resizeHandlers: ((size: TerminalSize) => void)[] = [];
  private current: TerminalSize = { cols: 80, rows: 24 };

  write(line: string): void {
    this.written.push(line);
  }
  clear(): void {
    this.written = [];
  }
  onData(handler: (input: string) => void) {
    this.dataHandlers.push(handler);
    return { dispose: () => {} };
  }
  onResize(handler: (size: TerminalSize) => void) {
    this.resizeHandlers.push(handler);
    return { dispose: () => {} };
  }
  size(): TerminalSize {
    return this.current;
  }
  dispose(): void {}

  type(input: string): void {
    act(() => this.dataHandlers.forEach((handler) => handler(input)));
  }
  resizeTo(size: TerminalSize): void {
    this.current = size;
    act(() => this.resizeHandlers.forEach((handler) => handler(size)));
  }
}

class FakeWebSocket {
  static instances: FakeWebSocket[] = [];
  readonly url: string;
  readonly sent: string[] = [];
  readyState = 0;
  onopen: (() => void) | null = null;
  onmessage: ((event: { data: string }) => void) | null = null;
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
    this.readyState = 3;
    this.onclose?.();
  }
  open(): void {
    this.readyState = 1;
    this.onopen?.();
  }
  message(frame: unknown): void {
    this.onmessage?.({ data: JSON.stringify(frame) });
  }
}

type LogsFn = (
  id: string,
  opts?: { cursor?: number; limit?: number },
) => Promise<{ lines: string[]; cursor: number }>;

/** page builds count consecutive log lines starting at start. */
function page(start: number, count: number): string[] {
  return Array.from({ length: count }, (_, i) => `L${start + i}`);
}

function makeClient(logs: LogsFn): Client {
  return {
    wsTicket: vi.fn(async (scope: string) => ({ ticket: "t-1", scope, expires_at: "x" })),
    console: {
      stream: vi.fn(
        (id: string, cursor?: number) =>
          `ws://127.0.0.1:24817/api/v1/instances/${id}/console/stream` +
          (cursor === undefined ? "" : `?cursor=${cursor}`),
      ),
      exec: vi.fn(async () => ({ output: "" })),
    },
    logs: vi.fn(logs),
  } as unknown as Client;
}

function renderConsole(client: Client): FakeTerminal {
  const terminal = new FakeTerminal();
  const factory: TerminalFactory = () => terminal;
  render(<Console client={client} instanceId={INSTANCE} createTerminal={factory} />);
  return terminal;
}

describe("Console", () => {
  beforeEach(() => {
    FakeWebSocket.instances = [];
    vi.stubGlobal("WebSocket", FakeWebSocket);
  });

  afterEach(() => {
    cleanup();
    vi.unstubAllGlobals();
  });

  it("renders streamed lines into the terminal", async () => {
    const terminal = renderConsole(makeClient(async () => ({ lines: [], cursor: 0 })));
    await waitFor(() => expect(FakeWebSocket.instances).toHaveLength(1));
    const socket = FakeWebSocket.instances[0];

    act(() => {
      socket.open();
      socket.message({ type: "ready" });
      socket.message({ type: "line", line: "Hello from the server" });
    });

    expect(terminal.written).toContain("Hello from the server");
  });

  it("authenticates the console socket with a scoped ticket", async () => {
    const client = makeClient(async () => ({ lines: [], cursor: 0 }));
    renderConsole(client);
    await waitFor(() => expect(FakeWebSocket.instances).toHaveLength(1));

    act(() => FakeWebSocket.instances[0].open());

    expect(client.wsTicket).toHaveBeenCalledWith(`console:${INSTANCE}`);
    expect(FakeWebSocket.instances[0].sent[0]).toBe(JSON.stringify({ type: "auth", ticket: "t-1" }));
  });

  it("resumes from the last cursor on reconnect without duplicating lines", async () => {
    const logs = vi
      .fn<LogsFn>()
      .mockResolvedValueOnce({ lines: ["a", "b", "c"], cursor: 3 })
      .mockResolvedValue({ lines: ["d", "e"], cursor: 5 });
    const terminal = renderConsole(makeClient(logs));
    await waitFor(() => expect(FakeWebSocket.instances).toHaveLength(1));
    expect(terminal.written).toEqual(["a", "b", "c"]);

    const first = FakeWebSocket.instances[0];
    expect(first.url).toContain("cursor=3");
    act(() => {
      first.open();
      first.message({ type: "line", line: "d" });
    });
    act(() => first.close());

    await waitFor(() => expect(FakeWebSocket.instances).toHaveLength(2));
    await waitFor(() => expect(FakeWebSocket.instances[1].url).toContain("cursor=5"));
    expect(terminal.written).toEqual(["a", "b", "c", "d", "e"]);
  });

  it("sends the terminal size when it changes", async () => {
    const terminal = renderConsole(makeClient(async () => ({ lines: [], cursor: 0 })));
    await waitFor(() => expect(FakeWebSocket.instances).toHaveLength(1));
    const socket = FakeWebSocket.instances[0];

    act(() => socket.open());
    terminal.resizeTo({ cols: 120, rows: 40 });

    expect(socket.sent).toContain(JSON.stringify({ type: "resize", cols: 120, rows: 40 }));
  });

  it("keeps the terminal history bounded to the last 5000 lines", async () => {
    const terminal = renderConsole(makeClient(async () => ({ lines: [], cursor: 0 })));
    await waitFor(() => expect(FakeWebSocket.instances).toHaveLength(1));
    const socket = FakeWebSocket.instances[0];

    act(() => {
      socket.open();
      for (let i = 0; i < 5001; i++) socket.message({ type: "line", line: `line ${i}` });
    });

    expect(terminal.written).toHaveLength(5001);
    expect(screen.getByTestId("console-buffered").textContent).toBe("5000");
  });

  it("renders a multi-page backfill exactly once", async () => {
    const logs = vi.fn<LogsFn>(async (_id, opts) => {
      const cursor = opts?.cursor ?? 0;
      if (cursor === 0) return { lines: page(0, 2000), cursor: 2000 };
      if (cursor === 2000) return { lines: page(2000, 5), cursor: 2005 };
      return { lines: [], cursor };
    });
    const terminal = renderConsole(makeClient(logs));

    await waitFor(() => expect(FakeWebSocket.instances).toHaveLength(1));

    expect(terminal.written).toHaveLength(2005);
    expect(new Set(terminal.written).size).toBe(2005);
    expect(FakeWebSocket.instances[0].url).toContain("cursor=2005");
  });

  it("does not commit a partly-synced backfill: a page-2 failure retries without a gap or duplicate", async () => {
    let page2Attempts = 0;
    const logs = vi.fn<LogsFn>(async (_id, opts) => {
      const cursor = opts?.cursor ?? 0;
      if (cursor === 0) return { lines: page(0, 2000), cursor: 2000 };
      if (cursor === 2000) return { lines: ["A", "B"], cursor: 2002 };
      if (cursor === 2002) return { lines: ["C", ...page(10000, 1999)], cursor: 6002 };
      if (cursor === 6002) {
        page2Attempts++;
        if (page2Attempts === 1) throw new TypeError("fetch failed");
        return { lines: ["E"], cursor: 6003 };
      }
      return { lines: [], cursor };
    });
    const terminal = renderConsole(makeClient(logs));
    await waitFor(() => expect(FakeWebSocket.instances).toHaveLength(1));
    expect(terminal.written).toHaveLength(2002);

    const first = FakeWebSocket.instances[0];
    act(() => {
      first.open();
      first.message({ type: "line", line: "C" });
    });
    act(() => first.close());

    // The reconnect backfill fails on its second page: nothing may be
    // rendered or committed from the partial sync.
    await waitFor(() => expect(logs).toHaveBeenCalledTimes(4), { timeout: 3000 });
    expect(terminal.written).toHaveLength(2003);

    // The retry re-reads from the last committed cursor and completes.
    await waitFor(() => expect(FakeWebSocket.instances).toHaveLength(2), { timeout: 3000 });
    expect(FakeWebSocket.instances[1].url).toContain("cursor=6003");

    const counts = new Map<string, number>();
    for (const line of terminal.written) counts.set(line, (counts.get(line) ?? 0) + 1);
    expect(terminal.written).toHaveLength(4003);
    expect(counts.get("C")).toBe(1);
    expect(counts.get("E")).toBe(1);
    expect([...counts.values()].every((n) => n === 1)).toBe(true);
  });
});
