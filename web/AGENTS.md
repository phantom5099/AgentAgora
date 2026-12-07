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
├── package.json      # Vite + Preact + TypeScript + Vitest（零重型 UI 库，gzip 目标 <50KB）
├── tsconfig.json
├── vite.config.ts    # 开发期 proxy 至 127.0.0.1:4318，保持 changeOrigin: false 兼容同源防护
└── src/
    ├── api/          # HTTP/JSON 强类型契约与单条全局 SSE 客户端
    ├── logic/        # 纯函数业务推导（状态机、安全 Markdown 解析、流向图计算、Query 路由）
    ├── styles/       # 浅色默认 + 哑光暗色 CSS 变量体系与去边框布局样式
    └── components/   # Preact 视图组件
```

## 2. 不可妥协的前端与视觉红线

1. **全中文、单色克制、去边框与渐进折叠**：遵循 `#web-ui-design` 定稿规范——默认浅色清爽两栏 + 按需滑出右侧抽屉；全屏仅 1 个交互主色，严禁霓虹外发光与多色徽章堆砌；常态不显示冗余“在线/就绪/实时”提示（异常断连或循环熔断时才显形）。
2. **100% 数据忠实度**：只渲染后端真实持久字段与实时内存快照；严禁捏造系统文案、虚构附件或挂载刷新即蒸发的单条历史回执。
3. **本地安全红线**：严禁使用 `dangerouslySetInnerHTML` 渲染未清洗文本（Markdown 必须解析为安全 VNode 树防本地 XSS）；开发期 `vite.config.ts` 代理严禁篡改 `Host`（保持 `changeOrigin: false`）以配合 Go `http.NewCrossOriginProtection()`。
4. **单条全局 SSE**：整个应用只维护一条 `GET /api/v1/events` 连接，切房不重连，收到 `event: sync` 后按 120ms 防抖刷新当前视图，断连重连后自动拉快照自愈。

## 3. 常用验证命令

```powershell
npm --prefix web run typecheck
npm --prefix web test
npm --prefix web run build
```
