// Contract test for the hand-written wire mirror in types.ts. The fixtures are
// generated from the Go structs (internal/daemon/api/wire_contract_test.go), so
// each `satisfies` below fails `tsc` when the daemon's JSON shape drifts from
// the TS interface. Regenerate after an intentional wire change:
//
//	go test ./internal/daemon/api -run TestWireFixtures -update
import { describe, expect, it } from "vitest";
import fixtures from "./__fixtures__/wire.json";
import type * as T from "./types";

// Compile-time assertions: checked by `npm run build` (tsc), not by vitest.
export const wireContract = {
  health: fixtures.health satisfies T.Health,
  operation: fixtures.operation satisfies T.Operation,
  instance: fixtures.instance satisfies T.Instance,
  baseline: fixtures.baseline satisfies T.Baseline,
  build_artifact: fixtures.build_artifact satisfies T.BuildArtifact,
  build: fixtures.build satisfies T.Build,
  session: fixtures.session satisfies T.Session,
  credential: fixtures.credential satisfies T.Credential,
  event: fixtures.event satisfies T.Event,
  activity_page: fixtures.activity_page satisfies T.ActivityPage,
  log_chunk: fixtures.log_chunk satisfies T.LogChunk,
  file_list: fixtures.file_list satisfies T.FileList,
  reset_summary: fixtures.reset_summary satisfies T.ResetSummary,
};

describe("wire contract fixtures", () => {
  it("asserts every generated fixture", () => {
    expect(Object.keys(wireContract).sort()).toEqual(Object.keys(fixtures).sort());
  });
});
