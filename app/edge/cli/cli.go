// Package cli 实现 AgentAgora 命令行子命令分发、共享连接与输出参数辅助，
// 以及在受限网络/文件沙盒下向进程内探测优雅降级的能力。
//
// 独占设计秘密：CLI 子命令参数解析与人机双格式（文本/JSON）渲染约定、
// 显式环境变量持久化与沙盒不可达场景下 `drivers` 进程内探测降级逻辑。
package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"

	"github.com/phantom5099/AgentAgora/app/domain/harness"
	"github.com/phantom5099/AgentAgora/app/domain/mobile"
	"github.com/phantom5099/AgentAgora/app/domain/room"
	"github.com/phantom5099/AgentAgora/app/edge/httpapi"
	"github.com/phantom5099/AgentAgora/app/platform/paths"
)

// 编译期校验 *httpapi.Client 原生满足 Daemon 接口，杜绝组合根手工编写字段拷贝适配器。
var _ Daemon = (*httpapi.Client)(nil)

// Daemon 定义 CLI 子命令依赖的守护进程操作集，由 *httpapi.Client 原生实现并支持单测注入替身。
type Daemon interface {
	// BaseURL 返回当前连接的守护进程基础 HTTP 地址。
	BaseURL() string
	// Status 查询守护进程健康状态、运行元数据及活跃房间摘要。
	Status(ctx context.Context) (httpapi.StatusResponse, error)
	// Stop 向运行中的守护进程发送优雅停机指令。
	Stop(ctx context.Context) error
	// ListDrivers 请求守护进程探测全部已注册外部驱动的可用状态。
	ListDrivers(ctx context.Context) (harness.ListDriversResponse, error)
	// SyncEnv 将白名单宿主环境变量推送同步至守护进程并持久化（供显式 env-sync 强校验调用）。
	SyncEnv(ctx context.Context, env map[string]string) error
	// SyncAmbientEnv 采集当前进程白名单宿主环境变量并尽力推送至守护进程（非取消失败仅告警）。
	SyncAmbientEnv(ctx context.Context) error
	// List 按过滤条件查询房间摘要列表。
	List(ctx context.Context, req room.ListRequest) (room.ListResponse, error)
	// Close 软关闭并归档指定房间。
	Close(ctx context.Context, req room.CloseRequest) (room.CloseResponse, error)
	// CloseInactive 批量软关闭当前零在线成员的闲置开放房间。
	CloseInactive(ctx context.Context) (room.CloseInactiveResponse, error)
	// Who 查询指定房间的成员在线态与驱动绑定信息。
	Who(ctx context.Context, req room.WhoRequest) (room.WhoResponse, error)
	// Detail 查询指定房间的只读快照（成员、固定 16/32 分页黑板索引与近期消息）。
	Detail(ctx context.Context, req room.DetailRequest) (room.DetailResponse, error)
	// Post 向指定房间发布一条消息并获取投递回执。
	Post(ctx context.Context, req room.PostRequest) (room.PostResponse, error)
	// Read 按游标增量读取指定房间的消息历史。
	Read(ctx context.Context, req room.ReadRequest) (room.ReadResponse, error)
	// Wait 执行 L1/L2 长轮询等待新消息或房间状态事件。
	Wait(ctx context.Context, req room.WaitRequest) (room.WaitResponse, error)
	// Resume 重置指定房间的循环熔断计数并可选更新最大跳数。
	Resume(ctx context.Context, req room.ResumeRequest) (room.ResumeResponse, error)
	// Summon 触发三阶段外部会话召入并绑定到指定房间。
	Summon(ctx context.Context, req room.SummonRequest) (room.SummonResponse, error)
	// Tail 订阅本地 SSE 消息流并将每条实时消息交由 onMsg 处理。
	Tail(ctx context.Context, roomName string, onMsg func(room.Message)) error
	// MobileStatus 查询移动端入口运行状态、活跃设备数与 2FA 启用情况。
	MobileStatus(ctx context.Context) (mobile.Status, error)
	// MobileCreatePair 生成一次性移动端配对短码及可选扫码链接。
	MobileCreatePair(ctx context.Context, req mobile.CreatePairRequest) (mobile.CreatePairResponse, error)
	// MobileListSessions 列出全部已配对移动设备的只读信息。
	MobileListSessions(ctx context.Context) (mobile.SessionsResponse, error)
	// MobileRevokeSession 使用已铅封设备 ID 定向吊销单个已配对移动设备。
	MobileRevokeSession(ctx context.Context, id mobile.SessionID) error
	// MobileRevokeAllSessions 吊销全部已配对移动设备并返回数量。
	MobileRevokeAllSessions(ctx context.Context) (int, error)
	// MobileTOTPStatus 查询 2FA 验证器的启用状态与召入权限策略。
	MobileTOTPStatus(ctx context.Context) (mobile.TOTPStatus, error)
	// MobileTOTPSetup 初始化一组待确认激活的 2FA 验证器密钥与 otpauth URI。
	MobileTOTPSetup(ctx context.Context, req mobile.TOTPSetupRequest) (mobile.TOTPSetupResponse, error)
	// MobileTOTPConfirm 校验 6 位动态码并激活 2FA 验证器登录能力。
	MobileTOTPConfirm(ctx context.Context, req mobile.TOTPConfirmRequest) (mobile.TOTPStatus, error)
	// MobileTOTPDisable 停用并清除持久化的 2FA 验证器配置。
	MobileTOTPDisable(ctx context.Context) (mobile.TOTPStatus, error)
}

