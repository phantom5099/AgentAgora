// Package httpapi 提供守护进程 HTTP/JSON API、SSE 实时房间事件流，以及支持透明自启与断线自愈的 HTTP 客户端。
// 独占设计秘密：控制面路由与跨源保护、统一请求体限流与哨兵错误状态码映射，以及独立移动端端口路由物理隔离。
package httpapi

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/phantom5099/AgentAgora/app/domain/harness"
	"github.com/phantom5099/AgentAgora/app/domain/mobile"
	"github.com/phantom5099/AgentAgora/app/domain/room"
	"github.com/phantom5099/AgentAgora/app/platform/paths"
)

// maxRequestBodyBytes 限制单个 HTTP JSON 请求体的最大字节数（4 MiB），防止恶意或异常大包耗尽内存。
const maxRequestBodyBytes = 4 << 20

// StatusResponse 汇报守护进程运行健康状态与活跃房间统计。
type StatusResponse struct {
	// Version 为守护进程版本号。
	Version string `json:"version"`
	// PID 为守护进程操作系统 PID。
	PID int `json:"pid"`
	// StartedAt 为守护进程启动时间。
	StartedAt time.Time `json:"started_at"`
	// DataDir 为当前使用的数据目录路径。
	DataDir string `json:"data_dir"`
	// MobileListen 为当前实际绑定的独立移动端监听地址（未开启时为空）。
	MobileListen string `json:"mobile_listen,omitempty"`
	// RoomCount 为开放房间总数。
	RoomCount int `json:"room_count"`
	// OnlineCount 为跨房间在线成员总数。
	OnlineCount int `json:"online_count"`
	// Rooms 为各开放房间摘要列表。
	Rooms []room.Summary `json:"rooms"`
}

// disconnectSessionRequest 请求将指定已断开 MCP 会话关联的全部成员标记为离线。
type disconnectSessionRequest struct {
	// SessionID 为待注销的 MCP 会话标识符。
	SessionID string `json:"session_id"`
}

// Options 配置守护进程 HTTP 服务的绑定参数及可选挂载点（Streamable HTTP MCP、内嵌 Web 控制台与独立移动端入口）。
type Options struct {
	// DataDir 为本地数据目录，非空时启动写入并退出清理 daemon.json。
	DataDir string
	// Host 为绑定主机地址，留空回落至 127.0.0.1。
	Host string
	// Port 为监听 TCP 端口，0 表示由内核分配临时端口，负数回落至默认端口。
	Port int
	// MobileListen 为经入口铅封的可选独立移动端受鉴权入口监听地址，零值表示不开启。
	MobileListen mobile.ListenAddr
	// MCPHandler 为可选的 Streamable HTTP MCP 处理器（挂载于 /mcp）。
	MCPHandler http.Handler
	// UIFS 为可选的内嵌前端静态资源文件系统（挂载于 /）。
	UIFS fs.FS
}

// Server 承载守护进程 HTTP/JSON 路由、SSE 房间事件推送，以及可选的 MCP、Web UI 与独立移动端鉴权入口。
type Server struct {
	// rooms 为房间核心领域服务。
	rooms *room.Service
	// harnesses 为纯外部驱动探测与环境同步引擎（允许为空以支持纯房间测试）。
	harnesses *harness.Service
	// mobiles 为注入的移动端鉴权领域服务（开启独立移动端端口时必须非空）。
	mobiles *mobile.Service
	// opts 为服务端启动与挂载配置。
	opts Options
	// httpSrv 为底层本机控制面标准库 HTTP 服务实例。
	httpSrv *http.Server
	// mobileSrv 为可选的独立移动端受鉴权 HTTP 服务实例。
	mobileSrv *http.Server
	// mobileMu 保护运行时解析后的移动端实际监听地址。
	mobileMu sync.RWMutex
	// mobileListen 记录当前生效的移动端监听地址（支持端口 0 动态绑定后回写）。
	mobileListen mobile.ListenAddr
	// shutdown 为内部优雅停机通知通道，关闭后唤醒主循环与在途 SSE。
	shutdown chan struct{}
	// shutdownOnce 保证 shutdown 通道仅关闭一次。
	shutdownOnce sync.Once
}

