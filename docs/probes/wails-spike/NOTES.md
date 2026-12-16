# Wails v3.1.0 spike (P0.4)

Scaffold: `wails3 init -n wails-spike -t react` · CLI `wails3` v3.1.0 (installed via `go install .../cmd/wails3@v3.1.0`).

## Verified CLI facts (VERIFY-AT-P0)

- Built-in template is **`react`** (React + TypeScript + Vite), not `react-ts`; list with `wails3 init -l`.
- Init flags: `-n <name> -t <template> -d <dir> -mod <module> -git <url>`; without `-git`/`-mod` the module is `changeme` (fine for a throwaway probe).
- `wails3 build` runs: go mod tidy → icons → generate bindings → npm install → npm build → generate syso → `go build -tags production -H windowsgui`.
- The generated `Taskfile.yml` needs unix tools (`uname`, `tail`): put `C:\Program Files\Git\usr\bin` on PATH on Windows.
- Go must be on PATH for the Wails tasks (`go mod tidy` step fails otherwise).

## Automated evidence (this session)

| Check | Result |
|---|---|
| `wails3 build` | **PASS** (bin/wails-spike.exe produced) |
| `go test ./...` (spike module) | **PASS** (tray menu model + second-launch decision helpers) |
| Launch exe, 4 s liveness | **PASS** (process alive; window/tray expected) |

Implementation used: `app.SystemTray.New()` + `application.NewMenu()` + `menu.Add(label).OnClick(func(*application.Context){...})`; `SingleInstance: &application.SingleInstanceOptions{UniqueID, OnSecondInstanceLaunch}`; close-to-tray via `win.RegisterHook(events.Common.WindowClosing, func(e *application.WindowEvent){ e.Cancel(); win.Hide() })`.

## Manual checklist (needs the user at the machine)

- [ ] Tray icon appears with Show/Quit.
- [ ] Second launch focuses the first window (no second window).
- [ ] `Greet` binding round-trip renders in the React view.
- [ ] Window close minimises to tray; app keeps running.
- [ ] Tray Quit closes the UI only (daemon-independence behaviour to mirror in the real app).
- [ ] WebView2-missing behaviour (NSIS bootstrapper fallback) — only testable on a clean VM.

## Go/no-go

**GO** for Wails v3.1.0: the automated parts (scaffold, build, tests, launch) all pass on this machine. Manual tray/focus items above are pending user confirmation; if any fail, B24 applies and the daemon-served browser UI becomes an executed deliverable in P3. Recorded as orchestrator call per the plan.
