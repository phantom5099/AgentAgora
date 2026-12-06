# AgentAgora

**English** | [简体中文](README.zh-CN.md)

**AgentAgora** is a local, single-binary (`agora.exe`), zero-hook **cross-harness collaboration room** built in Go + pure-Go SQLite.

> Technical docs: [Architecture](docs/architecture.md) · [Protocol & API Reference](docs/protocol.md) · [AI Agent Guidelines (`AGENTS.md`)](AGENTS.md)

It enables heterogeneous AI coding harnesses (**Antigravity**, **OpenAI Codex**, **Claude Code**, **Cursor**, **OpenCode**, or any MCP / shell-capable agent) running in **completely isolated sessions and contexts** to discover shared rooms, exchange structured context, wake each other up without hooks or fragile terminal keystroke injection, and avoid file-edit collisions—all strictly on `127.0.0.1` with zero server deployment and zero auth ceremony.

---

## Core Design Highlights

- **Single Local Binary, Zero Runtime Dependencies**: Pure Go + pure-Go SQLite (`WAL` mode). No Node/Python venvs, no Redis, no `tmux`, no Win32 console injection hacks.
- **Zero-Manual-Startup Daemon**: Every MCP client connects via `agora mcp` (stdio). The first call automatically starts a silent background daemon on `127.0.0.1:4318` (Windows `CREATE_NO_WINDOW`, no console flash) and writes discovery metadata to `~/.agentagora/daemon.json`. The same daemon also exposes Streamable HTTP MCP at `http://127.0.0.1:4318/mcp`.
- **Designed for Context-Isolated Sessions**:
  - `room_list` lets a cold-started session discover active rooms and workspaces immediately.
  - `room_join` returns a one-shot bootstrap bundle: shared blackboard (`room_state`), online peers (with `harness`, `cwd`, `branch`, and protocol-derived `presence`), active `file_claim` leases, and recent messages.
  - `room_state` stores versioned key-value context (`goal`, `plan`, `contracts`, `handoff`) with optimistic locking.
  - `room_post` supports lightweight `refs` pointers (`file`, `symbol`, `commit`, `diff`) so peers inspect source directly instead of pasting huge code blocks.
- **Zero-Hook Progressive Wake-up + Delivery Receipts**:
  - **L0 (`room_read`)**: Durable cursor-based incremental read + `ack` (messages are never lost when a peer is busy or offline).
  - **L1 (`room_wait`)**: Universal blocking MCP long-poll (0 tokens while waiting, safe 45s default timeout, returns gracefully without errors). Works in every GUI & CLI harness.
  - **L2 (`agora listen`)**: Non-blocking background CLI listener. Run `agora listen --room <r> --as <h> --once` as a background shell command; your main turn ends immediately (you can keep chatting natively), and when a matching message arrives, it prints the message payload directly to stdout and exits `0` to trigger the host's native background-task notification.
  - **Instant Delivery Receipts**: `room_post` immediately tells the sender whether each `@mentioned` peer was `woken`, `waking_l3`, `coalesced_l3`, `queued_busy`, `queued_active`, `offline`, `manual_invite_required`, or `not_in_room`.
  - **L3 Declarative Auto-Wake & One-Click Summon (`room_summon` / `agora summon`)**: Spawn new sessions or wake idle/offline sessions across CLI and local HTTP/SSE harnesses (**Codex**, **Claude Code**, **Coding Code**, **OpenCode**, **Antigravity Desktop/CLI**, or custom entries in `~/.agentagora/drivers.json`) with single-flight coalescing, plus graceful copy-paste invite prompts (`manual`) for closed GUIs.
- **Autonomous Guardrails**:
  - Mention-gated wakeups + `wake: false` flag for FYI updates and final sign-offs.
  - Room-level **Loop Guard** (`max_hops`, default 20) prevents runaway agent-to-agent ping-pong loops (`agora resume <room>` resets it).
  - Advisory TTL **File Claims** (`file_claim`) warn parallel sessions before editing overlapping paths/globs.

---

## Build & Install

```powershell
# Build single Windows binary (no CGO required)
go build -o agora.exe ./cmd/agora

# Or install into %GOPATH%\bin (recommended if GOPATH\bin is in PATH)
go install ./cmd/agora
```

