# AGENTS.md — app/（Go 后端）工作约定

> 本文件约束 `app/` 下全部 Go 后端代码，优先级高于根 [AGENTS.md](../AGENTS.md)。

---

## 1. 二维目录矩阵（横层 × 纵域）

```text
app/
├── arch_test.go               # 静态 AST 架构守卫：层间单向导入、接入面隔离与禁名检查
├── cmd/
│   └── agora/main.go          # 唯一组合根与可执行入口（装配 sqlite + room + harness + edge）
├── edge/                      # 横层 1：传输与交互接入层（同层严禁横向互调）
│   ├── cli/                   # CLI 子命令分发（含 mobile 配对/2FA）、共享标志与沙盒只读降级探测
│   ├── httpapi/               # 127.0.0.1 控制面 HTTP/SSE、可选独立移动端受鉴权入口与禁 3xx 重定向自愈 Client
│   └── mcp/                   # MCP Server（room_tools.go 核心工具 + summon_tools.go 扩展工具）
├── domain/                    # 横层 2：纯垂直业务领域层（零 MCP SDK 依赖，同层严禁互调）
│   ├── room/                  # 房间、成员、消息序号、L1/L2 Waiter、黑板、软关闭归档
│   │   └── sqlite/            # room.Store 的纯 Go SQLite WAL 适配器（仅允许 cmd 与测试导入）
│   └── harness/               # 声明式 DriverSpec（别名/按需自启/混合模式）、三阶段 Summon、单飞 Waker
└── platform/                  # 横层 3：零业务语义的进程与文件系统原语
    ├── paths/                 # ~/.agentagora 目录、原子写盘、daemon.json、ambient_env.json 与 mobile_auth.json
    └── proc/                  # 跨平台子进程与脱离父 Job Object 的后台守护自启原语
```

---

## 2. 单向依赖铁律（`app/arch_test.go` 强制拦截）

```text
app/cmd/agora ──► app/edge/{cli,httpapi,mcp} ──► app/domain/{room,harness} ──► app/platform/{paths,proc}
```

1. **原子域零横向耦合**：`domain/room` 与 `domain/harness` **严禁互相 import**。`room` 仅通过自身单方法接口 `WakeDispatcher` 请求唤醒处置，不拆读任何驱动内部字段；`harness` 仅通过自身窄接口 `RoomPort` 执行三阶段预注册/回滚，由 `cmd/agora` 桥接装配。
2. **接入面物理隔离**：`edge/cli`、`edge/httpapi`、`edge/mcp` 三者**严禁互相 import**，统一在 `cmd/agora` 注入。
3. **存储实现隐藏**：`domain/room/sqlite` 仅允许被组合根 `app/cmd/*`（及 `*_test.go`）import，上层业务与接入面只面向 `*room.Service` 编程。
4. **禁建无归属共享包**：禁止创建 `model`、`models`、`common`、`shared`、`util`、`utils`、`helper`、`helpers`、`misc`、`orchestrator` 目录或包；每个类型归属唯一领域包。
5. **消除上游特判下游**：通用编排/调度层严禁直接 `import` 具体子实现或子驱动并用 `switch`/`if` 硬编码特判具体类型；跨子域扩展统一经消费方窄接口并在组合根 `app/cmd/agora/main.go` 装配。

---

## 3. 接口准则与最小样板原则

1. **生产方返回具体结构体，消费方按需声明窄接口**：所有 `New*` / `Open` 构造函数一律返回具体结构体指针。仅当存在**双传输实现切换**（如 `mcp.RoomBackend` 同时对接进程内 `*room.Service` 与回环 `*httpapi.Client`）、**跨层依赖倒置**（`room.Store`、`room.WakeDispatcher`、`harness.RoomPort`）或**包内外部进程执行替身**（`harness.wakeExecutor`）时，才在消费方定义最小方法集接口。
2. **禁止手写透传样板**：`edge/httpapi` 服务端路由与客户端调用统一复用泛型编解码辅助函数 `handlePost[Req, Resp]` / `callPost[Req, Resp]`；`edge/cli` 统一复用 `commonOpts` 处理目录、守护发现、环境同步与 JSON 输出。
3. **MCP 工具契约强制要求**：`edge/mcp` 中每个工具必须显式声明 `ToolAnnotations`（`DestructiveHint: false`、`OpenWorldHint: false`，只读工具设 `ReadOnlyHint: true`），并保留共享连接下的多 `handle` 歧义拦截。

