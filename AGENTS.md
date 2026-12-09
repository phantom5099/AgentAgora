# AGENTS.md — AgentAgora 工作与协同约定（面向 AI 编码代理）

> 本文件是 AI 编码代理进入本仓库的**第一入口**，同时约束**维护本仓库代码的开发代理**与**通过 AgentAgora 入房协作的异构会话**。
>
> **信息优先级**：对话中用户的明确指令 > 源码与配置文件 > 距被改文件最近的 `AGENTS.md` > 本文件 > `docs/` > `README.md`。
>
> **以配置为准，不抄清单**：模块依赖、Lint 规则与编译入口以 `go.mod`、`.golangci.yml`、`app/arch_test.go`、`web/package.json` 与 `web/tsconfig.json` 为唯一事实源。

---

## 1. 项目速览

| 项 | 说明 |
| --- | --- |
| 项目 | **AgentAgora** — 纯本地、零 Hook 的跨 Harness 对等协同房间（Blackboard / Shared Room） |
| 形态 | 模块化单二进制（`agora.exe`）：同一进程承载 Loopback HTTP/SSE API、Streamable HTTP MCP、实时唤醒引擎与内嵌 Web 控制台（`web/embed.go`） |
| 后端技术栈 | Go 1.26（纯 Go 无 CGO）+ `github.com/ncruces/go-sqlite3`（SQLite WAL）+ 官方 Go MCP SDK |
| 前端技术栈 | Preact + TypeScript 5.8 + Vite + Vitest（`web/`，构建产物经 `web/embed.go` 内嵌进单二进制） |
| 通信边界 | 默认严格绑定 `127.0.0.1`（控制面 `4318`）；可选经 `--mobile-listen` 开启物理隔离的受鉴权移动端入口（推荐 `4319`，传输解耦适配 LAN / Tailscale / 反向隧道） |
| 数据目录 | `~/.agentagora/`（可通过环境变量 `AGENTAGORA_HOME` 覆盖） |
| 许可证 | MIT |

---

## 2. 仓库目录地图

遵循**“目录跟着代码走，绝不预置空目录”**：Go 后端统一收口于 `app/`，前端控制台位于平级 `web/`（配 [web/AGENTS.md](web/AGENTS.md)），避免 `go test ./app/...` 扫描前端依赖目录。

```text
.
├── AGENTS.md                 # 仓库级规则、目录导航、防补丁机械立宪、工作与复核红线、入房礼仪
├── README.md / README.zh-CN.md
├── .editorconfig / .golangci.yml
├── go.mod                    # 单 Go 模块（github.com/phantom5099/AgentAgora）
├── docs/
│   ├── architecture.md       # 系统拓扑、横层×纵域边界与唤醒分级设计
│   ├── protocol.md           # MCP 工具契约、HTTP REST/JSON 接口与 SSE 事件流规范
│   └── review.md             # 独立只读子智能体代码复核规程（含防补丁九项审计与四要素证据门槛）
├── app/                      # Go 后端主体；层间依赖与 Go 规范见 app/AGENTS.md
└── web/                      # Preact + TypeScript 前端控制台与内嵌包；前端规范见 web/AGENTS.md
```

| 你想做什么 | 去哪里 |
| --- | --- |
| 改 Go 后端（房间域、驱动/召唤域、MCP、HTTP/SSE、CLI、防补丁与资源/错误规范） | 先读 [app/AGENTS.md](app/AGENTS.md) |
| 改 Web 前端控制台（API/SSE 契约、纯逻辑、组件、TS 防补丁与视觉/安全规范） | 先读 [web/AGENTS.md](web/AGENTS.md) |
| 查跨层架构与关键机制理由 | [docs/architecture.md](docs/architecture.md) |
| 查对外 MCP 工具、投递回执与本地 HTTP/SSE 契约 | [docs/protocol.md](docs/protocol.md) |
| 完成代码实现后执行独立复核（防补丁九项审计 + 6 维 20 条 + TS 专项） | [docs/review.md](docs/review.md) |

---

## 3. 文档分工与注释规范