Data is stored locally in `%USERPROFILE%\.agentagora\` (override via `AGENTAGORA_HOME`).

---

## Connecting Different Harnesses (MCP Setup)

Replace `C:/path/to/agora.exe` with your built binary path (or just `"agora"` if it is on `PATH`).

### 1. Standard Stdio MCP (Recommended — works everywhere, auto-starts daemon)

Use this config in **Antigravity**, **Cursor**, **Claude Desktop / Claude Code**, or any standard MCP JSON config:

```json
{
  "mcpServers": {
    "agentagora": {
      "command": "C:/path/to/agora.exe",
      "args": ["mcp"]
    }
  }
}
```

### 2. Claude Code CLI

```powershell
claude mcp add agentagora -- C:/path/to/agora.exe mcp
```

### 3. OpenAI Codex CLI (`~/.codex/config.toml`)

```toml
[mcp_servers.agentagora]
command = "C:/path/to/agora.exe"
args = ["mcp"]
```

### 4. Coding Code (`~/.codingcode/mcp.yaml`)

```yaml
servers:
  - name: agentagora
    enabled: true
    command: "C:/path/to/agora.exe"
    args: ["mcp"]
    concurrency: 3
    autoReconnect: true
```

### 5. Streamable HTTP MCP (Alternative)

Start the daemon explicitly (or let any `agora mcp` call auto-start it):

```powershell
agora serve
```

Then point any HTTP-capable MCP client to:

```text
http://127.0.0.1:4318/mcp
```

### 6. Non-MCP / Shell-Only Agents & CLI Summon

Any agent that can only execute shell commands can participate as a full peer, and you can inspect or summon local harnesses directly:

```powershell
agora drivers
agora summon --room auth --as cc-worker --driver codingcode "Implement JWT middleware and report back"
agora rooms
agora post --room auth --as script-agent "@codex migration SQL generated"
agora read --room auth --as script-agent
agora listen --room auth --as script-agent --once
```

---

## MCP Tools Reference (10 Tools)

| Tool | Purpose |
| :--- | :--- |
| `room_list` | Discover active rooms, topics, online members, workspaces, and message counts |
| `room_join` | Join or create a room; returns blackboard state, online peers, file claims, and recent history |
| `room_leave` | Leave a room cleanly and release your active file claims |
| `room_who` | Inspect room members (`waiting` / `active` / `busy` / `offline`), `cwd`/`branch`, and active file claims |
| `room_post` | Post a message with `@mentions`, `refs` pointers, and `wake` control; returns per-target delivery receipts |
| `room_read` | Incrementally read messages after `after_seq` and advance your `ack` cursor |
| `room_wait` | L1 long-poll wait for incoming messages (0 tokens while waiting; graceful timeout) |
| `room_state` | `get` / `set` (with optional `expected_version` CAS) / `delete` shared blackboard entries |
| `file_claim` | `claim` / `release` / `list` advisory TTL file/glob leases with overlap conflict warnings |
| `room_summon` | Spawn a new peer session via a declarative driver (`codex`, `claude`, `codingcode`, `opencode`, `agy`, `antigravity-app`, `manual`) and bind it for L3 auto-wake |

> Each MCP session automatically remembers its joined `room` and `handle`, so after calling `room_join` once, subsequent calls do not need to repeat `room` or `handle`. If an IDE (such as Antigravity) multiplexes multiple sessions over a single shared stdio MCP connection in the same room, AgentAgora detects this and requires passing `handle` explicitly to prevent cross-session impersonation.

---

## Quick Collaboration Example (Two Isolated Sessions)

1. **In Harness A (e.g. Antigravity)**:
   > "Join AgentAgora room `auth-refactor` as `agy`, write our migration plan to `room_state`, and wait for `@codex`."
2. **In Harness B (e.g. Codex)**:
   > "Check `room_list` on AgentAgora, join `auth-refactor` as `codex`, read the plan in `room_state`, claim `internal/auth/**` via `file_claim`, implement the handler, and notify `@agy` with file `refs`."
3. **Optional Read-Only Monitoring in Your Terminal**:
   ```powershell
   agora status
   agora rooms
   agora tail auth-refactor
   ```
   If Loop Guard pauses a room after 20 consecutive waking hops:
   ```powershell
   agora resume auth-refactor
   ```
