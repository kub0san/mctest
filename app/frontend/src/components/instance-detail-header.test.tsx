// @vitest-environment jsdom
import { afterEach, describe, expect, it, vi } from "vitest";
import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import type { Client, PollOptions } from "../api/client";
import type { Instance, Operation } from "../api/types";
import { InstanceDetailHeader } from "./InstanceDetailHeader";

function instance(over: Partial<Instance> = {}): Instance {
  return {
    ID: "i-1",
    State: "STOPPED",
    Category: "temporary",
    Owner: "agent:alice",
    CleanupPolicy: "timeout",
    TTLHours: 2,
    ExpiresAt: "2026-12-17T10:00:00Z",
    LastActivity: "2026-12-17T08:00:00Z",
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

function setup(over: Partial<Instance> = {}, poll?: (id: string, opts?: PollOptions) => Promise<Operation>) {
  const get = vi.fn(async () => instance(over));
  const start = vi.fn(async () => operation());
  const stop = vi.fn(async () => operation({ Kind: "stop" }));
  const restart = vi.fn(async () => operation({ Kind: "restart" }));
  const destroy = vi.fn(async () => operation({ Kind: "destroy" }));
  const pollFn = vi.fn(
    poll ??
      (async (_id: string, opts?: PollOptions) => {
        opts?.onProgress?.(operation({ State: "running", Progress: 50 }));
        return operation({ State: "succeeded", Progress: 100 });
      }),
  );
  const client = {
    instances: { get, destroy },
    lifecycle: { start, stop, restart },
    operations: { poll: pollFn },
  } as unknown as Client;
  return { client, get, start, stop, restart, destroy, poll: pollFn };
}

describe("InstanceDetailHeader", () => {
  afterEach(cleanup);

  it("renders identity, state, owner and ports from the instance", async () => {
    const { client } = setup({ State: "READY" });
    render(<InstanceDetailHeader client={client} instanceId="i-1" onBack={() => {}} />);

    expect((await screen.findByTestId("detail-instance-id")).textContent).toBe("i-1");
    expect(screen.getByTestId("detail-state").textContent).toBe("Ready");
    expect(screen.getByText("agent:alice")).toBeTruthy();
    expect(screen.getByTestId("detail-ports").textContent).toContain("25565");
    expect(screen.getByTestId("detail-ports").textContent).toContain("25575");
    expect(screen.getByTestId("detail-ports").textContent).toContain("8123");
  });

  it("gates lifecycle buttons by state", async () => {
    const ready = setup({ State: "READY" });
    const { unmount } = render(
      <InstanceDetailHeader client={ready.client} instanceId="i-1" onBack={() => {}} />,
    );
    await screen.findByTestId("detail-instance-id");
    expect(screen.queryByRole("button", { name: "Start" })).toBeNull();
    expect(screen.getByRole("button", { name: "Stop" })).toBeTruthy();
    expect(screen.getByRole("button", { name: "Restart" })).toBeTruthy();
    unmount();

    const stopped = setup({ State: "STOPPED" });
    render(<InstanceDetailHeader client={stopped.client} instanceId="i-1" onBack={() => {}} />);
    expect(await screen.findByRole("button", { name: "Start" })).toBeTruthy();
    expect(screen.queryByRole("button", { name: "Stop" })).toBeNull();
  });

  it("runs a lifecycle action through the operation poller and refetches", async () => {
    const m = setup({ State: "STOPPED" });
    render(<InstanceDetailHeader client={m.client} instanceId="i-1" onBack={() => {}} />);

    fireEvent.click(await screen.findByRole("button", { name: "Start" }));

    await waitFor(() => expect(m.start).toHaveBeenCalledWith("i-1"));
    expect(m.poll).toHaveBeenCalledWith(
      "op-1",
      expect.objectContaining({ onProgress: expect.any(Function) }),
    );
    await waitFor(() => expect(m.get).toHaveBeenCalledTimes(2));
    expect((await screen.findByTestId("operation-run")).textContent).toContain("succeeded");
  });

  it("blocks destroy behind the danger confirmation until confirmed", async () => {
    const onBack = vi.fn();
    const m = setup({ State: "READY" });
    render(<InstanceDetailHeader client={m.client} instanceId="i-1" onBack={onBack} />);

    fireEvent.click(await screen.findByRole("button", { name: "Destroy" }));

    expect(screen.getByRole("dialog")).toBeTruthy();
    expect(screen.getByText(/permanently deletes/)).toBeTruthy();
    expect(m.destroy).not.toHaveBeenCalled();

    fireEvent.click(screen.getByRole("button", { name: "Destroy instance" }));

    await waitFor(() => expect(m.destroy).toHaveBeenCalledWith("i-1"));
    await waitFor(() => expect(onBack).toHaveBeenCalled());
  });

  it("does not destroy when the confirmation is cancelled", async () => {
    const m = setup({ State: "READY" });
    render(<InstanceDetailHeader client={m.client} instanceId="i-1" onBack={() => {}} />);

    fireEvent.click(await screen.findByRole("button", { name: "Destroy" }));
    fireEvent.click(screen.getByRole("button", { name: "Cancel" }));

    expect(m.destroy).not.toHaveBeenCalled();
    expect(screen.queryByRole("dialog")).toBeNull();
  });

  it("surfaces a failed operation with the daemon's code", async () => {
    const m = setup({ State: "READY" }, async () =>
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
    render(<InstanceDetailHeader client={m.client} instanceId="i-1" onBack={() => {}} />);

    fireEvent.click(await screen.findByRole("button", { name: "Stop" }));

    const run = await screen.findByTestId("operation-run");
    expect(run.textContent).toContain("INVALID_STATE");
    expect(run.textContent).toContain("cannot stop");
  });
});
