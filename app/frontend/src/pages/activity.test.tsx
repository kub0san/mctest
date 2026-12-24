// @vitest-environment jsdom
import { afterEach, describe, expect, it, vi } from "vitest";
import { cleanup, fireEvent, render, screen } from "@testing-library/react";
import { ApiError, type Client } from "../api/client";
import type { ActivityPage, Event } from "../api/types";
import { AgentActivity } from "./AgentActivity";

function clientWith(activity: (opts?: { cursor?: number; limit?: number }) => Promise<ActivityPage>): Client {
  return { activity: vi.fn(activity) } as unknown as Client;
}

function event(seq: number, over: Partial<Event> = {}): Event {
  return { seq, type: "instance", ...over };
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
              detail: "i-1",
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
    expect(screen.getByText("i-1")).toBeTruthy();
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

  it("pages forward with next_cursor and appends the next page", async () => {
    const activity = vi.fn(async (opts: { cursor?: number; limit?: number } = {}) =>
      (opts.cursor ?? 0) === 0
        ? { items: [event(1, { owner: "agent:alice", action: "first" })], next_cursor: 1 }
        : { items: [event(2, { owner: "agent:alice", action: "second" })], next_cursor: 2 },
    );
    render(<AgentActivity client={clientWith(activity)} />);

    expect(await screen.findByText("first")).toBeTruthy();
    expect(activity).toHaveBeenLastCalledWith({ cursor: 0, limit: 50 });

    fireEvent.click(screen.getByRole("button", { name: "Load more" }));

    expect(await screen.findByText("second")).toBeTruthy();
    // The first page stays on screen: history is appended, not replaced.
    expect(screen.getByText("first")).toBeTruthy();
    expect(activity).toHaveBeenLastCalledWith({ cursor: 1, limit: 50 });
  });

  it("keeps the loaded rows when a load-more page fails", async () => {
    let page = 0;
    const activity = vi.fn(async () => {
      if (page++ === 0)
        return { items: [event(1, { action: "first" })], next_cursor: 1 } as ActivityPage;
      throw new ApiError({ code: "INTERNAL", message: "boom", status: 500 });
    });
    render(<AgentActivity client={clientWith(activity)} />);

    await screen.findByText("first");
    fireEvent.click(screen.getByRole("button", { name: "Load more" }));

    expect(await screen.findByText("boom")).toBeTruthy();
    expect(screen.getByText("first")).toBeTruthy();
  });
});
