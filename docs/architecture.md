# AgentAgora 架构与工程设计说明

本文档说明 **AgentAgora** 的系统定位、横层×纵域模块边界、持久化模型、三阶段会话召入与 L3 单飞唤醒设计，以及内嵌单二进制 Web 检视页与传输解耦的独立移动端入口架构决策。

---

## 1. 核心架构取舍

1. **去中心化对等房间（Blackboard / Shared Room）**
   - 每个 Harness 会话在自身原生环境运行，保留各自 UI/TUI、长上下文、模型配置与沙箱权限，仅通过共享房间交换结构化黑板状态（`room_state`）与带源码指针的消息（`refs`）。
2. **横层 × 纵域无环解耦（`app/` 二维矩阵）**
   - Go 后端统一收口于 `app/`，按 `cmd → edge → domain → platform` 单向无环 DAG 组织，由 `app/arch_test.go` 在每次测试时静态扫描 AST 强制拦截违规引用、领域间横向互引、无归属共享包（`model` / `common` / `util`）以及组合根 `app/cmd/agora` 内的适配器/桥接类型或包级变量。
   - `app/domain/room`、`app/domain/harness` 与 `app/domain/mobile` 三个原子领域互不导入（零横向依赖），其中 `room`、`mobile` 与叶子契约 `driver` 保持零 `net/http` 依赖。房间域拥有三阶段召入编排与单飞 L3 唤醒策略，通过最小叶子契约 `app/domain/driver`（`Runtime` / `SpawnPlan` / `WakeInput`）委派外部驱动执行，`*harness.Service` 依赖并原生实现 `driver.Runtime`，组合根单行装配（零桥接层，移除 `harness` 不破坏契约与房间域）。`app/edge/cli` 单向复用 `app/edge/httpapi` 守护客户端契约，使 `*httpapi.Client` 原生满足 `cli.Daemon`。
3. **纯本地 Loopback 优先与单二进制（Windows 一等公民）**
   - 主控制面严格默认绑定 `127.0.0.1`（默认端口 `4318`），基于纯 Go + 纯 Go SQLite（`github.com/ncruces/go-sqlite3`）构建单一可执行文件 `agora.exe`，免 CGO 与外部运行时。
   - 移动端远程访问采用**“双端口物理隔离 + 能力内置、传输解耦”**决策：仅在显式配置 `--mobile-listen`（或 `AGENTAGORA_MOBILE_LISTEN`）时额外启动受鉴权的独立移动端端口（推荐 `4319`），不绑定 Tailscale/Cloudflare/frp 或自建云中继，由用户按自身网络条件自由组合传输层。

---

## 2. 进程与目录拓扑

```text
+---------------------------+     +---------------------------+     +---------------------------+
| Antigravity (MCP+Sidecar) |     | OpenAI Codex / Claude CLI |     | 桌面 Web / 手机 PWA 入口  |
+-------------+-------------+     +-------------+-------------+     +------+-------------+------+
              | stdio MCP + env-sync            | stdio 或 HTTP /mcp       | 本机直连    | LAN / Tailscale / Tunnel
              v                                 v                          v             v
      [ agora mcp / env-sync ]            [ agora mcp ]              4318 控制面     4319 移动鉴权面(可选)
              \                                 |                       /                | (Cookie + 2FA/配对码)
               +--------------------->  http://127.0.0.1:4318  <-------+                 |
                                                |                                        |
                                  +-------------+----------------------------------------+----+
                                  |              agora serve (单二进制守护进程)                |
                                  |  edge/httpapi (4318 控制面 + 可选 4319 移动面) + edge/mcp  |
                                  |        domain/room + domain/harness + domain/mobile       |
                                  +-------------+---------------------------------------------+
                                                |
                                                +──► ~/.agentagora/agora.db (WAL)
                                                └──► ~/.agentagora/mobile_auth.json (0600, SHA-256 会话 + 2FA)
```