---

## 4. 跨包硬不变量（改代码前必须核对）

1. **三阶段 `Summon` 失败零残留**：`harness.Service.Summon` 必须在阶段 A（`PrepareSpawn`）完成驱动别名解析、环境变量与端点探活、二进制查找、HTTP 服务按需自启及 `Preflight` 请求，失败直接返回且数据库零写入；阶段 B 预注册成员必须保持 `lease_expires_at` 为空（不授予假在线租约，直到被召入会话真正调用 `room_join`）；阶段 C 同步窗口内启动失败必须调用 `RollbackSummon` 回滚孤儿消息、调用方游标与预注册成员。
2. **`Wait` 防竞态与关房联动**：`room.Service.Wait` 必须保持 `checkQueued -> addWaiter -> checkQueued` 双检顺序，且 `Close` 归档房间时必须广播唤醒全部挂起 Waiter 返回 `status: "room_closed"`（`defer` 中不得对已关闭房间执行 `TouchMember` 复活成员）。
3. **子进程环境透传与沙盒容错**：`harness` 执行 `ModeExec` 时必须将合并后的 `ambientEnv` 注入 `cmd.Env`；`proc.StartDetached` 与 `cli` `drivers` 在受限沙盒无权写日志或连不上守护进程时必须优雅降级，不得崩溃退出。
4. **移动端双端口隔离与原子鉴权落盘**：独立移动端端口（`--mobile-listen`）严禁注册控制面高危路由（`/mcp`、`/shutdown`、`/env/sync`、`/sessions/disconnect`、`/mobile/*`）；SSE 吊销监听必须通过单锁原子 `WatchSession` 在写出响应头前校验并保持订阅通道防丢唤醒；`mobile_auth.json`（`0600`）仅保存令牌 SHA-256 哈希并以独立 `persistMu` 原子落盘，落盘失败必须回滚内存状态；回环 `httpapi.Client` 禁用 3xx 自动重定向且在入口校验 `mobileSessionID` 防路径穿越或写方法降级。

---

## 5. 防 AI 创可贴开发机械死锁（Go 专版）

Go 的结构体零值静默补全、缺少原生闭合和类型、`type X string` 允许任意外部强转，以及首字母大写即全仓导出且逃过部分 `unused` 扫描，使其成为 AI 局部打补丁与跨包拼胶水的高危语言。以下五条为 Go 代码硬约束：

1. **闭合状态建模、封杀 `(nil, nil)` 与封死零值开关**：
   - 互斥生命周期或业务载荷严禁在单一 `struct` 内堆叠多个互斥 `bool` 标志与可空指针拼盘；采用含未导出标记方法的闭合接口（Sealed Interface：`type Outcome interface { isOutcome() }`，仅同包有限具名变体实现）或职责正交的独立阶段类型。
   - **严禁返回 `(nil, nil)` 幽灵三态**：凡返回 `(*T, error)` 的函数，当 `err == nil` 时指针必须非空；“未找到”等可预期空结果必须返回具名领域哨兵错误（如 `ErrRoomNotFound`、`ErrMemberNotFound`）或闭合结果值，根除下游盲目 `if ptr == nil` 创可贴。
   - **封死零值静默塞开关**：核心领域实体与内部状态结构体禁止跨包以不完整字面量 `Entity{A: 1}` 依赖零值拼凑，应隐藏字段或强制经全参 `New*` 构造函数初始化，使新增关键字段在所有构造点显式触发编译决策。
   - **枚举与闭合接口穷举无兜底**：强类型枚举与闭合接口的 `switch` 须经 `exhaustive` 门禁强制穷举，严禁写吞掉未知枚举值的普通 `default:`（语法要求返回时，仅允许在列齐全部已知分支后于 `default:` 显式返回未识别协议错误或在内部不变量处 `panic("unreachable")`）。
2. **系统边界真铅封（`Parse, don't validate`）**：
   - 跨边界不可信输入（房间名、成员 `@handle`、驱动名、路径、URL、端口、令牌等）在入口一次性解析为真铅封值对象；内部核心函数拒收未经解析的裸原语，下游信任类型不变量，严禁在深层函数开头重复堆砌 `if strings.TrimSpace(s) == ""` 等防御性创可贴。
   - **必须用未导出字段 `struct`，严禁用 `type X string` 假铅封**：铅封值对象须定义为包裹未导出小写字段的小包 `struct { val string }`，仅暴露 `Parse*(raw string) (T, error)` 与只读访问器，从编译期阻断外部 `RoomName("raw")` 强转与 `RoomName{"raw"}` 字面量伪造；所在包保持短小纯粹，防止大胖包内部直接篡改小写字段。
   - **敏感凭据强制脱敏**：令牌、密钥等敏感类型必须重写 `String()`、`GoString()` 与 `MarshalJSON()` 固定返回 `"[REDACTED]"`。
