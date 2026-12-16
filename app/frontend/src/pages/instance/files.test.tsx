// @vitest-environment jsdom
import { afterEach, describe, expect, it, vi } from "vitest";
import { cleanup, fireEvent, render, screen } from "@testing-library/react";
import type { Client } from "../../api/client";
import type { FileContent, FileList } from "../../api/types";
import { Files } from "./Files";

const INSTANCE = "i-1";

function clientWith(
  list: (id: string, opts?: { path?: string; limit?: number }) => Promise<FileList>,
  content: (id: string, opts: { path: string; max_bytes?: number }) => Promise<FileContent>,
): Client {
  return { files: { list: vi.fn(list), content: vi.fn(content) } } as unknown as Client;
}

function serverFiles() {
  const list = vi.fn(async (_id: string, opts?: { path?: string }) =>
    opts?.path === "plugins"
      ? {
          path: "plugins",
          entries: [{ name: "config.yml", dir: false, size: 12, mod_time: "x" }],
        }
      : {
          path: ".",
          entries: [
            { name: "plugins", dir: true, size: 0, mod_time: "x" },
            { name: "server.properties", dir: false, size: 20, mod_time: "x" },
          ],
        },
  );
  const content = vi.fn(async (_id: string, opts: { path: string }) => ({
    path: opts.path,
    size: 7,
    content: "motd=hi",
  }));
  return { list, content };
}

describe("Files", () => {
  afterEach(cleanup);

  it("browses a directory and reads a file", async () => {
    const { list, content } = serverFiles();
    render(<Files client={clientWith(list, content)} instanceId={INSTANCE} />);

    fireEvent.click(await screen.findByTestId("file-entry-plugins"));
    expect(await screen.findByTestId("file-entry-config.yml")).toBeTruthy();
    expect(list).toHaveBeenLastCalledWith(INSTANCE, { path: "plugins" });

    fireEvent.click(screen.getByTestId("file-entry-config.yml"));
    expect((await screen.findByTestId("file-content")).textContent).toContain("motd=hi");
    expect(content).toHaveBeenCalledWith(INSTANCE, { path: "plugins/config.yml" });
  });

  it("offers no destructive controls", async () => {
    const { list, content } = serverFiles();
    const { container } = render(<Files client={clientWith(list, content)} instanceId={INSTANCE} />);
    await screen.findByTestId("file-entry-plugins");

    const destructive = screen
      .queryAllByRole("button")
      .filter((button) => /delete|remove|upload|rename|edit|save|write|truncate/i.test(button.textContent ?? ""));
    expect(destructive).toEqual([]);
    expect(container.querySelector('input[type="file"]')).toBeNull();
    expect(container.querySelector("textarea")).toBeNull();
  });
});
