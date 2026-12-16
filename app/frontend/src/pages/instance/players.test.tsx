// @vitest-environment jsdom
import { afterEach, describe, expect, it, vi } from "vitest";
import { cleanup, render, screen } from "@testing-library/react";
import { ApiError, type Client } from "../../api/client";
import type { Player } from "../../api/types";
import { Players } from "./Players";

function clientWith(players: () => Promise<Player[]>): Client {
  return { players: vi.fn(players) } as unknown as Client;
}

describe("Players", () => {
  afterEach(cleanup);

  it("lists players from the daemon's console list source", async () => {
    render(
      <Players
        client={clientWith(async () => [{ name: "Alice" }, { name: "Bob" }])}
        instanceId="i-1"
      />,
    );

    expect(await screen.findByText("Alice")).toBeTruthy();
    expect(screen.getByText("Bob")).toBeTruthy();
    expect(screen.getByText(/console .?list/i)).toBeTruthy();
  });

  it("shows an explicit offline state when the server is not running", async () => {
    render(
      <Players
        client={clientWith(() =>
          Promise.reject(
            new ApiError({
              code: "INVALID_STATE",
              message: "instance is not running (state STOPPED)",
              status: 409,
            }),
          ),
        )}
        instanceId="i-1"
      />,
    );

    const alert = await screen.findByRole("alert");
    expect(alert.textContent).toMatch(/offline/i);
    expect(alert.textContent).toContain("instance is not running");
  });
});
