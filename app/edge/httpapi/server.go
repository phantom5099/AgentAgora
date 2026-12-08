// Package httpapi 提供本地回环 HTTP/JSON API、SSE 实时房间事件流，以及支持透明守护自启与断线自愈的回环客户端。
// 独占设计秘密：本地回环路由与跨源保护、统一请求体限流与哨兵错误状态码映射、以及房间详情与活跃 L3 唤醒的边缘聚合。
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
	"github.com/phantom5099/AgentAgora/app/domain/room"
	"github.com/phantom5099/AgentAgora/app/platform/paths"
)

// maxRequestBodyBytes 限制单个 HTTP JSON 请求体的最大字节数（4 MiB），防止恶意或异常大包耗尽内存。
const maxRequestBodyBytes = 4 << 20

// StatusResponse 汇报本地守护进程运行健康状态与活跃房间统计。
type StatusResponse struct {
	// Version 为守护进程版本号。
	Version string `json:"version"`
	// PID 为守护进程操作系统 PID。
	PID int `json:"pid"`
	// StartedAt 为守护进程启动时间。
	StartedAt time.Time `json:"started_at"`
	// DataDir 为当前使用的数据目录路径。
	DataDir string `json:"data_dir"`
	// RoomCount 为开放房间总数。
	RoomCount int `json:"room_count"`
	// OnlineCount 为跨房间在线成员总数。
	OnlineCount int `json:"online_count"`
	// Rooms 为各开放房间摘要列表。
	Rooms []room.Summary `json:"rooms"`
}

// DisconnectSessionRequest 请求将指定已断开 MCP 会话关联的全部成员标记为离线。
type DisconnectSessionRequest struct {
	// SessionID 为待注销的 MCP 会话标识符。
	SessionID string `json:"session_id"`
}

// Options 配置本地 HTTP 服务的绑定参数及可选挂载点（Streamable HTTP MCP 与内嵌 Web 控制台）。
type Options struct {
	// DataDir 为本地数据目录，非空时启动写入并退出清理 daemon.json。
	DataDir string
	// Host 为绑定主机地址，留空回落至 127.0.0.1。
	Host string
	// Port 为监听 TCP 端口，0 表示由内核分配临时端口，负数回落至默认端口。
	Port int
	// MCPHandler 为可选的 Streamable HTTP MCP 处理器（挂载于 /mcp）。
	MCPHandler http.Handler
	// UIFS 为可选的内嵌前端静态资源文件系统（挂载于 /）。
	UIFS fs.FS
}

// Server 承载本地回环 HTTP/JSON 路由、SSE 房间事件推送以及可选的 MCP 与 Web UI 挂载点。
type Server struct {
	// rooms 为房间核心领域服务。
	rooms *room.Service
	// harnesses 为驱动与唤醒领域服务（允许为空以支持纯房间测试）。
	harnesses *harness.Service
	// opts 为服务端启动与挂载配置。
	opts Options
	// httpSrv 为底层标准库 HTTP 服务实例。
	httpSrv *http.Server
	// shutdown 为内部优雅停机通知通道，关闭后唤醒主循环与在途 SSE。
	shutdown chan struct{}
	// shutdownOnce 保证 shutdown 通道仅关闭一次。
	shutdownOnce sync.Once
}

// NewServer 构造并初始化本地回环 HTTP 服务端实例（含请求头超时与空闲连接超时防护）。
func NewServer(rooms *room.Service, harnesses *harness.Service, opts Options) *Server {
	if opts.Host == "" {
		opts.Host = paths.DefaultHost
	}
	if opts.Port < 0 {
		opts.Port = paths.DefaultPort
	}
	s := &Server{
		rooms:     rooms,
		harnesses: harnesses,
		opts:      opts,
		shutdown:  make(chan struct{}),
	}
	s.httpSrv = &http.Server{
		Handler:           s.routes(),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
	}
	return s
}

// Handler 返回已装配跨源保护中间件的根 HTTP 路由处理器（供集成测试直接挂载）。
func (s *Server) Handler() http.Handler { return s.httpSrv.Handler }

