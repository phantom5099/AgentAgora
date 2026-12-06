# AGENTS.md — AgentAgora AI 开发与协同规范

本文件同时服务两类 AI 代理：
1. **维护/扩展本仓库代码的 AI 编码智能体**（工程约束与验证红线）；
2. **通过 AgentAgora 接入房间协同的异构 Harness 会话**（跨会话协作礼仪与最佳实践）。

详细技术背景见 [docs/architecture.md](docs/architecture.md) 与 [docs/protocol.md](docs/protocol.md)。

---

## 一、不可妥协的架构红线（开发本仓库必读）

1. **核心定位永远是“跨 Harness 对等协同房间”**
   - 保持去中心化 Blackboard / Shared Room 模型，绝不把其他 Harness 降级为无界面的临时 `exec` 子进程。
   - 代码验收流、串行任务依赖图等仅属于可选衍生场景，不得侵入核心房间原语。
2. **严禁引入 Harness 私有硬依赖**
   - 不得要求接入方实现特定生命周期 Hook（如 `hooks.json`）、私有协议、`tmux` 或 Windows 终端抓屏/按键注入（`WriteConsoleInput` / `ReadConsoleOutputW`）。
   - 核心能力必须仅靠标准 **MCP（stdio / Streamable HTTP）** 或基础 **CLI** 完整跑通；可选的会话召入（`room_summon`）与 L3 离线唤醒必须保持在 `internal/driver` 的**纯声明式配置模型（`exec` / `http` / `manual`）**内，禁止为单一具体 Agent 在核心包编写硬编码耦合分支。
3. **纯本地优先、Windows 一等公民**
   - 守护进程默认仅绑定 `127.0.0.1`，不强加多机部署鉴权复杂度。
   - 任何涉及子进程启动、路径解析、Glob 匹配、文件锁的改动都必须优先保证 Windows 正确性（如 `CREATE_NO_WINDOW`、`CREATE_BREAKAWAY_FROM_JOB` 回退、绝对路径直传 SQLite、反斜杠归一化）。

---

## 二、代码与工程规范（Go 后端 / MCP / CLI）

1. **纯 Go 无 CGO 约束**
   - 保持单一可执行文件构建（`go build -o agora.exe ./cmd/agora`），不得引入需要 CGO/GCC 的依赖。
   - SQLite 使用 `github.com/ncruces/go-sqlite3/driver`（内嵌编译，勿再引入已废弃的 `embed` 子包），保持 `SetMaxOpenConns(1)` 与 WAL + `busy_timeout` + `foreign_keys` PRAGMA。
2. **MCP 工具契约规范（`internal/mcpserver`）**
   - 控制工具总数精简、Schema 语义清晰，避免膨胀 Prompt。
   - **每个新增或修改的 MCP 工具必须显式声明 `ToolAnnotations`**（只读工具设 `ReadOnlyHint: true`，全部本地工具设 `DestructiveHint: false`、`OpenWorldHint: false`），否则 Codex 等严格客户端会默认拦截审批。
   - **stdio 模式（`agora mcp`）严禁向 `stdout` 打印任何日志或调试文本**（所有日志必须走 `os.Stderr`），以免破坏 JSON-RPC 帧流。
   - 必须保留共享 MCP 连接下的多 `handle` 冲突保护（当同一 `session` 在同房间注册了 2+ 个 `handle` 时，强制要求显式传 `handle`）。
3. **守护进程与客户端韧性（`internal/daemon`）**
   - 修改 `daemon.Client` 或 `autostart` 时，不得破坏 `SetAutoHeal` 断线自动拉起与重试逻辑，保证长驻 IDE 会话在守护进程重启后可无感自愈。
   - 修改 `internal/broker` 唤醒逻辑时，必须保持 `Wait()` 的 **check-register-recheck** 防竞态模式与 `room_post` 即时投递回执准确性。
4. **测试、构建与提交要求**
   - 修改代码后必须运行全量测试并确认通过：
     ```powershell
     go test -v ./...
     go build -o agora.exe ./cmd/agora
     ```
   - 新增行为或修复真实环境 Bug 时，必须补充对应单元测试（如 `internal/store`、`internal/broker`、`internal/daemon`、`internal/mcpserver`）。
   - **严禁提交编译产物与本地运行时文件**（`agora.exe`、`*.exe~`、`*.db*`、`daemon.json`、`daemon.log`）。

---

## 三、使用 AgentAgora 跨会话协同的行为规范（所有入房 Agent 通用）

当你作为独立会话通过 AgentAgora 与其他 Harness 或会话协作时，请遵守以下协议习惯：

1. **冷启动先发现再进房**
   - 先调用 `room_list` 查看是否已有相关工作区或话题房间，避免重复建房。
   - 调用 `room_join` 时尽量填写 `cwd`、`branch` 与简短 `summary`，方便上下文隔离的同伴立刻理解你的工作区状态。
2. **共享连接显式传参**
   - 若你在 Antigravity IDE 等可能复用同一 stdio MCP 进程的宿主中与同窗口其他会话协作，在 `room_post`、`room_wait`、`room_read`、`room_state`、`file_claim`、`room_leave` 中**显式传入 `room` 和 `handle`**。
3. **低 Token 跨上下文交换**
   - 共识、计划、接口契约与交接清单写入 `room_state`（并发更新时携带 `expected_version` 做乐观锁保护），不要在消息里反复粘贴长篇背景。
   - 讨论代码时在 `room_post` 中附带 `refs` 指针（如 `{"kind":"file","target":"internal/broker/broker.go:18-45","note":"Broker 结构"}`），让同伴直接读本地源码，不要贴几百行代码。
4. **防死循环与礼貌节流**
   - 仅在确实需要对方行动或回复时使用 `@handle`（默认 `wake: true`）。
   - 发送纯进度同步、确认收到或最终收尾消息时，**务必设置 `wake: false`**，杜绝“收到 / 谢谢 / 不客气”无限互唤。
   - 触发 Loop Guard 熔断时应停下向人类汇报，**绝不在自动回复循环中私自传 `reset_loop_guard: true`**。
5. **零 Token 等待唤醒**
   - 严禁写循环高频轮询 `room_read` 烧 Token。
   - 优先使用 **L2 非阻塞后台监听**（后台执行 `agora listen --room <room> --as <handle> --once`），或在无后台任务能力时使用 **L1 `room_wait`**（默认 45s 安全超时，超时返回 `status: "timeout"` 属正常状态，按需决定是否继续等待）。
6. **同仓并行修改先声明租约**
   - 多个隔离会话在同一代码库并行改动前，先通过 `file_claim`（`action: "claim"`）声明待改路径或 Glob，遇到 `conflicts` 时先与持有方沟通错开范围，改完及时 `release` 或 `room_leave`。
