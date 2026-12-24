// @vitest-environment jsdom
import { afterEach, describe, expect, it, vi } from "vitest";
import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { ApiError, type Client } from "../api/client";
import type { BuildArtifact, Instance, Project } from "../api/types";
import { Projects } from "./Projects";

const JAR = "C:\\Projects\\pvp-core\\build\\libs\\pvp-core.jar";

function artifact(over: Partial<BuildArtifact> = {}): BuildArtifact {
  return {
    id: "art-1",
    project_id: "pvp-core",
    sha256: "sha-1",
    path: JAR,
    size: 1024,
    created_at: "2026-12-24T10:00:00Z",
    ...over,
  };
}

function instance(over: Partial<Instance> = {}): Instance {
  return {
    ID: "i-1",
    State: "READY",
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

// The daemon's GET /projects row: no id, no builds.
function project(over: Partial<Project> = {}): Project {
  return {
    dir: "C:\\Projects\\pvp-core",
    task: "build",
    jar_glob: "build/libs/*.jar",
    timeout_ns: 600_000_000_000,
    ...over,
  };
}

function setup(init: { projects?: Project[]; instances?: Instance[] } = {}) {
  const build = vi.fn(async () => artifact());
  const deploy = vi.fn(async () => undefined);
  const listProjects = vi.fn(async () => ({ projects: init.projects ?? [project()] }));
  const listInstances = vi.fn(async () => init.instances ?? [instance()]);
  const client = {
    projects: { list: listProjects, build, deploy },
    instances: { list: listInstances },
  } as unknown as Client;
  return { client, build, deploy, listProjects, listInstances };
}

function optionValues(select: HTMLElement): string[] {
  return Array.from((select as HTMLSelectElement).options)
    .filter((o) => o.value !== "")
    .map((o) => o.value);
}

describe("Projects", () => {
  afterEach(cleanup);

  it("unwraps the projects envelope and derives each id from its directory", async () => {
    const m = setup({
      projects: [project(), project({ dir: "C:\\Projects\\login-core", task: "assemble" })],
    });
    render(<Projects client={m.client} credentialClass="agent" />);

    expect(await screen.findByRole("button", { name: "Build pvp-core" })).toBeTruthy();
    expect(screen.getByRole("button", { name: "Build login-core" })).toBeTruthy();
    expect(screen.getByText("C:\\Projects\\pvp-core")).toBeTruthy();
    expect(screen.getAllByTestId("project-task")[1].textContent).toContain("assemble");
  });

  it("builds, shows the artifact and offers it for deploy", async () => {
    const m = setup();
    render(<Projects client={m.client} credentialClass="agent" />);

    fireEvent.click(await screen.findByRole("button", { name: "Build pvp-core" }));

    expect(m.build).toHaveBeenCalledWith("pvp-core");
    expect(await screen.findByText(`Built ${JAR}`)).toBeTruthy();
    await waitFor(() => expect(m.listProjects).toHaveBeenCalledTimes(2));
    expect(optionValues(screen.getByLabelText("Artifact"))).toEqual([JAR]);
  });

  it("renders a 403 FORBIDDEN_SCOPE build as denied with the allow_build reason", async () => {
    const m = setup();
    m.build.mockRejectedValueOnce(
      new ApiError({ code: "FORBIDDEN_SCOPE", message: "agent may not build", status: 403 }),
    );
    render(<Projects client={m.client} credentialClass="agent" />);

    fireEvent.click(await screen.findByRole("button", { name: "Build pvp-core" }));

    expect(await screen.findByText(/Access denied: agent may not build/)).toBeTruthy();
    expect(screen.getByText(/allow_build/)).toBeTruthy();
    expect(optionValues(screen.getByLabelText("Artifact"))).toEqual([]);
  });

  it.each([
    [409, "CONFLICT", "build already running"],
    [404, "NOT_FOUND", "project p1 is not registered"],
  ])(
    "shows the real build error for an admin (%i), never the allow_build hint",
    async (status, code, message) => {
      const m = setup();
      m.build.mockRejectedValueOnce(new ApiError({ code, message, status }));
      render(<Projects client={m.client} credentialClass="admin" />);

      fireEvent.click(await screen.findByRole("button", { name: "Build pvp-core" }));

      expect(await screen.findByText(new RegExp(message))).toBeTruthy();
      expect(screen.queryByText(/allow_build/)).toBeNull();
    },
  );

  it("dedupes artifacts from repeated builds by jar path", async () => {
    const m = setup();
    render(<Projects client={m.client} credentialClass="admin" />);

    const build = await screen.findByRole("button", { name: "Build pvp-core" });
    fireEvent.click(build);
    await screen.findByText(`Built ${JAR}`);
    fireEvent.click(build);

    await waitFor(() => expect(m.build).toHaveBeenCalledTimes(2));
    expect(optionValues(screen.getByLabelText("Artifact"))).toEqual([JAR]);
  });

  it("lists instances the principal may deploy to", async () => {
    const m = setup({
      instances: [instance({ ID: "i-temp" }), instance({ ID: "i-persist", Category: "persistent" })],
    });
    const { rerender } = render(<Projects client={m.client} credentialClass="agent" />);

    await screen.findByTestId("project-card");
    expect(optionValues(screen.getByLabelText("Target instance"))).toEqual(["i-temp"]);

    rerender(<Projects client={m.client} credentialClass="admin" />);
    expect(optionValues(screen.getByLabelText("Target instance"))).toEqual([
      "i-temp",
      "i-persist",
    ]);
  });

  it("deploys the selection, handles the 204 reply and shows success", async () => {
    const m = setup();
    render(<Projects client={m.client} credentialClass="agent" />);

    fireEvent.click(await screen.findByRole("button", { name: "Build pvp-core" }));
    await screen.findByText(`Built ${JAR}`);
    // The build's finally clears busy after the artifact commits; a change on
    // the disabled select would be dropped.
    const build = screen.getByRole("button", { name: "Build pvp-core" }) as HTMLButtonElement;
    await waitFor(() => expect(build.disabled).toBe(false));
    const deploy = screen.getByRole("button", { name: "Deploy" }) as HTMLButtonElement;
    fireEvent.change(screen.getByLabelText("Artifact"), { target: { value: JAR } });
    fireEvent.change(screen.getByLabelText("Target instance"), { target: { value: "i-1" } });
    await waitFor(() => expect(deploy.disabled).toBe(false));
    fireEvent.click(deploy);

    expect(m.deploy).toHaveBeenCalledWith("i-1", JAR);
    expect(await screen.findByText(`Deployed ${JAR} to i-1.`)).toBeTruthy();
  });

  it("shows the deploy failure detail", async () => {
    const m = setup();
    m.deploy.mockRejectedValueOnce(
      new ApiError({ code: "DEPLOY_FAILED", message: "plugin disabled after restart", status: 500 }),
    );
    render(<Projects client={m.client} credentialClass="agent" />);

    fireEvent.click(await screen.findByRole("button", { name: "Build pvp-core" }));
    await screen.findByText(`Built ${JAR}`);
    const build = screen.getByRole("button", { name: "Build pvp-core" }) as HTMLButtonElement;
    await waitFor(() => expect(build.disabled).toBe(false));
    const deploy = screen.getByRole("button", { name: "Deploy" }) as HTMLButtonElement;
    fireEvent.change(screen.getByLabelText("Artifact"), { target: { value: JAR } });
    fireEvent.change(screen.getByLabelText("Target instance"), { target: { value: "i-1" } });
    await waitFor(() => expect(deploy.disabled).toBe(false));
    fireEvent.click(deploy);

    expect(
      await screen.findByText(/DEPLOY_FAILED: plugin disabled after restart/),
    ).toBeTruthy();
  });
});
