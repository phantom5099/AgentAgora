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
│   ├── cli/                   # CLI 子命令分发、共享标志/连接辅助与沙盒只读降级探测
│   ├── httpapi/               # 127.0.0.1 HTTP/SSE 服务端、Web 详情快照接口与断线自愈 Client
│   └── mcp/                   # MCP Server（room_tools.go 核心工具 + summon_tools.go 扩展工具）
├── domain/                    # 横层 2：纯垂直业务领域层（零 MCP SDK 依赖，同层严禁互调）
│   ├── room/                  # 房间、成员、消息序号、L1/L2 Waiter、黑板、软关闭归档
│   │   └── sqlite/            # room.Store 的纯 Go SQLite WAL 适配器（仅允许 cmd 与测试导入）
│   └── harness/               # 声明式 DriverSpec（别名/按需自启/混合模式）、三阶段 Summon、单飞 Waker
└── platform/                  # 横层 3：零业务语义的进程与文件系统原语
    ├── paths/                 # ~/.agentagora 目录、原子写盘、daemon.json 与 ambient_env.json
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
4. **禁建无归属共享包**：禁止创建 `model`、`models`、`common`、`shared`、`util`、`utils`、`orchestrator` 目录或包；每个类型归属唯一领域包。

---

## 3. 接口准则与最小样板原则

1. **生产方返回具体结构体，消费方按需声明窄接口**：所有 `New*` / `Open` 构造函数一律返回具体结构体指针。仅当存在**双传输实现切换**（如 `mcp.RoomBackend` 同时对接进程内 `*room.Service` 与回环 `*httpapi.Client`）、**跨层依赖倒置**（`room.Store`、`room.WakeDispatcher`、`harness.RoomPort`）或**外部进程执行替身**（`harness.WakeExecutor`）时，才在消费方定义最小方法集接口。
2. **禁止手写透传样板**：`edge/httpapi` 服务端路由与客户端调用统一复用泛型编解码辅助函数 `handlePost[Req, Resp]` / `callPost[Req, Resp]`；`edge/cli` 统一复用 `commonOpts` 处理目录、守护发现、环境同步与 JSON 输出。
3. **MCP 工具契约强制要求**：`edge/mcp` 中每个工具必须显式声明 `ToolAnnotations`（`DestructiveHint: false`、`OpenWorldHint: false`，只读工具设 `ReadOnlyHint: true`），并保留共享连接下的多 `handle` 歧义拦截。

---

## 4. 跨包硬不变量（改代码前必须核对）

1. **三阶段 `Summon` 失败零残留**：`harness.Service.Summon` 必须在阶段 A（`PrepareSpawn`）完成驱动别名解析、环境变量与端点探活、二进制查找、HTTP 服务按需自启及 `Preflight` 请求，失败直接返回且数据库零写入；阶段 B 预注册成员必须保持 `lease_expires_at` 为空（不授予假在线租约，直到被召入会话真正调用 `room_join`）；阶段 C 同步窗口内启动失败必须调用 `RollbackSummon` 回滚孤儿消息、调用方游标与预注册成员。
2. **`Wait` 防竞态与关房联动**：`room.Service.Wait` 必须保持 `checkQueued -> addWaiter -> checkQueued` 双检顺序，且 `Close` 归档房间时必须广播唤醒全部挂起 Waiter 返回 `status: "room_closed"`（`defer` 中不得对已关闭房间执行 `TouchMember` 复活成员）。
3. **子进程环境透传与沙盒容错**：`harness` 执行 `ModeExec` 时必须将合并后的 `ambientEnv` 注入 `cmd.Env`；`proc.StartDetached` 与 `cli` `drivers` 在受限沙盒无权写日志或连不上守护进程时必须优雅降级，不得崩溃退出。

---

## 5. 改动落点与验证命令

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
go test -v ./app/domain/room/...
go test -v ./app/domain/harness/...

# 静态架构守卫 + 全量后端验证 + 单二进制构建
go vet ./app/...
go test -v ./app/...
go build -o agora.exe ./app/cmd/agora
```
