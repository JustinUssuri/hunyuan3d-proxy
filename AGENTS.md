# hunyuan3d-proxy (`AGENTS.md`)

- **Codebase role:** Forked pure-Go HTTP reverse proxy, Web console, and Streamable HTTP MCP server for Tencent Hunyuan 3D (`3d.hunyuan.tencent.com`) + official Tencent Cloud `ai3d` API.
- **Business & Strategy SSOT (Sync):** `N/A (--no-sync)`
- **Created:** `2026-12-03`

## Commands

- Install dependencies: Pure Go (`go.mod`, Go 1.22+ stdlib only; no Node/JS build toolchain)
- Dev server: `PORT=8812 DATA_DIR="$PWD/data" UPSTREAM="https://3d.hunyuan.tencent.com" go run .` (or `./scripts/start.sh`)
- Build: `go build -o hunyuan3d-proxy .` (do not commit build binaries)

## Testing & Lint

- Format / Vet: `gofmt -w .` and `go vet ./...`
- Tests: `go test -v ./...` (all unit & HTTP smoke tests run offline with `httptest` and stub seams)

## Architecture Map

- `main.go`, `config.go`, `routes.go`, `proxy.go`, `respond.go`, `helpers.go` — HTTP server, reverse proxies (`main`/`concept`), CORS, response envelope `{ok,data,error}`, sensitive-field redaction
- `signature.go` — Main-site HMAC-SHA256 query signer (`Hf6d6KFB3D`)
- `jar.go`, `login.go`, `login_qr.go`, `wxlogin.go` — Pure-Go cookie jar (`data/cookies.json`) & WeChat QR / Cookie import login
- `credits.go`, `assets.go` — Independent `main` vs `concept` credit queries & unified asset board
- `text3d.go`, `texture3d.go`, `image3d.go` — Go wrappers for text-to-3D, two-stage PBR texture painting, and image-to-3D (COS upload + single/multi-view geometry + `worksId` status polling)
- `cloud.go` — Official Tencent Cloud `ai3d` TC3-HMAC-SHA256 proxy (`/api/cloud/*`)
- `mcp.go`, `mcp_tools.go`, `mcp_http.go` — Built-in Streamable HTTP MCP server (`POST /mcp`)
- `web/` — Static Web console (`index.html`, `docs.html`, `openapi.json`, `ui/*`)
- `scripts/` — Startup scripts (`start.sh`, `start.ps1`, `start.bat`)
- `docs/` — Reverse-engineering notes, signature docs, proxy API & MCP docs
- `.agents/` — Workspace agent hooks & custom skills

## Code Style & Boundaries

- Keep functions small, modular, and strictly typed; do not introduce `node_modules` or browser automation (`login*.go` is pure protocol).
- Keep `web/openapi.json` and `ui_smoke_test.go` in sync whenever adding or changing HTTP routes.
- Concept 3D generation on `v3.0`/`v3.1`/`v3.5` is two-stage: geometry (`materials=0` white mesh) -> texture (`image2texture_v31` or `texture_edit_local` + `editType:1` on UV-unwrapped FBX; never `text2texture_v31`). Concept `v3.6` supports inline `enableTexture: true`.
- Never commit `data/cookies.json`, `.env`, `.env.local`, API keys, private keys, or customer PII.
- MCP must never expose account/cookie/credit mutation tools (`hunyuan_health` must not return `cookieCount`/`sessionLike`); keep `HOST` bound to `127.0.0.1` unless `MCP_HTTP_TOKEN` is configured.

## Git & Cross-Repo Sync Workflow

- Single Source of Truth (SSOT): keep architecture, schemas, commands, and code specs in this repo (`README.md` / `AGENTS.md`).
- Automated guards active: `.git/hooks/pre-commit` (secret + `AGENTS.md` path drift check) and `.agents/hooks.json` (`Stop` harness check).
