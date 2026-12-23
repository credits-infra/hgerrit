# AGENTS.md

Repository guidelines for AI coding agents working in `hgerrit`.

## Repository Map

- `cmd/hgerrit` — CLI entrypoint.
- `internal/actions` — High-level operations shared by CLI, MCP, and Web handlers.
- `internal/cli` — Command-line flags and subcommands.
- `internal/config` — `.hgerrit.yaml` schema, defaults, and validation.
- `internal/core` — Change state machine, triage, quorum, review dispatch, and human gates.
- `internal/daemon` — Background daemon lifecycle and multi-repo pool.
- `internal/gitx` — Git ref, worktree, snapshot, and diff helpers.
- `internal/mcp` — MCP server tools and request guards.
- `internal/parity` — Parity checks across CLI/MCP/Web surfaces.
- `internal/runner` — Subprocess execution, activity-aware watchdogs, broker events, and JSONL stream parsing.
- `internal/store` — SQLite persistence layer.
- `internal/web` — HTTP API, SSE streaming, and embedded UI (`internal/web/assets/index.html`).
- `docs/` & `docs/zh-CN/` — Bilingual documentation.
- `skills/hgerrit/` — Bilingual agent skill guides (`SKILL.md`, `SKILL.zh-CN.md`).

## Small, Atomic Changes

- Keep each commit and `hgerrit` change focused on **one logical concern**.
- Separate bug fixes, features, refactors, config changes, and documentation updates into distinct commits/reviews.
- Target **~100–300 lines** per commit or change. Split changes over ~500 lines into small vertical slices rather than batching unrelated edits together.
- When addressing a backlog of issues, fix them **one by one** (implement -> verify -> review/commit -> next issue).

## Commit Messages & Required Trailers

Use Conventional Commits:

```text
<type>(<scope>): <concise imperative summary>

<optional body explaining why, not just what>

Model: <model display name>
Harness: <harness name, e.g. Antigravity CLI / Claude Code / Codex / Pi>
Signed-off-by: <author name and email via git commit -s>
```

Common types: `feat`, `fix`, `refactor`, `test`, `docs`, `chore`, `ci`.

Every agent-authored commit MUST include:
- `Model:` — Exact model display name used to produce the commit.
- `Harness:` — Agent harness used to execute the session.
- `Signed-off-by:` — Added with `git commit -s`.

## Verification Gate

Run before committing or uploading a patchset:

```bash
go test -race ./...
go vet ./...
go build ./cmd/hgerrit
```

- Never skip tests, weaken assertions, or silence linter/vet checks just to pass.
- Add focused regression tests alongside bug fixes.

## `hgerrit` Review Workflow & Guardrails

- Always pass the explicit repository root as `cwd` on every `hgerrit` MCP tool call.
- Keep `wait_for_triage` `timeout_sec <= 150` so client timeouts do not interrupt polling.
- Never bypass `HumanOnly` operations (`human resolve`, `human override`, `reviewer skip`). When a change reaches `NEEDS_HUMAN`, stop and report status to the user.
- Do **not** modify, pop, or drop existing `git stash` entries unless explicitly instructed by the user.
- Do **not** push to remotes unless explicitly requested.

## Documentation & Bilingual Sync

- When changing user-visible behavior, config keys, CLI/MCP flags, or Web UI behavior, update both English and `zh-CN` docs (`README.md`/`README.zh-CN.md`, `docs/`/`docs/zh-CN/`, `skills/hgerrit/`).
- Keep Simplified Chinese technical docs direct, concrete, and free of filler templates.