// Hooks 允许测试替换守护进程的连接发现与自动拉起工厂；零值默认走 httpapi 客户端。
type Hooks struct {
	// Ensure 可选的守护进程发现与自动拉起替身；留空时默认使用 httpapi.EnsureDaemon。
	Ensure func(ctx context.Context, dataDir, explicitURL string, port int) (Daemon, error)
	// Discover 可选的已运行守护进程探测替身；留空时默认使用 httpapi.DiscoverClient。
	Discover func(ctx context.Context, dataDir, explicitURL string) (Daemon, error)
}

// ensureDaemon 优先调用测试注入的 Ensure 钩子，否则使用默认客户端发现或自启守护进程。
func (h Hooks) ensureDaemon(ctx context.Context, dataDir, explicitURL string, port int) (Daemon, error) {
	if h.Ensure != nil {
		return h.Ensure(ctx, dataDir, explicitURL, port)
	}
	return httpapi.EnsureDaemon(ctx, dataDir, explicitURL, port)
}

// discoverDaemon 优先调用测试注入的 Discover 钩子，否则使用默认回环客户端探测已运行守护进程。
func (h Hooks) discoverDaemon(ctx context.Context, dataDir, explicitURL string) (Daemon, error) {
	if h.Discover != nil {
		return h.Discover(ctx, dataDir, explicitURL)
	}
	return httpapi.DiscoverClient(ctx, dataDir, explicitURL)
}

// RunContext 在调用方托管的 ctx 取消边界下解析并执行对应的 CLI 客户端子命令。
func RunContext(ctx context.Context, args []string, hooks Hooks) error {
	if len(args) == 0 {
		printUsage()
		return errors.New("missing command")
	}

	cmd, rest := args[0], args[1:]
	switch cmd {
	case "listen":
		return cmdListen(ctx, rest, hooks)
	case "summon":
		return cmdSummon(ctx, rest, hooks)
	case "drivers":
		return cmdDrivers(ctx, rest, hooks)
	case "env-sync":
		return cmdEnvSync(ctx, rest, hooks)
	case "mobile":
		return cmdMobile(ctx, rest, hooks)
	case "rooms", "list":
		return cmdRooms(ctx, rest, hooks)
	case "who":
		return cmdWho(ctx, rest, hooks)
	case "detail":
		return cmdDetail(ctx, rest, hooks)
	case "post":
		return cmdPost(ctx, rest, hooks)
	case "read":
		return cmdRead(ctx, rest, hooks)
	case "tail":
		return cmdTail(ctx, rest, hooks)
	case "close":
		return cmdClose(ctx, rest, hooks)
	case "resume":
		return cmdResume(ctx, rest, hooks)
	case "status":
		return cmdStatus(ctx, rest, hooks)
	case "stop":
		return cmdStop(ctx, rest, hooks)
	case "version", "--version", "-v":
		fmt.Printf("agora %s\n", paths.Version)
		return nil
	case "help", "--help", "-h":
		printUsage()
		return nil
	default:
		printUsage()
		return fmt.Errorf("unknown command %q", cmd)
	}
}

