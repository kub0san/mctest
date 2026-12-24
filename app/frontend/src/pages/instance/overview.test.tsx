// @vitest-environment jsdom
import { afterEach, describe, expect, it, vi } from "vitest";
import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { ApiError, type Client } from "../../api/client";
import type { Instance, Operation } from "../../api/types";
import { Overview } from "./Overview";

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
    Kind: "snapshot",
    InstanceID: "i-1",
    State: "succeeded",
    Progress: 100,
    Error: null,
    TerminalIntent: "",
    ...over,
  };
}

function setup(over: Partial<Instance> = {}) {
  const get = vi.fn(async () => instance(over));
  const javaList = vi.fn(async () => ({
    runtimes: [
      { Major: 21, Version: "21.0.5", Implementor: "Temurin", Path: "C:\\jdk21", Managed: false },
    ],
  }));
  const snapshot = vi.fn(async () => operation());
  const reset = vi.fn(async () => operation({ Kind: "reset" }));
  const create = vi.fn(async () => operation({ ID: "op-baseline", Kind: "baseline_capture" }));
  const poll = vi.fn(async (id: string) => operation({ ID: id }));
  const client = {
    instances: { get },
    java: { list: javaList },
    snapshots: { snapshot, reset },
    baselines: { create },
    operations: { poll },
  } as unknown as Client;
  return { client, get, snapshot, reset, create, poll };
}

describe("instance Overview", () => {
  afterEach(cleanup);

  it("keeps the real instance fields", async () => {
    render(<Overview client={setup({ State: "READY" }).client} instanceId="i-1" />);

    expect((await screen.findByTestId("overview-state")).textContent).toBe("Ready");
    expect(screen.getByTestId("overview-ports").textContent).toContain("25565");
    expect(screen.getByTestId("overview-heap").textContent).toBe("2048 MB");
    expect(screen.getByTestId("overview-java").textContent).toContain("Java 21");
    expect(screen.getByText("agent:alice")).toBeTruthy();
    expect(screen.getByText("C:\\data\\i-1")).toBeTruthy();
    expect(screen.getByText("2026-12-17T10:00:00Z")).toBeTruthy();
  });

  it("captures a snapshot through the typed client", async () => {
    const m = setup();
    render(<Overview client={m.client} instanceId="i-1" />);

    fireEvent.click(await screen.findByRole("button", { name: "Capture snapshot" }));

    await waitFor(() => expect(m.snapshot).toHaveBeenCalledWith("i-1", "snapshot"));
    expect(m.poll).toHaveBeenCalledWith("op-1");
    expect(await screen.findByText(/Snapshot succeeded/)).toBeTruthy();
  });

  it("reports a failed snapshot operation instead of claiming success", async () => {
    const m = setup();
    m.poll.mockResolvedValueOnce(
      operation({
        State: "failed",
        Error: { Code: "SNAPSHOT_FAILED", Message: "world busy", Retryable: false, Diagnostics: "" },
      }),
    );
    render(<Overview client={m.client} instanceId="i-1" />);

    fireEvent.click(await screen.findByRole("button", { name: "Capture snapshot" }));

    expect(await screen.findByText(/Snapshot failed: SNAPSHOT_FAILED: world busy/)).toBeTruthy();
    expect(screen.queryByText(/Snapshot succeeded/)).toBeNull();
  });

  it("gates a world reset behind the danger confirmation", async () => {
    const m = setup();
    render(<Overview client={m.client} instanceId="i-1" />);

    fireEvent.click(await screen.findByRole("button", { name: "Reset world" }));

    expect(screen.getByRole("dialog")).toBeTruthy();
    expect(screen.getByText(/deleted files are gone/)).toBeTruthy();
    expect(m.reset).not.toHaveBeenCalled();

    fireEvent.click(screen.getByRole("button", { name: "Reset world now" }));

    await waitFor(() => expect(m.reset).toHaveBeenCalledWith("i-1", { mode: "world" }));
    // Reset stays a direct call: it returns its summary, not an operation.
    expect(m.poll).not.toHaveBeenCalled();
  });

  it("does not reset when the confirmation is cancelled", async () => {
    const m = setup();
    render(<Overview client={m.client} instanceId="i-1" />);

    fireEvent.click(await screen.findByRole("button", { name: "Reset world" }));
    fireEvent.click(screen.getByRole("button", { name: "Cancel" }));

    expect(m.reset).not.toHaveBeenCalled();
  });

  it("creates a baseline with the selected kind", async () => {
    const m = setup();
    render(<Overview client={m.client} instanceId="i-1" />);

    fireEvent.change(await screen.findByLabelText("Kind"), { target: { value: "snapshot" } });
    fireEvent.click(screen.getByRole("button", { name: "Create baseline" }));

    await waitFor(() =>
      expect(m.create).toHaveBeenCalledWith({ instance_id: "i-1", kind: "snapshot" }),
    );
  });

  it("surfaces the daemon's INVALID_STATE refusal honestly", async () => {
    const m = setup();
    m.reset.mockRejectedValueOnce(
      new ApiError({
        code: "INVALID_STATE",
        message: "instance i-1 is READY, reset requires STOPPED",
        status: 409,
      }),
    );
    render(<Overview client={m.client} instanceId="i-1" />);

    fireEvent.click(await screen.findByRole("button", { name: "Reset world" }));
    fireEvent.click(screen.getByRole("button", { name: "Reset world now" }));

    expect(
      await screen.findByText(/INVALID_STATE: instance i-1 is READY, reset requires STOPPED/),
    ).toBeTruthy();
  });

  it("disables instance-scoped actions while the server is not stopped", async () => {
    render(<Overview client={setup({ State: "READY" }).client} instanceId="i-1" />);

    expect((await screen.findByRole("button", { name: "Capture snapshot" }) as HTMLButtonElement).disabled).toBe(true);
    expect((screen.getByRole("button", { name: "Reset world" }) as HTMLButtonElement).disabled).toBe(true);
    expect((screen.getByRole("button", { name: "Create baseline" }) as HTMLButtonElement).disabled).toBe(true);
  });
});
