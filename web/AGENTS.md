# AGENTS.md — web/（前端工程）工作约定

> 本文件约束仓库根 `web/` 下的前端工程与静态资源内嵌入口，优先级高于根 [AGENTS.md](../AGENTS.md)。

---

## 1. 目录职责与单二进制内嵌边界

```text
web/
├── embed.go          # Go 内嵌包（//go:embed all:dist -> DistFS() fs.FS），仅由 app/cmd/agora 导入
├── dist/
│   └── .keep         # 保证无 Node 环境下 go build ./app/cmd/agora 正常编译
├── index.html
├── public/           # PWA 静态清单（manifest.webmanifest）与矢量图标（icon.svg）
├── package.json      # Vite + Preact + TypeScript + Vitest（零重型 UI 库，gzip 目标 <50KB）
├── tsconfig.json
├── vite.config.ts    # 开发期 proxy 至 127.0.0.1:4318，保持 changeOrigin: false 兼容同源防护
└── src/
    ├── api/          # HTTP/JSON 强类型契约、移动端鉴权/召入客户端与单条全局 SSE 客户端
    ├── logic/        # 纯函数业务推导（状态机、安全 Markdown、流向图、Query 路由与零依赖 QR 编码）
    ├── styles/       # 浅色默认 + 哑光暗色 CSS 变量体系、去边框布局与 <768px 移动端响应式样式
    └── components/   # Preact 视图组件（含移动端 PairGate、桌面端 MobileDrawer 与共用 SummonDrawer）
```

## 2. 不可妥协的前端与视觉红线

1. **全中文、单色克制、去边框与渐进折叠**：遵循 `#web-ui-design` 定稿规范——默认浅色清爽两栏 + 按需滑出右侧抽屉；全屏仅 1 个交互主色，严禁霓虹外发光与多色徽章堆砌；常态不显示冗余“在线/就绪/实时”提示（异常断连或循环熔断时才显形）。
2. **100% 数据忠实度**：只渲染后端真实持久字段与实时内存快照；严禁捏造系统文案、虚构附件或挂载刷新即蒸发的单条历史回执。
3. **本地安全红线**：严禁使用 `dangerouslySetInnerHTML` 渲染未清洗文本（Markdown 必须解析为安全 VNode 树防本地 XSS）；开发期 `vite.config.ts` 代理严禁篡改 `Host`（保持 `changeOrigin: false`）以配合 Go `http.NewCrossOriginProtection()`。
4. **单条全局 SSE**：整个应用只维护一条 `GET /api/v1/events` 连接，切房不重连，收到 `event: sync` 后按 120ms 防抖刷新当前视图，断连重连后自动拉快照自愈。

## 3. 防 AI 创可贴开发机械死锁（TypeScript 专版）

1. **锁 1（判别联合与穷举无兜底）**：
   - 互斥加载态、视图模式、连接态或请求结果严禁在同一状态对象中堆叠多个互斥布尔开关与可空字段拼盘，必须建模为 `readonly` 判别联合类型（Discriminated Unions，如 `{ readonly kind: 'loading' } | { readonly kind: 'ready'; readonly data: T } | { readonly kind: 'failed'; readonly error: ApiError }`）。
   - 对判别联合与受控枚举的 `switch` 必须在 `default` 分支写 `const _exhaustive: never = value; return _exhaustive;`（并在启用 ESLint 后配 `@typescript-eslint/switch-exhaustiveness-check`），严禁写吞掉新增分支的普通 `default:` 兜底。
   - 服务端协议枚举契约（如成员状态、事件 `kind`、同步 `reason`、回执 `status`、驱动 `mode`）应显式建模为受控联合类型，严禁在类型定义中混入 `| string` 逃生口使编译期穷举失效（兼容未知扩展值须在 `src/api/` 边界显式解析归类为 `{ kind: 'unknown'; raw: string }`）。
2. **锁 2（系统边界解析 `Parse, don't validate` 与名义 Branded Types）**：
   - 来自后端 HTTP/JSON/SSE 帧及 URL Query 的不可信输入必须在 `src/api/` 与 `src/logic/routing.ts` 边界一次性解析校验，拒绝直接把未校验的 `JSON.parse(...) as T` 裸透传进渲染层。
   - 关键业务标识（如房间名、成员 handle）在需要防原语串用时使用名义品牌类型（`unique symbol` Branded Type），仅在唯一解析边界构造，业务代码严禁使用 `as BrandedType` 强转伪造；下游 `src/logic/` 与 `src/components/` 信任类型不变量，严禁反复堆砌防御性判空/格式 `if` 创可贴。