| 路径 | 架构横层 | 职责边界 |
| :--- | :--- | :--- |
| `app/cmd/agora` | 进程入口与组合根 | 直接承接 `serve`（守护进程）与 `mcp`（stdio 服务）两种进程模式参数解析、信号绑定与唯一依赖装配，普通用户命令分发至 `edge/cli`（零适配器/桥接类型） |
| `app/edge/cli` | 接入层 | 用户客户端 CLI 子命令参数解析与人机双格式渲染、`env-sync [--sidecar]`、`mobile` 管理及沙盒内只读本地探测降级 |
| `app/edge/httpapi` | 接入层 | Loopback HTTP/JSON API、可选独立移动端受鉴权端口（Cookie/路由隔离薄适配）、SSE 实时流与禁 3xx 重定向的断线自愈 `Client` |
| `app/edge/mcp` | 接入层 | 官方 Go MCP SDK 封装，面向单一 `RoomBackend` 注册全部 10 个 `room_*` 工具并托管 stdio 协议日志隔离与退出退房（零 `harness` 依赖） |
| `app/domain/driver` | 领域契约 | 零内部依赖的外部驱动最小叶子契约（`Capabilities`、`SpawnPlan`、`WakeInput`、`Runtime` 接口，零房间状态与具体驱动细节） |
| `app/domain/room` | 领域层 | 房间状态机、成员租约与在线态推导、Waiter 防竞态唤醒、黑板乐观锁、软关闭归档、三阶段 `Summon` 编排与单飞 L3 唤醒调度（零 `net/http` 与 `harness`/`mobile` 依赖） |
| `app/domain/room/sqlite` | 领域适配器 | `room.Store` 的纯 Go SQLite WAL 实现（仅由 `app/cmd` 与测试导入） |
| `app/domain/harness` | 领域层 | 纯外部驱动引擎：声明式驱动配置、别名解析、白名单环境持久化探活及底层 `PrepareSpawn`/`Wake` 执行（零 `room` 依赖，原生实现 `driver.Runtime`） |
| `app/domain/mobile` | 领域层 | 传输解耦的移动端一次性配对码、RFC 6238 TOTP 2FA 防重放、限流防爆破、`0600` 原子回滚持久化与 `WatchSession` 吊销广播（零 `net/http` 依赖） |
| `app/platform/paths` | 平台底座 | `~/.agentagora` 目录、同目录随机临时文件原子替换、`daemon.json`、`ambient_env.json` 与 `mobile_auth.json` 路径 |
| `app/platform/proc` | 平台底座 | 跨平台无窗口子进程、脱离 Windows 父 Job Object 回退、沙盒日志只读降级 |

---

## 3. 关键可靠性设计

### 3.1 三阶段 `Summon`（单次配置解析 + 预检零污染 + 待握手态 + 同步/迟到互斥绑定）
1. **阶段 A（房间预检 + 单次解析外部预检）**：`room.Service.Summon` 先校验房间 Loop Guard 熔断状态与句柄占用冲突，再单次调用 `driver.Runtime.PrepareSpawn`；`harness.Service` 仅解析一次 `drivers.json`，手动驱动返回 `Start == nil` 的 `driver.SpawnPlan`，程序化驱动完成环境变量/端点 TCP 活性、正则与可执行文件定位等预检后返回携带启动闭包的 `driver.SpawnPlan`。任一步失败直接返回错误，数据库零写入。
2. **阶段 B（待握手态落库 `stageSummon`）**：房间域依据 `SpawnPlan` 在同一 SQLite 事务内预注册目标成员（`lease_expires_at` 置空，不授予假在线租约，直至被召入会话真实调用 `room_join`）并写入初始任务交接消息。
3. **阶段 C（启动、瞬时失败回滚与互斥绑定）**：调用 `SpawnPlan.Start` 启动后台子进程或 SSE 消息流；同步窗口失败或取消时先封死迟到回调并中止后台回合，由 `room` 原子回滚预注册成员、调用方游标与孤儿交接消息；同步窗口内返回会话 ID 与超窗后 `onLateSessionID` 回调严格互斥，各自至多执行一次成员绑定。

### 3.2 环境桥接与混合动作模式（打通桌面 GUI 宿主）
- 针对仅向子 Shell 或 Sidecar 注入动态地址与令牌的桌面宿主（如 Antigravity 的 `ANTIGRAVITY_LS_ADDRESS` / `ANTIGRAVITY_CSRF_TOKEN`）：
  - 提供 `agora env-sync [--sidecar]` 将动态环境原子持久化至 `~/.agentagora/ambient_env.json`（`0600`），并在每次探测与召唤前执行 TCP 活性校验剔除重启残留的死端口。
  - 驱动动作配置支持动作级模式覆盖（如 `Spawn` 走 HTTP JSON `CreateConversation`，`Wake` 走 `exec` `agentapi send-message` 并内置 `--as-user` 到普通消息的自动 `Fallback`）。

### 3.3 Windows 守护韧性与共享 MCP 连接隔离
- **脱离 Job Object 与客户端断线自愈**：`platform/proc` 优先以 `CREATE_BREAKAWAY_FROM_JOB | CREATE_NO_WINDOW` 启动后台守护进程；`httpapi.Client` 内置 `SetAutoHeal`，守护进程重启后下一次请求自动重建重连。
- **共享 Stdio MCP 多 Handle 冲突拦截**：当同一 IDE MCP 连接在同一房间注册了 2 个及以上 `handle` 时，强制要求显式传 `handle`，杜绝跨会话身份串扰。

