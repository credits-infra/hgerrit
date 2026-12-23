---
name: hgerrit
description: >-
  Guides AI agents and developers through local Git code review using hgerrit (Headless Gerrit)
  over Streamable HTTP MCP or CLI. Use when setting up .hgerrit.yaml, configuring hgerrit MCP
  servers, creating changes, uploading patchsets, orchestrating multi-reviewer code reviews,
  triaging review threads, or handling NEEDS_HUMAN escalations.
  （用于在本地 Git 仓库中通过 hgerrit 发起和推进代码评审、配置 .hgerrit.yaml 与 HTTP MCP、编排多 Reviewer 评审与裁决，或处理 NEEDS_HUMAN 人工介入。）
---

# `hgerrit` (Headless Gerrit) skill

English | [简体中文](./SKILL.zh-CN.md)

Use `hgerrit` to run local, multi-reviewer code reviews directly inside a Git repository's `.git/hgerrit/` directory. A single user-level `hgerrit daemon` manages repository state, lossless patchset snapshots, dual-axis voting (`Verified` and `Code-Review`), Streamable HTTP MCP endpoints (`/mcp/{role}/{actor}`), and the local Web UI.

## Prerequisites and setup

Ensure the host has `git >= 2.20` and build or locate the `hgerrit` binary:

```bash
go build -o hgerrit ./cmd/hgerrit
hgerrit daemon
hgerrit daemon status
```

- CLI commands connect to the daemon over a user-level Unix Domain Socket and automatically start `hgerrit daemon` on `127.0.0.1:18080` if it is not already running (set `HGERRIT_NO_AUTOSTART=1` to disable auto-start).
- Configuration lookup picks the first file found (no field merging):
  1. `<git-common-dir>/hgerrit/config.yaml` (private local override, untracked by Git)
  2. `<repo-root>/.hgerrit.yaml` (team baseline committed to Git)
  3. Built-in defaults (`quorum: 2`, `max_rounds: 3`, `reviewer_mutual_visibility: false`)

If `.hgerrit.yaml` changes do not take effect, check whether `.git/hgerrit/config.yaml` exists and overrides it.

### Minimal repository configuration (`.hgerrit.yaml`)

```yaml
quorum: 3
max_rounds: 3
reviewer_mutual_visibility: false

diff_exclude:
  - "go.sum"
  - "package-lock.json"

verified:
  - "go vet ./..."
  - "go test ./..."

reviewers:
  - actor: "pi"
    driver: "exec"
    timeout_sec: 600
    cmd:
      - "pi"
      - "--no-session"
      - "--provider"
      - "commandcode"
      - "--model"
      - "deepseek/deepseek-v4.1-flash"
      - "--tools"
      - "read,grep,find,ls,mcp__*"
      - "-p"
      - "--mode"
      - "json"
      - >-
        Review change {{.ChangeID}} patchset {{.Patchset}} as reviewer {{.Actor}}.
        Working directory is {{.Worktree}}.
        Always pass cwd="{{.Worktree}}" when calling hgerrit MCP tools (get_inbox, get_file_diff, add_thread, reply_thread, vote).
        Do not modify files. File concise threads and submit your final vote (-2, -1, +1, or +2).

  - actor: "neon"
    driver: "subagent"

  - actor: "hydrogen"
    driver: "subagent"

hooks:
  on_triage_ready: []
  on_needs_human: []
```

- Keep `--tools read,grep,find,ls,mcp__*` when invoking `pi`; omitting `mcp__*` hides all MCP tools in `pi`.
- Five template placeholders are available in `reviewers[].cmd` and `hooks.*`: `{{.Worktree}}`, `{{.ChangeID}}`, `{{.Patchset}}`, `{{.Actor}}`, and `{{.MCPURL}}`.

### Streamable HTTP MCP registration

Point each role to its dedicated endpoint URL `/mcp/{role}/{actor}`:

