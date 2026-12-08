// Package httpapi serves the local loopback HTTP/JSON API, SSE room stream,
// and loopback client with transparent daemon auto-start and self-healing reconnect.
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

const maxRequestBodyBytes = 4 << 20

// StatusResponse reports daemon health and active room counts.
type StatusResponse struct {
	Version     string         `json:"version"`
	PID         int            `json:"pid"`
	StartedAt   time.Time      `json:"started_at"`
	DataDir     string         `json:"data_dir"`
	RoomCount   int            `json:"room_count"`
	OnlineCount int            `json:"online_count"`
	Rooms       []room.Summary `json:"rooms"`
}

// DisconnectSessionRequest marks all memberships of a closed MCP session offline.
type DisconnectSessionRequest struct {
	SessionID string `json:"session_id"`
}

// Options configures optional server mounts (Streamable HTTP MCP and future embedded Web UI).
type Options struct {
	DataDir    string
	Host       string
	Port       int
	MCPHandler http.Handler
	UIFS       fs.FS
}

// Server exposes loopback HTTP/JSON endpoints, SSE room events, and optional MCP/UI mounts.
type Server struct {
	rooms        *room.Service
	harnesses    *harness.Service
	opts         Options
	httpSrv      *http.Server
	shutdown     chan struct{}
	shutdownOnce sync.Once
}

// NewServer constructs a concrete loopback HTTP server.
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

func (s *Server) Handler() http.Handler { return s.httpSrv.Handler }

// ListenAndServe binds on loopback, writes daemon.json, and serves until ctx or /api/v1/shutdown fires.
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

	// Disable Keep-Alive before canceling BaseContext so completing handlers (such as Wait/SSE)
	// send Connection: close and exit c.serve instead of looping back into readRequest during Shutdown.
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

func (s *Server) routes() http.Handler {
	mux := http.NewServeMux()

	if s.opts.MCPHandler != nil {
		mux.Handle("/mcp", s.opts.MCPHandler)
	}

	// System & Harness endpoints
	mux.HandleFunc("GET /api/v1/health", s.handleHealth)
	mux.HandleFunc("GET /api/v1/status", s.handleStatus)
	mux.HandleFunc("POST /api/v1/shutdown", s.handleShutdown)
	if s.harnesses != nil {
		mux.HandleFunc("GET /api/v1/drivers", s.handleDrivers)
		mux.HandleFunc("POST /api/v1/env/sync", s.handleSyncEnv)
		mux.HandleFunc("POST /api/v1/rooms/summon", handlePost(s.harnesses.Summon))
	}

	// Read-only REST GET endpoints (ready for browser/Web UI Room Inspector)
	mux.HandleFunc("GET /api/v1/rooms", s.handleGetRooms)
	mux.HandleFunc("GET /api/v1/rooms/{room}", s.handleGetRoomDetail)
	mux.HandleFunc("GET /api/v1/messages", s.handleGetRecentMessages)
	mux.HandleFunc("GET /api/v1/events", s.handleEvents)

	// RPC-style JSON endpoints consumed by CLI and MCP loopback Client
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

type apiError struct {
	Error string `json:"error"`
}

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

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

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

func (s *Server) handleHealth(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"version": paths.Version,
		"pid":     os.Getpid(),
	})
}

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

func (s *Server) handleDrivers(w http.ResponseWriter, r *http.Request) {
	resp, err := s.harnesses.ListDrivers(r.Context())
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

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

// RoomDetailView enriches room.DetailResponse with live in-memory L3 wake status at the HTTP edge.
type RoomDetailView struct {
	room.DetailResponse
	ActiveWakes []harness.ActiveWake `json:"active_wakes"`
}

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
