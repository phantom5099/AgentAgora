// Package cli 实现 AgentAgora 命令行子命令分发、共享连接与输出参数辅助，
// 以及在受限网络/文件沙盒下向进程内探测优雅降级的能力。
//
// 独占设计秘密：CLI 子命令参数解析与人机双格式（文本/JSON）渲染约定、
// 守护进程连接与白名单环境变量自动同步策略、沙盒不可达场景下 `drivers` 进程内探测降级逻辑。
package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/phantom5099/AgentAgora/app/domain/harness"
	"github.com/phantom5099/AgentAgora/app/domain/room"
	"github.com/phantom5099/AgentAgora/app/platform/paths"
)

// Daemon 定义 CLI 子命令依赖的本地回环守护进程窄操作集，由组合根注入具体客户端实现。
type Daemon interface {
	// BaseURL 返回当前连接的本地守护进程基础 HTTP 地址。
	BaseURL() string
	// Status 查询守护进程健康状态、运行元数据及活跃房间摘要。
	Status(ctx context.Context) (DaemonStatus, error)
	// Stop 向运行中的本地守护进程发送优雅停机指令。
	Stop(ctx context.Context) error
	// ListDrivers 请求守护进程探测全部已注册外部驱动的可用状态。
	ListDrivers(ctx context.Context) (harness.ListDriversResponse, error)
	// SyncEnv 将白名单宿主环境变量推送同步至守护进程并持久化。
	SyncEnv(ctx context.Context, env map[string]string) error
	// List 按过滤条件查询房间摘要列表。
	List(ctx context.Context, req room.ListRequest) (room.ListResponse, error)
	// Close 软关闭并归档指定房间。
	Close(ctx context.Context, req room.CloseRequest) (room.CloseResponse, error)
	// CloseInactive 批量软关闭当前零在线成员的闲置开放房间。
	CloseInactive(ctx context.Context) (room.CloseInactiveResponse, error)
	// Who 查询指定房间的成员在线态与驱动绑定信息。
	Who(ctx context.Context, req room.WhoRequest) (room.WhoResponse, error)
	// Detail 查询指定房间的完整快照（成员、黑板状态与近期消息）。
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
	Summon(ctx context.Context, req harness.SummonRequest) (harness.SummonResponse, error)
	// Tail 订阅本地 SSE 消息流并将每条实时消息交由 onMsg 处理。
	Tail(ctx context.Context, roomName string, onMsg func(room.Message)) error
	// MobileStatus 查询移动端入口运行状态、活跃设备数与 2FA 启用情况。
	MobileStatus(ctx context.Context) (MobileStatus, error)
	// MobileCreatePair 生成一次性移动端配对短码及可选扫码链接。
	MobileCreatePair(ctx context.Context, label string, allowSummon bool, baseURL string) (MobilePairResult, error)
	// MobileListSessions 列出全部已配对移动设备的只读信息。
	MobileListSessions(ctx context.Context) ([]MobileSession, error)
	// MobileRevokeSession 按设备 ID 吊销单个已配对移动设备。
	MobileRevokeSession(ctx context.Context, id string) error
	// MobileRevokeAllSessions 吊销全部已配对移动设备并返回数量。
	MobileRevokeAllSessions(ctx context.Context) (int, error)
	// MobileTOTPStatus 查询 2FA 验证器的启用状态与召入权限策略。
	MobileTOTPStatus(ctx context.Context) (MobileTOTPStatus, error)
	// MobileTOTPSetup 初始化一组待确认激活的 2FA 验证器密钥与 otpauth URI。
	MobileTOTPSetup(ctx context.Context, account string) (MobileTOTPSetupResult, error)
	// MobileTOTPConfirm 校验 6 位动态码并激活 2FA 验证器登录能力。
	MobileTOTPConfirm(ctx context.Context, code string, allowSummon bool) (MobileTOTPStatus, error)
	// MobileTOTPDisable 停用并清除持久化的 2FA 验证器配置。
	MobileTOTPDisable(ctx context.Context) (MobileTOTPStatus, error)
}

// DaemonStatus 投影守护进程健康元数据与活跃房间概览，用于 `agora status` 展示。
type DaemonStatus struct {
	// Version 为守护进程当前语义化版本号。
	Version string `json:"version"`
	// PID 为守护进程操作系统进程号。
	PID int `json:"pid"`
	// StartedAt 为守护进程启动时间戳。
	StartedAt time.Time `json:"started_at"`
	// DataDir 为守护进程当前使用的数据目录路径。
	DataDir string `json:"data_dir"`
	// MobileListen 为当前生效的移动端独立监听地址（未开启时为空）。
	MobileListen string `json:"mobile_listen,omitempty"`
	// RoomCount 为当前未归档开放房间数量。
	RoomCount int `json:"room_count"`
	// OnlineCount 为全部开放房间中当前在线成员总数。
	OnlineCount int `json:"online_count"`
	// Rooms 为当前活跃开放房间的摘要列表。
	Rooms []room.Summary `json:"rooms"`
}

// MobileStatus 投影移动端独立入口的运行状态与 2FA 概要，供 `agora mobile status` 输出。
type MobileStatus struct {
	// Enabled 表示移动端独立端口是否处于运行状态。
	Enabled bool `json:"enabled"`
	// ListenAddr 为移动端监听地址。
	ListenAddr string `json:"listen_addr,omitempty"`
	// ActiveSessions 为当前有效的已配对移动设备总数。
	ActiveSessions int `json:"active_sessions"`
	// TOTPEnabled 表示是否已启用 2FA 验证器自助登录。
	TOTPEnabled bool `json:"totp_enabled"`
	// TOTPAllowSummon 表示 2FA 登录签发的设备是否允许召入本机 Agent。
	TOTPAllowSummon bool `json:"totp_allow_summon"`
	// TOTPAccount 为 2FA 验证器展示的账户标识。
	TOTPAccount string `json:"totp_account,omitempty"`
	// SuggestedURLs 为守护进程自动检测的候选局域网/私网地址列表。
	SuggestedURLs []string `json:"suggested_urls"`
}

