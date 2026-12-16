// @vitest-environment jsdom
import { afterEach, describe, expect, it, vi } from "vitest";
import { cleanup, render, screen } from "@testing-library/react";
import { ApiError, type Client } from "../api/client";
import type { ActivityPage } from "../api/types";
import { AgentActivity } from "./AgentActivity";

function clientWith(activity: () => Promise<ActivityPage>): Client {
  return { activity: vi.fn(activity) } as unknown as Client;
}

describe("AgentActivity", () => {
  afterEach(cleanup);

  it("renders a feed row with owner, session, action and state", async () => {
    render(
      <AgentActivity
        client={clientWith(async () => ({
          items: [
            {
              seq: 3,
              time: "2026-12-17T00:00:00Z",
              type: "instance",
              owner: "agent:alice",
              session_id: "ses-1",
              action: "start",
              result: "succeeded",
            },
          ],
          next_cursor: 3,
        }))}
      />,
    );

    expect(await screen.findByText("agent:alice")).toBeTruthy();
    expect(screen.getByText("ses-1")).toBeTruthy();
    expect(screen.getByText("start")).toBeTruthy();
    expect(screen.getByText("succeeded")).toBeTruthy();
  });

  it("shows the empty state when the feed has no rows", async () => {
    render(<AgentActivity client={clientWith(async () => ({ items: [], next_cursor: 0 }))} />);
    expect(await screen.findByText(/No activity/)).toBeTruthy();
  });

  it("shows a denial for an auth refusal", async () => {
    render(
      <AgentActivity
        client={clientWith(() => Promise.reject(new ApiError({ code: "UNAUTHORIZED", message: "no", status: 401 })))}
      />,
    );
    expect(await screen.findByText(/Access denied: no/)).toBeTruthy();
  });
});
