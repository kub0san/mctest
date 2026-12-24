// @vitest-environment jsdom
import { afterEach, describe, expect, it, vi } from "vitest";
import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import type { Client } from "../api/client";
import type { Build, Operation } from "../api/types";
import { CreateWizard } from "./CreateWizard";

const BUILDS: Build[] = [
  { id: 10, channel: "STABLE", Name: "paper-10", URL: "https://example/10", SHA256: "a", Size: 1 },
  { id: 11, channel: "ALPHA", Name: "paper-11", URL: "https://example/11", SHA256: "b", Size: 2 },
];

function operation(over: Partial<Operation> = {}): Operation {
  return {
    ID: "op-1",
    Kind: "create",
    InstanceID: "i-1",
    State: "queued",
    Progress: 0,
    Error: null,
    TerminalIntent: "",
    ...over,
  };
}

function createClient(): Client {
  return {
    provisioning: {
      providers: vi.fn(async () => [{ id: "paper", name: "Paper" }]),
      versions: vi.fn(async () => [{ version: "26.3", java: { minimum: 21 } }]),
      builds: vi.fn(async () => BUILDS),
    },
    java: {
      list: vi.fn(async () => ({
        runtimes: [
          { Major: 21, Version: "21.0.5", Implementor: "Temurin", Path: "C:\\jdk21", Managed: false },
          { Major: 25, Version: "25.0.1", Implementor: "Zulu", Path: "C:\\jdk25", Managed: true },
        ],
      })),
    },
    instances: {
      create: vi.fn(async (): Promise<Operation> => operation()),
    },
    operations: {
      poll: vi.fn(async (): Promise<Operation> => operation({ State: "succeeded" })),
    },
  } as unknown as Client;
}

function next(times = 1) {
  for (let i = 0; i < times; i++) {
    fireEvent.click(screen.getByRole("button", { name: "Next" }));
  }
}

async function pick(label: RegExp, option: string) {
  const select = await screen.findByLabelText(label);
  const opt = await screen.findByRole("option", { name: option });
  fireEvent.change(select, { target: { value: (opt as HTMLOptionElement).value } });
}

function reviewPayload(): Record<string, unknown> {
  return JSON.parse(screen.getByTestId("review-json").textContent ?? "{}");
}

