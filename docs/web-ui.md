# Local Web UI and authentication

English | [简体中文](zh-CN/web-ui.md)

The `hgerrit` daemon embeds a loopback-only multi-repository Web UI for browsing tracked changes across local repositories, loading diffs on demand, reading external subprocess logs, and performing `Human-Override` or `reviewer-skip` actions when needed.

## Runtime and address binding

- **Multi-repository aggregation and persistence**: Running `hgerrit daemon` (or letting any CLI command auto-start it) launches the Web server on `127.0.0.1:18080` by default. The home view lists changes from all tracked repositories and updates live over `/api/events`. Submitting `Human-Override` leaves the daemon running.
- **Strict loopback binding**: `NewDaemonServer` validates `--listen` and only accepts `127.0.0.1`, `::1`, or `localhost`, rejecting `0.0.0.0`, LAN IP addresses, or external domains so local diffs and logs never leave the machine.

## Authentication mechanism

1. **Random token and atomic `ui.token` write**: On startup, the server generates a 32-byte (64-hex-character) random token using `crypto/rand`. Only after the HTTP listener successfully binds does it atomically write `ui.token` (`0600` file permissions inside a `0700` directory, defaulting to `~/.config/hgerrit/ui.token`), preventing duplicate failed starts from overwriting a live daemon's token.
2. **`HttpOnly` cookie exchange and redirect**: Visiting `GET /?token=<token>` triggers constant-time token verification, sets an `hgerrit_session` cookie (`HttpOnly: true`, `Path: /`, `SameSite: Lax`), strips `token` from the query string, and responds with `302 Found` so the secret does not stay in browser URL history.
3. **Write endpoint validation**: Mutating routes (`override` and `reviewer-skip`) check the `hgerrit_session` cookie, `X-HGerrit-Token` header, and `token` query parameter using `subtle.ConstantTimeCompare`, returning HTTP `401` on failure.

## HTTP and SSE endpoints

### Pages, static assets, and MCP

| Path | Method | Description |
| --- | --- | --- |
| `/` | `GET` | Serves the embedded Web UI HTML shell; exchanges a valid `?token=` for an `hgerrit_session` cookie via `302` redirect |
| `/assets/*` | `GET` | Serves embedded offline static assets (`app.css`, ES modules under `js/`, and `diff2html` stylesheet/script) |
| `/mcp/{role}/{actor}` | `POST`, `DELETE` | Streamable HTTP MCP endpoints routed by role, actor, and `cwd` (see [CLI and MCP guide](cli-and-mcp.md)) |

### Multi-repository data and action routes

| Path | Method | Description |
| --- | --- | --- |
| `/api/changes` | `GET` | Lists changes across all known repositories (`NEEDS_HUMAN` pinned first, then reverse chronological) |
| `/api/events` | `GET` | Global SSE stream emitting `GlobalEvent` frames (`repo_id`, `repo_name`, and `event`) |
| `/api/repos/{repo_id}/changes/{id}` | `GET` | Returns full change details, repository metadata, live watch flags, and `can_write` (whether the caller holds a valid session token) |
| `/api/repos/{repo_id}/changes/{id}/diff` | `GET` | Accepts `from` and `to`; `stats_only=1` returns file stats only, and `file=<path>` loads a single file diff on demand |
| `/api/repos/{repo_id}/changes/{id}/logs/{ps}/{actor}` | `GET` | Returns execution logs (`log` is the sanitized UTF-8 tail capped at the last 256 KiB covering `[log_offset, size)`, `log_offset` is its starting byte offset, `size` is the full sanitized UTF-8 byte count aligned with SSE `LogChunk` offsets, `truncated` indicates whether earlier output was dropped, plus `exists`) and parsed JSONL metadata (`format`, `current_activity`, `step_count`, `steps`). Live SSE `LogChunk` frames emit at most one event per 100 ms flush capped at the trailing 256 KiB, so clients repair any offset gap (`offset > received`) via this endpoint |
| `/api/repos/{repo_id}/changes/{id}/override` | `POST` | Authenticates the caller and runs `Human-Override` (`+1` or `-1`) |
| `/api/repos/{repo_id}/changes/{id}/reviewer-skip` | `POST` | Authenticates the caller and skips a reviewer actor, re-evaluating quorum |

## UI layout and interactive behavior

