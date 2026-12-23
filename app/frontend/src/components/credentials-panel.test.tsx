// @vitest-environment jsdom
import { afterEach, describe, expect, it, vi } from "vitest";
import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { ApiError, type Client } from "../api/client";
import type { AgentRequest, Credential } from "../api/types";
import { CredentialsPanel } from "./CredentialsPanel";

const ADMIN: Credential = {
  ID: "cred-admin",
  Class: "admin",
  Name: "ui",
  AllowBuild: true,
  ExpiresAt: null,
};

const AGENT: Credential = {
  ID: "cred-agent",
  Class: "agent",
  Name: "builder",
  AllowBuild: false,
  ExpiresAt: "2027-01-01T00:00:00Z",
};

function setup(init: { credentials?: Credential[] } = {}) {
  const credentials = vi.fn(async () => ({
    credentials: init.credentials ?? [ADMIN, AGENT],
  }));
  const createAgent = vi.fn(async (_req: AgentRequest) => ({ ID: "cred-new", Token: "tok-created" }));
  const revoke = vi.fn(async () => undefined);
  const rotate = vi.fn(async () => ({ ID: AGENT.ID, Token: "tok-rotated" }));
  const client = {
    auth: { credentials, createAgent, revoke, rotate },
  } as unknown as Client;
  return { client, credentials, createAgent, revoke, rotate };
}

describe("CredentialsPanel", () => {
  afterEach(cleanup);

  it("shows an admin-required note for an agent and never fetches", () => {
    const m = setup();
    render(<CredentialsPanel client={m.client} isAdmin={false} />);

    expect(screen.getByText(/Only an admin can manage credentials/)).toBeTruthy();
    expect(screen.queryByRole("table")).toBeNull();
    expect(m.credentials).not.toHaveBeenCalled();
  });

  it("lists credentials with class, build permission and expiry", async () => {
    const m = setup();
    render(<CredentialsPanel client={m.client} isAdmin />);

    const agent = await screen.findByTestId("credential-cred-agent");
    expect(agent.textContent).toContain("builder");
    expect(agent.textContent).toContain("agent");
    expect(agent.textContent).toContain("no");
    expect(agent.textContent).toContain("2027-01-01T00:00:00Z");

    // A null expiry renders as "never" instead of an empty cell.
    expect(screen.getByTestId("credential-cred-admin").textContent).toContain("never");
  });

  it("creates an agent credential and shows the token exactly once", async () => {
    const m = setup();
    render(<CredentialsPanel client={m.client} isAdmin />);
    await screen.findByTestId("credential-cred-agent");

    fireEvent.change(screen.getByLabelText("Agent name"), { target: { value: "new-agent" } });
    fireEvent.click(screen.getByRole("button", { name: "Create agent credential" }));

    await waitFor(() =>
      expect(m.createAgent).toHaveBeenCalledWith({ name: "new-agent", allow_build: false }),
    );
    expect(await screen.findByTestId("minted-token")).toBeTruthy();
    expect(screen.getByTestId("minted-token").textContent).toBe("tok-created");
    expect(screen.getByText(/shown once and cannot be recovered/)).toBeTruthy();
    // The list refreshes after a mint.
    await waitFor(() => expect(m.credentials).toHaveBeenCalledTimes(2));

    fireEvent.click(screen.getByRole("button", { name: "Done" }));
    expect(screen.queryByTestId("minted-dialog")).toBeNull();
    expect(document.body.textContent).not.toContain("tok-created");
  });

  it("requires confirmation before revoking, then refreshes the list", async () => {
    const m = setup();
    render(<CredentialsPanel client={m.client} isAdmin />);
    await screen.findByTestId("credential-cred-agent");

    fireEvent.click(screen.getByRole("button", { name: "Revoke builder" }));
    expect(screen.getByRole("dialog")).toBeTruthy();
    expect(m.revoke).not.toHaveBeenCalled();

    fireEvent.click(screen.getByRole("button", { name: "Revoke" }));
    await waitFor(() => expect(m.revoke).toHaveBeenCalledWith("cred-agent"));
    await waitFor(() => expect(m.credentials).toHaveBeenCalledTimes(2));
  });

  it("requires confirmation before rotating and shows the new token once", async () => {
    const m = setup();
    render(<CredentialsPanel client={m.client} isAdmin />);
    await screen.findByTestId("credential-cred-agent");

    fireEvent.click(screen.getByRole("button", { name: "Rotate builder" }));
    expect(screen.getByRole("dialog")).toBeTruthy();
    expect(m.rotate).not.toHaveBeenCalled();

    fireEvent.click(screen.getByRole("button", { name: "Rotate" }));
    await waitFor(() => expect(m.rotate).toHaveBeenCalledWith("cred-agent"));
    expect((await screen.findByTestId("minted-token")).textContent).toBe("tok-rotated");
    await waitFor(() => expect(m.credentials).toHaveBeenCalledTimes(2));

    fireEvent.click(screen.getByRole("button", { name: "Done" }));
    expect(document.body.textContent).not.toContain("tok-rotated");
  });

  it("surfaces the daemon error when creating fails", async () => {
    const m = setup();
    m.createAgent.mockRejectedValueOnce(
      new ApiError({ code: "FORBIDDEN", message: "admin required", status: 403 }),
    );
    render(<CredentialsPanel client={m.client} isAdmin />);
    await screen.findByTestId("credential-cred-agent");

    fireEvent.change(screen.getByLabelText("Agent name"), { target: { value: "new-agent" } });
    fireEvent.click(screen.getByRole("button", { name: "Create agent credential" }));

    expect(await screen.findByText("FORBIDDEN: admin required")).toBeTruthy();
    expect(screen.queryByTestId("minted-dialog")).toBeNull();
  });
});
