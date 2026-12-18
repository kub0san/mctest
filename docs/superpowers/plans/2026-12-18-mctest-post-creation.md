# mctest post-creation plan (DRAFT)

Status: DRAFT seeded at the end of the build session (2026-12-18). Per the
project workflow this becomes a real plan only after brainstorming with the
owner; the phase structure below is a proposal, not a commitment.

## Inputs

- Design: `docs/superpowers/specs/2026-12-16-mctest-design.md` (§20 roadmap)
- Deferred work: `docs/superpowers/followups.md`
- Execution ledger: `.superpowers/sdd/2026-12-16-mctest-implementation-plan/progress.md`

## Candidate workstreams

1. **Finish the migration** (required before the tool replaces the old server):
   green the gates, run `migrate cutover --confirm` with the owner watching,
   delete `C:\Tools\global-test-server-26.3` (A3), flip runtime launchers and
   MCP configs, and make `tools/check-docs.ps1 -Cutover` pass.
2. **Close the parked review items** (followups #4, #7, #15, #18).
3. **P7 Craftwire polish**: role/tool-group restrictions from the capability
   audit, scenario reuse, eval toggles, `wait_for{expr}` residual gap.
4. **P8+ features** (design §20): more server providers (Purpur/Spigot/Folia/
   Vanilla after endpoint verification), own scenario engine + reports if a
   Craftwire gap is proven, performance baselines, Docker execution backend,
   headless CI mode, MCP resources phase 2.
5. **Naming/cleanup pass**: qcart flags, `authmePAL` references, any other
   drift the audits found.

## Open questions for the owner (brainstorming)

- Does "post-creation" mean "finish the migration and retire the old server
  first", or "grow the tool's features first"?
- Which P8+ item matters most for daily use (multi-version testing is the
  design's own recommendation)?
- Is the desktop app going to become the daily driver, or is the CLI/MCP the
  primary interface (it changes where effort goes in P7/P8)?
