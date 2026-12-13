# CLI and MCP guide

English | [简体中文](zh-CN/cli-and-mcp.md)

`internal/actions` serves as the single interface definition layer for `hgerrit`. Using Go struct tags, it derives both MCP JSON schemas and CLI subcommand flags while enforcing caller role permissions and `HumanOnly` restrictions in one place. Whether you invoke `hgerrit` from the CLI or over MCP, both channels execute the same underlying logic and produce identical state transitions and JSON payloads.

## Role permission matrix

| Action (MCP tool) | CLI subcommand | Allowed roles | `HumanOnly` | Description |
| --- | --- | --- | --- | --- |
| `create_change` | `create-change` | `orchestrator`, `human` | No | Initializes a new change anchored at current `HEAD` |
| `list_changes` | `list-changes` | All roles | No | Lists all changes in the target repository |
| `get_change` | `get-change` | `orchestrator`, `human` | No | Returns full change details, votes, runs, and audit logs |
| `upload_patchset` | `upload-patchset` | `orchestrator`, `executor`, `human` | No | Captures snapshot, runs `Verified` checks, and dispatches reviewers |
| `get_todo_fix` | `get-todo-fix` | `orchestrator`, `executor`, `human` | No | Returns active fix instructions from triage or `Verified` failures |
| `get_inbox` | `get-inbox` | `reviewer`, `human` | No | Returns worktree path, diff stats, interdiff, and allowed threads |
| `get_file_diff` | `get-file-diff` | `orchestrator`, `reviewer`, `human` | No | Returns unified diff for one file or between patchsets |
| `get_triage_inbox` | `get-triage-inbox` | `orchestrator`, `human` | No | Returns all threads, votes, and `-2` veto lock status for triage |
| `add_thread` | `add-thread` | `reviewer`, `human` | No | Adds a line-level review thread on the active patchset |
| `reply_thread` | `reply-thread` | `orchestrator`, `reviewer`, `human` | No | Replies to a thread (`counterexample` required for reviewers on `DISPUTED`) |
| `vote` | `vote` | `reviewer` | No | Submits a `Code-Review` vote (`-2`, `-1`, `+1`, or `+2`) |
| `triage_thread` | `triage-thread` | `orchestrator`, `human` | No | Records a triage decision (`ACCEPT`, `DISPUTE`, or `WONTFIX`) |
| `finalize_triage` | `finalize-triage` | `orchestrator`, `human` | No | Applies triage decisions and advances change state |
| `wait_for_triage` | `wait-for-triage` | `orchestrator`, `human` | No | Blocks until quorum is met or human escalation triggers |
| `export_md` | `export-md` | `orchestrator`, `human` | No | Exports a Markdown summary suitable for Pull Request descriptions |
| `human_override` | `human-override` | `human` | Yes | Records a human decision (`+1` approve or `-1` return for fixes) |
| `reviewer_skip` | `reviewer-skip` | `human` | Yes | Skips an unresponsive reviewer and re-evaluates quorum |
| `close_change` | `close-change` | `human` | Yes | Removes refs and worktrees and marks the change `CLOSED` |
| `gc` | `gc` | `human` | Yes | Cleans up orphaned worktrees from closed changes |

## Streamable HTTP MCP transport

When `hgerrit daemon` starts its HTTP server, it mounts Streamable HTTP MCP endpoints at `http://127.0.0.1:18080/mcp/{role}/{actor}` without spawning any intermediate STDIO proxy process:

