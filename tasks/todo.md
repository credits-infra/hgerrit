# Task List: `hgerrit` V1.1

## Phase 0: Environment Setup, Plan Persistence & Scaffold

### Task 0.1: Persist planning documents and initial architecture doc
**Description:** Create `tasks/plan.md`, `tasks/todo.md`, and initial `docs/architecture.md` aligned with `PRD.md` and `document-style-guard`.
**Acceptance criteria:**
- [x] `tasks/plan.md` and `tasks/todo.md` record all phases, tasks, and checkpoints
- [x] `docs/architecture.md` documents overall package layout, storage layout, and V1 boundaries
- [x] `docs/` passes `document-style-guard` phrasing check
**Verification:**
- [x] `grep -rnE '不是.*而是|并非.*而是|而非|而不是|与其说.*不如说|众所周知|显而易见' docs/ tasks/plan.md` returns empty
**Dependencies:** None
**Files likely touched:** `tasks/plan.md`, `tasks/todo.md`, `docs/architecture.md`
**Estimated scope:** Small (3 files)

### Task 0.2: Install Go toolchain (`linux-arm64`) and initialize Go scaffold
**Description:** Install official stable Go for `linux-arm64` into `~/.local/go`, configure sandbox-visible Go cache/mod paths, initialize `go.mod`, update `.gitignore`, and add minimal `cmd/hgerrit/main.go`.
**Acceptance criteria:**
- [ ] `go version` succeeds inside sandbox on `linux/arm64`
- [ ] `go.mod` uses `github.com/endcredits/hgerrit` and `go build ./...` succeeds
- [ ] `.gitignore` ignores `/hgerrit`, `*.out`, `*.test` while keeping `PRD.md`
**Verification:**
- [ ] `go build ./... && go test ./... && go vet ./...`
**Dependencies:** Task 0.1
**Files likely touched:** `go.mod`, `.gitignore`, `cmd/hgerrit/main.go`
**Estimated scope:** Small (3 files)

---

## Phase 1: Foundation Layer

### Task 1.1: Implement config loader (`internal/config`) and `docs/configuration.md`
**Description:** Add `gopkg.in/yaml.v3`, implement YAML config loading, defaults, validation, template rendering, unit tests, and `docs/configuration.md`.
**Acceptance criteria:**
- [ ] Precedence `<gitCommonDir>/hgerrit/config.yaml` > `<repoRoot>/.hgerrit.yaml` > defaults
- [ ] Validates `quorum >= 1`, `max_rounds >= 1`, unique `actor`, valid `driver`
- [ ] `docs/configuration.md` documents all fields and passes style guard
**Verification:**
- [ ] `go test -race -v ./internal/config/...`
**Dependencies:** Task 0.2
**Files likely touched:** `go.mod`, `go.sum`, `internal/config/config.go`, `internal/config/config_test.go`, `docs/configuration.md`
**Estimated scope:** Small (3-5 files)

### Task 1.2: Implement Git plumbing wrapper and lossless snapshot (`internal/gitx`)
**Description:** Implement `internal/gitx` core client (`git >= 2.20` check, `--git-common-dir` resolution, sanitized env) and lossless index snapshot via `GIT_INDEX_FILE`, syncing `docs/architecture.md`.
**Acceptance criteria:**
- [ ] Rejects git `< 2.20` and resolves identical `GitCommonDir` across worktrees
- [ ] `CaptureSnapshot` includes staged/unstaged/untracked files, honors `.gitignore`, and leaves host index and `git status` untouched
- [ ] `docs/architecture.md` updated with Git storage and snapshot details
**Verification:**
- [ ] `go test -race -v ./internal/gitx/...`
**Dependencies:** Task 0.2
**Files likely touched:** `internal/gitx/git.go`, `internal/gitx/snapshot.go`, `internal/gitx/git_test.go`, `docs/architecture.md`
**Estimated scope:** Medium (4 files)

### Task 1.3: Implement readonly worktrees, diff/interdiff, and cleanup (`internal/gitx`)
**Description:** Add detached readonly worktree management, `diff_exclude`-filtered numstat/file/full diffs, and `CloseChange`/`GC`, syncing `docs/architecture.md`.
**Acceptance criteria:**
- [ ] Detached worktrees mark regular files `0444` and clean up cleanly via `RemoveWorktree`
- [ ] Diffs apply `:(exclude)` patterns and compute interdiff between patchsets
- [ ] `docs/architecture.md` updated with worktree and lifecycle cleanup details
**Verification:**
- [ ] `go test -race -v ./internal/gitx/...`
**Dependencies:** Task 1.2
**Files likely touched:** `internal/gitx/worktree.go`, `internal/gitx/diff.go`, `internal/gitx/worktree_diff_test.go`, `docs/architecture.md`
**Estimated scope:** Medium (4 files)

