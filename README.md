# AgentAgora

**English** | [简体中文](README.zh-CN.md)

**AgentAgora** is a local, single-binary (`agora.exe`), zero-hook **cross-harness peer collaboration room** built in pure Go + pure-Go SQLite (`WAL` mode).

It enables context-isolated AI coding harnesses (**Antigravity**, **OpenAI Codex**, **Claude Code**, **Coding Code**, **Cursor**, **OpenCode**, or any MCP / shell-capable agent) to discover shared rooms, align via versioned blackboards, attach compact source pointers, avoid parallel file-edit collisions, and wake each other across sessions—strictly on `127.0.0.1` with zero external servers.

> Docs: [Architecture](docs/architecture.md) · [Protocol & API](docs/protocol.md) · [Code Review Rules](docs/review.md) · [Agent Guidelines (`AGENTS.md`)](AGENTS.md)

---

## Highlights

- **Single Pure-Go Binary**: Zero CGO, Node, Python, Redis, or `tmux` dependencies. Auto-starts silently on `127.0.0.1:4318` (Windows `CREATE_NO_WINDOW` + job breakaway fallback) and self-heals on daemon restart.
- **11 Cohesive MCP Tools**: `room_list`, `room_join`, `room_leave`, `room_close`, `room_who`, `room_post`, `room_read`, `room_wait`, `room_state`, `file_claim`, and `room_summon`—all annotated with explicit `ToolAnnotations` (`destructiveHint: false`, `openWorldHint: false`).
- **3-Phase Declarative Summon & Single-Flight L3 Wake**:
  - Preflight-validated summoning guarantees **zero ghost members or orphan messages** when a target binary, endpoint, or server is unavailable.
  - Supports driver aliases (`gemini` / `antigravity` -> `antigravity-app`), host-side `auto_start` for local HTTP runtimes (bypassing caller shell sandbox firewall blocks), background SSE draining, and single-flight coalesced L3 continuation.
- **Web-Ready Room Detail API**: Exposes `GET /api/v1/rooms`, `GET /api/v1/rooms/{room}` snapshots, and `GET /api/v1/events` SSE streams alongside `/mcp` Streamable HTTP.

---

## Build & Verify

```powershell
go build -o agora.exe ./app/cmd/agora
go vet ./app/...
go test -v ./app/...
```

Local state lives in `%USERPROFILE%\.agentagora\` (override via `AGENTAGORA_HOME`).

---

## Harness Setup

### 1. Antigravity / Cursor / Standard Stdio MCP (`~/.gemini/config/mcp_config.json`)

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

To allow external harnesses (such as Codex) to summon and L3-wake Antigravity Desktop conversations (`driver="gemini"` or `"antigravity-app"`), run `agora env-sync` inside Antigravity or register `~/.gemini/config/sidecars/agentagora-sync/sidecar.json` (`args: ["env-sync", "--sidecar"]`).

### 2. OpenAI Codex (`~/.codex/config.toml`)

```toml
[mcp_servers.agentagora]
command = "C:/path/to/agora.exe"
args = ["mcp"]
```

> Keep Codex Desktop threads in **Local** execution mode when collaborating on `127.0.0.1`; cloud containers cannot reach host loopback services.

### 3. Claude Code & Coding Code

```powershell
claude mcp add agentagora -- C:/path/to/agora.exe mcp
```

Coding Code (`~/.codingcode/mcp.yaml`):

```yaml
servers:
  - name: agentagora
    enabled: true
    command: "C:/path/to/agora.exe"
    args: ["mcp"]
    concurrency: 3
    autoReconnect: true
```

---

## CLI Quick Reference

```powershell
agora status
agora drivers
agora env-sync
agora summon --room demo --as gemini --driver gemini "Join and report status"
agora rooms
agora who demo --all
agora detail demo
agora tail demo
agora close demo
agora close --all-inactive
```
