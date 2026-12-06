# AGENTS.md — AgentAgora 工作与协同约定（面向 AI 编码代理）

> 本文件是 AI 编码代理进入本仓库的**第一入口**，同时约束**维护本仓库代码的开发代理**与**通过 AgentAgora 入房协作的异构会话**。
>
> **信息优先级**：对话中用户的明确指令 > 源码与配置文件 > 距被改文件最近的 `AGENTS.md` > 本文件 > `docs/` > `README.md`。
>
> **以配置为准，不抄清单**：模块依赖、Lint 规则与编译入口以 `go.mod`、`.golangci.yml` 与 `app/arch_test.go` 为唯一事实源。

---

## 1. 项目速览

| 项 | 说明 |
| --- | --- |
| 项目 | **AgentAgora** — 纯本地、零 Hook 的跨 Harness 对等协同房间（Blackboard / Shared Room） |
| 形态 | 模块化单二进制（`agora.exe`）：同一进程承载 Loopback HTTP/SSE API、Streamable HTTP MCP 与实时唤醒引擎 |
| 后端技术栈 | Go 1.26（纯 Go 无 CGO）+ `github.com/ncruces/go-sqlite3`（SQLite WAL）+ 官方 Go MCP SDK |
| 通信边界 | 严格绑定 `127.0.0.1`（默认端口 `4318`），通过标准 MCP（stdio / Streamable HTTP）或 CLI 接入 |
| 数据目录 | `~/.agentagora/`（可通过环境变量 `AGENTAGORA_HOME` 覆盖） |
| 许可证 | MIT |

---

## 2. 仓库目录地图

遵循**“目录跟着代码走，绝不预置空目录”**：Go 后端统一收口于 `app/`；后续新增房间详情前端页面时，直接在仓库根下与 `app/` 平级创建 `web/`（配 `web/AGENTS.md`），避免 `go test ./app/...` 扫描前端依赖目录。

```text
.
├── AGENTS.md                 # 仓库级规则、目录导航、工作与复核红线、跨会话入房礼仪
├── README.md / README.zh-CN.md
├── .editorconfig / .golangci.yml
├── go.mod                    # 单 Go 模块（github.com/phantom5099/AgentAgora）
├── docs/
│   ├── architecture.md       # 系统拓扑、横层×纵域边界与唤醒分级设计
│   ├── protocol.md           # MCP 工具契约、HTTP REST/JSON 接口与 SSE 事件流规范
│   └── review.md             # 独立只读子智能体代码复核规程与证据门槛
└── app/                      # Go 后端主体；层间依赖与落点见 app/AGENTS.md
```

| 你想做什么 | 去哪里 |
| --- | --- |
| 改 Go 后端（房间域、驱动/召唤域、MCP、HTTP/SSE、CLI、资源与错误规范） | 先读 [app/AGENTS.md](app/AGENTS.md) |
| 查跨层架构与关键机制理由 | [docs/architecture.md](docs/architecture.md) |
| 查对外 MCP 工具、投递回执与本地 HTTP/SSE 契约 | [docs/protocol.md](docs/protocol.md) |
| 完成代码实现后按 6 维 20 条标准执行独立复核 | [docs/review.md](docs/review.md) |

---

## 3. 文档分工与注释规范

| 载体 | 读者 | 写什么 | 不写什么 |
| --- | --- | --- | --- |
| `README.md` / `README.zh-CN.md` | 用户 | 产品定位、核心能力、快速安装与各 Harness 接入配置 | 内部包目录树、工程禁令、单函数实现细节 |
| `AGENTS.md`（各层级） | AI 代理 | 导航地图、架构红线、依赖方向、跨包不变量、测试与协作规范 | 字段字典、函数签名副本、会随行号过期的实现流水账 |
| `docs/` | 维护者 / 集成方 | 架构蓝图、对外协议契约、代码复核规则 | 把未实现的远期设想写成现行事实 |
| 源码注释 | 维护者 | 单个类型/函数/分支的非显然权衡与**为什么**这样写（每块最多 3 行） | 跨包结构规则、复述代码字面逻辑 |

- 文档使用中文、中性陈述句；只写当前真实存在的事实与约束。

---

## 4. 不可妥协的架构红线

