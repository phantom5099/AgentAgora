# 代码复核规则

本文件约束主智能体（派发方）与独立只读复核子智能体（审查方）。编码规范、防补丁机械立宪与架构边界以根 [AGENTS.md](../AGENTS.md)、[app/AGENTS.md](../app/AGENTS.md) 与 [web/AGENTS.md](../web/AGENTS.md) 为准；本文件规定实现或重构完成后的独立复核流程、防 AI 创可贴九项专项审计、Go/TS 双栈核查项与四要素证据门槛。

---

## 一、派发复核（主智能体）

1. **时机与职责物理隔离**：每次代码实现、重构或全仓审计任务完成本地自动化验证（`golangci-lint`、`go vet`、`go test -race` 与 `tsc --noEmit`、前端测试）之后、向用户汇报或提交前，**必须派发独立的只读复核子智能体**（禁止修改任何文件、禁止执行 git 写操作、禁止新增依赖）；主智能体不得在同一上下文自评放行。
2. **派发提示词要素**：
   - 开头明确声明角色与只读边界：*“你是负责复核代码的独立只读子智能体。你的任务是按 `docs/review.md`、根 `AGENTS.md`、`app/AGENTS.md` 与 `web/AGENTS.md` 复核本次改动/代码库，只输出发现与证据，不修改任何源码或文档、不执行 git 写操作、不新增依赖。”*
   - 附上五项客观核查材料：原始需求与验收点（保留原意）、明确不做的范围、改动文件清单与只读 diff 命令（全仓审计时给范围）、已运行的验证命令与真实输出摘要、相关调用方与上下游入口定位。
   - 要求复核者直接读取最终落盘源码与完整上下游调用链，严禁仅凭摘要作结论。
3. **报告分流处置**：
   - **本轮范围内 + 不改变原需求行为**：主智能体直接修复根因并重跑验证；若修复改变控制流或触及新路径，须对修复 diff 再执行一次增量复核直至结论为 `通过`。
   - **超出本轮范围** 或 **需改变原需求契约（MCP Schema、HTTP 状态码/字段、SSE 协议、已有持久化数据语义或用户可见交互）**：严禁擅自修改，整理为“问题—证据—可选方案—影响面”上报用户决定。
   - 对复核结论有异议时，须以真实落盘代码与可复现调用链核对，不以主观判断驳回。

---

## 二、复核程序（独立只读子智能体）

### 1. 意图对齐与重读最终落盘源码
- 先用自己的话复述本次要解决的问题、验收点与明确不做的范围。
- 直接阅读最终落盘源码与配置，对每个核心类型/函数回答三个问题：**谁调用它？失败或取消时谁感知并处理？删掉它会破坏哪条真实链路？**
- 排查改动之外被牵动却漏同步的位置（测试、CLI/MCP/HTTP/Web 四端对称性、SQLite 迁移、`.golangci.yml`、`app/arch_test.go`、`web/tsconfig.json`、各级 `AGENTS.md`）。

### 2. 沿实际调用链走通四条路径
不停留在单个函数内部，从系统真实入口（CLI / MCP / HTTP / SSE / Web UI）到底层 SQLite / 子进程走通：
1. **正常路径**：入口解析 → 领域状态变更 / 持久化 → 返回值、投递回执、SSE 广播与前端渲染；
2. **失败路径**：结构化 `error` / `ApiError` 传播与回滚（预检报错、子进程秒退、HTTP 非 2xx、SQLite 冲突、畸形 JSON/SSE 帧）；
3. **取消与超时路径**：Go `ctx.Done()` 级联中止与 Goroutine/子进程回收、长轮询超时、守护进程关闭，以及 TS `AbortController`、切房/卸载时的 `EventSource` 与定时器释放；
4. **边界与并发退化路径**：空输入、超限载荷、保留字 `@all`、共享连接多 `handle`、重复并发请求与 `go test -race` 数据竞争。

### 3. 反 AI 创可贴开发 Go + TypeScript 九项专项审计清单（每次复核与全仓重审必查）

