// Command agora 是 AgentAgora 的单二进制可执行入口与唯一组合根。
// 独占设计秘密：SQLite 存储适配、内嵌 Web 资源以及 room/harness 跨域桥接的唯一装配边界。
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"strings"
	"time"

	"github.com/phantom5099/AgentAgora/app/domain/harness"
	"github.com/phantom5099/AgentAgora/app/domain/room"
	"github.com/phantom5099/AgentAgora/app/domain/room/sqlite"
	"github.com/phantom5099/AgentAgora/app/edge/cli"
	"github.com/phantom5099/AgentAgora/app/edge/httpapi"
	"github.com/phantom5099/AgentAgora/app/edge/mcp"
	"github.com/phantom5099/AgentAgora/app/platform/paths"
	"github.com/phantom5099/AgentAgora/web"
)

// main 注入 CLI 所需的服务端启动、MCP 入口与守护连接钩子，并执行命令行分发。
func main() {
	hooks := cli.Hooks{
		RunServe: runServe,
		RunMCP:   runMCP,
		Ensure: func(ctx context.Context, dataDir, explicitURL string, port int) (cli.Daemon, error) {
			c, err := httpapi.EnsureDaemon(ctx, dataDir, explicitURL, port)
			if err != nil {
				return nil, err
			}
			return &daemonAdapter{Client: c}, nil
		},
		Discover: func(ctx context.Context, dataDir, explicitURL string) (cli.Daemon, error) {
			c, err := httpapi.DiscoverClient(ctx, dataDir, explicitURL)
			if err != nil {
				return nil, err
			}
			return &daemonAdapter{Client: c}, nil
		},
	}

	if err := cli.Run(os.Args[1:], hooks); err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
}

// daemonAdapter 将回环 HTTP 客户端适配为 CLI 层消费的 cli.Daemon 接口。
type daemonAdapter struct {
	// Client 为底层回环 HTTP 守护客户端。
	*httpapi.Client
}

// Status 获取守护进程运行状态，并将 HTTP 响应字段映射为 CLI 状态视图。
func (a *daemonAdapter) Status(ctx context.Context) (cli.DaemonStatus, error) {
	st, err := a.Client.Status(ctx)
	if err != nil {
		return cli.DaemonStatus{}, err
	}
	return cli.DaemonStatus{
		Version:      st.Version,
		PID:          st.PID,
		StartedAt:    st.StartedAt,
		DataDir:      st.DataDir,
		MobileListen: st.MobileListen,
		RoomCount:    st.RoomCount,
		OnlineCount:  st.OnlineCount,
		Rooms:        st.Rooms,
	}, nil
}

// MobileStatus 将 HTTP 移动端状态响应映射为 CLI 消费视图。
func (a *daemonAdapter) MobileStatus(ctx context.Context) (cli.MobileStatus, error) {
	st, err := a.Client.MobileStatus(ctx)
	if err != nil {
		return cli.MobileStatus{}, err
	}
	return cli.MobileStatus{
		Enabled:         st.Enabled,
		ListenAddr:      st.ListenAddr,
		ActiveSessions:  st.ActiveSessions,
		TOTPEnabled:     st.TOTPEnabled,
		TOTPAllowSummon: st.TOTPAllowSummon,
		TOTPAccount:     st.TOTPAccount,
		SuggestedURLs:   st.SuggestedURLs,
	}, nil
}

// MobileCreatePair 请求本机控制面签发一次性配对码并映射返回给 CLI。
func (a *daemonAdapter) MobileCreatePair(ctx context.Context, label string, allowSummon bool, baseURL string) (cli.MobilePairResult, error) {
	resp, err := a.Client.MobileCreatePair(ctx, httpapi.MobileCreatePairRequest{
		Label:       label,
		AllowSummon: &allowSummon,
		BaseURL:     baseURL,
	})
	if err != nil {
		return cli.MobilePairResult{}, err
	}
	return cli.MobilePairResult{
		Code:        resp.Code,
		Label:       resp.Label,
		AllowSummon: resp.AllowSummon,
		ExpiresAt:   resp.ExpiresAt,
		PairURL:     resp.PairURL,
	}, nil
}

// MobileListSessions 拉取已配对移动设备列表并映射为 CLI 结构体切片。
func (a *daemonAdapter) MobileListSessions(ctx context.Context) ([]cli.MobileSession, error) {
	resp, err := a.Client.MobileListSessions(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]cli.MobileSession, 0, len(resp.Sessions))
	for _, s := range resp.Sessions {
		out = append(out, cli.MobileSession{
			ID:          s.ID,
			Label:       s.Label,
			AllowSummon: s.AllowSummon,
			AuthMethod:  s.AuthMethod,
			CreatedAt:   s.CreatedAt,
			LastSeenAt:  s.LastSeenAt,
			ExpiresAt:   s.ExpiresAt,
		})
	}
	return out, nil
}