### Task 1.4: Implement SQLite WAL store with `BEGIN IMMEDIATE` (`internal/store`)
**Description:** Add `modernc.org/sqlite`, initialize schema with `WAL`/`busy_timeout=5000`/`foreign_keys=ON`, implement `WithImmediateTx` and CRUD + table snapshots, syncing `docs/architecture.md`.
**Acceptance criteria:**
- [ ] Pragmas verified at runtime (`wal`, `5000`, `foreign_keys=1`)
- [ ] Concurrent goroutine writes via `WithImmediateTx` complete without `SQLITE_BUSY`
- [ ] `docs/architecture.md` documents schema and transaction semantics
**Verification:**
- [ ] `go test -race -v ./internal/store/...`
**Dependencies:** Task 0.2
**Files likely touched:** `go.mod`, `go.sum`, `internal/store/db.go`, `internal/store/repo.go`, `internal/store/store_test.go`, `docs/architecture.md`
**Estimated scope:** Medium (4-6 files)

### Checkpoint 1: Foundation
- [ ] `go test -race ./... && go vet ./...` passes
- [ ] `docs/` passes `document-style-guard` check

---

## Phase 2: Process Scheduler & Core State Machine

### Task 2.1: Implement subprocess runner and 100ms batched SSE broker (`internal/runner`)
**Description:** Implement `Broker` pub/sub and `RunCommand` with `NO_COLOR=1`, `TERM=dumb`, `HGERRIT_AGENT=1`, dual-write to `.git/hgerrit/logs/` and 100ms-batched SSE stream, syncing `docs/configuration.md`.
**Acceptance criteria:**
- [ ] Subprocess stdout+stderr merge into log file and 100ms-batched SSE events
- [ ] Injects required env vars and enforces command timeout
- [ ] `docs/configuration.md` updated with runner log and env behavior
**Verification:**
- [ ] `go test -race -v ./internal/runner/...`
**Dependencies:** Task 0.2
**Files likely touched:** `internal/runner/broker.go`, `internal/runner/runner.go`, `internal/runner/runner_test.go`, `docs/configuration.md`
**Estimated scope:** Medium (4 files)

### Task 2.2: Implement change lifecycle, `upload_patchset`, and `Verified` gate (`internal/core`)
**Description:** Implement `CreateChange`, idempotent `UploadPatchset`, `Verified` sequential execution, `exec`/`subagent` dispatch, and Executor-isolated `GetTodoFix`, syncing `docs/architecture.md`.
**Acceptance criteria:**
- [ ] `Verified` failure transitions to `EXECUTOR_FIXING` with `Verified -1` and P0 `todo_fixes` without launching reviewers
- [ ] `Verified` pass transitions to `IN_REVIEW`, launches `exec` reviewers, returns `PendingSubagents`
- [ ] `GetTodoFix` exposes zero raw reviewer threads
**Verification:**
- [ ] `go test -race -v ./internal/core/...`
**Dependencies:** Tasks 1.1, 1.3, 1.4, 2.1
**Files likely touched:** `internal/core/types.go`, `internal/core/engine.go`, `internal/core/upload_test.go`, `docs/architecture.md`
**Estimated scope:** Medium (4 files)

### Task 2.3: Implement reviewer inbox, threads, voting, quorum, and skip (`internal/core`)
**Description:** Implement `GetInbox`, `GetFileDiff`, `AddThread`, `ReplyThread` (counterexample required on disputed threads), `Vote`, and `SkipReviewer`, syncing `docs/architecture.md`.
**Acceptance criteria:**
- [ ] `reviewer_mutual_visibility` controls cross-reviewer thread visibility
- [ ] Reviewer reply to `DISPUTED` thread requires non-empty `counterexample`
- [ ] Quorum or all non-skipped votes transition `IN_REVIEW` -> `CODE_ORCHESTRATOR_TRIAGE`
**Verification:**
- [ ] `go test -race -v ./internal/core/...`
**Dependencies:** Task 2.2
**Files likely touched:** `internal/core/review.go`, `internal/core/review_test.go`, `docs/architecture.md`
**Estimated scope:** Small (3 files)