1. **根因修复 vs 下游局部 `if` 创可贴**：
   - 核查修复与分支是在系统边界解析层或核心状态模型消除了脏数据与非法状态源头，还是在下游第 N 层函数开头硬塞 `if req.Name == "" || res == nil { return fallback }` 临时掩盖上游契约松散？凡属下游创可贴者定为重要或阻断缺陷。
2. **Go 零值开关膨胀、`type X string` 假铅封与 `(nil, nil)` 幽灵三态（Go 必查重灾区）**：
   - **零值塞开关**：公开 `struct` 或内部状态是否堆叠了多个互斥 `bool` 标志与可空字段拼盘，且旧构造点靠 Go 零值静默补全蒙混过关，未收敛为闭合接口（Sealed Interface）或全参构造函数？
   - **假铅封穿透**：值对象是否误写成了可被外部包直接 `SafeID("raw")` 强转伪造的 `type SafeID string`，而非包裹未导出小写字段的 `struct { val string }`？所在包体积是否过大导致同包其他文件直接篡改小写私有字段？
   - **`(nil, nil)` 幽灵返回**：返回 `(*T, error)` 的函数是否存在既不返 `error` 又返 `nil` 指针的分支？
3. **穷举破坏与字符串判错补丁**：
   - Go 强类型枚举 / 闭合接口 `switch` 与 TS 判别联合 `switch` 是否写了吞掉新增分支的普通 `default:`（TS 缺少 `const _: never` 断言）？TS 协议联合类型是否混入 `| string` 逃生口破坏穷举？
   - Go 错误分支是否违规使用 `strings.Contains(err.Error(), ...)` 字符串匹配打补丁，而非 `errors.Is` / `errors.As` 结构化错误代数？
4. **静默吞错与并发/句柄泄漏**：
   - Go 侧是否存在 `_ = fallible()` 丢弃错误、`if err != nil { return nil }` 反向吞错、断掉 `context.Context` 传播，或启动了无退出回收保障的野生 `go func()`？
   - TS 侧是否存在空 `catch`、悬空未等待 Promise、未挂载 `AbortController` 的可取消请求，或未成对清理的 SSE / 定时器 / 事件监听句柄？
5. **暴力强转与撕毁门禁封条**：
   - TS 是否存在 `any`、`!` 非空强拆、`as unknown as T` 双重强转撬锁，或对未校验的 `JSON.parse` / `res.json()` 直接 `as T` 强转透传？
   - Go / TS 是否擅自添加了无底层 OS/Syscall/浏览器兼容硬理由的 `//nolint`、`@ts-ignore`、`@ts-expect-error`、`eslint-disable`？
6. **跨层偷渡与上游特判下游**：
   - 通用调度/编排包是否直接 `import` 具体子驱动/子业务包并用 `switch / if` 硬编码特判具体子类型？平级兄弟业务域/接入面/视图组件之间是否存在横向 `import`？是否违规创建了 `common` / `utils` / `util` / `helper` / `helpers` / `shared` / `misc` / `model(s)` / `orchestrator` 垃圾桶目录？
7. **实现风格一致性（单一事实源）**：
   - 同一种横切行为（参数归一化校验、HTTP/JSON 错误响应信封、SQLite 事务/锁管理、SSE 推送、前端 API 请求与状态同步）全仓只允许唯一实现，出现分叉的第二种写法即定为重要缺陷。
8. **僵尸死代码与空壳抽象**：
   - 逐一核查所有导出/未导出类型、接口、方法、结构体字段、DTO、组件 props 与辅助函数是否具有**真实生产调用方**（附全仓搜索与调用链位置证据）。新建 `V2` 却保留的旧死函数、无跨层解耦/外部 I/O 测试接缝价值的单实现空壳接口必须彻底清剿。