3. **锁 3（零容忍 TS 门禁、取消回收与僵尸清零）**：
   - `web/tsconfig.json` 目标严格编译集为：`strict: true`、`noUncheckedIndexedAccess: true`、`exactOptionalPropertyTypes: true`、`noImplicitOverride: true`、`noUnusedLocals: true`、`noUnusedParameters: true`、`noImplicitReturns: true`、`noFallthroughCasesInSwitch: true`（当前已启项以 `web/tsconfig.json` 为准，缺失项须作为防线缺口补齐；接入 ESLint 时执行 `--max-warnings 0` 强制拦截 `no-explicit-any`、`no-unsafe-*`、`no-non-null-assertion`、`no-floating-promises`、`no-empty`）。
   - 严禁使用 `any`、`!` 非空强拆、`as unknown as T` 双重强转撬锁、空 `catch` 块、悬空未处理 Promise，以及无底层浏览器/库兼容硬理由的 `@ts-ignore`、`@ts-expect-error`、`eslint-disable`。
   - 所有可被切房/卸载打断的 `fetch` 必须绑定 `AbortController` 并在 `useEffect` 清理函数内显式 `abort()`；`EventSource`、防抖定时器与 DOM 事件监听必须成对释放，零句柄/回调泄漏。
   - 失去真实生产调用方的死代码、废弃 props、旧包装函数与未用导出必须当场连根删除。
4. **锁 4（单向无环 DAG 依赖与禁建垃圾桶目录）**：
   - `web/src/` 严格保持单向依赖：`main.tsx -> components/ -> logic/ -> api/`（`components/` 可直接调用 `api/` 边界函数与类型）；严禁 `api/` 或 `logic/` 反向导入 `components/`，严禁 `api/` 导入 `logic/`，避免平级视图组件间横向互引（无状态共享原语仅限 `Icons` / `MessageParts`）。
   - 严禁在 `web/src/` 下创建 `common/`、`utils/`、`util/`、`helper/`、`helpers/`、`shared/`、`misc/`、`model/`、`models/`、`orchestrator/` 等无归属垃圾桶目录，全部由 `web/arch.test.ts` AST 守卫强制拦截。
5. **锁 5（深模块窄门、目录出口约束与独占设计秘密清单）**：
   - **封死跨层偷引内部实现**：`components/` 与 `logic/` 仅允许导入 `api/client`（运行时出口）与 `api/types`（类型出口），`web/arch.test.ts` 物理禁止外部绕过 `api/client` 直接导入 `api/parse` 等内部解析文件；无跨文件复用价值的内部加工步骤严禁 `export`。
   - **收束同模块连调胶水**：组件层严禁手动拼装领域内部数据结构（如手工构造 `TimelineItem` 键值或重复实现回执/引用归类），同一领域逻辑的过滤与组合必须下沉至 `logic/` 唯一入口。
   - **各层严禁外泄的独占设计秘密清单**：
     - `src/api/`：HTTP 请求/错误信封解码、`AbortError` 透传、移动端 `sessionID` 边界校验、SSE 指数退避重连与 `ensureConnected` 恢复接口，以及帧边界运行时解析（`parse.ts` 仅限 `api/` 内部使用）。
     - `src/logic/`：因果时间线交错与键值规则、历史翻页与断线自愈快照合并、唤醒回执归类、安全 Markdown VNode 渲染（含 URL 协议白名单）、Query 深链解析与 `?pair=` 一次性凭据立即剥离、零依赖 ISO/IEC 18004 二维码编码（`qr.ts`）与拓扑布局算法。
     - `src/components/`：纯视图渲染、用户交互态、`AbortController`/定时器生命周期、统一 `401` 门禁回退（由 `App.tsx` 单源收口，子抽屉不旁路直调）、`visualViewport` 软键盘高度同步与 `visibilitychange`/`online` 锁屏自愈，不复制业务判定口径。

## 4. 常用验证命令

```powershell
npm --prefix web run typecheck
npm --prefix web test
npm --prefix web run build
```