3. **零容忍静态门禁、结构化判错与僵尸清零**：
   - 必须通过 `go vet ./app/...` 与 `.golangci.yml` 零警告门禁（要求覆盖 `errcheck` 禁 `_ = fallible()` 丢错、`nilerr` 禁 `if err != nil { return nil }` 反向吞错、`errorlint` 强制 `%w` 与 `errors.Is`/`errors.As`、`exhaustive`、`unused`、`ineffassign`、`contextcheck`、`govet` 含 `copylocks`；若 `.golangci.yml` 尚缺项须列为防线缺口补齐）。
   - **严禁用 `strings.Contains(err.Error(), ...)` 字符串匹配打脆弱补丁**；生产请求与守护路径严禁用 `panic` 处理外部输入或运行时 I/O 错误；严禁无底层 OS/Syscall 硬理由添加 `//nolint`。
   - 修改或重构后，失去真实生产调用方的旧函数、`V2` 绕路包装、废弃结构体字段/接口方法与未用导出必须当场连根删除。
4. **单向无环 DAG 与短小包边界**：
   - 严格受 `app/arch_test.go` 静态 AST 检查约束；跨模块细节优先通过 `internal/` 收缩可见性，避免千行大包内跨文件隐式共享私有字段。
5. **深模块窄门、最小导出与独占设计秘密清单（Owned Secrets）**：
   - **工序可见性物理封死**：领域包严禁将物理存储分片、中间加工步骤（`GetGlobalX`/`MergeX`/`ParseRawX`）或内部编排子部件（如 `harness` 的 `registry`/`waker`/`preparedSpawn`）首字母大写导出，一律降为包内小写私有；严禁导出包级可变 `var` 切片/映射；包外仅暴露面向消费方业务意图的单一深入口（如 `room.Service.CloseInactive`、`room.Service.InspectWakeMember`、`harness.ProbeLocalDrivers`、`harness.PersistAmbientEnv`），优先通过消费方窄接口倒推方法语义。
   - **禁同包连调接力**：调用方严禁在同一函数内对同一外部领域包连续调用 `>= 2` 个细粒度查询/变更方法并在本地手写领域过滤或拼接；跨域正交编排（如 `httpapi` 并行聚合 `room.Detail` 与 `harness.ActiveWakes`）不受此限。
   - **各领域包严禁外泄的独占设计秘密清单**：
     - `domain/room`：成员租约与在线态（`waiting`/`busy`/`active`/`offline`）推导、“闲置可归档房间”的判定口径、房间软关闭与 Waiter 唤醒联动、黑板乐观锁版本校验、消息回执持久化与成员退出因果时间线。
     - `domain/harness`：声明式 `drivers.json` 与内置驱动合并/别名解析、白名单宿主环境变量前缀与脱敏落盘、三阶段 `Summon` 预检/自启/回滚编排、单飞合并 L3 `Waker` 冷却与去重策略。
     - `edge/httpapi`（移动端鉴权子域）：`redactedSecret` / `mobileSessionID` / `pairCode` / `totpCode` 真铅封类型、RFC 6238 TOTP 防重放步进与单来源防爆破限流、双端口路由物理隔离与 `WatchSession` 吊销广播。
     - `platform/{paths,proc}`：数据目录解析优先级、同目录随机临时文件原子替换（含 Windows 重试）与脱离父 Job Object 的无窗口子进程启动细节。

---

## 6. 资源、Context、Defer、内存安全与错误链路规范（6 维 20 条）