// MobileSession 投影单台已配对移动设备的只读审计信息。
type MobileSession struct {
	// ID 为设备会话唯一标识。
	ID string `json:"id"`
	// Label 为设备可读标签。
	Label string `json:"label"`
	// AllowSummon 表示该设备是否允许调用 room_summon。
	AllowSummon bool `json:"allow_summon"`
	// AuthMethod 表示认证签发来源（pair_code 或 totp）。
	AuthMethod string `json:"auth_method"`
	// CreatedAt 为配对签发时间。
	CreatedAt time.Time `json:"created_at"`
	// LastSeenAt 为最近活跃时间。
	LastSeenAt time.Time `json:"last_seen_at"`
	// ExpiresAt 为到期失效时间。
	ExpiresAt time.Time `json:"expires_at"`
}

// MobilePairResult 投影一次性移动端配对码签发结果。
type MobilePairResult struct {
	// Code 为带分组连字符的一次性短码。
	Code string `json:"code"`
	// Label 为关联设备标签。
	Label string `json:"label"`
	// AllowSummon 表示配对后是否允许召入本机 Agent。
	AllowSummon bool `json:"allow_summon"`
	// ExpiresAt 为配对码过期时间。
	ExpiresAt time.Time `json:"expires_at"`
	// PairURL 为拼入配对码的完整扫码链接（可选）。
	PairURL string `json:"pair_url,omitempty"`
}

// MobileTOTPSetupResult 投影 2FA 验证器初始化阶段的密钥与 otpauth URI。
type MobileTOTPSetupResult struct {
	// Secret 为手动录入验证器使用的 Base32 密钥。
	Secret string `json:"secret"`
	// OTPAuthURI 为供扫码录入验证器的标准 otpauth 链接。
	OTPAuthURI string `json:"otpauth_uri"`
	// Issuer 为验证器展示的发行方名称。
	Issuer string `json:"issuer"`
	// Account 为验证器展示的账户名称。
	Account string `json:"account"`
	// ExpiresAt 为本次初始化待确认窗口的过期时间。
	ExpiresAt time.Time `json:"expires_at"`
}

// MobileTOTPStatus 投影 2FA 验证器的启用状态与权限策略。
type MobileTOTPStatus struct {
	// Enabled 表示 2FA 验证器是否处于激活状态。
	Enabled bool `json:"enabled"`
	// AllowSummon 表示 2FA 登录签发的设备是否允许召入本机 Agent。
	AllowSummon bool `json:"allow_summon"`
	// Account 为关联的账户显示名。
	Account string `json:"account,omitempty"`
}

// Hooks 由组合根 app/cmd/agora 注入传输层入口（serve、mcp）及守护进程连接工厂，保持 edge 子包物理隔离。
type Hooks struct {
	// RunServe 启动本地回环 HTTP/SSE + Streamable HTTP MCP 守护进程。
	RunServe func(ctx context.Context, args []string) error
	// RunMCP 启动 stdio 模式 MCP 服务端。
	RunMCP func(ctx context.Context, args []string) error
	// Ensure 发现运行中的守护进程，若未运行则自动拉起后返回可用客户端。
	Ensure func(ctx context.Context, dataDir, explicitURL string, port int) (Daemon, error)
	// Discover 仅探测已运行的守护进程（不触发自动拉起），不可达时返回错误。
	Discover func(ctx context.Context, dataDir, explicitURL string) (Daemon, error)
}

// Run 绑定操作系统中断信号并分发 CLI 命令行参数至对应子命令。
func Run(args []string, hooks Hooks) error {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	return RunContext(ctx, args, hooks)
}