### Task 2.4: Implement triage guardrails, `Human-Override`, and export/cleanup (`internal/core`)
**Description:** Implement `GetTriageInbox`, `TriageThread` (`DISPUTE` evidence + `-2` veto lock), `FinalizeTriage`, `HumanOverride`, `ExportMarkdown`, `CloseChange`, and `GC`, syncing `docs/architecture.md`.
**Acceptance criteria:**
- [ ] `DISPUTE` requires `evidence`; `>= 2` distinct `-2` votes block `WONTFIX` and trigger `NEEDS_HUMAN`
- [ ] `round >= max_rounds` with remaining fixes triggers `NEEDS_HUMAN`
- [ ] `HumanOverride` `+1`/`-1` requires `description`, logs audit entry, and advances to `LGTM` or `EXECUTOR_FIXING`
**Verification:**
- [ ] `go test -race -v ./internal/core/...`
**Dependencies:** Task 2.3
**Files likely touched:** `internal/core/triage.go`, `internal/core/override.go`, `internal/core/triage_override_test.go`, `docs/architecture.md`
**Estimated scope:** Medium (4 files)

### Checkpoint 2: Core Engine
- [ ] `go test -race ./... && go vet ./...` passes
- [ ] `docs/` passes `document-style-guard` check

---

## Phase 3: Declarative Action Registry, Dual Channels & Parity Tests

### Task 3.1: Implement declarative action registry (`internal/actions`) and `docs/cli-and-mcp.md`
**Description:** Build struct-tag reflection generating MCP JSON Schema + CLI flags from shared parameter structs and enforce RBAC + `HumanOnly` rules, creating `docs/cli-and-mcp.md`.
**Acceptance criteria:**
- [ ] Single Go struct defines both MCP `inputSchema` and CLI flags per action
- [ ] Disallowed roles and `HumanOnly` on `ChannelMCP` are rejected by `Registry.Invoke`
- [ ] `docs/cli-and-mcp.md` documents the RBAC matrix and action catalog
**Verification:**
- [ ] `go test -race -v ./internal/actions/...`
**Dependencies:** Task 2.4
**Files likely touched:** `internal/actions/registry.go`, `internal/actions/schema.go`, `internal/actions/actions_test.go`, `docs/cli-and-mcp.md`
**Estimated scope:** Medium (4 files)

### Task 3.2: Implement MCP STDIO server and bounded `wait_for_triage` (`internal/mcp`)
**Description:** Build JSON-RPC 2.0 STDIO server locked to `--role`/`--actor`, pure stdout, filtered `tools/list`, and bounded `wait_for_triage` with `notifications/progress`, syncing `docs/cli-and-mcp.md`.
**Acceptance criteria:**
- [ ] `stdout` emits only valid JSON-RPC frames; logs go to `errOut`/debug file
- [ ] `tools/list` excludes `HumanOnly` and unauthorized role tools
- [ ] `wait_for_triage` emits progress notifications and wakes early or returns structured timeout hint
**Verification:**
- [ ] `go test -race -v ./internal/mcp/...`
**Dependencies:** Task 3.1
**Files likely touched:** `internal/mcp/server.go`, `internal/mcp/wait.go`, `internal/mcp/server_test.go`, `docs/cli-and-mcp.md`
**Estimated scope:** Medium (4 files)

### Task 3.3: Implement CLI connector and `HumanOnly` terminal guard (`internal/cli`, `cmd/hgerrit`)
**Description:** Add `golang.org/x/term`, auto-mount registry actions as kebab-case subcommands with `--json`, `logs`, `reviewer skip`, `export --md`, `HumanGuard`, and wire `cmd/hgerrit/main.go`, syncing `docs/cli-and-mcp.md`.
**Acceptance criteria:**
- [ ] All registry actions are callable via CLI with `--json`
- [ ] `HumanOnly` commands reject `HGERRIT_AGENT` env and non-TTY stdin, requiring confirmation
- [ ] `hgerrit logs <change-id> <actor>` reads raw execution logs
**Verification:**
- [ ] `go test -race -v ./internal/cli/... && go build ./...`
**Dependencies:** Task 3.1
**Files likely touched:** `go.mod`, `go.sum`, `internal/cli/cli.go`, `internal/cli/human_guard.go`, `internal/cli/cli_test.go`, `cmd/hgerrit/main.go`, `docs/cli-and-mcp.md`
**Estimated scope:** Medium (5 files)

