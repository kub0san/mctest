// @vitest-environment jsdom
import { afterEach, describe, expect, it, vi } from "vitest";
import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { ApiError, type Client, type PollOptions } from "../api/client";
import type { Instance, Operation, Project } from "../api/types";
import { Projects } from "./Projects";

const JAR = "C:\\Projects\\pvp-core\\build\\libs\\pvp-core.jar";

function op(over: Partial<Operation> = {}): Operation {
  return {
    ID: "op-1",
    Kind: "build",
    InstanceID: "",
    State: "succeeded",
    Progress: 100,
    Error: null,
    TerminalIntent: "",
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

function project(over: Record<string, unknown> = {}): Project {
  return {
    id: "p1",
    dir: "C:\\Projects\\pvp-core",
    task: "build",
    jar_glob: "build/libs/*.jar",
    builds: [{ path: JAR, label: "pvp-core.jar" }],
    ...over,
  };
}

function setup(init: { projects?: Project[]; instances?: Instance[] } = {}) {
  const build = vi.fn(async () => op({ State: "queued", Progress: 0 }));
  const deploy = vi.fn(async () => op({ ID: "op-d", Kind: "deploy" }));
  const poll = vi.fn(async () => op());
  const listProjects = vi.fn(async () => init.projects ?? [project()]);
  const listInstances = vi.fn(async () => init.instances ?? [instance()]);
  const client = {
    projects: { list: listProjects, build, deploy },
    instances: { list: listInstances },
    operations: { poll },
  } as unknown as Client;
  return { client, build, deploy, poll, listProjects, listInstances };
}

function optionValues(select: HTMLElement): string[] {
  return Array.from((select as HTMLSelectElement).options)
    .filter((o) => o.value !== "")
    .map((o) => o.value);
}

describe("Projects", () => {
  afterEach(cleanup);

  it("starts a build operation, polls it and refreshes the project list", async () => {
    const m = setup();
    render(<Projects client={m.client} credentialClass="agent" />);

    fireEvent.click(await screen.findByRole("button", { name: "Build p1" }));

    expect(m.build).toHaveBeenCalledWith("p1");
    expect(await screen.findByText(/Operation op-1: succeeded/)).toBeTruthy();
    expect(m.poll).toHaveBeenCalledWith("op-1", expect.anything());
    expect(m.listProjects).toHaveBeenCalledTimes(2);
  });

  it("renders a 403 FORBIDDEN_SCOPE build as denied with the allow_build reason", async () => {
    const m = setup();
    m.build.mockRejectedValueOnce(
      new ApiError({ code: "FORBIDDEN_SCOPE", message: "agent may not build", status: 403 }),
    );
    render(<Projects client={m.client} credentialClass="agent" />);

    fireEvent.click(await screen.findByRole("button", { name: "Build p1" }));

    expect(await screen.findByText(/Access denied: agent may not build/)).toBeTruthy();
    expect(screen.getByText(/allow_build/)).toBeTruthy();
    expect(m.poll).not.toHaveBeenCalled();
  });

  it.each([
    [409, "CONFLICT", "build already running"],
    [404, "NOT_FOUND", "project p1 is not registered"],
  ])("shows the real build error for an admin (%i), never the allow_build hint", async (status, code, message) => {
    const m = setup();
    m.build.mockRejectedValueOnce(new ApiError({ code, message, status }));
    render(<Projects client={m.client} credentialClass="admin" />);

    fireEvent.click(await screen.findByRole("button", { name: "Build p1" }));

    expect(await screen.findByText(new RegExp(message))).toBeTruthy();
    expect(screen.queryByText(/allow_build/)).toBeNull();
  });

  it("aborts the poll and stops polling when the page unmounts mid-build", async () => {
    const m = setup();
    let finishPoll: (op: Operation) => void = () => {};
    m.poll.mockReturnValueOnce(
      new Promise<Operation>((resolve) => {
        finishPoll = resolve;
      }),
    );
    const { unmount } = render(<Projects client={m.client} credentialClass="agent" />);

    fireEvent.click(await screen.findByRole("button", { name: "Build p1" }));
    await waitFor(() => expect(m.poll).toHaveBeenCalledTimes(1));
    const opts = (m.poll.mock.calls[0] as unknown as [string, PollOptions])[1];
    expect(opts.signal?.aborted).toBe(false);

    unmount();
    expect(opts.signal?.aborted).toBe(true);

    // A late poll result must not start another poll or a follow-up reload.
    finishPoll(op({ State: "succeeded" }));
    await Promise.resolve();
    expect(m.poll).toHaveBeenCalledTimes(1);
    expect(m.listProjects).toHaveBeenCalledTimes(1);
  });

  it("lists only registered build outputs and instances the principal may deploy to", async () => {
    const failedJar = "C:\\Projects\\pvp-core\\build\\libs\\stale.jar";
    const m = setup({
      projects: [
        project({
          builds: [{ path: JAR }, { path: failedJar, state: "failed" }],
        }),
        project({ id: "p2", builds: [{ jar_path: "C:\\Projects\\login-core\\build\\libs\\login-core.jar" }] }),
      ],
      instances: [instance({ ID: "i-temp" }), instance({ ID: "i-persist", Category: "persistent" })],
    });
    const { rerender } = render(<Projects client={m.client} credentialClass="agent" />);

    const artifact = await screen.findByLabelText("Artifact");
    expect(optionValues(artifact)).toEqual([JAR, "C:\\Projects\\login-core\\build\\libs\\login-core.jar"]);
    expect(optionValues(screen.getByLabelText("Target instance"))).toEqual(["i-temp"]);

    rerender(<Projects client={m.client} credentialClass="admin" />);
    expect(optionValues(screen.getByLabelText("Target instance"))).toEqual(["i-temp", "i-persist"]);
  });

  it("deploys the selection and shows the operation's failure detail", async () => {
    const m = setup();
    m.poll.mockResolvedValueOnce(
      op({
        ID: "op-d",
        Kind: "deploy",
        State: "failed",
        Progress: 40,
        Error: {
          Code: "DEPLOY_FAILED",
          Message: "plugin disabled after restart",
          Retryable: false,
          Diagnostics: "server.log line 12",
        },
      }),
    );
    render(<Projects client={m.client} credentialClass="agent" />);

    fireEvent.change(await screen.findByLabelText("Artifact"), { target: { value: JAR } });
    fireEvent.change(screen.getByLabelText("Target instance"), { target: { value: "i-1" } });
    fireEvent.click(screen.getByRole("button", { name: "Deploy" }));

    expect(m.deploy).toHaveBeenCalledWith("i-1", JAR);
    expect(await screen.findByText(/DEPLOY_FAILED: plugin disabled after restart/)).toBeTruthy();
    expect(screen.getByText(/server.log line 12/)).toBeTruthy();
  });
});