// NewServer 使用外部注入的领域服务构造守护进程 HTTP 服务端及可选独立移动端鉴权入口实例。
func NewServer(rooms *room.Service, harnesses *harness.Service, mobiles *mobile.Service, opts Options) *Server {
	if opts.Host == "" {
		opts.Host = paths.DefaultHost
	}
	if opts.Port < 0 {
		opts.Port = paths.DefaultPort
	}
	s := &Server{
		rooms:        rooms,
		harnesses:    harnesses,
		mobiles:      mobiles,
		opts:         opts,
		mobileListen: opts.MobileListen,
		shutdown:     make(chan struct{}),
	}
	if !opts.MobileListen.IsZero() {
		s.mobileSrv = &http.Server{
			Handler:           s.mobileRoutes(),
			ReadHeaderTimeout: 10 * time.Second,
			IdleTimeout:       120 * time.Second,
		}
	}
	s.httpSrv = &http.Server{
		Handler:           s.routes(),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
	return s
}

// mobileListenAddr 线程安全地返回当前生效的移动端已铅封监听地址（未开启时为零值）。
func (s *Server) mobileListenAddr() mobile.ListenAddr {
	s.mobileMu.RLock()
	addr := s.mobileListen
	s.mobileMu.RUnlock()
	return addr
}

// ListenAndServe 监听本机控制面与可选移动端端口、原子写入 daemon.json 并持续提供服务，直至 ctx 取消或收到停机请求。
func (s *Server) ListenAndServe(ctx context.Context) error {
	if s.mobileSrv != nil && s.mobiles == nil {
		return errors.New("mobile listener requires mobile.Service")
	}
	addr := fmt.Sprintf("%s:%d", s.opts.Host, s.opts.Port)
	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", addr)
	if err != nil {
		return fmt.Errorf("listen %s: %w", addr, err)
	}
	if tcpAddr, ok := ln.Addr().(*net.TCPAddr); ok {
		s.opts.Port = tcpAddr.Port
	}
	actualPort := s.opts.Port

	var mobileLn net.Listener
	if s.mobileSrv != nil {
		targetMobile := s.mobileListenAddr().String()
		mln, merr := (&net.ListenConfig{}).Listen(ctx, "tcp", targetMobile)
		if merr != nil {
			_ = ln.Close()
			return fmt.Errorf("listen mobile %s: %w", targetMobile, merr)
		}
		resolvedMobile, perr := mobile.ParseListenAddr(mln.Addr().String())
		if perr != nil {
			_ = mln.Close()
			_ = ln.Close()
			return perr
		}
		mobileLn = mln
		s.mobileMu.Lock()
		s.mobileListen = resolvedMobile
		s.mobileMu.Unlock()
	}

	pid := os.Getpid()
	if s.opts.DataDir != "" {
		info := paths.DaemonInfo{
			PID:       pid,
			Host:      s.opts.Host,
			Port:      actualPort,
			StartedAt: s.rooms.StartedAt(),
			Version:   paths.Version,
		}
		if err := paths.WriteDaemonInfo(s.opts.DataDir, info); err != nil {
			_ = ln.Close()
			if mobileLn != nil {
				_ = mobileLn.Close()
			}
			return err
		}
		defer paths.RemoveDaemonInfo(s.opts.DataDir, pid)
	}

	srvCtx, cancelSrv := context.WithCancel(ctx)
	defer cancelSrv()
	s.httpSrv.BaseContext = func(net.Listener) context.Context { return srvCtx }
	if s.mobileSrv != nil {
		s.mobileSrv.BaseContext = func(net.Listener) context.Context { return srvCtx }
	}

	errCh := make(chan error, 2)
	var serveWG sync.WaitGroup
	serveWG.Add(1)
	go func() {
		defer serveWG.Done()
		log.Printf("agentagora v%s listening on http://%s:%d (mcp: /mcp, data: %s)",
			paths.Version, s.opts.Host, actualPort, s.opts.DataDir)
		if err := s.httpSrv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
	}()

	if s.mobileSrv != nil && mobileLn != nil {
		serveWG.Add(1)
		go func() {
			defer serveWG.Done()
			log.Printf("agentagora mobile surface listening on http://%s (auth required)", s.mobileListenAddr().String())
			if err := s.mobileSrv.Serve(mobileLn); err != nil && !errors.Is(err, http.ErrServerClosed) {
				errCh <- err
			}
		}()
	}

	var serveErr error
	select {
	case serveErr = <-errCh:
	case <-ctx.Done():
	case <-s.shutdown:
	}

	// 先禁用 Keep-Alive 再取消 BaseContext，促使在途 Wait/SSE 处理器返回 Connection: close 并立即退出连接循环。
	s.httpSrv.SetKeepAlivesEnabled(false)
	if s.mobileSrv != nil {
		s.mobileSrv.SetKeepAlivesEnabled(false)
	}
	cancelSrv()

	shutCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	var shutWG sync.WaitGroup
	shutdownOne := func(label string, srv *http.Server) {
		defer shutWG.Done()
		if err := srv.Shutdown(shutCtx); err != nil && !errors.Is(err, context.Canceled) {
			log.Printf("daemon %s HTTP shutdown: %v", label, err)
			_ = srv.Close()
		}
	}
	shutWG.Add(1)
	go shutdownOne("local", s.httpSrv)
	if s.mobileSrv != nil {
		shutWG.Add(1)
		go shutdownOne("mobile", s.mobileSrv)
	}
	shutWG.Wait()
	serveWG.Wait()
	return serveErr
}

// routes 装配全部系统、驱动、房间 REST/RPC、SSE 事件流、MCP 及静态前端路由并包裹跨源保护。
func (s *Server) routes() http.Handler {
	mux := http.NewServeMux()

	if s.opts.MCPHandler != nil {
		mux.Handle("/mcp", s.opts.MCPHandler)
	}

	// 系统控制与驱动接口
	mux.HandleFunc("GET /api/v1/health", s.handleHealth)
	mux.HandleFunc("GET /api/v1/status", s.handleStatus)
	mux.HandleFunc("POST /api/v1/shutdown", s.handleShutdown)
	mux.HandleFunc("GET /api/v1/auth/me", s.handleLocalAuthMe)
	// 移动端配对、设备吊销与 2FA 管理接口（物理隔离，仅在本机控制面端口注册）
	mux.HandleFunc("GET /api/v1/mobile/status", s.withMobileService(s.handleMobileStatus))
	mux.HandleFunc("POST /api/v1/mobile/pair", s.withMobileService(handleSyncPost(func(req mobile.CreatePairRequest) (mobile.CreatePairResponse, error) {
		return s.mobiles.CreatePairCode(req)
	})))
	mux.HandleFunc("GET /api/v1/mobile/sessions", s.withMobileService(s.handleMobileListSessions))
	mux.HandleFunc("DELETE /api/v1/mobile/sessions/{id}", s.withMobileService(s.handleMobileRevokeSession))
	mux.HandleFunc("DELETE /api/v1/mobile/sessions", s.withMobileService(s.handleMobileRevokeAllSessions))
	mux.HandleFunc("GET /api/v1/mobile/totp", s.withMobileService(s.handleMobileTOTPStatus))
	mux.HandleFunc("POST /api/v1/mobile/totp/setup", s.withMobileService(handleSyncPost(func(req mobile.TOTPSetupRequest) (mobile.TOTPSetupResponse, error) {
		return s.mobiles.StartTOTPSetup(req)
	})))
	mux.HandleFunc("POST /api/v1/mobile/totp/confirm", s.withMobileService(handleSyncPost(func(req mobile.TOTPConfirmRequest) (mobile.TOTPStatus, error) {
		return s.mobiles.ConfirmTOTPSetup(req)
	})))
	mux.HandleFunc("DELETE /api/v1/mobile/totp", s.withMobileService(s.handleMobileTOTPDisable))
	if s.harnesses != nil {
		mux.HandleFunc("GET /api/v1/drivers", s.handleDrivers)
		mux.HandleFunc("POST /api/v1/env/sync", s.handleSyncEnv)
	}

	// 只读 REST GET 接口（供浏览器与 Web 控制台消费）
	mux.HandleFunc("GET /api/v1/rooms", s.handleGetRooms)
	mux.HandleFunc("GET /api/v1/rooms/{room}", s.handleGetRoomDetail)
	mux.HandleFunc("GET /api/v1/rooms/{room}/messages", s.handleGetMemberMessages)
	mux.HandleFunc("GET /api/v1/rooms/{room}/state", s.handleGetRoomStateEntry)
	mux.HandleFunc("GET /api/v1/messages", s.handleGetRecentMessages)
	mux.HandleFunc("GET /api/v1/events", s.handleEvents)

	// RPC 风格 JSON 接口（供 CLI 与 MCP 回环客户端调用）
	mux.HandleFunc("POST /api/v1/rooms/list", handlePost(s.rooms.List))
	mux.HandleFunc("POST /api/v1/rooms/join", handlePost(s.rooms.Join))
	mux.HandleFunc("POST /api/v1/rooms/leave", handlePost(s.rooms.Leave))
	mux.HandleFunc("POST /api/v1/rooms/close", handlePost(s.rooms.Close))
	mux.HandleFunc("POST /api/v1/rooms/close-inactive", s.handleCloseInactive)
	mux.HandleFunc("POST /api/v1/rooms/who", handlePost(s.rooms.Who))
	mux.HandleFunc("POST /api/v1/rooms/detail", handlePost(s.rooms.Detail))
	mux.HandleFunc("POST /api/v1/rooms/post", handlePost(s.rooms.Post))
	mux.HandleFunc("POST /api/v1/rooms/read", handlePost(s.rooms.Read))
	mux.HandleFunc("POST /api/v1/rooms/wait", handlePost(s.rooms.Wait))
	mux.HandleFunc("POST /api/v1/rooms/state", handlePost(s.rooms.State))
	mux.HandleFunc("POST /api/v1/rooms/resume", handlePost(s.rooms.Resume))
	mux.HandleFunc("POST /api/v1/rooms/summon", handlePost(s.rooms.Summon))
	mux.HandleFunc("POST /api/v1/sessions/disconnect", s.handleDisconnectSession)

	s.mountUI(mux)
	return http.NewCrossOriginProtection().Handler(mux)
}

// mobileRoutes 装配独立移动端端口的最小权限路由白名单，强制 Cookie 鉴权并物理屏蔽控制面高危端点。
func (s *Server) mobileRoutes() http.Handler {
	mux := http.NewServeMux()

	// 移动端公开入口：登录态探测、一次性配对码兑换与 2FA 动态码自助登录
	mux.HandleFunc("GET /api/v1/auth/me", s.withMobileService(s.handleMobileAuthMe))
	mux.HandleFunc("POST /api/v1/auth/pair", s.withMobileService(handleMobileLogin(s, func(rateKey string, req mobile.RedeemPairRequest) (mobile.AuthMe, string, error) {
		return s.mobiles.RedeemPairCode(rateKey, req)
	})))
	mux.HandleFunc("POST /api/v1/auth/totp", s.withMobileService(handleMobileLogin(s, func(rateKey string, req mobile.VerifyTOTPRequest) (mobile.AuthMe, string, error) {
		return s.mobiles.VerifyTOTPAndLogin(rateKey, req)
	})))

	// 移动端鉴权后只读与受控介入路由
	mux.HandleFunc("POST /api/v1/auth/logout", s.requireMobileAuth(s.withMobileService(s.handleMobileLogout)))
	mux.HandleFunc("GET /api/v1/rooms", s.requireMobileAuth(s.handleGetRooms))
	mux.HandleFunc("GET /api/v1/rooms/{room}", s.requireMobileAuth(s.handleGetRoomDetail))
	mux.HandleFunc("GET /api/v1/rooms/{room}/messages", s.requireMobileAuth(s.handleGetMemberMessages))
	mux.HandleFunc("GET /api/v1/rooms/{room}/state", s.requireMobileAuth(s.handleGetRoomStateEntry))
	mux.HandleFunc("GET /api/v1/messages", s.requireMobileAuth(s.handleGetRecentMessages))
	mux.HandleFunc("GET /api/v1/events", s.requireMobileAuth(s.handleEvents))
	mux.HandleFunc("POST /api/v1/rooms/post", s.requireMobileAuth(handlePost(s.rooms.Post)))
	mux.HandleFunc("POST /api/v1/rooms/resume", s.requireMobileAuth(handlePost(s.rooms.Resume)))
	mux.HandleFunc("POST /api/v1/rooms/close", s.requireMobileAuth(handlePost(s.rooms.Close)))
	mux.HandleFunc("POST /api/v1/rooms/summon", s.requireMobileSummonAuth(handlePost(s.rooms.Summon)))
	if s.harnesses != nil {
		mux.HandleFunc("GET /api/v1/drivers", s.requireMobileAuth(s.handleDrivers))
	}

	s.mountUI(mux)
	return http.NewCrossOriginProtection().Handler(mux)
}

// mountUI 在目标路由表根路径挂载内嵌 Web 控制台静态资源或构建缺失提示页，并对 HTML 入口禁止浏览器缓存以防升级滞留旧版前端。
func (s *Server) mountUI(mux *http.ServeMux) {
	if s.opts.UIFS != nil {
		fsHandler := http.FileServerFS(s.opts.UIFS)
		mux.Handle("/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/" || strings.HasSuffix(r.URL.Path, ".html") {
				w.Header().Set("Cache-Control", "no-cache")
			}
			fsHandler.ServeHTTP(w, r)
		}))
		return
	}
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = io.WriteString(w, "AgentAgora 守护进程运行中（Web 前端尚未构建至 web/dist）。\n")
	})
}