### 维度一：`context.Context` 传播与取消边界
1. **首参全链路透传**：所有涉及网络（含 `net.Dialer.DialContext`）、SQL、子进程或阻塞等待的函数首参必须为 `ctx context.Context` 并向下游原样透传，严禁在调用链中途替换为 `context.Background()`，且不为纯内存无阻塞函数强加无用 `ctx` 形参。
2. **后台脱钩双约束**：`context.WithoutCancel(reqCtx)` 仅允许在立即叠加 `context.WithTimeout`（毫秒/秒级上界）的前提下用于确定性收尾写库；任何跨请求存活的长时后台任务（`Summon` 异步执行、SSE 流排空、单飞 L3 `Waker`）必须统一从服务级生命周期根 `bgCtx` 派生（绝不夹带请求 `reqCtx` 值链），且每次外部轮次必须叠加 `context.WithTimeout` 硬上界。
3. **取消函数与生命周期隔离**：每次 `context.WithCancel` / `WithTimeout` 下一行必须紧跟 `defer cancel()`；业务状态或队列结构体严禁存储单次请求的 `ctx`。
4. **可中断等待**：带 `ctx` 的重试、退避与探活循环严禁调用裸 `time.Sleep`，且禁止在高频循环内使用 `time.After`；统一使用 `time.NewTimer` + `defer timer.Stop()` 配合 `select` 监听 `<-ctx.Done()`。

### 维度二：`defer` 纪律与句柄/连接归还
5. **禁循环内裸 `defer`**：严禁在 `for` 循环体内直接写 `defer` 关闭文件、连接、定时器或 `cancel()`；必须拆分为独立辅助函数或在当次迭代末尾显式释放。
6. **先判错再注册 `defer`**：打开文件、发起 HTTP 请求、开启 SQL 查询/事务后，必须先判 `err != nil` 返回，确认资源非空后再紧跟 `defer Close()`。
7. **HTTP 响应体排空与连接池复用**：非流式 HTTP 客户端在提前截断或丢弃 `resp.Body` 关闭前，必须执行 `io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))` 排空残余字节以使底层 TCP 连接归还 Keep-Alive 池；长连接 `text/event-stream`（SSE）流关闭时不得做阻塞排空，直接 `resp.Body.Close()` 立即断开连接。
8. **单连接 SQLite 游标与事务铁律**：`sqlite.Store` 采用 `MaxOpenConns(1)`，严禁在 `rows.Close()` 之前在同一函数内发起任何第二次 `db.Query*` / `db.Exec*`（会导致连接池永久自死锁）；`for rows.Next()` 结束后必须检查 `rows.Err()`；`db.BeginTx` 成功后下一行必须写 `defer func() { _ = tx.Rollback() }()`。

### 维度三：Goroutine、子进程与 `io.Pipe` 安全
9. **零孤儿 Goroutine 与取消联动**：每个 `go func()` 必须具备确定性退出条件并绑定至服务 `Close()` / `Shutdown()`；`http.Server` 必须通过 `BaseContext` 在停机时主动取消在途长轮询/SSE 请求；`Summon` 阶段 C 同步窗口内若请求取消或失败触发回滚，必须同步 `cancelSpawn()` 终止已拉起的后台子进程或 HTTP/SSE 流。
10. **零缓冲 `io.Pipe` 防死锁**：使用 `io.Pipe` 捕获子进程输出时，配置校验（如 `regexp.Compile`）必须在 `cmd.Start()` 前完成；若读端可能提前停止（如 `bufio.Scanner` 遇超长行返回 `ErrTooLong`），退出读协程前必须 `io.Copy(io.Discard, pr)` 持续排空至写端关闭，防止子进程写阻塞与父进程 `cmd.Wait()` 双向死锁。
11. **子进程 `WaitDelay` 防句柄继承挂死**：所有 `exec.CommandContext` 启动的子进程必须设置 `cmd.WaitDelay`（如 `3 * time.Second`），防止被唤醒工具派生的后台孙进程继承标准流句柄后无限期挂死 `cmd.Wait()`。

### 维度四：内存回收与防无界膨胀
12. **长驻 `map` 键清理与缩容重建**：长生命周期 `map`（MCP 会话记忆、单飞 `Waker` 槽位、房间 Waiter 表）在子集合清空、成员离线或会话断开时必须 `delete` 顶层键，活跃会话每次访问刷新 `lastSeen`；动态键集合超阈值做空闲淘汰后必须用 `make` + `maps.Copy` 重建新 `map` 交还底层 bucket 内存。
13. **网络与驱动 I/O 强制字节上界**：HTTP 服务端必须配置 `IdleTimeout` 并在解码请求体前套 `http.MaxBytesReader`；HTTP 客户端与驱动非流式响应读取严禁裸调 `io.ReadAll(resp.Body)`，必须套 `io.LimitReader(r, limit+1)` 并对超限显式报错。
14. **大切片局部截取防钉死底层数组**：从 MB 级响应缓冲或超长日志行截取需长期驻留内存的短字段时，必须拷贝为独立字符串/切片，防止小引用钉死整块底层大数组阻碍 GC 回收。