9. **同包/同模块连调接力与浅模块工序外溢（深模块职责探针）**：
   - **结构探针判据**：只要模块 A 在同一函数/调用链内对**同一外部 package / 模块 B** 连续调用 `>= 2` 个导出方法，且前序返回值仅充当后续调用输入或在 A 本地做领域过滤/切片拼接/去重（A 未基于中间产物执行 A 专属的异构域决策），即定性为**浅模块工序外溢（Major / Blocker）**，必须将整套内部工序下沉收束为 B 的单一意图深接口并回收中间步骤的导出可见性。
   - **宽导出与破窗核查**：核查 Go 领域包是否将内部子部件、存储分片、中间加工步骤或包级可变 `var` 随手首字母大写导出；核查 TS 是否绕过模块窄出口偷引内部实现文件（如 `api/parse`）或在组件层手拼领域内部结构体。
   - **合法豁免对照**：若上层协调者（如 `httpapi` / `App.tsx`）顺序或并行组装多个**彼此正交、互不知情的独立深模块**（例如 `rooms.Detail` + `harnesses.ActiveWakes`），且每一步产出均为独立完整领域结果，则属合法顶层用例编排，不判违规。

### 4. Go 后端专项检查清单（未涉及项写“未涉及”）

#### A. 架构边界与领域不变量
- **单向依赖与包边界**：是否通过 `app/arch_test.go` 与 `golangci-lint run ./app/...`？是否存在上游拆读下游内部结构、`room` 与 `harness` 横向互调、`edge/*` 横向互调或新增无归属共享包？
- **三阶段 `Summon` 与 `Wait` 竞态不变量**：`Summon` 阶段 A（配置正则、环境变量、端点探活、二进制解析、HTTP 自启与 `Preflight`）失败是否真正做到数据库零写入？阶段 B 预注册成员 `lease_expires_at` 是否为空？阶段 C 同步窗口失败回滚是否安全且不误删真实发言成员？`Wait` 是否保持 `check-register-recheck` 顺序且关房 `Close` 时正确唤醒挂起 Waiter 而不复活已归档房间成员？
- **Windows 与 MCP stdio 边界**：`agora mcp` stdio 模式是否绝不向 `stdout` 输出任何日志？Windows 下子进程是否隐藏控制台窗口、正确透传合并后的 `cmd.Env`，且沙盒只读目录能优雅降级？

#### B. 资源、Context、Defer、内存安全与错误链路（6 维 20 条逐项核对）
1. **`context.Context` 传播与取消边界（条目 1–4）**：
   - **(1) 首参贯穿**：所有网络（含 `DialContext`）、SQL、子进程与阻塞等待调用是否全链路透传首参 `ctx`，未在中途静默替换为 `context.Background()`，且未给纯内存函数强塞虚假 `ctx`？
   - **(2) 后台脱钩上界**：`context.WithoutCancel` 是否仅在立即包裹秒级 `WithTimeout` 的前提下用于收尾写库？跨请求长时后台任务（Spawn、SSE 排空、L3 `Waker`）是否统一派生自服务根 `bgCtx`（零 `reqCtx` 值链滞留）且套有 `WithTimeout` 上界？
   - **(3) `cancel` 释放与禁存请求 `ctx`**：每次 `WithCancel` / `WithTimeout` 下一行是否紧跟 `defer cancel()`？业务数据或队列结构体是否未夹带单次请求 `ctx`？
   - **(4) 可中断等待**：带 `ctx` 的重试/轮询是否全部用 `time.NewTimer` + `select <-ctx.Done()` 替代裸 `time.Sleep` 与循环内 `time.After`？
2. **`defer` 纪律与句柄/连接归还（条目 5–8）**：
   - **(5) 禁循环内 `defer`**：`for` 循环体内是否不存在直接注册的 `defer`？
   - **(6) 先判错再 `defer Close()`**：文件、HTTP 响应、SQL `Rows`/`Tx` 是否均在判完 `err != nil` 后才注册 `defer`？
   - **(7) HTTP 连接池归还与 SSE 区分**：非流式 `resp.Body` 未读至 EOF 关闭前是否执行 `io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))` 以复用 Keep-Alive 连接？SSE 流是否避免阻塞排空、直接 `Close()` 断流？
   - **(8) 单连接 SQLite 铁律**：`MaxOpenConns(1)` 下是否绝无在 `rows.Close()` 前嵌套发起第二次 DB 操作的自死锁隐患？遍历后是否检查 `rows.Err()`？`BeginTx` 后是否立即 `defer tx.Rollback()`？
