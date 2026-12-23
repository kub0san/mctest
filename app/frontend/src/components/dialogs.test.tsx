// @vitest-environment jsdom
import { useState, type ReactNode } from "react";
import { afterEach, describe, expect, it, vi } from "vitest";
import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { ApiError, type Client } from "../api/client";
import type { EulaAcceptance, EulaStatus, RecoveryReport } from "../api/types";
import { EulaDialog } from "./EulaDialog";
import { RecoveredDialog } from "./RecoveredDialog";

const ACCEPTANCE: EulaAcceptance = {
  accepted_at: "2026-12-17T10:00:00Z",
  accepted_by: "ui",
  eula_text_sha256: "abc",
};

function eulaClient(status: EulaStatus, accept = vi.fn(async () => ACCEPTANCE)): Client {
  return { eula: { status: vi.fn(async () => status), accept } } as unknown as Client;
}

function recoveryReport(over: Partial<RecoveryReport> = {}): RecoveryReport {
  const base: RecoveryReport = {
    mode: "RECOVERED",
    report_path: "C:\\data\\recovery-report-2026.json",
    confirmed: false,
    conflicts: [],
    blocked_instances: [],
    salvaged_instances: [],
    missing_instance_dirs: [],
  };
  return Object.assign(base, over);
}

function recoveryClient(
  get: () => Promise<RecoveryReport>,
  confirm: () => Promise<RecoveryReport>,
): Client {
  return { recovery: { get: vi.fn(get), confirm: vi.fn(confirm) } } as unknown as Client;
}

/** StartGate models a page: Start stays disabled until a dialog unlocks it. */
function StartGate({ dialog }: { dialog: (unlock: () => void) => ReactNode }) {
  const [ready, setReady] = useState(false);
  return (
    <>
      <button disabled={!ready}>Start instance</button>
      {dialog(() => setReady(true))}
    </>
  );
}

const startButton = () =>
  screen.getByRole("button", { name: /start instance/i }) as HTMLButtonElement;

describe("EulaDialog", () => {
  afterEach(cleanup);

  it("blocks start until the EULA is accepted", async () => {
    const accept = vi.fn(async () => ACCEPTANCE);
    const client = eulaClient(
      { Accepted: false, Reason: "EULA_NOT_ACCEPTED", Acceptance: null },
      accept,
    );
    render(
      <StartGate dialog={(unlock) => <EulaDialog client={client} isAdmin onAccepted={unlock} />} />,
    );
    // The client identity is stable across renders: the dialog must not refetch
    // (and re-block) just because the parent unlocked start.

    expect(startButton().disabled).toBe(true);
    await screen.findByTestId("eula-dialog");
    expect(screen.getByTestId("eula-reason").textContent).toContain("EULA_NOT_ACCEPTED");
    expect(
      screen.getByRole("link", { name: "https://aka.ms/MinecraftEULA" }).getAttribute("href"),
    ).toBe("https://aka.ms/MinecraftEULA");

    fireEvent.click(screen.getByRole("button", { name: "Accept EULA" }));
    await waitFor(() => expect(accept).toHaveBeenCalledTimes(1));
    await waitFor(() => expect(startButton().disabled).toBe(false));
    expect(screen.queryByTestId("eula-dialog")).toBeNull();
  });

  it("hides Accept from agent credentials and says why", async () => {
    render(
      <EulaDialog
        client={eulaClient({ Accepted: false, Reason: "EULA_NOT_ACCEPTED", Acceptance: null })}
        isAdmin={false}
      />,
    );

    await screen.findByTestId("eula-dialog");
    expect(screen.queryByRole("button", { name: /accept/i })).toBeNull();
    const note = screen.getByTestId("eula-agent-note").textContent ?? "";
    expect(note).toMatch(/admin/i);
    expect(note).toMatch(/FORBIDDEN_SCOPE/);
    expect(screen.getByTestId("eula-reason").textContent).toContain("EULA_NOT_ACCEPTED");
  });

  it("retries after a failed status fetch instead of staying blocked forever", async () => {
    const status = vi
      .fn()
      .mockRejectedValueOnce(new Error("daemon hiccup"))
      .mockResolvedValueOnce({
        Accepted: false,
        Reason: "EULA_NOT_ACCEPTED",
        Acceptance: null,
      } satisfies EulaStatus);
    const accept = vi.fn(async () => ACCEPTANCE);
    const client = { eula: { status, accept } } as unknown as Client;
    render(
      <StartGate
        dialog={(unlock) => <EulaDialog client={client} isAdmin onAccepted={unlock} />}
      />,
    );

    expect(startButton().disabled).toBe(true);
    expect((await screen.findByRole("alert")).textContent).toContain("daemon hiccup");
    // A failed status fetch never fakes acceptance or unlocks start.
    expect(startButton().disabled).toBe(true);
    expect(
      (screen.getByRole("button", { name: /accept eula/i }) as HTMLButtonElement).disabled,
    ).toBe(true);

    fireEvent.click(screen.getByRole("button", { name: /retry status/i }));

    expect(await screen.findByText(/EULA_NOT_ACCEPTED/)).toBeTruthy();
    await waitFor(() => expect(status).toHaveBeenCalledTimes(2));
    fireEvent.click(screen.getByRole("button", { name: /accept eula/i }));
    await waitFor(() => expect(startButton().disabled).toBe(false));
  });

  it("renders nothing once the EULA is already accepted", async () => {
    const client = eulaClient({ Accepted: true, Reason: "", Acceptance: ACCEPTANCE });
    render(<EulaDialog client={client} isAdmin={false} />);

    await waitFor(() => expect(client.eula.status).toHaveBeenCalled());
    expect(screen.queryByTestId("eula-dialog")).toBeNull();
  });
});