// RunContext 在调用方托管的 ctx 取消边界下解析并执行对应的 CLI 子命令。
func RunContext(ctx context.Context, args []string, hooks Hooks) error {
	if len(args) == 0 {
		printUsage()
		return errors.New("missing command")
	}

	cmd, rest := args[0], args[1:]
	switch cmd {
	case "mcp":
		return hooks.RunMCP(ctx, rest)
	case "serve":
		return hooks.RunServe(ctx, rest)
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
  drivers   Probe available local harness drivers (codex, claude, codingcode, gemini/antigravity-app, etc.)
  env-sync  Sync ambient harness environment variables to local daemon (--sidecar for continuous sync)
  mobile    Manage mobile pairing, paired devices, and 2FA TOTP authenticator (status|pair|list|revoke|totp)

Room & inspection commands:
  rooms     List open rooms (--closed to include archived, --online for online-only)
  who       Show room members, presence, and driver bindings
  detail    Show complete room snapshot (members, state, recent messages)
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

// connect 确保本地守护进程可用并建立连接，同时尽力同步当前进程的白名单宿主环境变量。
func (c *commonOpts) connect(ctx context.Context, hooks Hooks) (Daemon, string, error) {
	dir, err := c.resolveDataDir()
	if err != nil {
		return nil, "", err
	}
	d, err := hooks.Ensure(ctx, dir, c.url, paths.DefaultPort)
	if err != nil {
		return nil, dir, err
	}
	_ = d.SyncEnv(ctx, harness.CollectAmbientEnv())
	return d, dir, nil
}

// encodeJSON 将任意响应载荷以标准 JSON 格式编码写入标准输出。
func encodeJSON(v any) error {
	return json.NewEncoder(os.Stdout).Encode(v)
}

// cmdListen 实现 `agora listen` 子命令，通过长轮询实现零 Token 占用的 L2 后台唤醒监听。
func cmdListen(ctx context.Context, args []string, hooks Hooks) error {
	fs := flag.NewFlagSet("listen", flag.ContinueOnError)
	roomFlag := fs.String("room", "", "Room name (required)")
	asFlag := fs.String("as", "", "Your handle in the room (required)")
	filterFlag := fs.String("filter", "mentions", "Wake filter: 'mentions' or 'all'")
	afterFlag := fs.Int64("after", -1, "Optional sequence cursor override")
	onceFlag := fs.Bool("once", true, "Exit after first waking batch")
	timeoutFlag := fs.Int("timeout", 0, "Total timeout in seconds (0 = wait indefinitely)")
	cm := bindCommon(fs, true)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if strings.TrimSpace(*roomFlag) == "" || strings.TrimSpace(*asFlag) == "" {
		return errors.New("usage: agora listen --room <room> --as <handle> [--filter mentions|all] [--once]")
	}

	d, _, err := cm.connect(ctx, hooks)
	if err != nil {
		return err
	}

	var deadline time.Time
	if *timeoutFlag > 0 {
		deadline = time.Now().Add(time.Duration(*timeoutFlag) * time.Second)
	}
	var afterPtr *int64
	if *afterFlag >= 0 {
		v := *afterFlag
		afterPtr = &v
	}

	for {
		pollSec := 60
		if !deadline.IsZero() {
			rem := int(time.Until(deadline).Seconds())
			if rem <= 0 {
				fmt.Printf("timeout waiting on #%s as @%s\n", strings.TrimPrefix(*roomFlag, "#"), strings.TrimPrefix(*asFlag, "@"))
				return nil
			}
			if rem < pollSec {
				pollSec = rem
			}
		}

		resp, err := d.Wait(ctx, room.WaitRequest{
			Room:       *roomFlag,
			Handle:     *asFlag,
			AfterSeq:   afterPtr,
			Filter:     *filterFlag,
			TimeoutSec: pollSec,
		})
		if err != nil {
			if errors.Is(err, context.Canceled) {
				return nil
			}
			return err
		}

		switch resp.Status {
		case "messages":
			if len(resp.Messages) > 0 {
				if cm.jsonOut {
					if err := encodeJSON(resp); err != nil {
						return err
					}
				} else {
					printListenBatch(resp)
				}
				next := resp.NextCursor
				afterPtr = &next
				if *onceFlag {
					return nil
				}
			}
		case "room_closed":
			if cm.jsonOut {
				return encodeJSON(resp)
			}
			fmt.Printf("[#%s] room closed\n", resp.Room)
			return nil
		case "loop_guard_paused":
			if cm.jsonOut {
				if err := encodeJSON(resp); err != nil {
					return err
				}
			} else {
				fmt.Printf("[#%s] loop guard paused — run `agora resume %s` to continue wakes\n", resp.Room, resp.Room)
			}
			if *onceFlag {
				return nil
			}
		}

		if !deadline.IsZero() && time.Now().After(deadline) {
			fmt.Printf("timeout waiting on #%s as @%s\n", resp.Room, strings.TrimPrefix(*asFlag, "@"))
			return nil
		}
	}
}

// printListenBatch 将 `agora listen` 收到的唤醒消息批次格式化输出，并对超长正文按 UTF-8 边界截断提示。
func printListenBatch(resp room.WaitResponse) {
	const maxBodyChars = 1500
	fmt.Printf("[AgentAgora] #%s — %d new message(s) (cursor=%d)\n", resp.Room, len(resp.Messages), resp.NextCursor)
	for _, m := range resp.Messages {
		body := m.Body
		truncated := false
		if len(body) > maxBodyChars {
			body = truncateUTF8Prefix(body, maxBodyChars) + "... [truncated; call room_read for full text]"
			truncated = true
		}
		harnessTag := ""
		if m.SenderHarness != "" {
			harnessTag = "/" + m.SenderHarness
		}
		fmt.Printf("  #%d @%s%s: %s\n", m.Seq, m.SenderHandle, harnessTag, body)
		for _, ref := range m.Refs {
			note := ""
			if ref.Note != "" {
				note = " (" + ref.Note + ")"
			}
			fmt.Printf("    ref[%s]: %s%s\n", ref.Kind, ref.Target, note)
		}
		if truncated {
			fmt.Printf("    hint: call room_read(room=%q, after_seq=%d) for untruncated message\n", resp.Room, m.Seq-1)
		}
	}
}

// cmdDrivers 实现 `agora drivers` 子命令：优先经守护进程探测驱动，
// 未指定 --url 且处于受限沙盒连不上守护进程时优雅降级为进程内本地探测。
func cmdDrivers(ctx context.Context, args []string, hooks Hooks) error {
	fs := flag.NewFlagSet("drivers", flag.ContinueOnError)
	cm := bindCommon(fs, true)
	if err := fs.Parse(args); err != nil {
		return err
	}

	dir, err := cm.resolveDataDir()
	if err != nil {
		return err
	}

	// 优先走在线守护进程探测；仅当未显式指定 --url 时，在受限网络/文件沙盒内降级为进程内探测。
	var resp harness.ListDriversResponse
	localFallback := false
	if d, derr := hooks.Discover(ctx, dir, cm.url); derr == nil {
		_ = d.SyncEnv(ctx, harness.CollectAmbientEnv())
		resp, err = d.ListDrivers(ctx)
	} else if ctx.Err() != nil {
		return ctx.Err()
	} else if cm.url != "" {
		return derr
	} else if d, eerr := hooks.Ensure(ctx, dir, "", paths.DefaultPort); eerr == nil {
		_ = d.SyncEnv(ctx, harness.CollectAmbientEnv())
		resp, err = d.ListDrivers(ctx)
	} else if ctx.Err() != nil {
		return ctx.Err()
	} else {
		localFallback = true
		resp, err = harness.ProbeLocalDrivers(ctx, dir)
	}
	if err != nil {
		return err
	}

	if cm.jsonOut {
		return encodeJSON(resp)
	}
	if localFallback {
		fmt.Fprintln(os.Stderr, "note: daemon unreachable in current environment; showing local in-process driver probe")
	}
	for _, drv := range resp.Drivers {
		state := "UNAVAILABLE"
		if drv.Available {
			state = "READY"
		}
		target := drv.ResolvedTarget
		if !drv.Available && drv.Note != "" {
			target = drv.Note
		}
		aliasPart := ""
		if len(drv.Aliases) > 0 {
			aliasPart = fmt.Sprintf(" (aliases: %s)", strings.Join(drv.Aliases, ","))
		}
		fmt.Printf("%-26s [%-11s] mode=%-6s spawn=%-5v wake=%-5v %s\n",
			drv.Name+aliasPart, state, drv.Mode, drv.SupportsSpawn, drv.SupportsWake, target)
	}
	return nil
}

// cmdEnvSync 实现 `agora env-sync` 子命令，支持一次性或 --sidecar 周期性同步白名单宿主环境变量。
func cmdEnvSync(ctx context.Context, args []string, hooks Hooks) error {
	fs := flag.NewFlagSet("env-sync", flag.ContinueOnError)
	sidecarFlag := fs.Bool("sidecar", false, "Run continuously as a host-managed sidecar, syncing ambient env periodically")
	intervalFlag := fs.Int("interval", 30, "Heartbeat sync interval in seconds when --sidecar is set")
	cm := bindCommon(fs, true)
	if err := fs.Parse(args); err != nil {
		return err
	}

	dir, err := cm.resolveDataDir()
	if err != nil {
		return err
	}

	syncOnce := func() (int, error) {
		env := harness.CollectAmbientEnv()
		if len(env) == 0 {
			return 0, nil
		}
		// 先原子落盘至 ambient_env.json，再向运行中的本地守护进程推送同步。
		if err := harness.PersistAmbientEnv(dir, env); err != nil {
			return 0, err
		}
		if d, derr := hooks.Discover(ctx, dir, cm.url); derr == nil {
			if err := d.SyncEnv(ctx, env); err != nil {
				return 0, err
			}
		} else if ctx.Err() != nil {
			return 0, ctx.Err()
		} else if cm.url != "" {
			return 0, derr
		}
		return len(env), nil
	}

	count, err := syncOnce()
	if err != nil {
		return err
	}
	if !*sidecarFlag {
		if cm.jsonOut {
			return encodeJSON(map[string]any{"ok": true, "synced_keys": count})
		}
		fmt.Printf("Synced %d ambient environment variable(s) to %s\n", count, dir)
		return nil
	}

	sec := *intervalFlag
	if sec < 5 {
		sec = 5
	}
	ticker := time.NewTicker(time.Duration(sec) * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			if _, serr := syncOnce(); serr != nil && ctx.Err() == nil {
				fmt.Fprintf(os.Stderr, "warning: env-sync heartbeat failed: %v\n", serr)
			}
		}
	}
}

// cmdSummon 实现 `agora summon` 子命令，调用守护进程将外部 Harness 新会话召入房间。
func cmdSummon(ctx context.Context, args []string, hooks Hooks) error {
	fs := flag.NewFlagSet("summon", flag.ContinueOnError)
	roomFlag := fs.String("room", "", "Room name (required)")
	asFlag := fs.String("as", "", "Target handle to summon (required)")
	fromFlag := fs.String("from", "", "Optional caller handle")
	driverFlag := fs.String("driver", "", "Driver name or alias: codex|claude|codingcode|gemini|antigravity-app|opencode|agy|manual (required)")
	cwdFlag := fs.String("cwd", "", "Working directory for summoned session")
	modelFlag := fs.String("model", "", "Optional model override")
	baseURLFlag := fs.String("base-url", "", "Optional HTTP base URL override")
	wakeFlag := fs.String("wake-policy", "", "Optional wake policy: auto|manual")
	cm := bindCommon(fs, true)
	if err := fs.Parse(args); err != nil {
		return err
	}
	prompt := strings.TrimSpace(strings.Join(fs.Args(), " "))
	if *roomFlag == "" || *asFlag == "" || *driverFlag == "" || prompt == "" {
		return errors.New("usage: agora summon --room <room> --as <handle> --driver <driver> [--cwd <dir>] <prompt...>")
	}
	cwd := *cwdFlag
	if cwd == "" {
		cwd, _ = os.Getwd()
	}

	d, _, err := cm.connect(ctx, hooks)
	if err != nil {
		return err
	}
	resp, err := d.Summon(ctx, harness.SummonRequest{
		Room:         *roomFlag,
		Handle:       *asFlag,
		CallerHandle: *fromFlag,
		Driver:       *driverFlag,
		Prompt:       prompt,
		CWD:          cwd,
		Model:        *modelFlag,
		BaseURL:      *baseURLFlag,
		WakePolicy:   *wakeFlag,
	})
	if err != nil {
		return err
	}
	if cm.jsonOut {
		return encodeJSON(resp)
	}
	fmt.Printf("Summon #%s @%s via %s -> status=%s msg_seq=%d",
		resp.Room, resp.Handle, resp.Driver, resp.Status, resp.MessageSeq)
	if resp.ExternalSessionID != "" {
		fmt.Printf(" session_id=%s", resp.ExternalSessionID)
	}
	fmt.Println()
	if resp.InvitePrompt != "" {
		fmt.Printf("Invite prompt:\n  %s\n", resp.InvitePrompt)
	}
	if resp.Note != "" {
		fmt.Printf("Note: %s\n", resp.Note)
	}
	return nil
}

// cmdRooms 实现 `agora rooms` / `agora list` 子命令，列出满足筛选条件的房间摘要。
func cmdRooms(ctx context.Context, args []string, hooks Hooks) error {
	fs := flag.NewFlagSet("rooms", flag.ContinueOnError)
	includeEmpty := fs.Bool("all", false, "Include empty open rooms")
	includeClosed := fs.Bool("closed", false, "Include closed/archived rooms")
	onlyOnline := fs.Bool("online", false, "Only show rooms with at least 1 online member")
	wsFlag := fs.String("workspace", "", "Filter by workspace substring")
	cm := bindCommon(fs, true)
	if err := fs.Parse(args); err != nil {
		return err
	}

	d, _, err := cm.connect(ctx, hooks)
	if err != nil {
		return err
	}
	resp, err := d.List(ctx, room.ListRequest{
		IncludeEmpty:  *includeEmpty,
		IncludeClosed: *includeClosed,
		OnlyOnline:    *onlyOnline,
		Workspace:     *wsFlag,
	})
	if err != nil {
		return err
	}
	if cm.jsonOut {
		return encodeJSON(resp)
	}
	if len(resp.Rooms) == 0 {
		fmt.Println("No matching rooms.")
		return nil
	}
	for _, r := range resp.Rooms {
		members := make([]string, 0, len(r.OnlineMembers))
		for _, m := range r.OnlineMembers {
			members = append(members, fmt.Sprintf("@%s(%s)", m.Handle, m.Presence))
		}
		tags := ""
		if r.Closed {
			tags += " [CLOSED]"
		}
		topic := ""
		if r.Topic != "" {
			topic = " — " + r.Topic
		}
		fmt.Printf("#%-24s msgs=%-4d online=%-2d %s%s%s\n",
			r.Name, r.Seq, len(r.OnlineMembers), strings.Join(members, ", "), topic, tags)
	}
	return nil
}

// cmdWho 实现 `agora who` 子命令，展示目标房间的成员在线态、唤醒策略与外部会话绑定详情。
func cmdWho(ctx context.Context, args []string, hooks Hooks) error {
	fs := flag.NewFlagSet("who", flag.ContinueOnError)
	roomFlag := fs.String("room", "", "Room name")
	allFlag := fs.Bool("all", false, "Include offline members")
	cm := bindCommon(fs, true)
	if err := fs.Parse(args); err != nil {
		return err
	}
	rn := *roomFlag
	if rn == "" && fs.NArg() > 0 {
		rn = fs.Arg(0)
	}
	if rn == "" {
		return errors.New("usage: agora who <room> [--all]")
	}

	d, _, err := cm.connect(ctx, hooks)
	if err != nil {
		return err
	}
	resp, err := d.Who(ctx, room.WhoRequest{Room: rn, IncludeOffline: *allFlag})
	if err != nil {
		return err
	}
	if cm.jsonOut {
		return encodeJSON(resp)
	}
	fmt.Printf("Room #%s (seq=%d, wakes=%d/%d, paused=%v, closed=%v)\n",
		resp.Room.Name, resp.Room.Seq, resp.Room.ConsecutiveWakes, resp.Room.MaxHops, resp.Room.IsLoopGuardPaused(), resp.Room.Closed)
	for _, m := range resp.Members {
		sid := m.ExternalSessionID
		if sid == "" {
			sid = "-"
		}
		fmt.Printf("  @%-14s %-8s harness=%-14s wake=%-6s ext_sid=%-16s read=%d cwd=%s\n",
			m.Handle, m.Presence, m.Harness, m.WakePolicy, sid, m.ReadSeq, m.CWD)
	}
	return nil
}

// cmdDetail 实现 `agora detail` 子命令，输出房间的完整状态、黑板键统计及近期消息列表。
func cmdDetail(ctx context.Context, args []string, hooks Hooks) error {
	fs := flag.NewFlagSet("detail", flag.ContinueOnError)
	roomFlag := fs.String("room", "", "Room name")
	limitFlag := fs.Int("limit", 50, "Recent message limit")
	cm := bindCommon(fs, true)
	if err := fs.Parse(args); err != nil {
		return err
	}
	rn := *roomFlag
	if rn == "" && fs.NArg() > 0 {
		rn = fs.Arg(0)
	}
	if rn == "" {
		return errors.New("usage: agora detail <room> [--limit N] [--json]")
	}

	d, _, err := cm.connect(ctx, hooks)
	if err != nil {
		return err
	}
	resp, err := d.Detail(ctx, room.DetailRequest{Room: rn, HistoryLimit: *limitFlag})
	if err != nil {
		return err
	}
	if cm.jsonOut {
		return encodeJSON(resp)
	}
	fmt.Printf("Room #%s (seq=%d, wakes=%d/%d, paused=%v, closed=%v)\n",
		resp.Room.Name, resp.Room.Seq, resp.Room.ConsecutiveWakes, resp.Room.MaxHops, resp.Room.IsLoopGuardPaused(), resp.Room.Closed)
	if resp.Room.Topic != "" {
		fmt.Printf("Topic: %s\n", resp.Room.Topic)
	}
	fmt.Printf("Members (%d) | State keys (%d) | Recent messages (%d)\n",
		len(resp.Members), len(resp.State), len(resp.RecentMessages))
	for _, m := range resp.RecentMessages {
		printMessageLine(m)
	}
	return nil
}

// cmdPost 实现 `agora post` 子命令，向指定房间发送消息并打印投递回执与循环熔断告警。
func cmdPost(ctx context.Context, args []string, hooks Hooks) error {
	fs := flag.NewFlagSet("post", flag.ContinueOnError)
	roomFlag := fs.String("room", "", "Room name (required)")
	asFlag := fs.String("as", "", "Sender handle (required)")
	noWake := fs.Bool("no-wake", false, "Persist message without waking peers")
	resetGuard := fs.Bool("reset-guard", false, "Reset room loop guard")
	cm := bindCommon(fs, true)
	if err := fs.Parse(args); err != nil {
		return err
	}
	body := strings.TrimSpace(strings.Join(fs.Args(), " "))
	if *roomFlag == "" || *asFlag == "" || body == "" {
		return errors.New("usage: agora post --room <room> --as <handle> [--no-wake] <message...>")
	}

	d, _, err := cm.connect(ctx, hooks)
	if err != nil {
		return err
	}
	wake := !*noWake
	resp, err := d.Post(ctx, room.PostRequest{
		Room:           *roomFlag,
		Handle:         *asFlag,
		Harness:        "cli",
		Body:           body,
		Wake:           &wake,
		ResetLoopGuard: *resetGuard,
	})
	if err != nil {
		return err
	}
	if cm.jsonOut {
		return encodeJSON(resp)
	}
	fmt.Printf("Posted #%d in #%s", resp.Message.Seq, resp.Message.Room)
	if len(resp.Receipts) > 0 {
		parts := make([]string, 0, len(resp.Receipts))
		for _, r := range resp.Receipts {
			parts = append(parts, fmt.Sprintf("@%s=%s", r.Handle, r.Status))
		}
		fmt.Printf(" (%s)", strings.Join(parts, ", "))
	}
	fmt.Println()
	if resp.Warning != "" {
		fmt.Fprintf(os.Stderr, "warning: %s\n", resp.Warning)
	}
	return nil
}

// cmdRead 实现 `agora read` 子命令，按指定游标与上限拉取并展示房间历史消息。
func cmdRead(ctx context.Context, args []string, hooks Hooks) error {
	fs := flag.NewFlagSet("read", flag.ContinueOnError)
	roomFlag := fs.String("room", "", "Room name")
	asFlag := fs.String("as", "", "Optional handle for read cursor tracking")
	afterFlag := fs.Int64("after", -1, "Read messages strictly after seq")
	limitFlag := fs.Int("limit", 50, "Max messages")
	cm := bindCommon(fs, true)
	if err := fs.Parse(args); err != nil {
		return err
	}
	rn := *roomFlag
	if rn == "" && fs.NArg() > 0 {
		rn = fs.Arg(0)
	}
	if rn == "" {
		return errors.New("usage: agora read --room <room> [--as <handle>] [--after <seq>]")
	}

	d, _, err := cm.connect(ctx, hooks)
	if err != nil {
		return err
	}
	var afterPtr *int64
	if *afterFlag >= 0 {
		v := *afterFlag
		afterPtr = &v
	}
	resp, err := d.Read(ctx, room.ReadRequest{
		Room:     rn,
		Handle:   *asFlag,
		AfterSeq: afterPtr,
		Limit:    *limitFlag,
	})
	if err != nil {
		return err
	}
	if cm.jsonOut {
		return encodeJSON(resp)
	}
	for _, m := range resp.Messages {
		printMessageLine(m)
	}
	return nil
}

// cmdTail 实现 `agora tail` 子命令，经 SSE 实时订阅并流式打印单房间或全房间消息。
func cmdTail(ctx context.Context, args []string, hooks Hooks) error {
	fs := flag.NewFlagSet("tail", flag.ContinueOnError)
	roomFlag := fs.String("room", "", "Optional room name (omit to tail all rooms)")
	cm := bindCommon(fs, false)
	if err := fs.Parse(args); err != nil {
		return err
	}
	rn := *roomFlag
	if rn == "" && fs.NArg() > 0 {
		rn = fs.Arg(0)
	}

	d, _, err := cm.connect(ctx, hooks)
	if err != nil {
		return err
	}
	if rn != "" {
		fmt.Printf("Tailing #%s (Ctrl+C to exit)...\n", strings.TrimPrefix(rn, "#"))
	} else {
		fmt.Println("Tailing all rooms (Ctrl+C to exit)...")
	}
	err = d.Tail(ctx, rn, printMessageLine)
	if errors.Is(err, context.Canceled) {
		return nil
	}
	return err
}

// printMessageLine 以单行时间轴格式向标准输出打印单条房间消息及其引用指针列表。
func printMessageLine(m room.Message) {
	ts := m.CreatedAt.Local().Format("15:04:05")
	hTag := ""
	if m.SenderHarness != "" {
		hTag = "/" + m.SenderHarness
	}
	fmt.Printf("[%s] #%s #%d @%s%s: %s\n", ts, m.Room, m.Seq, m.SenderHandle, hTag, m.Body)
	for _, ref := range m.Refs {
		fmt.Printf("    ref[%s]: %s %s\n", ref.Kind, ref.Target, ref.Note)
	}
}

// cmdClose 实现 `agora close` 子命令，支持软关闭指定房间或通过 --all-inactive 批量归档闲置房间。
func cmdClose(ctx context.Context, args []string, hooks Hooks) error {
	fs := flag.NewFlagSet("close", flag.ContinueOnError)
	allInactive := fs.Bool("all-inactive", false, "Close all open rooms that currently have 0 online members")
	cm := bindCommon(fs, true)
	if err := fs.Parse(args); err != nil {
		return err
	}
	targets := fs.Args()
	if !*allInactive && len(targets) == 0 {
		return errors.New("usage: agora close [--all-inactive] [room...]")
	}

	d, _, err := cm.connect(ctx, hooks)
	if err != nil {
		return err
	}

	closed := make([]string, 0, len(targets))
	seen := make(map[string]struct{}, len(targets))
	if *allInactive {
		resp, err := d.CloseInactive(ctx)
		if err != nil {
			return err
		}
		for _, rn := range resp.Closed {
			seen[rn] = struct{}{}
			closed = append(closed, rn)
		}
	}

	for _, rn := range targets {
		resp, err := d.Close(ctx, room.CloseRequest{Room: rn})
		if err != nil {
			return err
		}
		if _, dup := seen[resp.Room.Name]; !dup {
			seen[resp.Room.Name] = struct{}{}
			closed = append(closed, resp.Room.Name)
		}
	}
	if cm.jsonOut {
		return encodeJSON(map[string]any{"closed": closed})
	}
	if len(closed) == 0 {
		fmt.Println("No inactive open rooms to close.")
		return nil
	}
	fmt.Printf("Closed %d room(s): %s\n", len(closed), strings.Join(closed, ", "))
	return nil
}

// cmdResume 实现 `agora resume` 子命令，解除房间循环熔断暂停状态并可选调整最大跳数。
func cmdResume(ctx context.Context, args []string, hooks Hooks) error {
	fs := flag.NewFlagSet("resume", flag.ContinueOnError)
	maxHops := fs.Int("max-hops", 0, "Optional new max_hops limit")
	cm := bindCommon(fs, false)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() == 0 {
		return errors.New("usage: agora resume <room> [--max-hops N]")
	}

	d, _, err := cm.connect(ctx, hooks)
	if err != nil {
		return err
	}
	resp, err := d.Resume(ctx, room.ResumeRequest{Room: fs.Arg(0), MaxHops: *maxHops})
	if err != nil {
		return err
	}
	fmt.Printf("Resumed #%s (max_hops=%d, consecutive_wakes=%d)\n", resp.Room.Name, resp.Room.MaxHops, resp.Room.ConsecutiveWakes)
	return nil
}

// cmdStatus 实现 `agora status` 子命令，探查本地守护进程存活状态并输出活跃房间概览。
func cmdStatus(ctx context.Context, args []string, hooks Hooks) error {
	fs := flag.NewFlagSet("status", flag.ContinueOnError)
	cm := bindCommon(fs, true)
	if err := fs.Parse(args); err != nil {
		return err
	}
	dir, err := cm.resolveDataDir()
	if err != nil {
		return err
	}
	d, derr := hooks.Discover(ctx, dir, cm.url)
	if derr != nil {
		if cerr := ctx.Err(); cerr != nil {
			return cerr
		}
		if cm.url != "" {
			return derr
		}
		if cm.jsonOut {
			return encodeJSON(map[string]any{
				"running": false,
				"version": paths.Version,
			})
		}
		fmt.Println("AgentAgora daemon: NOT RUNNING")
		return nil
	}
	_ = d.SyncEnv(ctx, harness.CollectAmbientEnv())
	st, err := d.Status(ctx)
	if err != nil {
		return err
	}
	if cm.jsonOut {
		return encodeJSON(st)
	}
	fmt.Printf("AgentAgora daemon v%s — RUNNING (pid=%d, url=%s, mcp=%s/mcp)\n", st.Version, st.PID, d.BaseURL(), d.BaseURL())
	if st.MobileListen != "" {
		fmt.Printf("Mobile surface: http://%s (auth required)\n", st.MobileListen)
	}
	fmt.Printf("Data dir: %s | Open rooms: %d | Online members: %d\n", st.DataDir, st.RoomCount, st.OnlineCount)
	for _, r := range st.Rooms {
		fmt.Printf("  #%-24s msgs=%-4d online=%d\n", r.Name, r.Seq, len(r.OnlineMembers))
	}
	return nil
}

// cmdStop 实现 `agora stop` 子命令，向运行中的本地守护进程发送优雅停机请求。
func cmdStop(ctx context.Context, args []string, hooks Hooks) error {
	fs := flag.NewFlagSet("stop", flag.ContinueOnError)
	cm := bindCommon(fs, true)
	if err := fs.Parse(args); err != nil {
		return err
	}
	dir, err := cm.resolveDataDir()
	if err != nil {
		return err
	}
	d, derr := hooks.Discover(ctx, dir, cm.url)
	if derr != nil {
		if cerr := ctx.Err(); cerr != nil {
			return cerr
		}
		if cm.url != "" {
			return derr
		}
		if cm.jsonOut {
			return encodeJSON(map[string]any{"stopping": false, "already_stopped": true})
		}
		fmt.Println("AgentAgora daemon is already stopped.")
		return nil
	}
	if err := d.Stop(ctx); err != nil {
		return err
	}
	if cm.jsonOut {
		return encodeJSON(map[string]any{"stopping": true})
	}
	fmt.Println("AgentAgora daemon stopping.")
	return nil
}

// cmdMobile 分发 `agora mobile` 子命令组（status、pair、list、revoke 与 totp 2FA 管理）。
func cmdMobile(ctx context.Context, args []string, hooks Hooks) error {
	if len(args) == 0 {
		return errors.New("usage: agora mobile <status|pair|list|revoke|totp> [flags]")
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "status":
		return cmdMobileStatus(ctx, rest, hooks)
	case "pair":
		return cmdMobilePair(ctx, rest, hooks)
	case "list":
		return cmdMobileList(ctx, rest, hooks)
	case "revoke":
		return cmdMobileRevoke(ctx, rest, hooks)
	case "totp":
		return cmdMobileTOTP(ctx, rest, hooks)
	default:
		return fmt.Errorf("unknown mobile subcommand %q (expected status|pair|list|revoke|totp)", sub)
	}
}

// connectRunningMobile 仅连接已运行的本地守护进程（不触发静默拉起），用于移动端状态与设备管理。
func connectRunningMobile(ctx context.Context, cm *commonOpts, hooks Hooks) (Daemon, error) {
	dir, err := cm.resolveDataDir()
	if err != nil {
		return nil, err
	}
	return hooks.Discover(ctx, dir, cm.url)
}

// cmdMobileStatus 实现 `agora mobile status`，展示移动端监听入口状态、设备数、2FA 配置与候选地址。
func cmdMobileStatus(ctx context.Context, args []string, hooks Hooks) error {
	fs := flag.NewFlagSet("mobile status", flag.ContinueOnError)
	cm := bindCommon(fs, true)
	if err := fs.Parse(args); err != nil {
		return err
	}
	d, err := connectRunningMobile(ctx, cm, hooks)
	if err != nil {
		return err
	}
	st, err := d.MobileStatus(ctx)
	if err != nil {
		return err
	}
	if cm.jsonOut {
		return encodeJSON(st)
	}
	if st.Enabled {
		fmt.Printf("Mobile surface: ENABLED (%s)\n", st.ListenAddr)
	} else {
		fmt.Println("Mobile surface: DISABLED (start with `agora serve --mobile-listen 127.0.0.1:4319`)")
	}
	fmt.Printf("Active devices: %d | 2FA TOTP: %v", st.ActiveSessions, st.TOTPEnabled)
	if st.TOTPEnabled {
		fmt.Printf(" (account=%s, allow_summon=%v)", st.TOTPAccount, st.TOTPAllowSummon)
	}
	fmt.Println()
	if len(st.SuggestedURLs) > 0 {
		fmt.Printf("Suggested LAN/overlay URLs: %s\n", strings.Join(st.SuggestedURLs, ", "))
	}
	return nil
}

// cmdMobilePair 实现 `agora mobile pair`，在本机控制面签发一次性配对码与可选完整扫码链接。
func cmdMobilePair(ctx context.Context, args []string, hooks Hooks) error {
	fs := flag.NewFlagSet("mobile pair", flag.ContinueOnError)
	labelFlag := fs.String("label", "我的手机", "Device label")
	allowSummonFlag := fs.Bool("allow-summon", true, "Allow this mobile device to summon local agents")
	baseURLFlag := fs.String("base-url", "", "Optional mobile access URL (e.g. https://host.ts.net or http://192.168.x.x:4319)")
	cm := bindCommon(fs, true)
	if err := fs.Parse(args); err != nil {
		return err
	}
	d, err := connectRunningMobile(ctx, cm, hooks)
	if err != nil {
		return err
	}
	resp, err := d.MobileCreatePair(ctx, *labelFlag, *allowSummonFlag, *baseURLFlag)
	if err != nil {
		return err
	}
	if cm.jsonOut {
		return encodeJSON(resp)
	}
	fmt.Printf("One-time pair code: %s (expires %s)\n", resp.Code, resp.ExpiresAt.Local().Format("15:04:05"))
	fmt.Printf("Device label: %s | allow_summon=%v\n", resp.Label, resp.AllowSummon)
	if resp.PairURL != "" {
		fmt.Printf("Pair URL: %s\n", resp.PairURL)
	}
	return nil
}

// cmdMobileList 实现 `agora mobile list`，输出当前全部有效已配对移动设备的审计表格。
func cmdMobileList(ctx context.Context, args []string, hooks Hooks) error {
	fs := flag.NewFlagSet("mobile list", flag.ContinueOnError)
	cm := bindCommon(fs, true)
	if err := fs.Parse(args); err != nil {
		return err
	}
	d, err := connectRunningMobile(ctx, cm, hooks)
	if err != nil {
		return err
	}
	sessions, err := d.MobileListSessions(ctx)
	if err != nil {
		return err
	}
	if cm.jsonOut {
		return encodeJSON(map[string]any{"sessions": sessions})
	}
	if len(sessions) == 0 {
		fmt.Println("No paired mobile devices.")
		return nil
	}
	for _, s := range sessions {
		fmt.Printf("%-12s %-18s method=%-9s summon=%-5v last_seen=%s expires=%s\n",
			s.ID, s.Label, s.AuthMethod, s.AllowSummon,
			s.LastSeenAt.Local().Format("2006-01-02 15:04"),
			s.ExpiresAt.Local().Format("2006-01-02"))
	}
	return nil
}

// cmdMobileRevoke 实现 `agora mobile revoke`，支持按设备 ID 或 --all 吊销移动设备会话。
func cmdMobileRevoke(ctx context.Context, args []string, hooks Hooks) error {
	fs := flag.NewFlagSet("mobile revoke", flag.ContinueOnError)
	allFlag := fs.Bool("all", false, "Revoke all paired mobile devices")
	cm := bindCommon(fs, true)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if !*allFlag && fs.NArg() == 0 {
		return errors.New("usage: agora mobile revoke <session-id> | --all")
	}
	d, err := connectRunningMobile(ctx, cm, hooks)
	if err != nil {
		return err
	}
	if *allFlag {
		count, err := d.MobileRevokeAllSessions(ctx)
		if err != nil {
			return err
		}
		if cm.jsonOut {
			return encodeJSON(map[string]any{"revoked_count": count})
		}
		fmt.Printf("Revoked %d mobile device(s).\n", count)
		return nil
	}
	id := strings.TrimSpace(fs.Arg(0))
	if !isValidMobileSessionID(id) {
		return fmt.Errorf("invalid mobile session id %q", fs.Arg(0))
	}
	if err := d.MobileRevokeSession(ctx, id); err != nil {
		return err
	}
	if cm.jsonOut {
		return encodeJSON(map[string]any{"revoked": true, "id": id})
	}
	fmt.Printf("Revoked mobile device %s.\n", id)
	return nil
}

// isValidMobileSessionID 校验 CLI 传入的移动设备会话 ID 仅含安全字符，拒绝路径点号与斜杠。
func isValidMobileSessionID(id string) bool {
	if len(id) == 0 || len(id) > 64 {
		return false
	}
	for i := range len(id) {
		ch := id[i]
		isDigit := ch >= '0' && ch <= '9'
		isLower := ch >= 'a' && ch <= 'z'
		isUpper := ch >= 'A' && ch <= 'Z'
		if !isDigit && !isLower && !isUpper && ch != '-' && ch != '_' {
			return false
		}
	}
	return true
}

// cmdMobileTOTP 分发 `agora mobile totp` 子命令（status、setup、confirm 与 disable）。
func cmdMobileTOTP(ctx context.Context, args []string, hooks Hooks) error {
	if len(args) == 0 {
		return errors.New("usage: agora mobile totp <status|setup|confirm|disable> [flags]")
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "status":
		fs := flag.NewFlagSet("mobile totp status", flag.ContinueOnError)
		cm := bindCommon(fs, true)
		if err := fs.Parse(rest); err != nil {
			return err
		}
		d, err := connectRunningMobile(ctx, cm, hooks)
		if err != nil {
			return err
		}
		st, err := d.MobileTOTPStatus(ctx)
		if err != nil {
			return err
		}
		if cm.jsonOut {
			return encodeJSON(st)
		}
		if !st.Enabled {
			fmt.Println("2FA TOTP: DISABLED")
			return nil
		}
		fmt.Printf("2FA TOTP: ENABLED (account=%s, allow_summon=%v)\n", st.Account, st.AllowSummon)
		return nil
	case "setup":
		fs := flag.NewFlagSet("mobile totp setup", flag.ContinueOnError)
		accountFlag := fs.String("account", "", "Optional account label shown in authenticator app")
		cm := bindCommon(fs, true)
		if err := fs.Parse(rest); err != nil {
			return err
		}
		d, err := connectRunningMobile(ctx, cm, hooks)
		if err != nil {
			return err
		}
		resp, err := d.MobileTOTPSetup(ctx, *accountFlag)
		if err != nil {
			return err
		}
		if cm.jsonOut {
			return encodeJSON(resp)
		}
		fmt.Printf("2FA TOTP pending setup (expires %s)\n", resp.ExpiresAt.Local().Format("15:04:05"))
		fmt.Printf("Manual secret (Base32): %s\n", resp.Secret)
		fmt.Printf("OTPAuth URI: %s\n", resp.OTPAuthURI)
		fmt.Println("Add this secret in your authenticator app, then run: agora mobile totp confirm --code <6-digits>")
		return nil
	case "confirm":
		fs := flag.NewFlagSet("mobile totp confirm", flag.ContinueOnError)
		codeFlag := fs.String("code", "", "6-digit TOTP code from authenticator app")
		allowSummonFlag := fs.Bool("allow-summon", true, "Allow 2FA-authenticated sessions to summon local agents")
		cm := bindCommon(fs, true)
		if err := fs.Parse(rest); err != nil {
			return err
		}
		code := strings.TrimSpace(*codeFlag)
		if code == "" && fs.NArg() > 0 {
			code = strings.TrimSpace(fs.Arg(0))
		}
		if code == "" {
			return errors.New("usage: agora mobile totp confirm --code <6-digits> [--allow-summon=true]")
		}
		d, err := connectRunningMobile(ctx, cm, hooks)
		if err != nil {
			return err
		}
		resp, err := d.MobileTOTPConfirm(ctx, code, *allowSummonFlag)
		if err != nil {
			return err
		}
		if cm.jsonOut {
			return encodeJSON(resp)
		}
		fmt.Printf("2FA TOTP enabled (account=%s, allow_summon=%v).\n", resp.Account, resp.AllowSummon)
		return nil
	case "disable":
		fs := flag.NewFlagSet("mobile totp disable", flag.ContinueOnError)
		cm := bindCommon(fs, true)
		if err := fs.Parse(rest); err != nil {
			return err
		}
		d, err := connectRunningMobile(ctx, cm, hooks)
		if err != nil {
			return err
		}
		resp, err := d.MobileTOTPDisable(ctx)
		if err != nil {
			return err
		}
		if cm.jsonOut {
			return encodeJSON(resp)
		}
		fmt.Println("2FA TOTP disabled.")
		return nil
	default:
		return fmt.Errorf("unknown mobile totp subcommand %q (expected status|setup|confirm|disable)", sub)
	}
}

// truncateUTF8Prefix 按最大字节数截取字符串前缀，并向前对齐至合法 UTF-8 字符边界避免截断乱码。
func truncateUTF8Prefix(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	end := maxBytes
	for end > 0 && !utf8.RuneStart(s[end]) {
		end--
	}
	return s[:end]
}