3. **Goroutine、子进程与 `io.Pipe` 安全（条目 9–11）**：
   - **(9) 零孤儿 Goroutine 与取消联动**：所有后台协程是否有确定退出路径并随宿主服务 `Close()` 终止？`http.Server` 是否配置 `BaseContext` 联动取消在途 `Wait`/SSE 请求？`Summon` 阶段 C 同步窗口取消/失败时是否同步 `cancelSpawn()` 终止已拉起的后台进程或 SSE 流？
   - **(10) `io.Pipe` 排空与前置校验防死锁**：正则/模板编译是否在 `cmd.Start()` 前完成？`io.Pipe` 读端若提前退出（如 `bufio.Scanner` 超长行报错），是否调用 `io.Copy(io.Discard, pr)` 排空防止写端子进程与 `cmd.Wait()` 双向死锁？
   - **(11) 子进程 `WaitDelay`**：`exec.CommandContext` 是否设置 `cmd.WaitDelay`，防止孙进程继承标准流句柄挂死 `cmd.Wait()`？
4. **内存回收与防无界膨胀（条目 12–14）**：
   - **(12) 长驻 `map` 清理与缩容**：长驻 `map` 在子项清空或会话结束时是否 `delete` 顶层键且活跃访问刷新 `lastSeen`？动态键超阈值淘汰后是否通过 `make` + `maps.Copy` 重建 `map` 释放底层 bucket？
   - **(13) I/O 字节硬上界**：HTTP 服务端请求体是否套 `http.MaxBytesReader` 且配置 `IdleTimeout`？客户端与驱动非流式响应是否套 `io.LimitReader`（无裸 `io.ReadAll`）？
   - **(14) 防大缓冲底层数组钉死**：从大 `[]byte` / `string` 提取长期驻留字段时是否独立拷贝，未钉死整块大缓冲？
5. **锁粒度与并发落盘一致性（条目 15–16）**：
   - **(15) 锁内零阻塞 I/O**：持有 `sync.Mutex` / `sync.RWMutex` 期间是否绝无磁盘、网络、SQL、子进程或阻塞 `chan` 操作？并发快照落盘是否由独立持久化锁串行化最新状态？
   - **(16) 随机临时文件与 Windows 原子替换**：原子写文件是否使用 `os.CreateTemp` 同目录随机后缀、校验完 `Write` + `Close` 后再替换（不提前 `os.Remove` 目标文件），且在 Windows 下通过进程内互斥 + 随机抖动重试消除 `MoveFileExW` 竞争？
6. **错误分类与抛错链路（条目 17–20）**：
   - **(17) 源头定性无错配**：`ErrInvalidArgument`(`400`)、`ErrRoomNotFound`/`ErrMemberNotFound`(`404`)、`ErrHandleInUse`/`ErrVersionConflict`/`ErrRoomPaused`(`409`)、`ErrDriverConfig`(`500`)、`ErrDriverUnavailable`(`503`) 是否在原发点准确标记？是否存在上层一刀切 catch 后重包为 `ErrInvalidArgument` 混淆错误种类的情况？
   - **(18) 抛错链路干净可溯**：中间层是否做到无额外语义时直接原样上抛、补充上下文时用单层 `%w` 保留根因链？是否存在机械重复套壳或在连接/回退失败时丢弃根因 `err` 的无意义 catch？
   - **(19) 取消/超时不误吞**：重试、回退（`Wake.Fallback` / 端口轮换）与沙盒降级分支是否先判 `ctx.Err()` / `Canceled` / `DeadlineExceeded` 直接返回，未把取消或超时误当作普通不可达或 `invalid JSON` 吞掉？
   - **(20) 禁静默吞错与双错合并**：SQL 写语句、显式 `env-sync` 落盘与主路径 `BindMemberDriver` 是否均检查并返回 `err`（无 `_ =` 伪造成功）？主路径失败伴随回滚报错时是否使用 `errors.Join` 合并？

