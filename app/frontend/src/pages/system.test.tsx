// @vitest-environment jsdom
import { afterEach, describe, expect, it, vi } from "vitest";
import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { ApiError, type Client } from "../api/client";
import type { HubStatus, JavaRuntime, Provider, SystemInfo } from "../api/types";
import { System } from "./System";

const RUNTIME: JavaRuntime = {
  Major: 21,
  Version: "21.0.4+7",
  Implementor: "Temurin",
  Path: "C:\\Tools\\Java\\temurin-21",
  Managed: true,
};

const INFO: SystemInfo = {
  version: "1.2.3",
  commit: "abc123",
  go_version: "go1.25.0",
  platform: "windows/amd64",
  uptime_seconds: 3661,
  started_at: "2026-12-24T08:00:00Z",
  daemon_port: 24817,
};

const HUB: HubStatus = {
  port: 25566,
  endpoint: "http://127.0.0.1:25566",
  listening: true,
  healthy: true,
  compatible: true,
  owned: true,
  spawned: false,
  version: "0.9.0",
  instances: 2,
  detail: "",
};

function setup(
  init: {
    runtimes?: JavaRuntime[];
    providers?: Provider[];
    settings?: Record<string, unknown>;
    hub?: HubStatus;
  } = {},
) {
  const settings = init.settings ?? { DaemonPort: 24817, MaxConcurrentInstances: 3 };
  const listJava = vi.fn(async () => ({ runtimes: init.runtimes ?? [RUNTIME] }));
  const installJava = vi.fn(async () => RUNTIME);
  const getSettings = vi.fn(async () => settings);
  const patchSettings = vi.fn(async (patch: Record<string, unknown>) => ({ ...settings, ...patch }));
  const providers = vi.fn(async () => init.providers ?? ["paper", "leaf"]);
  const systemInfo = vi.fn(async () => INFO);
  const hubStatus = vi.fn(async () => init.hub ?? HUB);
  const hubEnsure = vi.fn(async () => ({ ...(init.hub ?? HUB), spawned: true }));
  const credentials = vi.fn(async () => ({ credentials: [] }));
  const client = {
    java: { list: listJava, install: installJava },
    settings: { get: getSettings, patch: patchSettings },
    provisioning: { providers },
    systemInfo,
    hub: { status: hubStatus, ensure: hubEnsure },
    auth: { credentials },
  } as unknown as Client;
  return {
    client,
    listJava,
    installJava,
    getSettings,
    patchSettings,
    providers,
    systemInfo,
    hubStatus,
    hubEnsure,
  };
}

function openTab(name: string) {
  fireEvent.click(screen.getByRole("button", { name }));
}

