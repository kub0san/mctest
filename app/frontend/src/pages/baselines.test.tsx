// @vitest-environment jsdom
import { afterEach, describe, expect, it, vi } from "vitest";
import { act, cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { ApiError, type Client } from "../api/client";
import type { Baseline, Instance, Operation } from "../api/types";
import { Baselines } from "./Baselines";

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

function baseline(over: Partial<Baseline> = {}): Baseline {
  return {
    id: "bl-1",
    kind: "baseline",
    state: "READY",
    instance_id: "i-1",
    owner: "agent:alice",
    dir: "C:\\data\\baselines\\bl-1",
    manifest: {
      id: "bl-1",
      kind: "baseline",
      created_at: "2026-12-24T10:00:00Z",
      owner: "agent:alice",
      instance_id: "i-1",
      files: [{ path: "world/level.dat" }, { path: "server.properties" }],
      jars: [{ path: "server.jar" }],
      world_dirs: ["world"],
      sanitized: true,
      partially_sanitized: false,
      allowed_identities: [{ name: "alice", uuid: "u-1" }],
      sanitized_categories: ["playerdata"],
      unsanitized_categories: ["logs"],
    },
    created_at: "2026-12-24T10:00:00Z",
    ...over,
  };
}

function operation(over: Partial<Operation> = {}): Operation {
  return {
    ID: "op-restore",
    Kind: "baseline_restore",
    InstanceID: "i-1",
    State: "succeeded",
    Progress: 100,
    Error: null,
    TerminalIntent: "",
    ...over,
  };
}

function setup(init: { baselines?: Baseline[]; instances?: Instance[] } = {}) {
  const list = vi.fn(async () => init.baselines ?? [baseline()]);
  const get = vi.fn(async (id: string) => baseline({ id }));
  const restore = vi.fn(async () => operation());
  const poll = vi.fn(async (id: string) => operation({ ID: id }));
  const listInstances = vi.fn(
    async () => init.instances ?? [instance(), instance({ ID: "i-2", State: "READY" })],
  );
  const client = {
    baselines: { list, get, restore },
    instances: { list: listInstances },
    operations: { poll },
  } as unknown as Client;
  return { client, list, get, restore, poll, listInstances };
}

describe("Baselines", () => {
  afterEach(cleanup);

  it("lists summary rows without loading the manifest", async () => {
    const m = setup({ baselines: [baseline({ manifest: {} })] });
    render(<Baselines client={m.client} />);

    const row = await screen.findByTestId("baseline-row");
    expect(row.textContent).toContain("bl-1");
    expect(row.textContent).toContain("baseline");
    expect(row.textContent).toContain("i-1");
    expect(row.textContent).toContain("agent:alice");
    expect(row.textContent).toContain("2026-12-24T10:00:00Z");
    // The list route carries no manifest: detail fields must not be read from it.
    expect(m.get).not.toHaveBeenCalled();
    expect(screen.queryByText(/Allowed identities/)).toBeNull();
  });

  it("shows an intentional empty state when there are no baselines", async () => {
    render(<Baselines client={setup({ baselines: [], instances: [] }).client} />);
    expect(await screen.findByText(/No baselines yet/)).toBeTruthy();
  });

  it("filters the inventory by instance", async () => {
    const m = setup({
      baselines: [baseline(), baseline({ id: "bl-2", instance_id: "i-2" })],
    });
    render(<Baselines client={m.client} />);

    await screen.findAllByTestId("baseline-row");
    fireEvent.change(screen.getByLabelText("Filter by instance"), {
      target: { value: "i-2" },
    });

    await waitFor(() => expect(screen.getAllByTestId("baseline-row")).toHaveLength(1));
    expect(screen.getByTestId("baseline-row").textContent).toContain("bl-2");
  });

  it("inspects a row through baselines.get and shows the manifest summary", async () => {
    const m = setup();
    render(<Baselines client={m.client} />);

    fireEvent.click(await screen.findByTestId("baseline-row"));

    expect(m.get).toHaveBeenCalledWith("bl-1");
    expect(await screen.findByText(/Allowed identities: alice/)).toBeTruthy();
    expect(screen.getByText(/Sanitized categories: playerdata/)).toBeTruthy();
    expect(screen.getByText(/Unsanitized categories: logs/)).toBeTruthy();
    expect(screen.getByText("2")).toBeTruthy(); // files
  });

  it("restores only after the danger confirmation states the consequences", async () => {
    const m = setup();
    render(<Baselines client={m.client} />);

    fireEvent.click(await screen.findByTestId("baseline-row"));
    fireEvent.click(await screen.findByRole("button", { name: "Restore baseline" }));

    expect(screen.getByText(/overwrites the world/)).toBeTruthy();
    expect(screen.getByText(/must be STOPPED/)).toBeTruthy();
    expect(m.restore).not.toHaveBeenCalled();

    fireEvent.click(screen.getByRole("button", { name: "Restore" }));

    await waitFor(() => expect(m.restore).toHaveBeenCalledWith("bl-1", { instance_id: "i-1" }));
    expect(m.poll).toHaveBeenCalledWith("op-restore");
    expect(await screen.findByText(/restored to i-1/)).toBeTruthy();
  });

  it("waits for the restore operation to reach a terminal state before claiming success", async () => {
    const m = setup();
    let finish!: (op: Operation) => void;
    m.poll.mockImplementationOnce(
      () => new Promise<Operation>((resolve) => (finish = resolve)),
    );
    render(<Baselines client={m.client} />);

    fireEvent.click(await screen.findByTestId("baseline-row"));
    fireEvent.click(await screen.findByRole("button", { name: "Restore baseline" }));
    fireEvent.click(screen.getByRole("button", { name: "Restore" }));

    await waitFor(() => expect(m.poll).toHaveBeenCalledWith("op-restore"));
    expect(screen.queryByText(/restored to i-1/)).toBeNull();

    await act(async () => finish(operation()));
    expect(await screen.findByText(/restored to i-1/)).toBeTruthy();
  });

  it("reports a failed restore operation instead of claiming success", async () => {
    const m = setup();
    m.poll.mockResolvedValueOnce(
      operation({
        State: "failed",
        Error: { Code: "RESTORE_FAILED", Message: "disk full", Retryable: false, Diagnostics: "" },
      }),
    );
    render(<Baselines client={m.client} />);

    fireEvent.click(await screen.findByTestId("baseline-row"));
    fireEvent.click(await screen.findByRole("button", { name: "Restore baseline" }));
    fireEvent.click(screen.getByRole("button", { name: "Restore" }));

    expect(await screen.findByText(/RESTORE_FAILED: disk full/)).toBeTruthy();
    expect(screen.queryByText(/restored to i-1/)).toBeNull();
  });

  it("does not restore when the confirmation is cancelled", async () => {
    const m = setup();
    render(<Baselines client={m.client} />);

    fireEvent.click(await screen.findByTestId("baseline-row"));
    fireEvent.click(await screen.findByRole("button", { name: "Restore baseline" }));
    fireEvent.click(screen.getByRole("button", { name: "Cancel" }));

    expect(m.restore).not.toHaveBeenCalled();
  });

  it("surfaces the daemon's INVALID_STATE refusal honestly", async () => {
    const m = setup();
    m.restore.mockRejectedValueOnce(
      new ApiError({
        code: "INVALID_STATE",
        message: "instance i-1 is READY; restore requires STOPPED",
        status: 409,
      }),
    );
    render(<Baselines client={m.client} />);

    fireEvent.click(await screen.findByTestId("baseline-row"));
    fireEvent.click(await screen.findByRole("button", { name: "Restore baseline" }));
    fireEvent.click(screen.getByRole("button", { name: "Restore" }));

    expect(
      await screen.findByText(/INVALID_STATE: instance i-1 is READY; restore requires STOPPED/),
    ).toBeTruthy();
  });
});
