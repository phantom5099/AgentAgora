package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/agentagora/agentagora/internal/broker"
	"github.com/agentagora/agentagora/internal/config"
	"github.com/agentagora/agentagora/internal/mcpserver"
	"github.com/agentagora/agentagora/internal/model"
	"github.com/agentagora/agentagora/internal/store"
)

// Server runs the local loopback HTTP API, SSE event stream, and Streamable HTTP MCP endpoint.
type Server struct {
	broker   *broker.Broker
	dataDir  string
	host     string
	port     int
	httpSrv  *http.Server
	mcpInst  *mcpserver.Instance
	shutdown chan struct{}
}

func NewServer(b *broker.Broker, dataDir, host string, port int) *Server {
	if host == "" {
		host = config.DefaultHost
	}
	if port <= 0 {
		port = config.DefaultPort
	}
	s := &Server{
		broker:   b,
		dataDir:  dataDir,
		host:     host,
		port:     port,
		mcpInst:  mcpserver.New(b),
		shutdown: make(chan struct{}),
	}
	s.httpSrv = &http.Server{
		Handler:           s.routes(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	return s
}

func (s *Server) ShutdownCh() <-chan struct{} { return s.shutdown }

// ListenAndServe binds strictly on loopback (127.0.0.1), writes daemon.json, and serves requests.
func (s *Server) ListenAndServe(ctx context.Context) error {
	addr := fmt.Sprintf("%s:%d", s.host, s.port)
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("listen %s: %w", addr, err)
	}
	actualPort := ln.Addr().(*net.TCPAddr).Port
	s.port = actualPort

	pid := os.Getpid()
	info := config.DaemonInfo{
		PID:       pid,
		Host:      s.host,
		Port:      actualPort,
		StartedAt: s.broker.StartedAt(),
		Version:   config.Version,
	}
	if err := config.WriteDaemonInfo(s.dataDir, info); err != nil {
		_ = ln.Close()
		return err
	}
	defer config.RemoveDaemonInfo(s.dataDir, pid)

	errCh := make(chan error, 1)
	go func() {
		log.Printf("agentagora daemon listening on http://%s:%d (mcp: /mcp, data: %s)", s.host, actualPort, s.dataDir)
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

	shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = s.httpSrv.Shutdown(shutCtx)
	return nil
}

// Handler returns the HTTP handler (useful for httptest.NewServer).
func (s *Server) Handler() http.Handler {
	return s.httpSrv.Handler
}

func (s *Server) routes() http.Handler {
	mux := http.NewServeMux()

	// Streamable HTTP MCP endpoint (stateful so each connected client gets its own Mcp-Session-Id).
	mcpHandler := mcp.NewStreamableHTTPHandler(func(r *http.Request) *mcp.Server {
		return s.mcpInst.Server
	}, &mcp.StreamableHTTPOptions{
		SessionTimeout: 60 * time.Minute,
	})
	mux.Handle("/mcp", mcpHandler)

	// Local JSON API
	mux.HandleFunc("GET /api/v1/health", s.handleHealth)
	mux.HandleFunc("GET /api/v1/status", s.handleStatus)
	mux.HandleFunc("GET /api/v1/drivers", s.handleDrivers)
	mux.HandleFunc("POST /api/v1/env/sync", s.handleSyncEnv)
	mux.HandleFunc("POST /api/v1/shutdown", s.handleShutdown)
	mux.HandleFunc("POST /api/v1/rooms/list", s.handleListRooms)
	mux.HandleFunc("POST /api/v1/rooms/join", s.handleJoinRoom)
	mux.HandleFunc("POST /api/v1/rooms/leave", s.handleLeaveRoom)
	mux.HandleFunc("POST /api/v1/rooms/who", s.handleWho)
	mux.HandleFunc("POST /api/v1/rooms/post", s.handlePostMessage)
	mux.HandleFunc("POST /api/v1/rooms/read", s.handleReadMessages)
	mux.HandleFunc("POST /api/v1/rooms/wait", s.handleWait)
	mux.HandleFunc("POST /api/v1/rooms/state", s.handleState)
	mux.HandleFunc("POST /api/v1/rooms/claim", s.handleFileClaim)
	mux.HandleFunc("POST /api/v1/rooms/summon", s.handleSummon)
	mux.HandleFunc("POST /api/v1/rooms/resume", s.handleResumeRoom)
	mux.HandleFunc("POST /api/v1/sessions/disconnect", s.handleDisconnectSession)
	mux.HandleFunc("GET /api/v1/events", s.handleEvents)

	return mux
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, err error) {
	status := http.StatusInternalServerError
	switch {
	case errors.Is(err, store.ErrInvalidArgument):
		status = http.StatusBadRequest
	case errors.Is(err, store.ErrRoomNotFound), errors.Is(err, store.ErrMemberNotFound):
		status = http.StatusNotFound
	case errors.Is(err, store.ErrHandleInUse), errors.Is(err, store.ErrVersionConflict):
		status = http.StatusConflict
	case errors.Is(err, context.Canceled):
		status = 499
	}
	writeJSON(w, status, apiError{Error: err.Error()})
}

func decodeJSON(r *http.Request, dst any) error {
	if r.Body == nil {
		return nil
	}
	defer r.Body.Close()
	dec := json.NewDecoder(r.Body)
	if err := dec.Decode(dst); err != nil && !errors.Is(err, context.Canceled) {
		if err.Error() == "EOF" {
			return nil
		}
		return fmt.Errorf("%w: invalid JSON: %v", store.ErrInvalidArgument, err)
	}
	return nil
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":      true,
		"version": config.Version,
		"pid":     os.Getpid(),
	})
}

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	list, err := s.broker.ListRooms(r.Context(), model.ListRoomsRequest{IncludeEmpty: true})
	if err != nil {
		writeErr(w, err)
		return
	}
	online := 0
	for _, rm := range list.Rooms {
		online += rm.OnlineCount
	}
	writeJSON(w, http.StatusOK, model.StatusResponse{
		Version:     config.Version,
		PID:         os.Getpid(),
		StartedAt:   s.broker.StartedAt(),
		DataDir:     s.dataDir,
		RoomCount:   len(list.Rooms),
		OnlineCount: online,
		Rooms:       list.Rooms,
	})
}