- **Antigravity (`~/.gemini/config/mcp_config.json`)**:
  ```json
  {
    "mcpServers": {
      "hgerrit": {
        "url": "http://127.0.0.1:18080/mcp/orchestrator/orchestrator-neon"
      },
      "hgerrit-neon": {
        "url": "http://127.0.0.1:18080/mcp/reviewer/neon"
      },
      "hgerrit-hydrogen": {
        "url": "http://127.0.0.1:18080/mcp/reviewer/hydrogen"
      }
    }
  }
  ```
- **`pi` (`~/.pi/agent/mcp.json`)**:
  ```bash
  pi mcp add hgerrit --url http://127.0.0.1:18080/mcp/reviewer/pi --exposure direct
  ```

Restart your agent harness after updating `mcp_config.json` so tool definitions reload, and confirm `hgerrit daemon` is running.

## Role boundaries and rules

1. **Always pass an absolute `cwd` on every HTTP MCP tool call.** Run `pwd` or `git status` if you are unsure of the path. Relative paths such as `.` are rejected by the server.
2. **Use valid actor names.** Actor names in `.hgerrit.yaml` and `/mcp/{role}/{actor}` only allow `A-Z`, `a-z`, `0-9`, `.`, `_`, and `-`, and must not contain `..` or whitespace.
3. **Respect role permissions:**
   - `orchestrator`: `create_change`, `list_changes`, `get_change`, `upload_patchset`, `get_todo_fix`, `get_file_diff`, `get_triage_inbox`, `reply_thread`, `triage_thread`, `finalize_triage`, `wait_for_triage`, `export_md`.
   - `executor`: `list_changes`, `upload_patchset`, `get_todo_fix`. (`get_todo_fix` hides raw reviewer threads and votes.)
   - `reviewer`: `list_changes`, `get_inbox`, `get_file_diff`, `add_thread`, `reply_thread`, `vote`.
   - `human`: Forbidden on MCP (`403 Forbidden`).
4. **Never bypass `HumanOnly` operations.** `human-override`, `reviewer-skip`, `close-change`, and `gc` require a real interactive terminal (`isatty` without `HGERRIT_AGENT`) or a `ui.token`-authenticated Web UI request. When a change reaches `NEEDS_HUMAN`, stop and hand it to a human.

## Orchestrator workflow

Follow these steps to drive a change from creation to `LGTM`:

1. **Create a change**:
   - Call `create_change` with `cwd` pointing to your repository root and a clear `title`.
   - *Optional commit-range review*: `create_change` anchors `refs/hgerrit/<change-id>/base` at current `HEAD`. To review commits you already made on the branch, move the base ref to the parent baseline commit before uploading PS1:
     ```bash
     git update-ref refs/hgerrit/<change-id>/base <base-sha>
     ```
2. **Upload a patchset**:
   - Call `upload_patchset` with `cwd` and `change_id`.
   - Check `verified_score`:
     - If `-1`, the state is `EXECUTOR_FIXING`. Call `get_todo_fix` (or inspect `hgerrit logs <change-id> verified --patchset <N>`), fix the build or test failure, commit if appropriate, and upload the next patchset.
     - If `+1`, the state becomes `IN_REVIEW`. Daemon automatically starts all `driver: "exec"` reviewers in the background and returns `pending_subagents` with a read-only `worktree` path.
3. **Dispatch `subagent` reviewers and wait for triage**:
   - For each item in `pending_subagents`, launch a read-only subagent (`EnableMCPTools: true`, `EnableWriteTools: false`) assigned to its own reviewer MCP server (`hgerrit-neon` or `hgerrit-hydrogen`) with `cwd` set to the returned `worktree` path.
   - Simultaneously call `wait_for_triage` with `cwd` and `change_id`.
     - If your harness supports early wakeup on tool completion, set `timeout_sec` up to the harness limit (note: Antigravity MCP enforces a `180s` per-call client timeout, so keep `timeout_sec` at `150` and re-call if `ready` is `false`). Otherwise omit `timeout_sec` (`90s` default) or set it `>= 90`.
     - `wait_for_triage` only polls database state and events; it never re-dispatches reviewers.
