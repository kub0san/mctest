# Fill v3 probe results (P0.3)

Run: `go test -tags=probe -v ./docs/probes/fillv3` · 2026-12-16 · PASS (12.7s)

| Probe | Result | Detail |
|---|---|---|
| Paper 26.3 latest STABLE download | **PASS** | build **277**, sha256 `7b1ede07ecd07adea3b6fa1f6438a4e05c9ad7884306f9f91529e702be66c425`, size+sha256 verified after download |
| Leaf 1.21.11 latest STABLE download | **PASS** | build **185**, sha256 `770de08e38a207e814be0154fd0bea6606b301581338a113bcfc989765977432`, size+sha256 verified |
| `/builds/latest` channel behaviour | **RECORDED** | newest Paper version 26.4 → build 70, channel **ALPHA**. The shortcut does NOT honour a STABLE filter; channel policy must filter the builds list explicitly. |
| Build-id gaps | **RECORDED** | Paper 26.3 ids are non-contiguous (e.g. 277,276,273,272,...,163,162,161,...,153,152,...,49,48,...). Never synthesise ids. |
| `go-sdk` v1.9.1 published | **PASS** | `go list -m -versions github.com/modelcontextprotocol/go-sdk` contains `v1.9.1` |
| Wails v3.1.0 available | **PASS** | `go list -m github.com/wailsapp/wails/v3@v3.1.0` resolves |

Notes for P2.1: build the provider around `downloads."server:default".{name,url,checksums.sha256,size}`, use the URL verbatim, verify sha256+size, cache by sha256, and send a non-generic User-Agent (generic clients are rejected). A 404 for a version that does not exist (e.g. Leaf 26.4 today) is a documented outcome, not proof of provider health.