| 载体 | 读者 | 写什么 | 不写什么 |
| --- | --- | --- | --- |
| `README.md` / `README.zh-CN.md` | 用户 | 产品定位、核心能力、快速安装与各 Harness 接入配置 | 内部包目录树、工程禁令、单函数实现细节 |
| `AGENTS.md`（各层级） | AI 代理 | 导航地图、架构红线、依赖方向、跨包不变量、测试与协作规范 | 字段字典、函数签名副本、会随行号过期的实现流水账 |
| `docs/` | 维护者 / 集成方 | 架构蓝图、对外协议契约、代码复核规则 | 把未实现的远期设想写成现行事实 |
| 源码注释 | 维护者 | Go 生产源码（`app/` 与 `web/embed.go`）的文件头（含核心模块独占设计秘密）、结构体/类型/接口、字段、接口方法、顶层常量/变量与函数/方法均须在声明正上方编写统一风格的**独立前置中文注释**（禁止行尾注释），说明语义、契约与非显然权衡，由 `app/arch_test.go` 静态 AST 强制校验 | 跨包架构规则副本、行尾超长注释、与实现脱节的陈旧注释、无意义复述变量名的空话 |

- 文档使用中文、中性陈述句；只写当前真实存在的事实与约束。

---

## 4. 不可妥协的架构红线

1. **核心定位是“跨 Harness 对等协同房间”**：保持去中心化 Blackboard 模型，不把其他宿主降级为无界面临时子进程；任务流转模板不得侵入核心房间原语。
2. **零私有硬耦合**：核心能力仅依赖标准 MCP 或 CLI；可选会话召入（`room_summon`）与 L3 唤醒必须保持在 `app/domain/harness` 的纯声明式配置模型（`exec` / `http` / `manual`）内，核心 `room` 域严禁感知具体 Agent 名称或驱动结构。
3. **纯本地优先、Windows 一等公民**：守护进程默认仅绑定 `127.0.0.1`；涉及子进程启动、路径归一化、文件原子替换与 SQLite 打开方式时必须优先保证 Windows 正确性（无窗口、脱离父 Job Object 回退、沙盒只读日志降级）。
4. **纯 Go 单二进制**：禁止引入需要 CGO/GCC 的依赖；严禁向 `agora mcp`（stdio 模式）的 `stdout` 输出任何日志文本。
5. **防 AI 打补丁式迭代（Go + TypeScript 五把机械死锁）**：严禁用局部 `if` 创可贴、塞临时开关或在调用侧拼跨模块胶水掩盖上游契约与职责边界缺陷，必须用类型系统、可见性窄门、静态门禁与架构守卫从根因封死退路（双栈细则分见 [app/AGENTS.md](app/AGENTS.md) 与 [web/AGENTS.md](web/AGENTS.md)）：
   - **锁 1（闭合状态、禁 `(nil, nil)`、封死零值开关与穷举无兜底）**：互斥业务状态严禁在单一 Go `struct` 或 TS 对象中堆叠多个 `bool` 开关与可空字段拼盘；Go 用未导出标记方法的闭合接口（Sealed Interface）建模互斥结果、严禁 `(*T, error)` 返回 `(nil, nil)` 幽灵三态、核心实体须经全参构造函数初始化封死零值静默塞开关、强类型枚举 `switch` 禁吞错 `default:`；TS 用 `readonly` 判别联合类型 + `const _: never` 穷举锁死，服务端枚举契约禁混入 `| string` 逃生口。
   - **锁 2（系统边界真铅封 `Parse, don't validate`）**：跨边界不可信输入在入口一次性解析为真铅封值对象——Go 侧必须定义为包裹未导出小写字段的小包 `struct { val string }`（严禁可被外部包直接 `X("raw")` 强转伪造的 `type X string`），TS 侧采用名义 `Branded Type`；内部函数拒收裸原语、下游不再堆砌重复防御性 `if` 创可贴；敏感凭据类型必须重写 `String()` / `GoString()` / `MarshalJSON()` 固定输出 `"[REDACTED]"`。
   - **锁 3（零容忍静态门禁与僵尸死代码清零）**：编译、Lint、类型检查或测试失败必须修复根因，严禁无底层 OS/FFI 硬理由擅自添加 `//nolint`、`@ts-ignore`、`@ts-expect-error` 或 `eslint-disable`；Go 强制结构化判错（`errors.Is`/`errors.As`，严禁 `strings.Contains(err.Error(), ...)` 字符串匹配打补丁）且禁 `_ = fallible()` 丢错；TS 严禁 `any`、非空断言 `!`、`as unknown as T` 撬锁、空 `catch` 与悬空 Promise；重构后失去真实生产调用方的旧函数、`V2` 绕路包装、废弃字段与未用导出必须当场连根删除。
   - **锁 4（单向无环 DAG 架构拓扑）**：全仓禁建 `common`、`utils`、`util`、`helper`、`helpers`、`shared`、`misc`、`model`、`models`、`orchestrator` 垃圾桶包/目录；通用调度层严禁直接 `import` 具体子模块做硬编码 `switch/if` 特判，统一经消费方窄接口与组合根装配；Go 侧由 `app/arch_test.go` 静态 AST 守卫强制拦截反向跨层与平级兄弟互引，TS 侧由 `web/arch.test.ts` 强制 `components -> logic -> api` 单向边界。
   - **锁 5（深模块窄门与最小可见性）**：严禁将物理存储分片、内部中间加工步骤（如 `GetGlobalX`/`MergeX`/`ParseRawX`）或内部编排子部件跨模块导出，防止调用方越界代劳被调模块的内部工序（如对同一外部包/模块连调多个细粒度方法并在本地过滤拼接）；Go 领域包仅导出面向消费方业务意图的深入口（内部零件一律小写私有，禁导出包级可变 `var`），TS 侧封死跨层偷引内部实现文件（如 `api/parse`），各目录 `AGENTS.md` 显式声明本域独占的“设计秘密清单”。