// ListenAndServe 监听回环端口、原子写入 daemon.json 并持续提供服务，直至 ctx 取消或收到停机请求。
func (s *Server) ListenAndServe(ctx context.Context) error {
	addr := fmt.Sprintf("%s:%d", s.opts.Host, s.opts.Port)
	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", addr)
	if err != nil {
		return fmt.Errorf("listen %s: %w", addr, err)
	}
	if tcpAddr, ok := ln.Addr().(*net.TCPAddr); ok {
		s.opts.Port = tcpAddr.Port
	}
	actualPort := s.opts.Port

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
			return err
		}
		defer paths.RemoveDaemonInfo(s.opts.DataDir, pid)
	}

	srvCtx, cancelSrv := context.WithCancel(ctx)
	defer cancelSrv()
	s.httpSrv.BaseContext = func(net.Listener) context.Context { return srvCtx }

	errCh := make(chan error, 1)
	go func() {
		log.Printf("agentagora v%s listening on http://%s:%d (mcp: /mcp, data: %s)",
			paths.Version, s.opts.Host, actualPort, s.opts.DataDir)
		if err := s.httpSrv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
		close(errCh)
	}()

	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
	case <-s.shutdown:
	}

	// 先禁用 Keep-Alive 再取消 BaseContext，促使在途 Wait/SSE 处理器返回 Connection: close 并立即退出连接循环。
	s.httpSrv.SetKeepAlivesEnabled(false)
	cancelSrv()
	shutCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := s.httpSrv.Shutdown(shutCtx); err != nil && !errors.Is(err, context.Canceled) {
		log.Printf("daemon HTTP shutdown: %v", err)
		_ = s.httpSrv.Close()
	}
	return nil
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
	if s.harnesses != nil {
		mux.HandleFunc("GET /api/v1/drivers", s.handleDrivers)
		mux.HandleFunc("POST /api/v1/env/sync", s.handleSyncEnv)
		mux.HandleFunc("POST /api/v1/rooms/summon", handlePost(s.harnesses.Summon))
	}

	// 只读 REST GET 接口（供浏览器与 Web 控制台消费）
	mux.HandleFunc("GET /api/v1/rooms", s.handleGetRooms)
	mux.HandleFunc("GET /api/v1/rooms/{room}", s.handleGetRoomDetail)
	mux.HandleFunc("GET /api/v1/messages", s.handleGetRecentMessages)
	mux.HandleFunc("GET /api/v1/events", s.handleEvents)

	// RPC 风格 JSON 接口（供 CLI 与 MCP 回环客户端调用）
	mux.HandleFunc("POST /api/v1/rooms/list", handlePost(s.rooms.List))
	mux.HandleFunc("POST /api/v1/rooms/join", handlePost(s.rooms.Join))
	mux.HandleFunc("POST /api/v1/rooms/leave", handlePost(s.rooms.Leave))
	mux.HandleFunc("POST /api/v1/rooms/close", handlePost(s.rooms.Close))
	mux.HandleFunc("POST /api/v1/rooms/close-inactive", handlePost(s.rooms.CloseInactive))
	mux.HandleFunc("POST /api/v1/rooms/who", handlePost(s.rooms.Who))
	mux.HandleFunc("POST /api/v1/rooms/detail", handlePost(s.rooms.Detail))
	mux.HandleFunc("POST /api/v1/rooms/post", handlePost(s.rooms.Post))
	mux.HandleFunc("POST /api/v1/rooms/read", handlePost(s.rooms.Read))
	mux.HandleFunc("POST /api/v1/rooms/wait", handlePost(s.rooms.Wait))
	mux.HandleFunc("POST /api/v1/rooms/state", handlePost(s.rooms.State))
	mux.HandleFunc("POST /api/v1/rooms/resume", handlePost(s.rooms.Resume))
	mux.HandleFunc("POST /api/v1/sessions/disconnect", s.handleDisconnectSession)

	if s.opts.UIFS != nil {
		mux.Handle("/", http.FileServerFS(s.opts.UIFS))
	} else {
		mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			_, _ = io.WriteString(w, "AgentAgora 守护进程运行中（Web 前端尚未构建至 web/dist）。\n")
		})
	}
	return http.NewCrossOriginProtection().Handler(mux)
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
	if err := json.NewDecoder(r.Body).Decode(dst); err != nil {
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
	case errors.Is(err, room.ErrInvalidArgument), errors.Is(err, harness.ErrInvalidArgument):
		status = http.StatusBadRequest
	case errors.Is(err, room.ErrRoomNotFound), errors.Is(err, room.ErrMemberNotFound):
		status = http.StatusNotFound
	case errors.Is(err, room.ErrHandleInUse), errors.Is(err, room.ErrVersionConflict), errors.Is(err, room.ErrRoomPaused):
		status = http.StatusConflict
	case errors.Is(err, harness.ErrDriverUnavailable):
		status = http.StatusServiceUnavailable
	case errors.Is(err, context.DeadlineExceeded):
		status = http.StatusGatewayTimeout
	case errors.Is(err, context.Canceled):
		status = 499
	}
	writeJSON(w, status, apiError{Error: err.Error()})
}