// apiError 定义 HTTP 异常响应的统一 JSON 载荷格式。
type apiError struct {
	// Error 为面向调用方的可读错误描述。
	Error string `json:"error"`
}

// handlePost 将标准业务函数包装为统一的 JSON POST HTTP 处理器，避免手写编解码样板。
func handlePost[Req, Resp any](fn func(context.Context, Req) (Resp, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var req Req
		if err := decodeJSON(w, r, &req); err != nil {
			writeErr(w, err)
			return
		}
		resp, err := fn(r.Context(), req)
		if err != nil {
			writeErr(w, err)
			return
		}
		writeJSON(w, http.StatusOK, resp)
	}
}

// decodeJSON 在施加字节上限保护的前提下解码 HTTP 请求体，将空体视为合法并将语法/超限错误标定为入参错误。
func decodeJSON(w http.ResponseWriter, r *http.Request, dst any) error {
	if r.Body == nil {
		return nil
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxRequestBodyBytes)
	defer func() { _ = r.Body.Close() }()
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		if errors.Is(err, io.EOF) {
			return nil
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return err
		}
		var maxBytesErr *http.MaxBytesError
		if errors.As(err, &maxBytesErr) {
			return fmt.Errorf("%w: request body exceeds %d bytes", room.ErrInvalidArgument, maxRequestBodyBytes)
		}
		return fmt.Errorf("%w: invalid JSON: %w", room.ErrInvalidArgument, err)
	}
	return nil
}