### 3.4 内嵌 Web 房间检视页（`web/`）
- Go 后端收口于 `app/`，前端控制台位于仓库根平级 `web/` 目录（Preact + TypeScript + Vite），由 `web/embed.go` 通过 `DistFS()` 仅在组合根 `app/cmd/agora` 注入 `httpapi.Server`，实现纯 Go 单二进制分发。
- `edge/httpapi` 提供只读聚合端点 `GET /api/v1/rooms`、`GET /api/v1/rooms/{room}`（单次返回房间元信息、全体成员实时状态、共享黑板、持久化唤醒回执、成员退出时间线与活跃 L3 唤醒状态）、`GET /api/v1/messages` 及 `GET /api/v1/events?room={room}` SSE 实时流，并以 `http.NewCrossOriginProtection()` 提供本地同源防护。
- 前端支持 `< 768px` 响应式侧栏与全屏抽屉、图形化召入电脑端 Agent（`SummonDrawer`）、零依赖 ISO/IEC 18004 二维码生成（`web/src/logic/qr.ts`）、PWA `manifest.webmanifest`、`interactive-widget=resizes-content` + `window.visualViewport` 软键盘高度/偏移同步，以及 `visibilitychange` / `online` 锁屏断线自愈。

### 3.5 移动端远程接入架构决策（双端口物理隔离 + 双轨认证）
1. **传输层完全解耦（兼顾三类用户）**：
   - 应用核心不内置或强依赖任何云端中继或商业 VPN，仅提供 `--mobile-listen` 独立受鉴权 HTTP 入口；用户可按环境自由组合：① **Tailscale / WireGuard / ZeroTier 私网反代**（监听 `127.0.0.1:4319` + `tailscale serve`，零公网暴露且 Wi-Fi/5G 全通 + 自动 HTTPS）、② **纯局域网直连**（监听 `0.0.0.0:4319`，零第三方软件）、③ **反向出站隧道**（监听 `127.0.0.1:4319` + `cloudflared` / `frp` / `zrok`，手机零安装且 Wi-Fi/5G 全通）。
2. **双端口物理隔离（根治反代回环 Confused Deputy 漏洞）**：
   - 本地反向代理（如 `tailscale serve`、`cloudflared`）转发外部请求时，内核层 `r.RemoteAddr` 恒为 `127.0.0.1:<ephemeral>`；若复用 `4318` 并按回环 IP 或 `X-Forwarded-For` 判断免密，极易因代理漏头导致失败开放（Fail-Open）越权。
   - 因此在操作系统端口层硬切分：`4318` 仅服务本机 CLI/MCP/桌面端与设备配对管理（绝不挂载外网反代）；`4319` 独立路由表物理不注册 `/mcp`、`/api/v1/shutdown`、`/api/v1/env/sync`、`/api/v1/sessions/disconnect` 与 `/api/v1/mobile/*`（命中一律 `404`），并对 `POST /api/v1/rooms/summon` 追加设备级 `allow_summon` 守卫（未授权 `403`）。
3. **Cookie + 同源保护（适配原生 `EventSource`）**：
   - 浏览器原生 `EventSource` 无法附加自定义 `Authorization` 请求头；本方案签发 30 天有效期 `HttpOnly; SameSite=Strict` 会话 Cookie（HTTPS 下自动附 `Secure`），叠加 Go 标准库 `http.NewCrossOriginProtection()` 校验 `Sec-Fetch-Site` / `Origin`，同时防御 XSS 窃取与跨站/兄弟子域 CSRF。
4. **一次性扫码配对 + 纯 Go RFC 6238 TOTP 2FA 共存**：
   - 保留 5 分钟单次消费的一次性配对码（照顾无验证器用户与精细单设备控权），并内建零依赖 RFC 6238 HMAC-SHA1 TOTP（6 位动态码、30 秒步长、±1 窗口容错、`last_used_step` 防同窗口重放、桌面端两步验证激活），解决外出后 Cookie 失效或换设备无法坐回电脑前扫码的痛点。
   - 两种登录入口共用按底层对端地址限流（不信任可伪造的 `X-Forwarded-For`，每分钟连续失败 5 次返回 `429`）；会话仅以 SHA-256 哈希 + 常量时间比对落盘至 `mobile_auth.json`（`0600` 权限，写盘失败自动回滚内存）；移动端 SSE 通过单锁原子 `WatchSession` 监听吊销广播，在桌面吊销设备后即时断流。