// handleHealth 响应本地守护进程存活探活请求，返回版本号与当前进程 PID。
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
		Version:     paths.Version,
		PID:         os.Getpid(),
		StartedAt:   s.rooms.StartedAt(),
		DataDir:     s.opts.DataDir,
		RoomCount:   len(list.Rooms),
		OnlineCount: online,
		Rooms:       list.Rooms,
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
	var req DisconnectSessionRequest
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

// RoomDetailView 在 HTTP 边缘层将房间详情快照与内存中的活跃 L3 唤醒状态聚合输出。
type RoomDetailView struct {
	// DetailResponse 内嵌房间元信息、成员、黑板与分页消息响应。
	room.DetailResponse
	// ActiveWakes 为当前房间正在进行中的 L3 唤醒状态列表。
	ActiveWakes []harness.ActiveWake `json:"active_wakes"`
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

// handleGetRoomDetail 返回指定房间的完整详情快照，支持按 before_seq 与 limit 向上分页并附带活跃唤醒信息。
func (s *Server) handleGetRoomDetail(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	limit, err := parsePositiveIntQuery(r, "limit", 50)
	if err != nil {
		writeErr(w, err)
		return
	}
	var beforePtr *int64
	if rawBefore := strings.TrimSpace(q.Get("before_seq")); rawBefore != "" {
		n, perr := strconv.ParseInt(rawBefore, 10, 64)
		if perr != nil || n <= 0 {
			writeErr(w, fmt.Errorf("%w: invalid before_seq %q", room.ErrInvalidArgument, rawBefore))
			return
		}
		beforePtr = &n
	}
	resp, err := s.rooms.Detail(r.Context(), room.DetailRequest{
		Room:         r.PathValue("room"),
		BeforeSeq:    beforePtr,
		HistoryLimit: limit,
	})
	if err != nil {
		writeErr(w, err)
		return
	}
	activeWakes := []harness.ActiveWake{}
	if s.harnesses != nil {
		activeWakes = s.harnesses.ActiveWakes(resp.Room.Name)
	}
	writeJSON(w, http.StatusOK, RoomDetailView{
		DetailResponse: resp,
		ActiveWakes:    activeWakes,
	})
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

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	flusher.Flush()

	sub, cancel := s.rooms.SubscribeTail(roomFilter)
	defer cancel()

	keepalive := time.NewTicker(20 * time.Second)
	defer keepalive.Stop()

	for {
		select {
		case ev := <-sub.Ch:
			switch e := ev.(type) {
			case room.MessageEvent:
				raw, err := json.Marshal(e.Message)
				if err != nil {
					continue
				}
				_, _ = fmt.Fprintf(w, "data: %s\n\n", raw)
				flusher.Flush()
			case room.SyncEvent:
				raw, err := json.Marshal(e.Notice)
				if err != nil {
					continue
				}
				_, _ = fmt.Fprintf(w, "event: sync\ndata: %s\n\n", raw)
				flusher.Flush()
			}
		case <-keepalive.C:
			_, _ = fmt.Fprint(w, ": ping\n\n")
			flusher.Flush()
		case <-r.Context().Done():
			return
		case <-s.shutdown:
			return
		}
	}
}