- **Identity and role binding via URL path**: `{role}` only accepts `orchestrator`, `executor`, or `reviewer` (`human` returns `403 Forbidden`), and `{actor}` undergoes URL/filename character validation (rejecting `/`, `\`, `..`, and whitespace). `tools/list` returns only non-`HumanOnly` actions permitted for that role.
- **Dynamic repository routing via `cwd`**: Every HTTP MCP tool's `inputSchema` includes a required `cwd` string parameter instructing the caller to supply the absolute path to its Git repository or worktree (run `pwd` or `git status` if unsure). The daemon resolves and mounts the repository automatically, letting a single global MCP entry serve multiple local repositories.
- **Stateless protocol handling**: `POST /mcp/{role}/{actor}` handles `initialize` (returning a random `Mcp-Session-Id` header for client compatibility without validating or persisting sessions on the server), `ping`, `tools/list`, and `tools/call`. JSON-RPC notifications without an `id` (such as `notifications/initialized`) return `202 Accepted` with an empty body, and `DELETE /mcp/{role}/{actor}` returns `204 No Content`.
- **`wait_for_triage` timeout and progress streaming**: When `Accept: text/event-stream` and `_meta.progressToken` are provided, `wait_for_triage` streams vote progress notifications over SSE and wakes up immediately when quorum or escalation is reached. If your agent harness supports early wakeup on tool completion, set `timeout_sec` to the maximum duration your harness allows; otherwise omit it or use at least `90` seconds.

## CLI commands and human-operation protection

The CLI maps each registry action to a kebab-case subcommand and communicates with the daemon over a Unix Domain Socket. If you pass a relative path to `--repo`, the CLI converts it to an absolute path in the caller's working directory before sending the request.

- **Daemon auto-start**: Running `hgerrit` against a stopped daemon automatically launches `hgerrit daemon` in the background before executing your command (disable with `HGERRIT_NO_AUTOSTART=1`).
- **Common global flags**: `--json`, `--role`, `--actor`, `--repo <path>`, `--socket <path>`.

Built-in management commands:

- `hgerrit daemon [--foreground] [--listen 127.0.0.1:18080] [--socket <path>] [--idle-timeout 10m]`: Starts the user-level persistent daemon (detached by default, or foreground logging with `--foreground`).
- `hgerrit daemon status`: Reports the running daemon's PID, HTTP listen address, `ui.token` path, and mounted repositories (never triggers auto-start).
- `hgerrit logs <change-id> <actor> [--patchset N]`: Reads plain-text subprocess logs from `.git/hgerrit/logs/`, validating `change_id` and `actor` paths and capping output at `12 MB`.
- `hgerrit reviewer skip --change-id <id> --actor <name>`: Convenience alias for `reviewer-skip`.
- `hgerrit export --md --change-id <id>`: Convenience alias for `export-md`.
- `hgerrit ui [--change <id>]`: Reads the daemon's `ui.token` and opens the local multi-repository Web UI (or jumps directly to `--change`).

Before executing `HumanOnly` commands (`human-override`, `reviewer-skip`, `close-change`, `gc`), the local `HumanGuard` verifies two conditions before contacting the daemon:

1. Rejects the command if `HGERRIT_AGENT` is set in the environment, preventing spawned agent subprocesses from invoking human-only operations.
2. Uses `golang.org/x/term` to verify stdin is an interactive TTY (`isatty`) and prompts for explicit confirmation.

## CLI and MCP parity tests

The `internal/parity` package enforces consistency across the CLI (UDS) and Streamable HTTP MCP channels at two levels:

- **Static contract check**: Compares the action registry, CLI `--help` output, JSON schemas, and HTTP MCP `tools/list` output (including injected `cwd`) for every role, confirming all `HumanOnly` tools remain hidden on MCP and `human` is rejected.
- **Concurrent state check**: Mounts two independent temporary repositories inside one daemon, runs the full review workflow and unauthorized-role checks through CLI (UDS) on one repo and HTTP MCP (`/mcp/{role}/{actor}`) on the other, and asserts identical responses, SQLite table snapshots, and `refs/hgerrit/*` tree SHAs.

Run the parity suite from the repository root:

```bash
go test -race -v ./internal/parity/...
```

## Boundaries and limitations

- `HumanOnly` actions can only run from a human interactive terminal or a token-authenticated local Web UI request; MCP blocks them at both the HTTP endpoint and registry layers.
- Callers with the `executor` role can only invoke `list_changes`, `upload_patchset`, and `get_todo_fix`, and cannot read raw reviewer line comments or votes.
- To keep local static MCP configuration simple, `/mcp/{role}/{actor}` does not check `ui.token`; instead, the server rejects requests carrying an `Origin` header, a non-loopback or empty `Host` header, or a `POST` request whose `Content-Type` is not `application/json`, blocking browser CSRF and DNS rebinding attacks.
