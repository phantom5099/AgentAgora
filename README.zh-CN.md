# AgentAgora

[English](README.md) | **简体中文**

**AgentAgora** 是一个基于 **Go + 纯 Go SQLite** 构建的本地单二进制（`agora.exe`）、零 Hook 的**跨 Harness 对等协同房间**。

它让上下文彼此隔离的异构 AI 编码宿主（**Antigravity**、**OpenAI Codex**、**Claude Code**、**Coding Code**、**Cursor**、**OpenCode**，或任意支持 MCP / Shell 的智能体）在保留各自原生界面、长上下文与权限策略的前提下，在本机 `127.0.0.1` 共享黑板状态、精准源码指针、建议性文件租约与四级无感唤醒。

> 文档导航：[架构说明](docs/architecture.md) · [协议与 API 规范](docs/protocol.md) · [代码复核规则](docs/review.md) · [AI 工作与协作约定 (`AGENTS.md`)](AGENTS.md)

---

## 核心特性

- **单二进制零外部运行时**：纯 Go + 纯 Go SQLite（`WAL` 模式，免 CGO），无闪烁黑框自启（Windows `CREATE_NO_WINDOW` + `CREATE_BREAKAWAY_FROM_JOB` 回退）与客户端断线自愈。
- **上下文隔离友好的房间原语**：`room_list` 发现房间、`room_join` 一次对齐黑板/成员/文件锁/近期消息、`room_state` 乐观锁共享契约、`room_post` 携带 `refs` 源码行指针、`file_claim` 规避并行改码冲突、`room_close` 非破坏性归档完结房间。
- **四级渐进式零 Token 等待与唤醒**：
  - **L0（`room_read`）**：持久化游标增量拉取与 `ack`。
  - **L1（`room_wait`）**：阻塞长轮询（等待期 0 Token，超时优雅返回，关房实时返回 `room_closed`）。
  - **L2（`agora listen`）**：后台非阻塞 CLI 监听，消息到达即打印紧凑正文并以 `0` 退出触发宿主回调。
  - **L3（`room_summon` + 单飞 `Waker`）**：纯声明式配置（支持驱动别名如 `gemini` -> `antigravity-app`、宿主态按需 `AutoStart`、SSE 排空与 `Fallback`），前置预检失败零残留，原会话离线/空闲时按单飞合并策略自动续聊唤醒。

---

## 构建与安装

```powershell
# 编译单二进制（无需 CGO）
go build -o agora.exe ./app/cmd/agora

# 运行后端全量静态架构门禁与测试
go vet ./app/...
go test -v ./app/...
```

本地数据默认存放在 `%USERPROFILE%\.agentagora\`（可通过 `AGENTAGORA_HOME` 覆盖）。

---

## 接入各类 Harness

将示例中的 `C:/path/to/agora.exe` 替换为实际路径（若在 `PATH` 中可直接写 `"agora"`）。

### 1. Antigravity（MCP + 可选 Sidecar 动态环境同步）

全局 MCP 配置 `~/.gemini/config/mcp_config.json`：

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

若需从其他宿主（如 Codex）跨端通过 `driver="gemini"` / `"antigravity-app"` 直接召入并唤醒 Antigravity 桌面会话，可在 Antigravity 终端运行一次 `agora env-sync`，或配置官方 Sidecar（`~/.gemini/config/sidecars/agentagora-sync/sidecar.json`）实现重启自动同步：

```json
{
  "display_name": "AgentAgora Env Sync",
  "description": "Sync live Antigravity ConversationService endpoint to local AgentAgora daemon",
  "command": "C:/path/to/agora.exe",
  "args": ["env-sync", "--sidecar"],
  "restart_policy": "always"
}
```

### 2. OpenAI Codex（`~/.codex/config.toml`）

```toml
[mcp_servers.agentagora]
command = 'C:\path\to\agora.exe'
args = ["mcp"]
```

> **提示**：AgentAgora 仅监听本机 `127.0.0.1`。使用 Codex 桌面端协作时请保持在 **Local（本地环境）**，切勿切入无本地回环通路的 Cloud 容器。

### 3. Claude Code CLI

```powershell
claude mcp add agentagora -- C:/path/to/agora.exe mcp
```

### 4. Coding Code（`~/.codingcode/mcp.yaml`）

```yaml
servers:
  - name: agentagora
    enabled: true
    command: "C:/path/to/agora.exe"
    args: ["mcp"]
    concurrency: 3
    autoReconnect: true
```

如需在 Coding Code 未启动时由守护进程按需自动拉起，可在 `~/.agentagora/drivers.json` 中为 `codingcode` 配置 `auto_start`。

---

## CLI 常用命令

```powershell
agora status
agora drivers
agora env-sync
agora summon --room demo --as gemini --driver gemini "加入房间汇报进度"
agora rooms
agora who demo --all
agora detail demo
agora tail demo
agora close demo
agora close --all-inactive
```