func (s *Server) handleShutdown(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"stopping": true})
	select {
	case <-s.shutdown:
	default:
		close(s.shutdown)
	}
}

func (s *Server) handleListRooms(w http.ResponseWriter, r *http.Request) {
	var req model.ListRoomsRequest
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	resp, err := s.broker.ListRooms(r.Context(), req)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleJoinRoom(w http.ResponseWriter, r *http.Request) {
	var req model.JoinRoomRequest
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	resp, err := s.broker.JoinRoom(r.Context(), req)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleLeaveRoom(w http.ResponseWriter, r *http.Request) {
	var req model.LeaveRoomRequest
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	resp, err := s.broker.LeaveRoom(r.Context(), req)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleWho(w http.ResponseWriter, r *http.Request) {
	var req model.WhoRequest
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	resp, err := s.broker.Who(r.Context(), req)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handlePostMessage(w http.ResponseWriter, r *http.Request) {
	var req model.PostMessageRequest
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	resp, err := s.broker.PostMessage(r.Context(), req)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleReadMessages(w http.ResponseWriter, r *http.Request) {
	var req model.ReadMessagesRequest
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	resp, err := s.broker.ReadMessages(r.Context(), req)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleWait(w http.ResponseWriter, r *http.Request) {
	var req model.WaitRequest
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	resp, err := s.broker.Wait(r.Context(), req)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleState(w http.ResponseWriter, r *http.Request) {
	var req model.StateRequest
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	resp, err := s.broker.State(r.Context(), req)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleFileClaim(w http.ResponseWriter, r *http.Request) {
	var req model.FileClaimRequest
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	resp, err := s.broker.FileClaim(r.Context(), req)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleResumeRoom(w http.ResponseWriter, r *http.Request) {
	var req model.ResumeRoomRequest
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	resp, err := s.broker.ResumeRoom(r.Context(), req)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleDrivers(w http.ResponseWriter, r *http.Request) {
	resp, err := s.broker.ListDrivers(r.Context())
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleSyncEnv(w http.ResponseWriter, r *http.Request) {
	var req model.SyncEnvRequest
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	s.broker.SyncEnv(req.Env)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleSummon(w http.ResponseWriter, r *http.Request) {
	var req model.SummonRequest
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	resp, err := s.broker.Summon(r.Context(), req)
	if err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleDisconnectSession(w http.ResponseWriter, r *http.Request) {
	var req model.DisconnectSessionRequest
	if err := decodeJSON(r, &req); err != nil {
		writeErr(w, err)
		return
	}
	if err := s.broker.DisconnectSession(r.Context(), req.SessionID); err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleEvents(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "streaming unsupported", http.StatusInternalServerError)
		return
	}
	room := strings.TrimPrefix(strings.TrimSpace(r.URL.Query().Get("room")), "#")
	if room != "" {
		norm, err := config.NormalizeRoom(room)
		if err != nil {
			writeErr(w, fmt.Errorf("%w: %v", store.ErrInvalidArgument, err))
			return
		}
		room = norm
	}

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	flusher.Flush()

	sub, cancel := s.broker.SubscribeTail(room)
	defer cancel()

	keepalive := time.NewTicker(20 * time.Second)
	defer keepalive.Stop()

	for {
		select {
		case msg := <-sub.Ch:
			raw, err := json.Marshal(msg)
			if err != nil {
				continue
			}
			_, _ = fmt.Fprintf(w, "data: %s\n\n", raw)
			flusher.Flush()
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