// MobileTOTPStatus 查询 2FA 验证器启用状态并映射为 CLI 视图。
func (a *daemonAdapter) MobileTOTPStatus(ctx context.Context) (cli.MobileTOTPStatus, error) {
	st, err := a.Client.MobileTOTPStatus(ctx)
	if err != nil {
		return cli.MobileTOTPStatus{}, err
	}
	return cli.MobileTOTPStatus{
		Enabled:     st.Enabled,
		AllowSummon: st.AllowSummon,
		Account:     st.Account,
	}, nil
}

// MobileTOTPSetup 初始化待验证的 2FA 密钥与 otpauth URI 并映射为 CLI 视图。
func (a *daemonAdapter) MobileTOTPSetup(ctx context.Context, account string) (cli.MobileTOTPSetupResult, error) {
	resp, err := a.Client.MobileTOTPSetup(ctx, httpapi.MobileTOTPSetupRequest{Account: account})
	if err != nil {
		return cli.MobileTOTPSetupResult{}, err
	}
	return cli.MobileTOTPSetupResult{
		Secret:     resp.Secret,
		OTPAuthURI: resp.OTPAuthURI,
		Issuer:     resp.Issuer,
		Account:    resp.Account,
		ExpiresAt:  resp.ExpiresAt,
	}, nil
}

// MobileTOTPConfirm 提交 6 位动态码激活 2FA 验证器并返回最新状态。
func (a *daemonAdapter) MobileTOTPConfirm(ctx context.Context, code string, allowSummon bool) (cli.MobileTOTPStatus, error) {
	resp, err := a.Client.MobileTOTPConfirm(ctx, httpapi.MobileTOTPConfirmRequest{
		Code:        code,
		AllowSummon: &allowSummon,
	})
	if err != nil {
		return cli.MobileTOTPStatus{}, err
	}
	return cli.MobileTOTPStatus{
		Enabled:     resp.Enabled,
		AllowSummon: resp.AllowSummon,
		Account:     resp.Account,
	}, nil
}

// MobileTOTPDisable 停用并清除持久化的 2FA 验证器密钥。
func (a *daemonAdapter) MobileTOTPDisable(ctx context.Context) (cli.MobileTOTPStatus, error) {
	resp, err := a.Client.MobileTOTPDisable(ctx)
	if err != nil {
		return cli.MobileTOTPStatus{}, err
	}
	return cli.MobileTOTPStatus{
		Enabled:     resp.Enabled,
		AllowSummon: resp.AllowSummon,
		Account:     resp.Account,
	}, nil
}

// roomHarnessBridge 在组合根桥接 room.Service 与 harness.Service，避免领域层发生横向依赖。
type roomHarnessBridge struct {
	// rooms 为房间与消息核心领域服务。
	rooms *room.Service
	// harnesses 为驱动注册、召入与 L3 唤醒领域服务。
	harnesses *harness.Service
}

// CheckSummonTarget 代理预检目标房间的 Loop Guard 熔断状态与活跃句柄占用冲突。
func (b *roomHarnessBridge) CheckSummonTarget(ctx context.Context, roomName, handle string) (string, string, error) {
	return b.rooms.CheckSummonTarget(ctx, roomName, handle)
}

// StageSummon 执行召入阶段 B 的预注册与交接消息落库，并返回用于阶段 C 失败回滚的闭包与消息序号。
func (b *roomHarnessBridge) StageSummon(ctx context.Context, in harness.StageInput) (harness.RollbackFunc, int64, error) {
	st, msg, err := b.rooms.StageSummon(ctx, room.StageSummonParams{
		Room:              in.Room,
		Handle:            in.Handle,
		CallerHandle:      in.CallerHandle,
		Driver:            in.Driver,
		ExternalSessionID: in.ExternalSessionID,
		WakePolicy:        in.WakePolicy,
		DriverMeta:        in.DriverMeta,
		CWD:               in.CWD,
		HandoffBody:       in.HandoffBody,
		ReceiptStatus:     in.ReceiptStatus,
	})
	if err != nil {
		return nil, 0, err
	}
	return func(rbCtx context.Context) error {
		return b.rooms.RollbackSummon(rbCtx, st)
	}, msg.Seq, nil
}

// BindMemberDriver 将已解析的驱动名称、外部会话 ID 与唤醒策略回写绑定至房间成员记录。
func (b *roomHarnessBridge) BindMemberDriver(ctx context.Context, roomName, handle, drv, extSessionID, wakePolicy string, meta map[string]string) error {
	return b.rooms.BindMemberDriver(ctx, roomName, handle, drv, extSessionID, wakePolicy, meta)
}

