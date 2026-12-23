# Configuration and subprocess logs

English | [简体中文](zh-CN/configuration.md)

When `hgerrit` runs, the configuration loader looks up files in a fixed order: first checking the repository-private `.git/hgerrit/config.yaml`, then `.hgerrit.yaml` at the repository root, and finally falling back to built-in defaults. You can commit shared team rules in `.hgerrit.yaml` while keeping personal reviewer model preferences in the Git-untracked `.git/hgerrit/config.yaml`.

## Precedence rules

Lookup stops at the first file found and uses that file directly without merging fields from lower-priority files:

1. `<git-common-dir>/hgerrit/config.yaml` (repository-private configuration, suitable for personal model overrides or sharing across linked worktrees).
2. `<repo-root>/.hgerrit.yaml` (team baseline configuration committed to version control).
3. Built-in defaults (`quorum: 2`, `max_rounds: 3`, `reviewer_mutual_visibility: false`).

## Complete configuration example

```yaml
quorum: 2
max_rounds: 3
reviewer_mutual_visibility: false
diff_exclude:
  - "go.sum"
  - "package-lock.json"
  - "*.pb.go"

verified:
  - "go test ./..."
  - "golangci-lint run"

reviewers:
  # External process: submits comments and votes via Daemon HTTP MCP
  - actor: "pi"
    driver: "exec"
    timeout_sec: 600
    max_timeout_sec: 1800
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
      - "Review change {{.ChangeID}} patchset {{.Patchset}}. Working directory is {{.Worktree}}; pass cwd='{{.Worktree}}' to hgerrit MCP tools (get_inbox, get_file_diff, add_thread, vote)."

  # Harness subagent: upload_patchset returns pending_subagents for the current orchestrator to dispatch
  - actor: "neon"
    driver: "subagent"

hooks:
  on_triage_ready: []
  on_needs_human: ["hgerrit", "ui", "--change", "{{.ChangeID}}"]
```

With the `pi` configuration above, register the daemon's Streamable HTTP MCP URL once in `pi`'s global config (`~/.pi/agent/mcp.json`), matching the `actor` name to the `<actor>` path segment:

```bash
pi mcp add hgerrit --url http://127.0.0.1:18080/mcp/reviewer/pi --exposure direct
```

## Fields and validation rules

| Field | Type | Default | Description |
| --- | --- | --- | --- |
| `quorum` | `int` | `2` | Minimum valid votes required to advance to `CODE_ORCHESTRATOR_TRIAGE` (must be `>= 1`) |
| `max_rounds` | `int` | `3` | Maximum review rounds allowed for a change (must be `>= 1`) |
| `reviewer_mutual_visibility` | `bool` | `false` | Controls whether reviewers can see comments submitted by other reviewers in the same round |
| `diff_exclude` | `[]string` | `[]` | Path exclusion patterns passed to `git diff` as `:(exclude)` filters |
| `verified` | `[]string` | `[]` | Local verification commands run sequentially on every `upload_patchset` |
| `reviewers[].actor` | `string` | Required | Unique reviewer identifier; allows only `A-Z`, `a-z`, `0-9`, `.`, `_`, and `-` without `..`, matching `/mcp/reviewer/<actor>` and log filenames |
| `reviewers[].driver` | `string` | Required | `exec` (spawns an external CLI process) or `subagent` (dispatched by the current harness) |
| `reviewers[].cmd` | `[]string` | `[]` | Required when `driver` is `exec`; supports Go template placeholders |
| `reviewers[].timeout_sec` | `int` | `300` | Inactivity (idle) timeout in seconds for `exec` subprocesses; resets whenever output is produced (`0` resolves to `300`) |
| `reviewers[].max_timeout_sec` | `int` | `1800` | Hard total duration cap in seconds for `exec` subprocesses (`0` resolves to `max(1800, timeout_sec)`) |
| `hooks.on_triage_ready` | `[]string` | `[]` | External command launched asynchronously when entering `CODE_ORCHESTRATOR_TRIAGE` |
| `hooks.on_needs_human` | `[]string` | `[]` | External command launched asynchronously when entering `NEEDS_HUMAN` |

## Template variables

Both `reviewers[].cmd` and `hooks.*` command arrays support five Go `text/template` placeholders:

- `{{.Worktree}}`: Absolute path to the current patchset's read-only worktree.
- `{{.ChangeID}}`: Current change ID.
- `{{.Patchset}}`: Current patchset number (integer).
- `{{.Actor}}`: Current reviewer's `actor` name.
- `{{.MCPURL}}`: Streamable HTTP MCP URL rendered by the daemon for this reviewer (for example, `http://127.0.0.1:18080/mcp/reviewer/<actor>`).

## Subprocess environment and log capture

When `internal/runner` runs `verified` commands or `driver: "exec"` reviewer processes, it applies the following environment and logging setup:

- **Environment injection**: Appends `NO_COLOR=1`, `TERM=dumb`, and `HGERRIT_AGENT=1` to suppress ANSI control codes and interactive progress bars while blocking spawned agents from invoking `HumanOnly` CLI commands.
- **Dual-sink and streaming JSONL parsing**: Merged stdout and stderr streams write raw bytes in real time to `<git-common-dir>/hgerrit/logs/<change-id>/ps<N>/<actor>.log` and flush in `100 ms` batches to the in-memory SSE hub. The runner automatically detects JSONL event streams from common harnesses (Pi `--mode json`, Claude Code `--output-format stream-json`, Codex CLI `exec --json`, and Gemini CLI `--output-format stream-json`), emitting incremental `current_activity` and `updated_steps` for the Web UI while falling back to plain text otherwise (`driver: "subagent"` runs execute outside subprocesses, so empty subprocess log cards for `subagent` actors stay hidden in the Web UI).

## Boundaries and limitations

- When no configuration file exists, `hgerrit` silently falls back to built-in defaults. If a config file exists with invalid YAML or failed field validation, commands abort immediately with details.
- Command templates use `missingkey=error`, causing undefined placeholders (such as `{{.Unknown}}`) to fail immediately rather than spawning malformed commands.
