// @vitest-environment jsdom
import { afterEach, describe, expect, it, vi } from "vitest";
import { cleanup, render, screen } from "@testing-library/react";
import type { Client } from "../../api/client";
import type { PluginStatus } from "../../api/types";
import { Plugins } from "./Plugins";

function clientWith(plugins: () => Promise<PluginStatus[]>): Client {
  return { plugins: vi.fn(plugins) } as unknown as Client;
}

describe("Plugins", () => {
  afterEach(cleanup);

  it("shows configured vs enabled with readiness evidence", async () => {
    render(
      <Plugins
        client={clientWith(async () => [
          {
            name: "essentialsx",
            configured: true,
            enabled: true,
            detail: "loaded: EssentialsX 2.20",
          },
          {
            name: "worldedit",
            configured: true,
            enabled: false,
            detail: "disabled in plugins.yml",
          },
        ])}
        instanceId="i-1"
      />,
    );

    expect((await screen.findByTestId("configured-essentialsx")).textContent).toBe("configured");
    expect(screen.getByTestId("enabled-essentialsx").textContent).toBe("enabled");
    expect(screen.getByTestId("evidence-essentialsx").textContent).toContain("loaded");

    expect(screen.getByTestId("configured-worldedit").textContent).toBe("configured");
    expect(screen.getByTestId("enabled-worldedit").textContent).toBe("disabled");
    expect(screen.getByTestId("evidence-worldedit").textContent).toContain("plugins.yml");
  });
});