// writeJSON 以 application/json 格式向响应流写出状态码与序列化后的 JSON 数据。
func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// writeErr 依据领域哨兵错误与上下文错误链映射对应的 HTTP 状态码并输出统一 JSON 错误体。
func writeErr(w http.ResponseWriter, err error) {
	status := http.StatusInternalServerError
	switch {
	case errors.Is(err, room.ErrInvalidArgument), errors.Is(err, harness.ErrInvalidArgument), errors.Is(err, mobile.ErrInvalidInput):
		status = http.StatusBadRequest
	case errors.Is(err, mobile.ErrUnauthorized):
		status = http.StatusUnauthorized
	case errors.Is(err, mobile.ErrForbidden):
		status = http.StatusForbidden
	case errors.Is(err, room.ErrRoomNotFound), errors.Is(err, room.ErrMemberNotFound), errors.Is(err, room.ErrStateNotFound), errors.Is(err, mobile.ErrNotFound):
		status = http.StatusNotFound
	case errors.Is(err, room.ErrHandleInUse), errors.Is(err, room.ErrVersionConflict), errors.Is(err, room.ErrRoomPaused):
		status = http.StatusConflict
	case errors.Is(err, mobile.ErrRateLimited):
		status = http.StatusTooManyRequests
	case errors.Is(err, room.ErrDriverUnavailable), errors.Is(err, harness.ErrDriverUnavailable):
		status = http.StatusServiceUnavailable
	case errors.Is(err, context.DeadlineExceeded):
		status = http.StatusGatewayTimeout
	case errors.Is(err, context.Canceled):
		status = 499
	}
	writeJSON(w, status, apiError{Error: err.Error()})
}