### Task 3.4: Implement static and dynamic dual-channel parity tests (`internal/parity`)
**Description:** Add static contract scan and dynamic CLI (`--json`) vs pipe MCP parity suite verifying identical payloads, SQLite snapshots, and Git refs, syncing `docs/cli-and-mcp.md`.
**Acceptance criteria:**
- [ ] Static scan verifies 1:1 alignment across Registry, CLI, and role-filtered MCP `tools/list`
- [ ] Dynamic parity verifies identical outputs, DB snapshots, and Git refs on happy and unauthorized paths
**Verification:**
- [ ] `go test -race -v ./internal/parity/...`
**Dependencies:** Tasks 3.2, 3.3
**Files likely touched:** `internal/parity/parity_test.go`, `docs/cli-and-mcp.md`
**Estimated scope:** Small (2 files)

### Checkpoint 3: Dual Channels & Parity
- [ ] `go test -race ./... && go vet ./...` passes
- [ ] `docs/` passes `document-style-guard` check

---

## Phase 4: Lightweight On-Demand Web UI & Final E2E

### Task 4.1: Implement Web HTTP/SSE server with 32-byte token auth (`internal/web`) and `docs/web-ui.md`
**Description:** Build ephemeral localhost HTTP/SSE server with 32-byte `crypto/rand` token protection on write endpoints and arbitration auto-shutdown vs `--watch`, creating `docs/web-ui.md`.
**Acceptance criteria:**
- [ ] Write routes return `401` on missing/invalid token and `200` on valid token
- [ ] Arbitration mode shuts down server after `Human-Override`; `--watch` keeps SSE alive
- [ ] `docs/web-ui.md` documents endpoints, token mechanism, and modes
**Verification:**
- [ ] `go test -race -v ./internal/web/...`
**Dependencies:** Task 2.4
**Files likely touched:** `internal/web/server.go`, `internal/web/handlers.go`, `internal/web/server_test.go`, `docs/web-ui.md`
**Estimated scope:** Medium (4 files)

### Task 4.2: Embed offline single-file Web UI (`internal/web`, `internal/cli`)
**Description:** Query Ant Design tokens and Modern Web Guidance, vendor offline `diff2html`, build `//go:embed` single-file `index.html`, wire `hgerrit ui`, and sync `docs/web-ui.md`.
**Acceptance criteria:**
- [ ] Zero external `http://`/`https://` `<script>` or `<link>` references in `index.html`
- [ ] Implements Patchset switcher, Votes Matrix, inline diff + threads, log status folding (`RUNNING`/`DONE`/`FAILED`), and `Human-Override` bar
- [ ] `hgerrit ui` starts server, outputs `?token=` URL, and respects `HGERRIT_NO_BROWSER=1`
**Verification:**
- [ ] `go test -race -v ./internal/web/... ./internal/cli/... && go build ./...`
**Dependencies:** Tasks 3.3, 4.1
**Files likely touched:** `internal/web/embed.go`, `internal/web/assets/index.html`, `internal/web/assets/diff2html.min.css`, `internal/web/assets/diff2html.min.js`, `internal/cli/cli.go`, `docs/web-ui.md`
**Estimated scope:** Medium (5-6 files)

### Task 4.3: End-to-end integration tests (`internal/e2e_test.go`) and `README.md`
**Description:** Add full multi-round and veto-lock E2E tests plus concise `README.md` linking all `docs/`.
**Acceptance criteria:**
- [ ] E2E covers verified fail/fix -> multi-reviewer -> triage -> LGTM and 2x `-2` -> `NEEDS_HUMAN` -> Web UI override
- [ ] `README.md` and `docs/*.md` pass `document-style-guard` check
- [ ] Full binary builds cleanly and all commits use `-s` + `Model:`/`Harness:` trailers
**Verification:**
- [ ] `go test -race ./... && go vet ./... && go build -o /tmp/hgerrit ./cmd/hgerrit`
**Dependencies:** Tasks 3.4, 4.2
**Files likely touched:** `internal/e2e_test.go`, `README.md`, `tasks/todo.md`
**Estimated scope:** Small (3 files)

### Checkpoint 4: Final Release Readiness
- [ ] `go test -race ./...` passes
- [ ] `go vet ./...` passes
- [ ] `document-style-guard` grep check returns empty across `docs/` and `README.md`
- [ ] `git log` confirms every commit has `Signed-off-by:`, `Model:`, and `Harness:`
