import { describe, expect, it } from "vitest";
import { ApiError } from "../api/client";
import { classifyError, fromData } from "./state";

describe("ui state helpers", () => {
  it("maps empty payloads to empty and others to ready", () => {
    expect(fromData([])).toEqual({ kind: "empty" });
    expect(fromData(null)).toEqual({ kind: "empty" });
    expect(fromData([1])).toEqual({ kind: "ready", data: [1] });
  });

  it("classifies auth refusals as denied", () => {
    const err = new ApiError({ code: "FORBIDDEN_SCOPE", message: "no", status: 403 });
    expect(classifyError(err).kind).toBe("denied");
  });

  it("classifies a stale daemon from the bootstrap error", () => {
    expect(classifyError(new Error("STALE_DAEMON: running dev, expected 1.0")).kind).toBe("stale");
  });

  it("classifies network and server failures as disconnected", () => {
    expect(classifyError(new TypeError("fetch failed")).kind).toBe("disconnected");
    const err = new ApiError({ code: "INTERNAL", message: "boom", status: 500 });
    expect(classifyError(err).kind).toBe("disconnected");
  });
});