// handleHealth 响应守护进程存活探活请求，返回版本号与当前进程 PID。
func (s *Server) handleHealth(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"version": paths.Version,
		"pid":     os.Getpid(),
	})
}

// handleStatus 汇总全部开放房间及在线成员数量，返回守护进程运行状态视图。
func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	list, err := s.rooms.List(r.Context(), room.ListRequest{IncludeEmpty: true})
	if err != nil {
		writeErr(w, err)
		return
	}
	online := 0
	for _, rm := range list.Rooms {
		online += len(rm.OnlineMembers)
	}
	writeJSON(w, http.StatusOK, StatusResponse{
		Version:      paths.Version,
		PID:          os.Getpid(),
		StartedAt:    s.rooms.StartedAt(),
		DataDir:      s.opts.DataDir,
		MobileListen: s.mobileListenAddr().String(),
		RoomCount:    len(list.Rooms),
		OnlineCount:  online,
		Rooms:        list.Rooms,
	})
}

// handleShutdown 立即向客户端回传停机确认并触发守护进程异步优雅关闭。
func (s *Server) handleShutdown(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Connection", "close")
	writeJSON(w, http.StatusOK, map[string]any{"stopping": true})
	if fl, ok := w.(http.Flusher); ok {
		fl.Flush()
	}
	s.shutdownOnce.Do(func() {
		close(s.shutdown)
	})
}