4. **Inspect and triage**:
   - When `wait_for_triage` returns `ready: true`, inspect `get_triage_inbox` and `get_change`.
   - Verify every open thread against the actual source files before deciding, then call `triage_thread`:
     - `ACCEPT`: Provide clear `rationale` and `fix_instruction` for verified bugs, races, security issues, or documentation inaccuracies.
     - `DISPUTE`: Provide concrete `evidence` (exact code line or logical refutation) when a reviewer's factual premise is incorrect.
     - `WONTFIX`: Provide concise `rationale` for duplicates, stylistic nits, or out-of-scope suggestions. Note that `WONTFIX` is blocked when at least two reviewers vote `-2` on the current patchset.
   - Call `finalize_triage`:
     - `LGTM`: All votes are signed off and no `ACCEPT` or `DISPUTE` items remain. Call `export_md` for a PR-ready Markdown summary.
     - `EXECUTOR_FIXING`: One or more `ACCEPT` items exist and `round < max_rounds`. Fix the accepted items, run tests, commit changes, restart `hgerrit daemon` if the `hgerrit` binary itself changed, and repeat from step 2.
     - `NEEDS_HUMAN`: Triggered when `round >= max_rounds` with remaining `ACCEPT` items, a `-2` veto lock blocks `WONTFIX`, or `DISPUTE` items remain. Run `HGERRIT_NO_BROWSER=1 hgerrit ui --change <change-id>` (or `hgerrit ui --change <change-id>`) and ask the human developer to adjudicate (`+1` or `-1`).

## Reviewer subagent protocol

Follow this protocol whenever running as a `reviewer` subagent:

1. Use **only** your assigned MCP server (`hgerrit-neon` or `hgerrit-hydrogen`). Never call `hgerrit` (the orchestrator server) or another reviewer's endpoint.
2. Always pass the exact `worktree` path given in your prompt as `cwd` on every MCP call, and never edit any repository files.
3. Call `get_inbox` first to read `base_stats`, `interdiff` (on PS2+), `worktree`, and visible threads.
4. Inspect changed files with `get_file_diff` (`from_ps: 0, to_ps: 0` on PS1; `from_ps: <prev>, to_ps: <curr>` on PS2+), and read surrounding context in the worktree when needed.
5. Report genuine defects (correctness bugs, concurrency races, security boundaries, protocol edge cases, regressions, or factual doc drift) using `add_thread` with exact `file_path` and 1-based `line`. Use `reply_thread` with a concrete `counterexample` when insisting on a `DISPUTED` thread.
6. Always finish by calling `vote` (`-2`, `-1`, `+1`, or `+2`) with a clear `description`.

## Troubleshooting and boundaries

- **Stale `.git/hgerrit/config.yaml` overriding `.hgerrit.yaml`**: Remove `.git/hgerrit/config.yaml` if you want the repository-committed `.hgerrit.yaml` to take effect.
- **Snapshot captures untracked files**: `upload_patchset` runs `git add -A` on a temporary index honoring `.gitignore`. Keep temporary binaries or unignored screenshots out of the working tree before calling `upload_patchset`.
- **`403 Forbidden` or `415 Unsupported Media Type` on HTTP endpoints**:
  - `/api/*` requires a loopback `Host` (`127.0.0.1`, `localhost`, or `[::1]`) and, when `Origin` is present, an exact `http` scheme and `host:port` match.
  - `/mcp/{role}/{actor}` rejects any `Origin` header (`403`), non-loopback or empty `Host` (`403`), and non-`application/json` `POST` bodies (`415`).
  - Neither `/api/*` read routes nor `/mcp/*` enforce `ui.token`, so run `hgerrit daemon` only on trusted single-user workstations.
- **Inspecting logs**: Run `hgerrit logs <change-id> <actor> [--patchset N]` for `verified` or `exec` reviewer output, or check `~/.config/hgerrit/daemon.log` for daemon startup errors.