### 5. TypeScript 前端专项检查清单（`web/`，未涉及项写“未涉及”）
- **单向依赖与模块边界**：是否严格遵守 `main.tsx -> components/ -> logic/ -> api/` 单向依赖（`api/`、`logic/` 零反向导入 `components/`，`api/` 零导入 `logic/`）且无垃圾桶目录？
- **类型门禁与边界校验**：`web/tsconfig.json` 是否覆盖 `strict` + `noUncheckedIndexedAccess` + `exactOptionalPropertyTypes` + `noImplicitOverride` + `noUnusedLocals` + `noUnusedParameters` + `noFallthroughCasesInSwitch`？是否存在 ESLint / 依赖边界守卫缺口？外部 JSON/SSE/Query 是否在边界解析而非裸 `as T` 强转？
- **本地安全与同源防护**：是否绝对禁止 `dangerouslySetInnerHTML` 渲染未清洗内容（含 Markdown URL 协议白名单防 `javascript:` XSS）？`vite.config.ts` 代理是否保持 `changeOrigin: false`？
- **单条全局 SSE 与异步取消**：是否保持单条 `GET /api/v1/events` 且切房不重连、120ms 防抖与断连自愈？所有切房/刷新异步请求是否绑定 `AbortController` 防止竞态覆盖与卸载后更新？
- **数据忠实度与视觉红线**：是否 100% 仅渲染后端真实持久字段与实时快照，未捏造假文案或易蒸发假回执？

### 6. 测试质量与冗余清理
- 新增或既有测试是否满足“改生产逻辑必挂、改无关文案不挂”且使用独立临时目录 / `:memory:` / `t.Setenv`（绝不触碰宿主机真实守护进程或外部服务）？是否混入根 [AGENTS.md](../AGENTS.md) §7 禁止的 8 类无效测试？
- 是否覆盖正常、失败、取消/超时、边界输入四路径且退出后工作区零残留？

---

## 三、四要素证据门槛与输出格式

每条正式发现必须同时具备四要素（缺一则降级为“待确认”或不写）：
1. **触发条件**：具体输入、状态演进或并发/取消时序；
2. **精确位置**：文件路径、符号与关键行号（同类不一致或重复代码须列出全部对比位置）；
3. **实际后果**：契约破坏、修改放大、死锁/Goroutine/句柄泄漏、状态撕裂、安全越界或静默吞错；
4. **防线缺口**：为何现有 `struct`/类型封装、`golangci-lint` / `tsconfig` / ESLint 或 `app/arch_test.go` 未能在编译/测试期提前拦下，以及应补齐哪道机械门禁。

每条发现同时标注：
- `[范围：本轮内 | 超范围]`
- `[行为：不变更契约 | 需变更契约]`

### 严重级别
- **阻断（Blocker）**：违反硬红线（数据损坏/静默吞错、死锁/Goroutine 或句柄泄漏、XSS/越权、反向跨层或兄弟域循环耦合、生产路径 `panic`/强转崩溃、`(nil, nil)` 或取消误吞引发状态撕裂）。
- **重要（Major）**：局部 `if` 创可贴掩盖上游契约、Go 零值布尔开关拼盘或 `type X string` 假铅封、穷举破坏（吞分支 `default:` / `| string` 逃生口）或字符串判错、同类操作分叉写法、残留死代码/空壳接口、缺失关键静态门禁防线或核心路径缺测。
- **建议（Minor）**：局部命名、精简或微调，不影响契约、防线与模块边界。

### 输出结构
1. **意图与边界复述**
2. **复核结论**：`通过` / `有风险（需修复后复审）` / `未验证`
3. **独立执行的只读检查命令与结果**
4. **分级发现列表**（按 `阻断` → `重要` → `建议` 排序；零问题时须列出已走通核验的关键调用链与一致性比对项）
5. **防线缺口与机械门禁加固建议清单**
6. **需上报用户裁决事项**（无则写“无”）
7. **未验证项及客观原因**

---

## 四、常见误报护栏
- 只看单个函数，未沿组合根与调用方核对完整调用链。
- 把编译器、SQLite 事务或已铅封类型系统保证的不变量当成缺失防御，或反过来把不可信外部输入当成受信任结构。
- 用“测试全部通过”代替并发、取消、类型防线与架构边界核查。
- 报告不存在真实调用入口的假想链路，或把刻意保留的协议扩展字段误判为僵尸死代码。
