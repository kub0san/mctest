// @vitest-environment jsdom
import { afterEach, describe, expect, it, vi } from "vitest";
import { cleanup, render, screen, waitFor } from "@testing-library/react";
import type { Client } from "../api/client";
import type { EulaStatus, RecoveryReport } from "../api/types";
import { ShellGates } from "./ShellGates";

const ACCEPTED: EulaStatus = {
  Accepted: true,
  Reason: "",
  Acceptance: { accepted_at: "2026-12-17T10:00:00Z", accepted_by: "ui", eula_text_sha256: "abc" },
};
const NOT_ACCEPTED: EulaStatus = { Accepted: false, Reason: "EULA_NOT_ACCEPTED", Acceptance: null };

function report(over: Partial<RecoveryReport> = {}): RecoveryReport {
  const base: RecoveryReport = {
    mode: "NORMAL",
    confirmed: false,
    conflicts: [],
    blocked_instances: [],
    salvaged_instances: [],
    missing_instance_dirs: [],
  };
  return Object.assign(base, over);
}

function gatesClient(eula: EulaStatus, recovery: RecoveryReport): Client {
  return {
    eula: { status: vi.fn(async () => eula), accept: vi.fn(async () => ACCEPTED.Acceptance) },
    recovery: { get: vi.fn(async () => recovery), confirm: vi.fn(async () => recovery) },
  } as unknown as Client;
}

describe("ShellGates", () => {
  afterEach(cleanup);

  it("mounts both gates when the daemon reports blocking states", async () => {
    render(
      <ShellGates
        client={gatesClient(NOT_ACCEPTED, report({ mode: "RECOVERED", confirmed: false }))}
        isAdmin
      />,
    );

    expect(await screen.findByTestId("eula-dialog")).toBeTruthy();
    expect(await screen.findByTestId("recovery-dialog")).toBeTruthy();
  });

  it("renders no gate when the EULA is accepted and recovery is clean", async () => {
    render(<ShellGates client={gatesClient(ACCEPTED, report())} isAdmin={false} />);

    await waitFor(() => expect(screen.queryByTestId("eula-dialog")).toBeNull());
    await waitFor(() => expect(screen.queryByTestId("recovery-dialog")).toBeNull());
  });
});