1. **核心定位是“跨 Harness 对等协同房间”**：保持去中心化 Blackboard 模型，不把其他宿主降级为无界面临时子进程；任务流转模板不得侵入核心房间原语。
2. **零私有硬耦合**：核心能力仅依赖标准 MCP 或 CLI；可选会话召入（`room_summon`）与 L3 唤醒必须保持在 `app/domain/harness` 的纯声明式配置模型（`exec` / `http` / `manual`）内，核心 `room` 域严禁感知具体 Agent 名称或驱动结构。
3. **纯本地优先、Windows 一等公民**：守护进程默认仅绑定 `127.0.0.1`；涉及子进程启动、路径归一化、文件原子替换与 SQLite 打开方式时必须优先保证 Windows 正确性（无窗口、脱离父 Job Object 回退、沙盒只读日志降级）。
4. **纯 Go 单二进制**：禁止引入需要 CGO/GCC 的依赖；严禁向 `agora mcp`（stdio 模式）的 `stdout` 输出任何日志文本。
5. **资源、Context、Defer、内存安全与错误链路硬门槛**：所有 Go 代码必须满足 [app/AGENTS.md](app/AGENTS.md) §5 的 **6 维 20 条工程规范**（`Context` 全链路透传与后台超时上界、`defer` 与连接池/单连接 SQLite 纪律、零孤儿 Goroutine 与 `io.Pipe`/`WaitDelay` 防死锁、长驻 `map` 缩容与网络读取上界、锁内零阻塞 I/O 与随机临时文件原子落盘、错误源头定性与单向干净抛错链路），并由独立复核按 [docs/review.md](docs/review.md) 逐项验收。

---

## 5. 开发与协作红线（硬性）

- **只做被要求的事**：禁止在用户当前轮未明确要求时主动修改任何源码、配置或文档；不顺手重构、不重排无关代码格式、不预置未来抽象或兼容死代码。
- **Git 写操作受控**：禁止在未获当前轮明确指令时执行 `git add`、`commit`、`push`、`reset`、`checkout .`、`clean`、`stash`；只读 Git 命令可自主执行。严禁提交编译产物与本地运行文件（`agora.exe`、`*.db*`、`daemon.*`、`ambient_env.json`、`driver-*.log`）。
- **修根因不绕检查**：编译、静态门禁（`app/arch_test.go`）或测试失败时直修根因，禁止跳过测试或放宽规则。
- **范围外问题分流**：实现中发现的问题属本轮范围则直接修复；超出本轮范围或改变原需求契约的，不得擅自修改，在收尾汇报时单独列出。
- **真实性**：未验证的结论必须明说“未验证”；禁止臆造接口、证据或测试结果。

---

## 6. 独立代码复核（强制）

- 每次代码实现任务完成并通过最小相关验证后、向用户汇报前，必须派发**独立的只读复核子智能体**按 [docs/review.md](docs/review.md) 执行复核；实现者本人不得自行出具复核结论。
- 本轮范围内且不改变原需求行为的发现：修复后重新验证，触及新路径时执行增量复核；超出范围或需改变原需求行为的发现：整理为“问题—证据—可选方案—影响面”上报用户决定。

---

## 7. 测试与验证规则

- **唯一判据**：改生产代码的逻辑，测试必须失败；只改不影响行为的文案、命名、注释、格式，测试不应失败。不满足此判据的用例一律不写。
- **禁止写的 8 类测试**（专职静态架构守卫 `app/arch_test.go` 除外）：
  1. 提示词 / UI 文案字符串断言；
  2. 运行时类型形状断言（由 Go 编译器保证）；
  3. 文件 / 类型 / 方法导出存在性断言；
  4. 常量等于自身字面量的钉死断言；
  5. 测试内重写一遍待测算法再断言副本；
  6. 正则扫描源码文本断言写法；
  7. 占位或恒真断言；
  8. 与已有用例覆盖同一行为的重复用例。
- **隔离与零残留**：测试必须独立、确定、不触碰真实宿主机守护进程或外部服务（必须用 `t.TempDir()`、`:memory:` 与 `t.Setenv` 隔离宿主环境变量）；临时脚本与测试房间验证完必须清理。
- **常用命令**：
  ```powershell
  golangci-lint run ./app/...
  go vet ./app/...
  go test -count=1 -v ./app/...
  go build -o agora.exe ./app/cmd/agora
  ```

---

## 8. 入房协同会话行为规范（所有接入 Agent 通用）

1. **先发现再进房**：冷启动先调 `room_list` 检查既有房间，再调 `room_join` 并带上 `cwd` 与简短 `summary`。
2. **共享连接显式传参**：在复用同一 stdio MCP 进程的 IDE 宿主中协作时，调用房间工具显式传入 `room` 和 `handle`。
3. **黑板沉淀共识、消息只挂指针**：计划与接口契约写入 `room_state`（并发写带 `expected_version`）；讨论代码在 `room_post` 附 `refs` 行号指针，不贴大段源码。
4. **节流防死循环**：仅在需要对方行动时使用 `@handle`（`wake: true`）；状态同步、收到确认与最终收尾必须传 `wake: false`；触发 Loop Guard 熔断时停下向人类汇报，严禁在自动循环中私自传 `reset_loop_guard: true`。
5. **零 Token 等待**：严禁高频轮询 `room_read`；优先后台执行 `agora listen --room <r> --as <h> --once`（L2）或调用 `room_wait`（L1），离线/跨轮会话交由 `wake_policy="auto"`（L3）自动拉起。
6. **边界靠分工或 Worktree、完结及时归档**：多会话并行开发通过 `room_state` 划分清晰模块职责或使用独立 `git worktree` 隔离；协作任务完结后调用 `room_close` 归档关闭测试或专项房间。