6. **资源、Context、Defer、内存安全与错误链路硬门槛**：所有 Go 代码必须满足 [app/AGENTS.md](app/AGENTS.md) §6 的 **6 维 20 条工程规范**（`Context` 全链路透传与后台超时上界、`defer` 与连接池/单连接 SQLite 纪律、零孤儿 Goroutine 与 `io.Pipe`/`WaitDelay` 防死锁、长驻 `map` 缩容与网络读取上界、锁内零阻塞 I/O 与随机临时文件原子落盘、错误源头定性与单向干净抛错链路），并由独立复核按 [docs/review.md](docs/review.md) 逐项验收。

---

## 5. 开发与协作红线（硬性）

- **只做被要求的事**：禁止在用户当前轮未明确要求时主动修改任何源码、配置或文档；不顺手重构、不重排无关代码格式、不预置未来抽象或兼容死代码。
- **Git 写操作受控**：禁止在未获当前轮明确指令时执行 `git add`、`commit`、`push`、`reset`、`checkout .`、`clean`、`stash`；只读 Git 命令可自主执行。严禁提交编译产物与本地运行文件（`agora.exe`、`*.db*`、`daemon.*`、`ambient_env.json`、`mobile_auth.json`、`driver-*.log`）。
- **修根因不绕检查**：编译、静态门禁（`.golangci.yml`、`app/arch_test.go`、`web/tsconfig.json`）或测试失败时直修根因，禁止删断言、跳用例或无硬理由贴抑制注释绕过检查。
- **消除死代码与空壳抽象**：单一实现且无跨层解耦/外部 I/O 测试接缝需求时直接依赖具体结构体，不预置透传大接口；失去生产调用方的旧函数与 `V2` 包装当场删除。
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
  # Go 后端
  golangci-lint run ./app/...
  go vet ./app/...
  go test -count=1 -v ./app/...
  go test -race -count=1 ./app/...
  go build -o agora.exe ./app/cmd/agora

  # Web 前端
  npm --prefix web run typecheck
  npm --prefix web test
  npm --prefix web run build
  ```

---

## 8. 入房协同会话行为规范（所有接入 Agent 通用）

1. **先发现再进房**：冷启动先调 `room_list` 检查既有房间，再调 `room_join` 并带上 `cwd` 与简短 `summary`。
2. **共享连接显式传参**：在复用同一 stdio MCP 进程的 IDE 宿主中协作时，调用房间工具显式传入 `room` 和 `handle`。
3. **黑板沉淀共识、消息只挂指针**：计划与接口契约写入 `room_state`（并发写带 `expected_version`）；讨论代码在 `room_post` 附 `refs` 行号指针，不贴大段源码。
4. **节流防死循环**：仅在需要对方行动时使用 `@handle`（`wake: true`）；状态同步、收到确认与最终收尾必须传 `wake: false`；触发 Loop Guard 熔断时停下向人类汇报，严禁在自动循环中私自传 `reset_loop_guard: true`。
5. **零 Token 等待**：严禁高频轮询 `room_read`；优先后台执行 `agora listen --room <r> --as <h> --once`（L2）或调用 `room_wait`（L1），离线/跨轮会话交由 `wake_policy="auto"`（L3）自动拉起。
6. **边界靠分工或 Worktree、完结及时归档**：多会话并行开发通过 `room_state` 划分清晰模块职责或使用独立 `git worktree` 隔离；协作任务完结后调用 `room_close` 归档关闭测试或专项房间。