The HTML page, ES modules, and `diff2html` assets are compiled into the `hgerrit` binary via `//go:embed`. To avoid blocking first paint on restricted or offline networks, `Google Sans Flex` and `Noto Sans SC` are injected asynchronously from Google Fonts (`fonts.googleapis.com` / `fonts.gstatic.com`, centrally allowlisted in tests) with `referrerPolicy="no-referrer"` and full system-font fallbacks (note: when online, font requests remain visible to Google from the client IP). The UI follows Material Design 3 Expressive semantic tokens with automatic `prefers-color-scheme: dark` support:

- **Multi-repository home view (`#/`):** Displays `Subject / ID`, `Repo`, `Status`, `PS`, `V`, `CR`, and `Updated` in a Gerrit-style table, highlighting `NEEDS_HUMAN` rows at the top and collapsing into labeled cards on narrow screens.
- **Search and quick filters**: The search box supports in-memory `status:`, `repo:`, `is:open`, `is:closed`, `actor:`, and free-text matching alongside `Needs Human`, `Active`, and `All` quick filters.
- **Cross-repository escalation banner**: While inspecting one change, `/api/events` continues listening globally; if another repository enters `NEEDS_HUMAN`, a dismissible top banner provides a direct jump link without interrupting your current view.
- **Detail view app bar, Change Header, and full-width sections**: The sticky top app bar holds navigation, the `From`/`To` patchset switcher (`Base` or `PS<N>`), and `Refresh` without being inflated by long titles. Below it, the Change Header renders repository/state/round metadata and the full-width change title, followed by full-width stacked `Votes Matrix` (`Verified`, `Code-Review`, and `Human-Override`, clamping long notes to 3 lines with a `Show more` toggle and showing `Skip` buttons only when `can_write` is true) and `Execution & Logs` sections.
- **On-demand and responsive diffs**: Opening a change or switching patchsets requests `stats_only=1` first so large diffs never block initial page rendering. You can click **View Diff** on individual files to render with `diff2html` on demand or click **Load All Diffs** for the full patchset. Desktop supports `Unified` and `Side-by-Side` modes, while screens `<= 960 px` switch to `Unified` with horizontal scrolling inside each file card and wrapped file paths.
- **Execution log visibility**: Execution & Logs displays `verified` and `driver: "exec"` subprocess runs while hiding `driver: "subagent"` entries (whose status remains visible in the Votes Matrix). Each run card stays collapsed by default, showing a single-line GitHub Actions-style status bar (`Current running: ...` while active or `Last activity: ...` after completion) and step counter. Clicking **Expand** opens a drawer with `Steps` (collapsible per-step cards inside a bounded scrollable list updated live over SSE) and `Raw Log` views (`verified` `DONE` runs collapse to a single status pill with a raw log toggle). To keep browser memory bounded, the live `Raw Log` view retains at most the last 256 KiB (trimmed at 320 KiB on UTF-8 codepoint boundaries) and displays a truncation notice when earlier output is dropped.
- **Threads and token-gated human decision bar**: Unresolved threads (`OPEN`, `DISPUTED`) start expanded while resolved threads (`RESOLVED`, `WONTFIX`) collapse by default; thread bodies, replies, and triage rationales render structured Markdown safely via pure DOM nodes (`createElement`/`textContent`, never `innerHTML`) with separated `Fix:` sections. The sticky `Human-Override` footer bar (requiring a `description` and native `<dialog>` confirmation) and `Skip` buttons appear only when authenticated (`can_write: true`, e.g., opened via `hgerrit ui`); unauthenticated read-only sessions hide them completely.

## Boundaries and limitations

- The Web UI binds only to local loopback interfaces and does not support deployment as a shared LAN or public server.
- Write actions (`override` and `reviewer-skip`) rely on host file permissions (`0600` on `ui.token`). The read-only `/api/*` endpoints do not check `ui.token`, and validate a loopback `Host` (`127.0.0.1`, `localhost`, or `[::1]` only; custom `/etc/hosts` aliases are rejected) plus an empty or exact same-origin `Origin` (matching `http` scheme, host, and port) to block DNS rebinding and cross-origin reads. The `/mcp/{role}/{actor}` endpoints also omit `ui.token`, while rejecting any `Origin` header, non-loopback or empty `Host`, and non-`application/json` `POST` bodies. Consequently, `hgerrit` does not isolate multiple UNIX users on the same host and should only run on a trusted single-user machine.
- When `HGERRIT_NO_BROWSER=1` is set, `hgerrit ui` prints the tokenized URL to stdout without launching a host browser.
