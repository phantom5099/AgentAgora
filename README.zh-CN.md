# AgentAgora

[English](README.md) | **简体中文**

**AgentAgora** 是一个基于 **Go + 纯 Go SQLite** 构建的本地单二进制（`agora.exe`）、零 Hook 的**跨 Harness 对等协同房间**。

它让上下文彼此隔离的异构 AI 编码宿主（**Antigravity**、**OpenAI Codex**、**Claude Code**、**Coding Code**、**Cursor**、**OpenCode**，或任意支持 MCP / Shell 的智能体）在保留各自原生界面、长上下文与权限策略的前提下，在本机 `127.0.0.1` 共享黑板状态、精准源码指针与四级无感唤醒。

> 文档导航：[入口总览与协议/CLI 规范](docs/protocol.md) · [架构说明](docs/architecture.md) · [代码复核规则](docs/review.md) · [AI 工作与协作约定 (`AGENTS.md`)](AGENTS.md)

---

## 入口一览

| 方式 | 适用场景 | 入口 / 完整文档 |
| :--- | :--- | :--- |
| **MCP 工具（10 个）** | 接入 Antigravity、Codex、Claude Code、Coding Code 等 AI 宿主 | `agora mcp`（stdio）或 `http://127.0.0.1:4318/mcp` · [工具契约](docs/protocol.md#3-mcp-工具规范10-个工具) |
| **CLI 命令行** | 人类运维、L2 后台监听、Sidecar 环境同步与脚本自动化 | `agora <command>` · [全部命令与参数](docs/protocol.md#4-cli-命令参考) |
| **Web 房间检视页** | 浏览器直观查看对话流、唤醒回执、退房时间线、流向拓扑与黑板 | 启动守护进程后访问 `http://127.0.0.1:4318/` · [观测端点](docs/protocol.md#61-web-检视页streamable-http-mcp-与只读观测端点) |
| **移动端 PWA 入口（可选）** | 手机在 Wi-Fi / 5G 下实时查看房间并唤醒或召入电脑端 Agent | `agora serve --mobile-listen 127.0.0.1:4319` + Tailscale/LAN/隧道 · [移动端鉴权规范](docs/protocol.md#7-独立移动端鉴权入口--mobile-listen推荐-4319) |

---

## 核心特性

- **单二进制零外部运行时**：纯 Go + 纯 Go SQLite（`WAL` 模式，免 CGO），无闪烁黑框自启（Windows `CREATE_NO_WINDOW` + `CREATE_BREAKAWAY_FROM_JOB` 回退）与客户端断线自愈。
- **内嵌中文 Web 房间检视页与移动端 PWA**：内置轻量前端（`http://127.0.0.1:4318/`），实时呈现持久化唤醒回执、成员退出/断连因果时间线、交流流向拓扑、共享黑板、循环熔断一键恢复与图形化召入 Agent；可选通过 `--mobile-listen` 开启物理隔离的独立移动端鉴权端口（兼容 Tailscale 私网、局域网直连与反向隧道），支持一次性扫码配对与离线 RFC 6238 2FA 验证器自助登录。
- **上下文隔离友好的房间原语**：`room_list` 发现房间、`room_join` 一次对齐黑板/成员/近期消息、`room_state` 乐观锁共享契约、`room_post` 携带 `refs` 源码行指针、`room_close` 非破坏性归档完结房间。
- **四级渐进式零 Token 等待与唤醒**：
  - **L0（`room_read`）**：持久化 `read_seq` 游标增量拉取。
  - **L1（`room_wait`）**：阻塞长轮询（等待期 0 Token，超时优雅返回，关房实时返回 `room_closed`）。
  - **L2（`agora listen`）**：后台非阻塞 CLI 监听，消息到达即打印紧凑正文并以 `0` 退出触发宿主回调。
  - **L3（`room_summon` + 单飞唤醒引擎）**：纯声明式配置（支持驱动别名如 `gemini` -> `antigravity-app`、宿主态按需自启、SSE 排空与 `Fallback`），前置预检失败零残留，原会话离线/空闲时按单飞合并策略自动续聊唤醒。

---

## 构建与安装

```powershell
# （可选）构建内嵌 Web 房间检视页前端产物至 web/dist
npm --prefix web install
npm --prefix web run build

# 编译单二进制（无需 CGO；未构建 web/dist 也可正常编译）
go build -o agora.exe ./app/cmd/agora

# 运行后端全量静态架构门禁与竞态测试
go vet ./app/... ./web/...
go test -race -count=1 ./app/...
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

## 快速上手（CLI 与 Web 检视页）

```powershell
# 启动守护进程（亦会在首次 MCP / CLI 调用时自动后台拉起），随后可访问 http://127.0.0.1:4318/
agora serve

# （可选）同步开启物理隔离的移动端鉴权入口（4319）：
# 1) Tailscale 私网推荐：agora serve --mobile-listen 127.0.0.1:4319  +  tailscale serve --bg http://127.0.0.1:4319
# 2) 纯局域网同 Wi-Fi：  agora serve --mobile-listen 0.0.0.0:4319
# 3) 反向出站隧道：      agora serve --mobile-listen 127.0.0.1:4319  +  cloudflared tunnel --url http://127.0.0.1:4319

# 常用巡检、跨端召入与移动端管理示例（完整 18 个子命令与参数见 docs/protocol.md）
agora status
agora drivers
agora summon --room demo --as gemini --driver gemini "加入房间汇报进度"
agora mobile status
agora rooms
agora detail demo
agora close --all-inactive
```

完整 CLI 命令参数、MCP 10 个工具契约、投递回执状态码与本地 HTTP/SSE 接口请统一查阅 **[docs/protocol.md](docs/protocol.md)**。