describe("RecoveredDialog", () => {
  afterEach(cleanup);

  it("blocks start until the recovery is confirmed", async () => {
    const get = vi.fn(async () => recoveryReport());
    const confirm = vi.fn(async () => recoveryReport({ confirmed: true }));
    const client = recoveryClient(get, confirm);
    render(
      <StartGate
        dialog={(unlock) => <RecoveredDialog client={client} isAdmin onConfirmed={unlock} />}
      />,
    );

    expect(startButton().disabled).toBe(true);
    expect((await screen.findByTestId("recovery-title")).textContent).toMatch(/backup/i);

    fireEvent.click(screen.getByRole("button", { name: /confirm/i }));
    await waitFor(() => expect(confirm).toHaveBeenCalledTimes(1));
    await waitFor(() => expect(startButton().disabled).toBe(false));
    expect(screen.queryByTestId("recovery-dialog")).toBeNull();
  });

  it("shows RECOVERED_REBUILD differently from RECOVERED", async () => {
    const first = render(
      <RecoveredDialog
        client={recoveryClient(async () => recoveryReport(), async () => recoveryReport())}
        isAdmin
      />,
    );
    const recoveredTitle = (await screen.findByTestId("recovery-title")).textContent;
    const recoveredText = screen.getByTestId("recovery-explanation").textContent ?? "";
    first.unmount();

    render(
      <RecoveredDialog
        client={recoveryClient(
          async () => recoveryReport({ mode: "RECOVERED_REBUILD" }),
          async () => recoveryReport(),
        )}
        isAdmin
      />,
    );
    const rebuildTitle = (await screen.findByTestId("recovery-title")).textContent;
    const rebuildText = screen.getByTestId("recovery-explanation").textContent ?? "";

    expect(rebuildTitle).not.toBe(recoveredTitle);
    expect(recoveredText).not.toBe(rebuildText);
    expect(recoveredText).toMatch(/backup/i);
    expect(rebuildText).toMatch(/mirror|rebuild/i);
  });

  it("lists unresolved port conflicts, keeps start blocked and re-renders on CONFLICT", async () => {
    const get = vi
      .fn()
      .mockResolvedValueOnce(
        recoveryReport({ conflicts: [{ instance_id: "i-1", port: 25566, role: "game" }] }),
      )
      .mockResolvedValueOnce(
        recoveryReport({ conflicts: [{ instance_id: "i-2", port: 25567, role: "game" }] }),
      );
    const confirm = vi.fn(async () => {
      throw new ApiError({ code: "CONFLICT", message: "unresolved port conflicts", status: 409 });
    });
    const client = recoveryClient(get, confirm);
    render(
      <StartGate
        dialog={(unlock) => <RecoveredDialog client={client} isAdmin onConfirmed={unlock} />}
      />,
    );

    expect(startButton().disabled).toBe(true);
    await screen.findByTestId("recovery-dialog");
    expect(screen.getByTestId("recovery-conflict").textContent).toContain("i-1");
    expect(screen.getByTestId("recovery-conflict").textContent).toContain("25566");

    fireEvent.click(screen.getByRole("button", { name: /confirm/i }));
    await waitFor(() => expect(get).toHaveBeenCalledTimes(2));
    await waitFor(() => expect(screen.getByTestId("recovery-conflict").textContent).toContain("i-2"));
    expect(startButton().disabled).toBe(true);
    expect(screen.getByRole("alert").textContent).toMatch(/conflict/i);
  });

  it("fails closed for a NORMAL report that still has port conflicts", async () => {
    const onConfirmed = vi.fn();
    const client = recoveryClient(
      async () =>
        recoveryReport({
          mode: "NORMAL",
          conflicts: [{ instance_id: "i-9", port: 25570, role: "game" }],
        }),
      async () => recoveryReport(),
    );
    render(<RecoveredDialog client={client} isAdmin onConfirmed={onConfirmed} />);

    // A held port blocks starts even without a recovery, so the dialog must not
    // treat NORMAL as "all clear" while the conflict list is non-empty.
    expect(await screen.findByTestId("recovery-conflict")).toBeTruthy();
    expect(screen.getByTestId("recovery-conflict").textContent).toContain("25570");
    expect(screen.getByTestId("recovery-dialog")).toBeTruthy();
    expect(onConfirmed).not.toHaveBeenCalled();
  });

  it("fails closed for an unknown recovery mode", async () => {
    const onConfirmed = vi.fn();
    const client = recoveryClient(
      async () => recoveryReport({ mode: "SOMETHING_NEW" }),
      async () => recoveryReport(),
    );
    render(<RecoveredDialog client={client} isAdmin onConfirmed={onConfirmed} />);

    await waitFor(() =>
      expect(screen.getByTestId("recovery-title").textContent).toMatch(/review/i),
    );
    expect(screen.getByTestId("recovery-dialog")).toBeTruthy();
    expect(onConfirmed).not.toHaveBeenCalled();
  });

  it("opens the gate for a clean NORMAL report", async () => {
    const onConfirmed = vi.fn();
    const client = recoveryClient(
      async () => recoveryReport({ mode: "NORMAL" }),
      async () => recoveryReport(),
    );
    render(<RecoveredDialog client={client} isAdmin onConfirmed={onConfirmed} />);

    await waitFor(() => expect(onConfirmed).toHaveBeenCalledTimes(1));
    expect(screen.queryByTestId("recovery-dialog")).toBeNull();
  });

  it("retries after a failed status fetch and reopens the gate when clean", async () => {
    const onConfirmed = vi.fn();
    const get = vi
      .fn()
      .mockRejectedValueOnce(new Error("daemon hiccup"))
      .mockResolvedValueOnce(recoveryReport({ mode: "NORMAL" }));
    const client = recoveryClient(get, async () => recoveryReport());
    render(<RecoveredDialog client={client} isAdmin onConfirmed={onConfirmed} />);

    expect((await screen.findByRole("alert")).textContent).toContain("daemon hiccup");
    expect(onConfirmed).not.toHaveBeenCalled();

    fireEvent.click(screen.getByRole("button", { name: /retry status/i }));

    await waitFor(() => expect(onConfirmed).toHaveBeenCalledTimes(1));
    expect(screen.queryByTestId("recovery-dialog")).toBeNull();
  });

  it("hides Confirm from agent credentials", async () => {
    render(
      <RecoveredDialog
        client={recoveryClient(async () => recoveryReport(), async () => recoveryReport())}
        isAdmin={false}
      />,
    );

    await screen.findByTestId("recovery-dialog");
    expect(screen.queryByRole("button", { name: /confirm/i })).toBeNull();
    expect(screen.getByTestId("recovery-agent-note")).toBeTruthy();
  });
});