// printUsage 向标准输出打印 AgentAgora CLI 帮助摘要与子命令列表。
func printUsage() {
	fmt.Printf(`AgentAgora (%s) — Local cross-harness collaboration room

Usage:
  agora <command> [flags]

Core commands:
  mcp       Run stdio MCP server (auto-starts local daemon if needed)
  serve     Run the local loopback daemon (HTTP API + SSE + Streamable HTTP MCP at /mcp)
  listen    L2 background wakeup listener (blocks until matching message, prints payload, exits 0)
  summon    Spawn a new session in another harness and bind it into a room
  drivers   Probe available local harness drivers (codex, claude, gemini/antigravity-app, opencode, etc.)
  env-sync  Sync ambient harness environment variables to local daemon (--sidecar for continuous sync)
  mobile    Manage mobile pairing, paired devices, and 2FA TOTP authenticator (status|pair|list|revoke|totp)

Room & inspection commands:
  rooms     List open rooms (--closed to include archived, --online for online-only)
  who       Show room members, presence, and driver bindings
  detail    Show room snapshot (members, fixed-page state index: page 1=16, page 2+=32 via --state-page, recent messages)
  post      Post a message to a room
  read      Read messages from a room
  tail      Stream real-time messages via SSE
  close     Archive/close room(s) (<room...> or --all-inactive)
  resume    Reset loop guard pause on a room
  status    Show daemon status and active rooms
  stop      Stop the running local daemon
  version   Print version
`, paths.Version)
}

// commonOpts 聚合各 CLI 子命令共享的数据目录、显式守护地址与 JSON 输出选项。
type commonOpts struct {
	// dataDir 为用户通过 --data-dir 覆盖的本地数据目录路径。
	dataDir string
	// url 为用户通过 --url 指定的显式守护进程 HTTP 地址。
	url string
	// jsonOut 为 true 时以原始 JSON 行格式输出子命令结果。
	jsonOut bool
}

// bindCommon 向指定 FlagSet 绑定共享标志（--data-dir、--url 及可选的 --json）。
func bindCommon(fs *flag.FlagSet, withJSON bool) *commonOpts {
	c := &commonOpts{}
	fs.StringVar(&c.dataDir, "data-dir", "", "Override local data directory (default ~/.agentagora)")
	fs.StringVar(&c.url, "url", "", "Explicit daemon URL")
	if withJSON {
		fs.BoolVar(&c.jsonOut, "json", false, "Output raw JSON")
	}
	return c
}

// resolveDataDir 按统一优先级解析本次命令生效的数据目录路径。
func (c *commonOpts) resolveDataDir() (string, error) {
	return paths.ResolveDataDir(c.dataDir)
}

// connect 确保守护进程可用并建立连接（生产路径经 httpapi.EnsureDaemon 同步白名单宿主环境）。
func (c *commonOpts) connect(ctx context.Context, hooks Hooks) (Daemon, string, error) {
	dir, err := c.resolveDataDir()
	if err != nil {
		return nil, "", err
	}
	d, err := hooks.ensureDaemon(ctx, dir, c.url, paths.DefaultPort)
	if err != nil {
		return nil, dir, err
	}
	return d, dir, nil
}

// encodeJSON 将任意响应载荷以标准 JSON 格式编码写入标准输出。
func encodeJSON(v any) error {
	return json.NewEncoder(os.Stdout).Encode(v)
}