describe("CreateWizard", () => {
  afterEach(cleanup);

  it("accepts the daemon's string provider/version lists", async () => {
    const client = createClient();
    (client.provisioning.providers as ReturnType<typeof vi.fn>).mockResolvedValue(["paper"] as never);
    (client.provisioning.versions as ReturnType<typeof vi.fn>).mockResolvedValue(["26.4.1"] as never);
    const builds = client.provisioning.builds as ReturnType<typeof vi.fn>;
    builds.mockClear();

    render(<CreateWizard client={client} isAdmin />);
    await pick(/software/i, "paper");
    fireEvent.click(screen.getByRole("button", { name: "Next" }));
    await pick(/minecraft version/i, "26.4.1");
    await waitFor(() => expect(builds).toHaveBeenCalledWith("paper", "26.4.1"));
  });

  it("walks every step and reviews the exact CreateRequest", async () => {
    const client = createClient();
    const onCreate = vi.fn();
    render(
      <CreateWizard
        client={client}
        isAdmin
        bytecodeFloor={25}
        namedSets={["bridges", "utility"]}
        snapshots={[{ id: "snap-1", name: "before-pvp" }]}
        baselines={[{ id: "base-1", name: "clean" }]}
        onCreate={onCreate}
      />,
    );

    expect(await screen.findByTestId("wizard-steps")).toBeTruthy();

    // software
    await pick(/software/i, "Paper");
    next();

    // version
    await pick(/minecraft version/i, "26.3");
    next();

    // channel: the ALPHA warning follows the selected build's channel.
    await pick(/build channel/i, "STABLE");
    expect(screen.queryByTestId("alpha-warning")).toBeNull();
    await pick(/build channel/i, "ALPHA");
    expect(screen.getByTestId("alpha-warning").textContent).toMatch(/alpha/i);
    next();

    // Java (auto): server minimum plus the attached jars' bytecode floor.
    expect((await screen.findByTestId("java-server-minimum")).textContent).toContain("21");
    expect(screen.getByTestId("java-bytecode-floor").textContent).toBe(
      "Java 25 required by attached jars",
    );
    next();

    // memory
    fireEvent.change(screen.getByLabelText(/heap/i), { target: { value: "3072" } });
    next();

    // port (informational: the daemon allocates the slot)
    expect(screen.getByTestId("port-pool").textContent).toContain("25566");
    next();

    // plugin sets: named set plus explicit include/exclude
    fireEvent.click(screen.getByLabelText("bridges"));
    fireEvent.change(screen.getByLabelText(/include plugins/i), {
      target: { value: "EssentialsX, WorldEdit" },
    });
    fireEvent.change(screen.getByLabelText(/exclude plugins/i), {
      target: { value: "worldguard" },
    });
    next();

    // world source: only fresh is offered while the daemon accepts just that.
    const world = screen.getByLabelText(/world source/i) as HTMLSelectElement;
    expect([...world.options].map((option) => option.value)).toEqual(["fresh"]);
    expect(screen.queryByRole("option", { name: "before-pvp" })).toBeNull();
    next();

    // lifetime policy (admin): persistent proves the admin control is wired.
    fireEvent.change(screen.getByLabelText(/category/i), { target: { value: "persistent" } });
    fireEvent.change(screen.getByLabelText(/cleanup policy/i), { target: { value: "timeout" } });
    fireEvent.change(screen.getByLabelText(/ttl/i), { target: { value: "4" } });
    next();

    // review: exactly the request POST /instances receives.
    const payload = reviewPayload();
    expect(payload).toEqual({
      Software: "paper",
      Version: "26.3",
      Build: "11",
      Channel: "ALPHA",
      HeapMB: 3072,
      Autostart: true,
      Category: "persistent",
      CleanupPolicy: "timeout",
      TTLHours: 4,
      PluginSets: ["bridges"],
      ExplicitPlugins: ["EssentialsX", "WorldEdit"],
      ExcludePlugins: ["worldguard"],
    });
    for (const forbidden of ["Owner", "CredentialID", "SessionID", "Migration"]) {
      expect(payload).not.toHaveProperty(forbidden);
    }

    fireEvent.click(screen.getByRole("button", { name: /create instance/i }));
    await waitFor(() => expect(client.instances.create).toHaveBeenCalledWith(payload));
    await waitFor(() => expect(onCreate).toHaveBeenCalled());
  });

  it("lists builds with channel labels and warns on a non-STABLE exact build", async () => {
    render(<CreateWizard client={createClient()} isAdmin />);

    await pick(/software/i, "Paper");
    next();
    await pick(/minecraft version/i, "26.3");
    next();
    await pick(/build channel/i, "STABLE");

    const buildSelect = (await screen.findByTestId("build-select")) as HTMLSelectElement;
    expect([...buildSelect.options].map((o) => o.textContent)).toEqual([
      "#10 · STABLE · paper-10",
      "#11 · ALPHA · paper-11",
    ]);
    expect(screen.queryByTestId("alpha-warning")).toBeNull();

    fireEvent.change(buildSelect, { target: { value: "11" } });
    expect(screen.getByTestId("alpha-warning").textContent).toMatch(/alpha/i);
    expect(screen.getByTestId("selected-build").textContent).toContain("ALPHA");
    expect((screen.getByLabelText(/build channel/i) as HTMLSelectElement).value).toBe("ALPHA");
  });

  it("sends the exact build picked, not the first build of the channel", async () => {
    render(<CreateWizard client={createClient()} isAdmin />);

    await pick(/software/i, "Paper");
    next();
    await pick(/minecraft version/i, "26.3");
    next();
    await pick(/build channel/i, "ALPHA");
    fireEvent.change(screen.getByTestId("build-select"), { target: { value: "10" } });
    next(7); // java, memory, port, plugins, world, lifetime, review

    const payload = reviewPayload();
    expect(payload.Build).toBe("10");
    expect(payload.Channel).toBe("STABLE");
  });

  it("keeps the accepted operation, shows progress and blocks duplicate creates", async () => {
    const client = createClient();
    let finish!: (op: Operation) => void;
    (client.operations.poll as ReturnType<typeof vi.fn>).mockImplementation(
      async (_id: string, opts?: { onProgress?: (op: Operation) => void }) => {
        opts?.onProgress?.(operation({ State: "running", Progress: 40 }));
        return new Promise<Operation>((resolve) => {
          finish = resolve;
        });
      },
    );
    const onCreate = vi.fn();
    render(<CreateWizard client={client} isAdmin onCreate={onCreate} />);

    await pick(/software/i, "Paper");
    next();
    await pick(/minecraft version/i, "26.3");
    next();
    await pick(/build channel/i, "STABLE");
    next(7); // java, memory, port, plugins, world, lifetime, review

    fireEvent.click(screen.getByRole("button", { name: /create instance/i }));
    await waitFor(() => expect(onCreate).toHaveBeenCalledTimes(1));
    await waitFor(() =>
      expect(screen.getByTestId("create-operation").textContent).toContain("40%"),
    );

    const create = screen.getByRole("button", { name: /create instance/i }) as HTMLButtonElement;
    expect(create.disabled).toBe(true);
    fireEvent.click(create);
    expect(client.instances.create).toHaveBeenCalledTimes(1);

    finish(operation({ State: "succeeded" }));
    expect(await screen.findByRole("button", { name: /start over/i })).toBeTruthy();
  });

  it("offers only the world source the daemon accepts (#82)", async () => {
    render(
      <CreateWizard
        client={createClient()}
        isAdmin
        snapshots={[{ id: "snap-1", name: "before-pvp" }]}
        baselines={[{ id: "base-1", name: "clean" }]}
      />,
    );

    await pick(/software/i, "Paper");
    next();
    await pick(/minecraft version/i, "26.3");
    next();
    await pick(/build channel/i, "STABLE");
    next(5); // java, memory, port, plugins -> world source

    const world = screen.getByLabelText(/world source/i) as HTMLSelectElement;
    expect([...world.options].map((option) => option.value)).toEqual(["fresh"]);
    // Snapshot/baseline props must not become dead options the daemon rejects.
    expect(screen.queryByRole("option", { name: "before-pvp" })).toBeNull();
    expect(screen.queryByRole("option", { name: "clean" })).toBeNull();
    expect(screen.getByTestId("world-source-note").textContent).toMatch(/daemon/i);
    expect((screen.getByRole("button", { name: "Next" }) as HTMLButtonElement).disabled).toBe(false);
  });

  it("hides lifetime controls for agents and always sends temporary", async () => {
    const client = createClient();
    render(<CreateWizard client={client} isAdmin={false} />);

    await pick(/software/i, "Paper");
    next();
    await pick(/minecraft version/i, "26.3");
    next();
    await pick(/build channel/i, "STABLE");
    next(6); // java, memory, port, plugins, world, lifetime

    expect(screen.queryByLabelText(/category/i)).toBeNull();
    expect(screen.queryByLabelText(/cleanup policy/i)).toBeNull();
    expect(screen.queryByLabelText(/ttl/i)).toBeNull();

    next(); // review
    const payload = reviewPayload();
    expect(payload.Category).toBe("temporary");
    expect(payload).not.toHaveProperty("CleanupPolicy");
    expect(payload).not.toHaveProperty("TTLHours");
  });

  it("shows only the server minimum and defers the bytecode floor to the daemon", async () => {
    render(<CreateWizard client={createClient()} isAdmin />);

    await pick(/software/i, "Paper");
    next();
    await pick(/minecraft version/i, "26.3");
    next();
    await pick(/build channel/i, "STABLE");
    next();

    expect((await screen.findByTestId("java-server-minimum")).textContent).toContain("21");
    expect(screen.queryByTestId("java-bytecode-floor")).toBeNull();
    expect(screen.getByTestId("java-floor-unknown").textContent).toMatch(/daemon/i);
  });
});