// InspectWakeTarget 查询目标成员当前的实时在线、等待及驱动绑定快照，供单飞唤醒器执行前复核。
func (b *roomHarnessBridge) InspectWakeTarget(ctx context.Context, roomName, handle string) (harness.TargetCheckSnapshot, error) {
	snap, err := b.rooms.InspectWakeMember(ctx, roomName, handle)
	if err != nil {
		return harness.TargetCheckSnapshot{}, err
	}
	return harness.TargetCheckSnapshot{
		Waiting:           snap.Waiting,
		LoopGuardPaused:   snap.Room.IsLoopGuardPaused(),
		Closed:            snap.Room.Closed,
		Driver:            snap.Member.Driver,
		ExternalSessionID: snap.Member.ExternalSessionID,
		WakePolicy:        snap.Member.WakePolicy,
		CWD:               snap.Member.CWD,
		DriverMeta:        snap.Member.DriverMeta,
		ReadSeq:           snap.Member.ReadSeq,
	}, nil
}

// DispatchWake 将房间域的唤醒派发请求转交 harness 域评估，并返回对应的消息投递回执。
func (b *roomHarnessBridge) DispatchWake(req room.WakeDispatchRequest) (room.DeliveryReceipt, bool) {
	out, handled := b.harnesses.EvaluateWake(harness.WakeEvalInput{
		Room:              req.Room,
		Handle:            req.Member.Handle,
		Driver:            req.Member.Driver,
		ExternalSessionID: req.Member.ExternalSessionID,
		WakePolicy:        req.Member.WakePolicy,
		HasLiveSession:    req.HasLiveSession,
		Sender:            req.Sender,
		Seq:               req.Seq,
	})
	if !handled {
		return room.DeliveryReceipt{}, false
	}
	return room.DeliveryReceipt{
		Handle: req.Member.Handle,
		Status: out.Status,
		Note:   out.Note,
	}, true
}

// runServe 解析 serve 子命令参数，装配存储、领域服务、MCP 与 HTTP/SSE 服务端并阻塞运行守护进程。
func runServe(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	hostFlag := fs.String("host", paths.DefaultHost, "Bind address (loopback recommended)")
	portFlag := fs.Int("port", paths.DefaultPort, "Port to listen on")
	mobileListenFlag := fs.String("mobile-listen", strings.TrimSpace(os.Getenv("AGENTAGORA_MOBILE_LISTEN")), "Optional dedicated mobile auth listener (e.g. 127.0.0.1:4319 or 0.0.0.0:4319)")
	dataDirFlag := fs.String("data-dir", "", "Override local data directory")
	if err := fs.Parse(args); err != nil {
		return err
	}

	dataDir, err := paths.ResolveDataDir(*dataDirFlag)
	if err != nil {
		return err
	}
	if err := paths.EnsureDir(dataDir); err != nil {
		return err
	}

	st, err := sqlite.Open(ctx, paths.DBFile(dataDir))
	if err != nil {
		return err
	}
	defer func() { _ = st.Close() }()

	roomSvc := room.NewService(st)
	bridge := &roomHarnessBridge{rooms: roomSvc}
	harnessSvc := harness.NewService(ctx, dataDir, bridge)
	defer harnessSvc.Close()
	harnessSvc.SetOnWakeChange(func(rn string) {
		roomSvc.NotifySync(rn, "waker")
	})
	bridge.harnesses = harnessSvc
	roomSvc.SetWakeDispatcher(bridge)

	mcpInst := mcp.New(roomSvc, harnessSvc)
	srv := httpapi.NewServer(roomSvc, harnessSvc, httpapi.Options{
		DataDir:      dataDir,
		Host:         *hostFlag,
		Port:         *portFlag,
		MobileListen: *mobileListenFlag,
		MCPHandler:   mcpInst.HTTPHandler(),
		UIFS:         web.DistFS(),
	})
	return srv.ListenAndServe(ctx)
}

// runMCP 解析 mcp 子命令参数，确保本地守护进程就绪并同步宿主环境后，通过 stdio 提供 MCP 服务。
func runMCP(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("mcp", flag.ContinueOnError)
	dataDirFlag := fs.String("data-dir", "", "Override local data directory")
	urlFlag := fs.String("url", "", "Explicit daemon URL")
	portFlag := fs.Int("port", paths.DefaultPort, "Default daemon port if auto-starting")
	if err := fs.Parse(args); err != nil {
		return err
	}

	// stdio JSON-RPC 帧协议要求 stdout 严禁输出任何无关日志。
	log.SetOutput(os.Stderr)

	dataDir, err := paths.ResolveDataDir(*dataDirFlag)
	if err != nil {
		return err
	}
	client, err := httpapi.EnsureDaemon(ctx, dataDir, *urlFlag, *portFlag)
	if err != nil {
		return err
	}
	_ = client.SyncEnv(ctx, harness.CollectAmbientEnv())

	inst := mcp.New(client, client)
	cleanCtx := context.WithoutCancel(ctx)
	defer func() {
		dctx, cancel := context.WithTimeout(cleanCtx, 2*time.Second)
		defer cancel()
		_ = inst.Close(dctx)
	}()
	return inst.RunStdio(ctx)
}