describe("System", () => {
  afterEach(cleanup);

  it("lists Java runtimes and installs a major as admin", async () => {
    const m = setup();
    render(<System client={m.client} credentialClass="admin" />);

    const row = await screen.findByTestId("java-runtime-21");
    expect(row.textContent).toContain("21.0.4+7");
    expect(row.textContent).toContain("Temurin");
    expect(row.textContent).toContain("C:\\Tools\\Java\\temurin-21");
    expect(row.textContent).toContain("managed");

    fireEvent.change(screen.getByLabelText("Java major version"), { target: { value: "17" } });
    fireEvent.click(screen.getByRole("button", { name: "Install Java" }));

    await waitFor(() => expect(m.installJava).toHaveBeenCalledWith(17));
    await waitFor(() => expect(m.listJava).toHaveBeenCalledTimes(2));
  });

  it("keeps the install control read-only for an agent and says why", async () => {
    const m = setup();
    render(<System client={m.client} credentialClass="agent" />);

    await screen.findByTestId("java-runtime-21");
    expect((screen.getByLabelText("Java major version") as HTMLInputElement).disabled).toBe(true);
    expect((screen.getByRole("button", { name: "Install Java" }) as HTMLButtonElement).disabled).toBe(
      true,
    );
    expect(screen.getByText(/Admin credential required/)).toBeTruthy();
  });

  it("shows a disconnect when the Java registry cannot be reached", async () => {
    const m = setup();
    m.listJava.mockRejectedValueOnce(new TypeError("fetch failed"));
    render(<System client={m.client} credentialClass="admin" />);

    expect(await screen.findByText(/Disconnected: fetch failed/)).toBeTruthy();
  });

  it("shows the configured provisioning providers as read-only downloads info", async () => {
    const m = setup({ providers: ["leaf", "paper"] as unknown as Provider[] });
    render(<System client={m.client} credentialClass="admin" />);
    openTab("Downloads info");

    expect(await screen.findByTestId("provider-leaf")).toBeTruthy();
    expect(screen.getByText("paper")).toBeTruthy();
    // No downloads start here: the provider list is plain text.
    const list = screen.getByTestId("provider-leaf").closest("ul")!;
    expect(within(list).queryAllByRole("button")).toHaveLength(0);
  });

  it("loads settings and never renders a secret's value", async () => {
    const m = setup({ settings: { DaemonPort: 24817, HubToken: "super-secret" } });
    render(<System client={m.client} credentialClass="admin" />);
    openTab("Settings");

    const port = (await screen.findByLabelText("DaemonPort")) as HTMLInputElement;
    expect(port.value).toBe("24817");

    const secret = screen.getByLabelText("HubToken") as HTMLInputElement;
    expect(secret.value).toBe("");
    expect(secret.placeholder).toMatch(/write-only/);
    expect(screen.queryByDisplayValue("super-secret")).toBeNull();
    expect(document.body.textContent).not.toContain("super-secret");
  });

  it("sends only changed settings and leaves untouched secrets out of the patch", async () => {
    const m = setup({ settings: { DaemonPort: 24817, HubToken: "super-secret" } });
    render(<System client={m.client} credentialClass="admin" />);
    openTab("Settings");

    fireEvent.change(await screen.findByLabelText("DaemonPort"), { target: { value: "24999" } });
    fireEvent.click(screen.getByRole("button", { name: "Save settings" }));

    await waitFor(() => expect(m.patchSettings).toHaveBeenCalledWith({ DaemonPort: 24999 }));
  });

  it("maps the daemon's snake_case validation error onto the named field", async () => {
    const m = setup();
    // The real 400 body is "VALIDATION: daemon_port 70000 out of range"; the
    // client strips the code, so the UI sees the toml key message.
    m.patchSettings.mockRejectedValueOnce(
      new ApiError({
        code: "VALIDATION",
        message: "daemon_port 70000 out of range",
        status: 400,
      }),
    );
    render(<System client={m.client} credentialClass="admin" />);
    openTab("Settings");

    fireEvent.change(await screen.findByLabelText("DaemonPort"), { target: { value: "70000" } });
    fireEvent.click(screen.getByRole("button", { name: "Save settings" }));

    const field = await screen.findByTestId("setting-field-DaemonPort");
    expect(within(field).getByRole("alert").textContent).toContain("out of range");
  });

  it("falls back to a form-level alert when a 400 names no field", async () => {
    const m = setup();
    m.patchSettings.mockRejectedValueOnce(
      new ApiError({ code: "VALIDATION", message: "config is not writable", status: 400 }),
    );
    render(<System client={m.client} credentialClass="admin" />);
    openTab("Settings");

    fireEvent.change(await screen.findByLabelText("DaemonPort"), { target: { value: "24999" } });
    fireEvent.click(screen.getByRole("button", { name: "Save settings" }));

    expect(await screen.findByText("config is not writable")).toBeTruthy();
    expect(within(screen.getByTestId("setting-field-DaemonPort")).queryByRole("alert")).toBeNull();
  });

  it("treats a server-redacted value as write-only", async () => {
    const m = setup({ settings: { DaemonPort: 24817, HubToken: "REDACTED" } });
    render(<System client={m.client} credentialClass="admin" />);
    openTab("Settings");

    const secret = (await screen.findByLabelText("HubToken")) as HTMLInputElement;
    expect(secret.value).toBe("");
    expect(secret.placeholder).toMatch(/write-only/);
    expect(screen.queryByDisplayValue("REDACTED")).toBeNull();
  });

  it("re-renders the server's saved values after a successful patch", async () => {
    const m = setup();
    m.patchSettings.mockResolvedValueOnce({ DaemonPort: 24999, MaxConcurrentInstances: 3 });
    render(<System client={m.client} credentialClass="admin" />);
    openTab("Settings");

    fireEvent.change(await screen.findByLabelText("DaemonPort"), { target: { value: "24999" } });
    fireEvent.click(screen.getByRole("button", { name: "Save settings" }));

    await waitFor(() =>
      expect((screen.getByLabelText("DaemonPort") as HTMLInputElement).value).toBe("24999"),
    );
  });

  it("shows the settings denial for an agent", async () => {
    const m = setup();
    m.getSettings.mockRejectedValueOnce(
      new ApiError({ code: "FORBIDDEN", message: "admin required", status: 403 }),
    );
    render(<System client={m.client} credentialClass="agent" />);
    openTab("Settings");

    expect(await screen.findByText(/Access denied: admin required/)).toBeTruthy();
    expect(screen.getByText(/admin credential/i)).toBeTruthy();
  });

  it("shows the daemon identity from systemInfo", async () => {
    const m = setup();
    render(<System client={m.client} credentialClass="admin" />);

    expect(await screen.findByText("1.2.3")).toBeTruthy();
    expect(screen.getByText("windows/amd64")).toBeTruthy();
    expect(screen.getByText("go1.25.0")).toBeTruthy();
    // 3661s rendered without inventing precision.
    expect(screen.getByText("1h 1m")).toBeTruthy();
    expect(m.systemInfo).toHaveBeenCalled();
  });

  it("confirms before ensuring the hub as admin", async () => {
    const m = setup({ hub: { ...HUB, listening: false, healthy: false, owned: false } });
    render(<System client={m.client} credentialClass="admin" />);

    await screen.findByText(/Hub not running/);
    fireEvent.click(screen.getByRole("button", { name: "Ensure hub" }));

    expect(screen.getByRole("dialog")).toBeTruthy();
    expect(m.hubEnsure).not.toHaveBeenCalled();

    fireEvent.click(screen.getByRole("button", { name: "Start hub" }));
    await waitFor(() => expect(m.hubEnsure).toHaveBeenCalledTimes(1));
  });

  it("keeps hub ensure admin-only", async () => {
    const m = setup();
    render(<System client={m.client} credentialClass="agent" />);

    await screen.findByText(/Hub healthy/);
    expect(
      (screen.getByRole("button", { name: "Ensure hub" }) as HTMLButtonElement).disabled,
    ).toBe(true);
    expect(screen.getByText(/Only an admin can start the hub/)).toBeTruthy();
  });

  it("shows the daemon's hub ensure error", async () => {
    const m = setup();
    m.hubEnsure.mockRejectedValueOnce(
      new ApiError({ code: "HTTP_503", message: "hub port busy", status: 503 }),
    );
    render(<System client={m.client} credentialClass="admin" />);

    await screen.findByText(/Hub healthy/);
    fireEvent.click(screen.getByRole("button", { name: "Ensure hub" }));
    fireEvent.click(screen.getByRole("button", { name: "Start hub" }));

    expect(await screen.findByText(/HTTP_503: hub port busy/)).toBeTruthy();
  });
});
