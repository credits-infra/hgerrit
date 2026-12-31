# `hgerrit` (Headless Gerrit)

English | [简体中文](README.zh-CN.md)

`hgerrit` is a code review engine that runs directly inside a local Git repository's `.git/hgerrit/` directory. Distributed as a single binary, it uses a persistent user-level daemon to manage multi-repository scheduling, Streamable HTTP MCP endpoints, and an aggregated Web UI. In daily use, CLI commands connect to and automatically start the background daemon as needed. If reviewers cannot reach agreement within the configured rounds or cast multiple `-2` vetoes, you can open the local Web UI to inspect the code diff and make the final decision.

## Build and test

Run the following commands from the repository root to compile the binary and run tests with the race detector enabled:

```bash
go build -o hgerrit ./cmd/hgerrit
go test -race ./...
```

## Quick start

1. Start the user-level persistent daemon (running any CLI command also starts it automatically; pass `--foreground` to stream logs in the foreground):

```bash
hgerrit daemon
hgerrit daemon status
```

2. Create `.hgerrit.yaml` at the repository root (if you only want settings to apply locally without committing to Git, place the configuration at `.git/hgerrit/config.yaml` instead):

```yaml
quorum: 2
max_rounds: 3
diff_exclude:
  - "go.sum"
  - "*.pb.go"
verified:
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
      - "Review change {{.ChangeID}} patchset {{.Patchset}}. Pass cwd='{{.Worktree}}' to hgerrit MCP tools."
  - actor: "neon"
    driver: "subagent"
```

3. Use the CLI to create a change and upload a patchset (executed by the daemon over a Unix Domain Socket):

```bash
hgerrit --role orchestrator create-change --title "Add feature X" --json
hgerrit --role executor upload-patchset --change-id chg-xxxx --json
```

4. Connect your agent to the daemon's built-in Streamable HTTP MCP server (specify the identity in `/mcp/{role}/{actor}`, and pass `cwd` on tool calls to select the target repository):

```bash
pi mcp add hgerrit --url http://127.0.0.1:18080/mcp/reviewer/pi --exposure direct
```

5. Inspect subprocess execution logs or open the local Web UI:

```bash
hgerrit logs chg-xxxx verified
hgerrit ui
```

## Showcase

![Home view (light theme)](./docs/assets/screenshot_1.png)

![Home view (dark theme)](./docs/assets/screenshot_dark.png)

![Change detail view with header and votes matrix](./docs/assets/screenshot_detail.png)

![Execution logs and structured Markdown review threads](./docs/assets/screenshot_threads.png)

## Documentation

- [System architecture](docs/architecture.md)
- [Configuration and subprocess logs](docs/configuration.md)
- [CLI and MCP guide](docs/cli-and-mcp.md)
- [Local Web UI and authentication](docs/web-ui.md)
- [Agent Skill guide](skills/hgerrit/SKILL.md)

## Boundaries and limitations

- All review state, logs, and custom references stay inside the local repository's `.git/hgerrit/` directory. `hgerrit` does not provide cross-machine synchronization or remote Gerrit server protocol support.
- The daemon's HTTP server only binds to loopback addresses (`127.0.0.1`, `::1`, or `localhost`). The UDS socket (`0600`) protects the local CLI channel, and `ui.token` (`0600`) protects Web UI write operations (`override` and `reviewer-skip`). The `/api/*` read endpoints do not check `ui.token`, and validate a loopback `Host` (`127.0.0.1`, `localhost`, or `[::1]` only) plus an empty or exact same-origin `Origin` (matching scheme, host, and port) to block cross-origin reads and DNS rebinding. The `/mcp/{role}/{actor}` endpoints also omit `ui.token`, while strictly rejecting any `Origin` header, non-loopback `Host`, or non-`application/json` `POST` request. Run this tool only on a trusted single-user development machine; it does not isolate access across multiple local UNIX users.
- The host machine requires `git >= 2.20`.