// handleDrivers 返回当前已注册的内置与用户自定义宿主驱动及就绪探测结果。
func (s *Server) handleDrivers(w http.ResponseWriter, r *http.Request) {
	resp, err := s.harnesses.ListDrivers(r.Context())
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

// handleSyncEnv 接收调用方采集的白名单宿主环境变量并同步持久化至驱动服务。
func (s *Server) handleSyncEnv(w http.ResponseWriter, r *http.Request) {
	var req harness.SyncEnvRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeErr(w, err)
		return
	}
	if err := s.harnesses.SyncEnv(req.Env); err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// handleDisconnectSession 处理 MCP 会话断开通知，将对应会话的成员租约标记为离线。
func (s *Server) handleDisconnectSession(w http.ResponseWriter, r *http.Request) {
	var req disconnectSessionRequest
	if err := decodeJSON(w, r, &req); err != nil {
		writeErr(w, err)
		return
	}
	if err := s.rooms.DisconnectSession(r.Context(), req.SessionID); err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// handleCloseInactive 批量软关闭当前零在线成员的闲置开放房间。
func (s *Server) handleCloseInactive(w http.ResponseWriter, r *http.Request) {
	resp, err := s.rooms.CloseInactive(r.Context())
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

// handleGetRooms 解析 URL 查询参数并以只读 REST 形式返回房间列表。
func (s *Server) handleGetRooms(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	resp, err := s.rooms.List(r.Context(), room.ListRequest{
		IncludeEmpty:  q.Get("include_empty") == "true" || q.Get("include_empty") == "1",
		IncludeClosed: q.Get("include_closed") == "true" || q.Get("include_closed") == "1",
		OnlyOnline:    q.Get("only_online") == "true" || q.Get("only_online") == "1",
		Workspace:     q.Get("workspace"),
	})
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

// parsePositiveIntQuery 解析 URL 中的正整数查询参数；参数缺失时返回默认值，非法值标定为入参错误。
func parsePositiveIntQuery(r *http.Request, name string, defaultVal int) (int, error) {
	raw := strings.TrimSpace(r.URL.Query().Get(name))
	if raw == "" {
		return defaultVal, nil
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n <= 0 {
		return 0, fmt.Errorf("%w: invalid %s %q", room.ErrInvalidArgument, name, raw)
	}
	return n, nil
}

// parseOptionalPositiveInt64Query 解析可选的正 64 位整数查询参数；留空返回 (0, false, nil)，合法正整数返回 (n, true, nil)，非法或非正整数返回 ErrInvalidArgument。
func parseOptionalPositiveInt64Query(r *http.Request, name string) (int64, bool, error) {
	raw := strings.TrimSpace(r.URL.Query().Get(name))
	if raw == "" {
		return 0, false, nil
	}
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || n <= 0 {
		return 0, false, fmt.Errorf("%w: invalid %s %q", room.ErrInvalidArgument, name, raw)
	}
	return n, true, nil
}

// handleGetRoomDetail 返回面向 Web 控制台的房间详情快照，支持消息按 before_seq/limit 向上翻页并返回全量轻量黑板索引。
func (s *Server) handleGetRoomDetail(w http.ResponseWriter, r *http.Request) {
	limit, err := parsePositiveIntQuery(r, "limit", 50)
	if err != nil {
		writeErr(w, err)
		return
	}
	var beforePtr *int64
	if beforeSeq, ok, err := parseOptionalPositiveInt64Query(r, "before_seq"); err != nil {
		writeErr(w, err)
		return
	} else if ok {
		beforePtr = &beforeSeq
	}
	resp, err := s.rooms.ConsoleDetail(r.Context(), room.ConsoleDetailRequest{
		Room:         r.PathValue("room"),
		BeforeSeq:    beforePtr,
		HistoryLimit: limit,
	})
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

// handleGetMemberMessages 按发送者查询房间发言，使用本页最早消息的序号向前翻页。
func (s *Server) handleGetMemberMessages(w http.ResponseWriter, r *http.Request) {
	limit, err := parsePositiveIntQuery(r, "limit", 50)
	if err != nil {
		writeErr(w, err)
		return
	}
	beforeSeq, _, err := parseOptionalPositiveInt64Query(r, "before_seq")
	if err != nil {
		writeErr(w, err)
		return
	}
	resp, err := s.rooms.MemberMessages(r.Context(), r.PathValue("room"), r.URL.Query().Get("sender"), beforeSeq, limit)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

// handleGetRoomStateEntry 返回指定房间共享黑板单个键的完整只读条目，供 Web 控制台展开卡片按需拉取。
func (s *Server) handleGetRoomStateEntry(w http.ResponseWriter, r *http.Request) {
	entry, err := s.rooms.GetStateEntry(r.Context(), r.PathValue("room"), r.URL.Query().Get("key"))
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, entry)
}

// handleGetRecentMessages 返回跨房间的近期全局消息流，供控制台总览视图展示。
func (s *Server) handleGetRecentMessages(w http.ResponseWriter, r *http.Request) {
	limit, err := parsePositiveIntQuery(r, "limit", 50)
	if err != nil {
		writeErr(w, err)
		return
	}
	resp, err := s.rooms.RecentFeed(r.Context(), limit)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

// handleEvents 建立 SSE（text/event-stream）实时订阅，按需过滤单房间并持续推送消息、状态同步与心跳注释。
func (s *Server) handleEvents(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	var roomFilter room.RoomName
	if rawRoom := strings.TrimSpace(r.URL.Query().Get("room")); rawRoom != "" {
		parsed, err := room.ParseRoomName(rawRoom)
		if err != nil {
			writeErr(w, err)
			return
		}
		roomFilter = parsed
	}

	mobileSess, isMobile := mobileSessionFromContext(r.Context())
	var revokeCh <-chan struct{}
	if isMobile {
		if s.mobiles == nil {
			writeErr(w, mobile.ErrUnauthorized)
			return
		}
		var active bool
		revokeCh, active = s.mobiles.WatchSession(mobileSess.ID)
		if !active {
			writeErr(w, mobile.ErrUnauthorized)
			return
		}
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	flusher.Flush()

	sub, cancel := s.rooms.SubscribeTail(roomFilter)
	defer cancel()

	keepalive := time.NewTicker(20 * time.Second)
	defer keepalive.Stop()

	checkMobileActive := func() bool {
		nextCh, active := s.mobiles.WatchSession(mobileSess.ID)
		if !active {
			return false
		}
		revokeCh = nextCh
		return true
	}

	for {
		select {
		case ev := <-sub.Ch:
			switch {
			case ev.Message != nil:
				raw, err := json.Marshal(ev.Message)
				if err != nil {
					continue
				}
				_, _ = fmt.Fprintf(w, "data: %s\n\n", raw)
				flusher.Flush()
			case ev.Sync != nil:
				raw, err := json.Marshal(ev.Sync)
				if err != nil {
					continue
				}
				_, _ = fmt.Fprintf(w, "event: sync\ndata: %s\n\n", raw)
				flusher.Flush()
			}
		case <-keepalive.C:
			if isMobile && !checkMobileActive() {
				return
			}
			_, _ = fmt.Fprint(w, ": ping\n\n")
			flusher.Flush()
		case <-revokeCh:
			if !checkMobileActive() {
				return
			}
		case <-r.Context().Done():
			return
		case <-s.shutdown:
			return
		}
	}
}
