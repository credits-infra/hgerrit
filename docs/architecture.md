# `hgerrit` system architecture

English | [简体中文](zh-CN/architecture.md)

`hgerrit` is a code review engine that runs directly inside a local Git repository's `.git/hgerrit/` directory. Built around the core state engine (`internal/core`) and unified action registry (`internal/actions`), it provides lossless patchset snapshots, interdiffs, dual-axis voting, a Streamable HTTP MCP server, and a multi-repository Web UI inside a persistent user-level daemon. Automated reviews run in the background; if reviewers cannot reach agreement within the configured rounds or cast multiple `-2` vetoes, the system moves to `NEEDS_HUMAN` so you can open the local Web UI to inspect diffs and make the final decision.

## Layered modules and communication paths

The entire system compiles to a single `hgerrit` binary. The CLI communicates with the persistent daemon over a UDS socket, while agents connect through the daemon's Streamable HTTP MCP endpoints. Both channels share the same underlying engine:

```text
cmd/hgerrit
  └── internal/cli            # CLI client (connects to the daemon over UDS and auto-starts it if stopped)
        └── internal/daemon   # User-level persistent service (RepoEngine pool, single-writer lock, UDS RPC, global event hub)
              ├── internal/mcp      # Streamable HTTP MCP handler (/mcp/{role}/{actor}, routes repositories by cwd)
              ├── internal/web      # Local HTTP + SSE server and embedded frontend UI (HTML shell + CSS + ES modules)
              └── internal/actions  # Unified registry (generates MCP schemas, CLI flags, and role checks from struct tags)
                    └── internal/core     # State machine, dual-axis voting, anti-loop rules, and visibility isolation
                          ├── internal/config # YAML config loading, actor validation, and template rendering
                          ├── internal/gitx   # Git plumbing wrappers, temporary-index snapshots, and read-only worktrees
                          ├── internal/store  # SQLite WAL persistence with BEGIN IMMEDIATE transactions
                          └── internal/runner # Dual-sink subprocess logging and 100 ms batched SSE broadcasting
  └── internal/parity         # Parity tests across CLI (UDS) and Streamable HTTP MCP
```

## Technology stack

| Layer | Choice | Notes |
| --- | --- | --- |
| Runtime | Go (`github.com/endcredits/hgerrit`) | Single-binary delivery using the Go standard library for CLI, HTTP/SSE, JSON-RPC, and UDS |
| Persistence | `modernc.org/sqlite` | Pure-Go SQLite driver without CGO for straightforward cross-platform builds |
| Config and terminal | `gopkg.in/yaml.v3`, `golang.org/x/term` | Parses YAML configuration and verifies an interactive TTY before running human-only commands |
| Version control | Host `git >= 2.20` | Maintains custom refs and read-only worktrees via low-level Git plumbing commands |
| Frontend UI | `//go:embed` HTML shell, CSS, native ES modules + offline `diff2html` | Built with Material Design 3 Expressive semantic tokens and standard Web APIs; asynchronously loads Google Fonts (`no-referrer`) with full system-font fallbacks |

## Runtime storage layout

Repository review state and user-level daemon metadata are stored separately with distinct responsibilities:

### Repository review directory

All review data for a repository resides under the shared `.git/hgerrit/` directory resolved via `git rev-parse --git-common-dir`:

```text
.git/hgerrit/
├── config.yaml                    # Optional repository-private config (takes precedence over root .hgerrit.yaml)
├── state.db                       # SQLite state database (WAL mode)
├── worktrees/<change-id>/ps<N>/   # Read-only detached worktree (write permission bits stripped, files 0444)
└── logs/<change-id>/ps<N>/        # Plain-text execution logs for Verified and external exec reviewer subprocesses
```

When you invoke `hgerrit` from the main repository root, a subdirectory, or any linked `git worktree`, it resolves the same `.git/hgerrit/` directory using `--git-common-dir` combined with `filepath.EvalSymlinks`, ensuring every working tree shares the same state database.

### User-level daemon configuration and socket paths

The user-level daemon stores its connection files and runtime metadata in the following locations:

- **Configuration directory**: Checks `HGERRIT_CONFIG_DIR`, then `$XDG_CONFIG_HOME/hgerrit`, and defaults to `~/.config/hgerrit/` with `0700` permissions. It stores the visited repository registry `repos.json` (`0600`), background log `daemon.log` (`0600`), and Web UI authentication token `ui.token` (`0600`).
- **UDS socket path**: Checks the `--socket` flag, then `HGERRIT_SOCKET`. On macOS, it defaults to `~/Library/Caches/hgerrit/daemon.sock`. On Linux, it uses `$XDG_RUNTIME_DIR/hgerrit.sock` when set, or falls back to `/tmp/hgerrit-<uid>/daemon.sock` (directory `0700`, socket file `0600`).

## User-level daemon and multi-repository scheduling

```text
CLI client ──(UDS newline-delimited JSON frames)──┐
                                                  ▼
                                            hgerrit daemon
                                                  ├── Pool (RepoEngine cache keyed by gitCommonDir)
                                                  ├── GlobalHub (cross-repo in-memory event bus)
                                                  └── HTTP Server (127.0.0.1:18080)
                                                        ├── Web UI + SSE (/ and /api/...)
                                                        └── Streamable HTTP MCP (/mcp/{role}/{actor})
```

1. **Auto-start and repository routing**: When a CLI command fails to reach the default UDS socket, it silently starts `hgerrit daemon` in the background (set `HGERRIT_NO_AUTOSTART=1` to disable auto-start in tests). When the daemon receives `cwd`/`--repo` over UDS or `cwd` in an HTTP MCP tool call, it resolves `git rev-parse --git-common-dir` and symlinks to derive a short hash `repo_id`. On first access to a repository, `Pool` opens its SQLite database and configuration and injects the current HTTP base URL; subsequent requests reuse the cached `RepoEngine`.
2. **Reference counting and single-writer serialization**: Before accessing a `RepoEngine`, requests call `Acquire` to increment active reference counts and update the last-used timestamp, then call `Release` when finished. State-mutating operations within the same repository serialize on `writeMu`, while read-only queries and blocking `wait_for_triage` calls run concurrently.
3. **Idle eviction and duplicate directory names**: A background reaper periodically scans mounted repositories and closes and unmounts a repository only when it has no active operations, no `RUNNING` subprocesses, no active SSE subscribers, and has been idle longer than `--idle-timeout` (default `10m`). The daemon also prunes deleted repository paths from disk records and appends a parent directory name when two tracked repositories share the same basename.
4. **Ordered startup and safety limits**: The daemon initializes strictly in the order "bind UDS socket -> start HTTP server, write `ui.token`, and mount `/mcp/` -> accept UDS connections". This prevents duplicate daemon launches from overwriting an active server's `ui.token` and ensures HTTP endpoints and tokens are ready as soon as UDS responds. Single UDS frames are capped at `16 MB`, `logs` queries validate `change_id` and `log_actor` path safety and cap output at `12 MB`, and shutdown waits for the UDS accept loop and active requests before closing the pool.

## Lossless Git snapshots and read-only worktrees

`internal/gitx` wraps host `git` commands (verifying `git >= 2.20` at startup). To prevent local Git configuration from altering machine-readable output, every subprocess receives `LC_ALL=C`, `GIT_PAGER=cat`, `GIT_TERMINAL_PROMPT=0`, and `-c core.quotepath=false -c diff.external=`.

Each `upload_patchset` call captures a lossless snapshot without modifying your working tree or staging index:

1. Records the baseline commit under custom ref `refs/hgerrit/<change-id>/base`, creating no branches under `refs/heads/*`.
2. Copies the real `.git/index` into a temporary index file, sets `GIT_INDEX_FILE` to that temporary file, and runs `git add -A` and `git write-tree` while honoring `.gitignore`.
3. Uses `git commit-tree` to create a snapshot commit anchored on the baseline and updates `refs/hgerrit/<change-id>/ps<N>`, leaving your `.git/index` and `git status` untouched.

Worktrees and diff generation enforce the following safeguards:

- **Read-only worktree isolation**: `EnsureWorktree` checks out a detached worktree under `.git/hgerrit/worktrees/<change-id>/ps<N>` and removes write permission bits (`0444`) so concurrent reviewers cannot accidentally modify source files. During deletion, `RemoveWorktree` restores write bits before running `git worktree remove --force`.
- **Noise filtering and interdiffs**: Stats and diffs pass `--no-ext-diff` and translate `diff_exclude` entries into `:(exclude)` pathspecs. On subsequent rounds, the engine diffs `ps(N-1)` against `psN` to produce an incremental interdiff.
- **Ref and directory cleanup**: `close_change` removes a change's worktrees and `refs/hgerrit/<change-id>/*` refs; `gc` scans for and cleans up orphaned worktree directories left by closed changes.

## SQLite state persistence

`internal/store` uses the pure-Go `modernc.org/sqlite` driver to persist state in `<git-common-dir>/hgerrit/state.db` and enforces three PRAGMAs on initialization:

- `PRAGMA journal_mode = WAL`
- `PRAGMA busy_timeout = 5000`
- `PRAGMA foreign_keys = ON`

Every write runs inside `WithImmediateTx` (`BEGIN IMMEDIATE`) to acquire the write lock at transaction start and prevent lock-upgrade conflicts across concurrent callers. The schema consists of 8 core tables: `changes`, `patchsets`, `threads`, `thread_replies`, `votes`, `todo_fixes`, `reviewer_runs`, and `audit_logs`.

## Core state machine and review mechanics

`internal/core` manages 8 lifecycle states (`INIT`, `VERIFYING`, `EXECUTOR_FIXING`, `IN_REVIEW`, `CODE_ORCHESTRATOR_TRIAGE`, `LGTM`, `NEEDS_HUMAN`, and `CLOSED`). When build or test checks fail, the change returns straight to the Executor without invoking reviewers:

```text
INIT ──► VERIFYING ──(Fail: Verified -1)──► EXECUTOR_FIXING
             │                                     ▲
       (Pass: Verified +1)                         │ (ACCEPT items or human -1)
             ▼                                     │
         IN_REVIEW ──(Quorum met)──────► CODE_ORCHESTRATOR_TRIAGE
                                                   │
                                    ┌──────────────┴──────────────┐
                                    ▼                             ▼
                                  LGTM                       NEEDS_HUMAN
```

Core rules:

- **Idempotent re-upload**: Calling `upload_patchset` in `VERIFYING` or `IN_REVIEW` when the working tree SHA matches the latest patchset immediately returns the existing patchset and pending subagents without re-running checks or reviews.
- **Executor visibility isolation**: `get_todo_fix` returns only triaged fix instructions or `Verified` failure summaries, hiding raw reviewer comments and vote details from the Executor.
- **Vote completeness check**: An external `driver: "exec"` reviewer process that exits with code `0` without recording a `Code-Review` vote for the current patchset is still marked `FAILED`.
- **Reviewer visibility and counterexamples**: `get_inbox` respects `reviewer_mutual_visibility` when returning same-round threads. Once the Orchestrator marks a thread `DISPUTED`, a reviewer persisting that objection in `reply_thread` must supply a reproducible `counterexample`.
- **Quorum and skipping**: When valid `Code-Review` votes reach `quorum`—or all non-skipped reviewers have voted—the change advances to `CODE_ORCHESTRATOR_TRIAGE`. A human operator can run `reviewer-skip` to unblock stalled reviewers and re-evaluate quorum.
- **Triage guards and human escalation**: Marking a thread `DISPUTE` requires concrete `evidence`. If at least two reviewers cast `-2` on the current patchset, `WONTFIX` is blocked. Exceeding `max_rounds` with remaining accepted fixes transitions the change to `NEEDS_HUMAN`.
- **Human decision**: `human-override` in the Web UI or an interactive TTY immediately logs an audit entry and moves the change to `LGTM` (`+1`), or writes the required `description` as a `P0` item in `todo_fixes` and returns the state to `EXECUTOR_FIXING` (`-1`).

## Boundaries and limitations

- All state records, execution logs, and custom Git refs remain inside local `.git/hgerrit/` directories; cross-host synchronization and remote Gerrit protocols are not supported.
- The host requires `git >= 2.20`, and any binary referenced by a `driver: "exec"` reviewer command must be available on `PATH`.
- The local Web UI focuses on patchset diffs, subprocess logs, review threads, and `Human-Override` decisions; it does not provide full repository file browsing or global code search.