### 维度五：锁粒度与并发落盘一致性
15. **锁内零慢操作**：持有 `sync.Mutex` / `sync.RWMutex` 期间仅允许纯内存读写与非阻塞通知（如 `close(ch)`），严禁在持锁状态下执行磁盘读写、网络请求、SQL 查询、子进程启动或阻塞式 `chan` 发送；并发内存快照持久化须由独立 `persistMu` 串行落盘最新状态。
16. **随机临时文件与 Windows 原子替换**：并发写配置文件必须通过 `os.CreateTemp(dir, base+".tmp.*")` 创建同目录随机临时文件并校验 `Write` + `Close` 无错后再替换（严禁提前 `os.Remove` 目标文件破坏读原子性）；Windows 下须加进程内互斥锁并配合带随机抖动的 `os.Rename` 重试以消除 `MoveFileExW` 瞬时句柄竞争。

### 维度六：错误分类与抛错链路
17. **源头定性，严禁上层一刀切重贴标签**：领域哨兵错误（`ErrInvalidArgument` 客户端入参非法 → `400`、`ErrRoomNotFound` / `ErrMemberNotFound` 资源不存在 → `404`、`ErrHandleInUse` / `ErrVersionConflict` / `ErrRoomPaused` 状态冲突 → `409`、`ErrDriverConfig` 本地配置语法损坏 → `500`、`ErrDriverUnavailable` 外部宿主/环境不可达 → `503`）必须在**最早获知失败性质的原发点**用 `%w` 标记；严禁在上层聚合入口对整段下游调用无差别重包为 `ErrInvalidArgument`，防止把运行时故障或配置错误伪装成客户端参数错误。
18. **单向透传与按层添义，严禁无意义拦截套壳**：中间层若无恢复动作且无新增跨层定位信息，必须直接 `return err` 原样上抛；确需补充边界上下文时仅用单层 `%w` 包装保留错误链，严禁每层机械 catch-and-rewrap 制造重复前缀，更严禁在显式目标连接失败时丢弃底层根因 `err` 另造无 `%w` 的笼统新错。
19. **严禁混淆取消/超时与业务失败**：在执行端口轮换重试、备用命令回退（`Wake.Fallback`）、守护探活或 CLI 沙盒本地降级前，必须先判 `ctx.Err() != nil`（或 `errors.Is` 匹配 `context.Canceled` / `DeadlineExceeded`）并原样返回，严禁将取消或超时当作“服务未运行/参数非法”吞掉后触发二次重试或错误降级。
20. **禁静默吞错与回滚双错合并**：SQL 事务内外的写语句、显式环境落盘（`env-sync`）与主路径元数据绑定（`BindMemberDriver`）必须显式检查并返回 `err`，严禁用 `_ =` 静默忽略后返回成功假象；当主操作失败且回滚清理（`RollbackSummon`）亦报错时，必须用 `errors.Join(err, rollbackErr)` 合并返回，既保留主错哨兵链又不掩盖回滚异常。

---

## 7. 改动落点与验证命令

| 你想做什么 | 去哪里 |
| --- | --- |
| 房间状态机、在线态推导、Waiter 或共享黑板规则 | `app/domain/room/` |
| SQLite 建表结构与 SQL 实现 | `app/domain/room/sqlite/` |
| 内置驱动声明、别名、HTTP `AutoStart`、SSE 排空或单飞 `Waker` | `app/domain/harness/` |
| MCP 工具定义、注解或共享连接会话默认态 | `app/edge/mcp/` |
| Loopback HTTP/SSE 路由、房间详情聚合接口或断线自愈客户端 | `app/edge/httpapi/` |
| CLI 子命令、`env-sync` 或沙盒降级输出 | `app/edge/cli/` |
| 跨层桥接装配与启动入口 | `app/cmd/agora/main.go` |

```powershell
# 跑指定模块最小验证（禁止在仓库根跑 ./...，防止误扫未来 web/node_modules）
go test -count=1 -v ./app/domain/room/...
go test -count=1 -v ./app/domain/harness/...

# 静态门禁 + 架构守卫 + 全量与竞态后端验证 + 单二进制构建
golangci-lint run ./app/...
go vet ./app/...
go test -count=1 -v ./app/...
go test -race -count=1 ./app/...
go build -o agora.exe ./app/cmd/agora
```
