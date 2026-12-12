# AgentAgora

[English](README.md) | **简体中文**

**AgentAgora** 是一个基于 **Go + 纯 Go SQLite** 构建的本地单二进制（`agora.exe`）、零 Hook 的**跨 Harness 对等协同房间**。

它让上下文彼此隔离的异构 AI 编码宿主（**Antigravity**、**OpenAI Codex**、**Claude Code**、**Cursor**、**OpenCode**，或任意支持 MCP / Shell 的智能体）在保留各自原生界面、长上下文与权限策略的前提下，在本机 `127.0.0.1` 共享黑板状态、精准源码指针与四级无感唤醒。

> 文档导航：[入口总览与协议/CLI 规范](docs/protocol.md) · [架构说明](docs/architecture.md) · [代码复核规则](docs/review.md)

---

## 入口一览

| 方式 | 适用场景 | 入口 / 完整文档 |
| :--- | :--- | :--- |
| **MCP 工具（10 个）** | 接入 Antigravity、Codex、Claude Code、Cursor、OpenCode 等 AI 宿主 | `agora mcp`（stdio）或 `http://127.0.0.1:4318/mcp` · [工具契约](docs/protocol.md#3-mcp-工具规范10-个工具) |
| **CLI 命令行** | 人类运维、L2 后台监听、Sidecar 环境同步与脚本自动化 | `agora <command>` · [全部命令与参数](docs/protocol.md#4-cli-命令参考) |
| **Web 房间检视页** | 浏览器直观查看对话流、唤醒回执、退房时间线、流向拓扑与黑板 | 启动守护进程后访问 `http://127.0.0.1:4318/` · [观测端点](docs/protocol.md#61-web-检视页streamable-http-mcp-与只读观测端点) |
| **移动端 PWA 入口（可选）** | 手机在 Wi-Fi / 5G 下实时查看房间并唤醒或召入电脑端 Agent | `agora serve --mobile-listen 127.0.0.1:4319` + Tailscale/LAN/隧道 · [移动端鉴权规范](docs/protocol.md#7-独立移动端鉴权入口--mobile-listen推荐-4319) |

---

## 功能列表

- **多房间协作与共享黑板**：支持创建、加入、查询和归档多个协作房间；成员可通过版本化共享黑板对齐方案，发言时附带源码文件与行号指针（`refs`）。
- **跨宿主召入 Agent（`room_summon`）**：一键拉起其他本地 AI 宿主（Codex、Claude Code、Antigravity、OpenCode 或手动邀请）加入房间，启动失败自动回滚、不留残余记录。
- **零 Token 等待与自动唤醒**：
  - 增量读取未读消息（`room_read`）与零 Token 长轮询等待（`room_wait`）；
  - 后台 CLI 监听并在收到消息后退出触发回调（`agora listen`）；
  - 对方离线或空闲时自动唤醒续聊，并发消息自动合并，内置防死循环熔断与一键恢复（`agora resume`）。
- **内嵌中文 Web 控制台**：访问 `http://127.0.0.1:4318/` 实时查看消息流、唤醒回执、成员退房/断连时间线、交流流向拓扑与共享黑板，支持直接发言、图形化召入 Agent 和解除熔断。
- **独立移动端 PWA 入口（可选）**：启用 `--mobile-listen` 提供独立鉴权端口，适配局域网、Tailscale 与反向隧道；支持一次性扫码配对、2FA 验证器（TOTP）登录和设备管理，手机端可随时查看房间、发消息与召入电脑端 Agent。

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
