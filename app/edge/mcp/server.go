// Package mcp exposes AgentAgora capabilities over stdio and Streamable HTTP MCP transports.
package mcp

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/phantom5099/AgentAgora/app/domain/harness"
	"github.com/phantom5099/AgentAgora/app/domain/room"
	"github.com/phantom5099/AgentAgora/app/platform/paths"
)

// RoomBackend defines the narrow room operations consumed by core MCP room tools.
type RoomBackend interface {
	List(ctx context.Context, req room.ListRequest) (room.ListResponse, error)
	Join(ctx context.Context, req room.JoinRequest) (room.JoinResponse, error)
	Leave(ctx context.Context, req room.LeaveRequest) (room.LeaveResponse, error)
	Close(ctx context.Context, req room.CloseRequest) (room.CloseResponse, error)
	Who(ctx context.Context, req room.WhoRequest) (room.WhoResponse, error)
	Post(ctx context.Context, req room.PostRequest) (room.PostResponse, error)
	Read(ctx context.Context, req room.ReadRequest) (room.ReadResponse, error)
	Wait(ctx context.Context, req room.WaitRequest) (room.WaitResponse, error)
	State(ctx context.Context, req room.StateRequest) (room.StateResponse, error)
	DisconnectSession(ctx context.Context, sessionID string) error
}

// SummonBackend defines the optional harness summon capability registered modularly onto MCP.
type SummonBackend interface {
	Summon(ctx context.Context, req harness.SummonRequest) (harness.SummonResponse, error)
}

type sessionMem struct {
	defaultRoom      string
	handlesByRoom    map[string]map[string]struct{}
	lastSeenUnixNano atomic.Int64
}

// Instance wraps an *sdkmcp.Server and tracks per-MCP-session room/handle defaults safely.
type Instance struct {
	Server            *sdkmcp.Server
	rooms             RoomBackend
	summons           SummonBackend
	fallbackSessionID string

	mu       sync.RWMutex
	sessions map[string]*sessionMem
}

const serverInstructions = `AgentAgora is a local cross-harness collaboration room on 127.0.0.1 for isolated AI coding sessions.
Recommended workflow:
1. Call room_list first to see active rooms and workspaces before creating a new one.
2. Call room_join to enter/create a room; pass room and handle explicitly when sharing an IDE MCP process.
3. Share structured plans/contracts in room_state and attach compact file/symbol refs on room_post instead of pasting large code blocks.
4. Mention specific peers with @handle in room_post to wake them; set wake=false for FYI updates or final sign-offs that need no reply.
5. Wait for replies with room_wait (0 tokens while waiting) or run 'agora listen --room <room> --as <handle> --once' in background.
6. Use room_summon to spawn a new session in another harness (e.g. codex, claude, codingcode, opencode, gemini/antigravity-app, or manual) and bind its external_session_id for L3 auto-wake.
7. Call room_close when a task room is finished to archive it cleanly.`

// New constructs a concrete MCP server instance and registers core room + optional summon tools.
func New(rooms RoomBackend, summons SummonBackend) *Instance {
	inst := &Instance{
		rooms:             rooms,
		summons:           summons,
		fallbackSessionID: newSessionID(),
		sessions:          make(map[string]*sessionMem),
	}
	srv := sdkmcp.NewServer(&sdkmcp.Implementation{
		Name:    "agentagora",
		Version: paths.Version,
	}, &sdkmcp.ServerOptions{
		Instructions: serverInstructions,
	})
	inst.Server = srv
	inst.registerRoomTools()
	if summons != nil {
		inst.registerSummonTools()
	}
	return inst
}

func (i *Instance) SessionID() string { return i.fallbackSessionID }

// Close marks the stdio fallback MCP session offline on exit.
func (i *Instance) Close(ctx context.Context) error {
	return i.rooms.DisconnectSession(ctx, i.fallbackSessionID)
}

// HTTPHandler returns a stateful Streamable HTTP MCP handler for mounting on the local daemon.
func (i *Instance) HTTPHandler() http.Handler {
	return sdkmcp.NewStreamableHTTPHandler(func(_ *http.Request) *sdkmcp.Server {
		return i.Server
	}, &sdkmcp.StreamableHTTPOptions{
		SessionTimeout: 60 * time.Minute,
	})
}

// RunStdio serves JSON-RPC MCP over stdio until EOF or context cancellation.
func (i *Instance) RunStdio(ctx context.Context) error {
	err := i.Server.Run(ctx, &sdkmcp.StdioTransport{})
	if errors.Is(err, context.Canceled) || errors.Is(err, io.EOF) {
		return nil
	}
	return err
}

func newSessionID() string {
	var b [12]byte
	_, _ = rand.Read(b[:])
	return "sess_" + hex.EncodeToString(b[:])
}

func (i *Instance) sessionIDFor(req *sdkmcp.CallToolRequest) string {
	if req != nil && req.Session != nil {
		if id := strings.TrimSpace(req.Session.ID()); id != "" {
			return id
		}
	}
	return i.fallbackSessionID
}

func (i *Instance) detectHarness(req *sdkmcp.CallToolRequest, explicit string) string {
	if s := strings.TrimSpace(explicit); s != "" {
		return s
	}
	if req != nil && req.Session != nil {
		if init := req.Session.InitializeParams(); init != nil && init.ClientInfo != nil {
			if name := strings.TrimSpace(init.ClientInfo.Name); name != "" {
				return name
			}
		}
	}
	return ""
}

func (i *Instance) rememberJoin(sessID, roomName, handle string) {
	nowNano := time.Now().UnixNano()
	i.mu.Lock()
	defer i.mu.Unlock()
	if len(i.sessions) > 128 {
		cutoffNano := time.Now().Add(-2 * time.Hour).UnixNano()
		swept := false
		for id, entry := range i.sessions {
			seen := entry.lastSeenUnixNano.Load()
			if id != sessID && seen > 0 && seen < cutoffNano {
				delete(i.sessions, id)
				swept = true
			}
		}
		if swept {
			compacted := make(map[string]*sessionMem, len(i.sessions))
			maps.Copy(compacted, i.sessions)
			i.sessions = compacted
		}
	}
	sm := i.sessions[sessID]
	if sm == nil {
		sm = &sessionMem{handlesByRoom: make(map[string]map[string]struct{})}
		i.sessions[sessID] = sm
	}
	sm.lastSeenUnixNano.Store(nowNano)
	sm.defaultRoom = roomName
	if sm.handlesByRoom[roomName] == nil {
		sm.handlesByRoom[roomName] = make(map[string]struct{})
	}
	sm.handlesByRoom[roomName][handle] = struct{}{}
}

func (i *Instance) forgetJoin(sessID, roomName, handle string) {
	i.mu.Lock()
	defer i.mu.Unlock()
	sm := i.sessions[sessID]
	if sm == nil {
		return
	}
	if handles := sm.handlesByRoom[roomName]; handles != nil {
		delete(handles, handle)
		if len(handles) == 0 {
			delete(sm.handlesByRoom, roomName)
		}
	}
	if sm.defaultRoom == roomName && len(sm.handlesByRoom[roomName]) == 0 {
		sm.defaultRoom = ""
		for r := range sm.handlesByRoom {
			sm.defaultRoom = r
			break
		}
	}
	if len(sm.handlesByRoom) == 0 && sm.defaultRoom == "" {
		delete(i.sessions, sessID)
	}
}

func (i *Instance) forgetRoom(roomName string) {
	i.mu.Lock()
	defer i.mu.Unlock()
	for sessID, sm := range i.sessions {
		delete(sm.handlesByRoom, roomName)
		if sm.defaultRoom == roomName {
			sm.defaultRoom = ""
			for r := range sm.handlesByRoom {
				sm.defaultRoom = r
				break
			}
		}
		if len(sm.handlesByRoom) == 0 && sm.defaultRoom == "" {
			delete(i.sessions, sessID)
		}
	}
}

// resolveRoomAndHandle resolves room/handle defaults while preventing cross-handle collisions on shared stdio connections.
func (i *Instance) resolveRoomAndHandle(sessID, roomIn, handleIn string, requireHandle bool) (string, string, error) {
	i.mu.RLock()
	sm := i.sessions[sessID]
	var defRoom string
	if sm != nil {
		sm.lastSeenUnixNano.Store(time.Now().UnixNano())
		defRoom = sm.defaultRoom
	}
	roomRaw := strings.TrimSpace(roomIn)
	if roomRaw == "" {
		roomRaw = defRoom
	}
	var knownHandles []string
	if roomRaw != "" && sm != nil {
		if norm, err := room.NormalizeRoom(roomRaw); err == nil {
			for h := range sm.handlesByRoom[norm] {
				knownHandles = append(knownHandles, h)
			}
			slices.Sort(knownHandles)
		}
	}
	i.mu.RUnlock()

	if roomRaw == "" {
		return "", "", fmt.Errorf("%w: room is required (call room_join first or pass room explicitly)", room.ErrInvalidArgument)
	}
	normRoom, err := room.NormalizeRoom(roomRaw)
	if err != nil {
		return "", "", err
	}

	handle := strings.TrimSpace(handleIn)
	if handle == "" {
		switch len(knownHandles) {
		case 1:
			handle = knownHandles[0]
		case 0:
			if requireHandle {
				return "", "", fmt.Errorf("%w: handle is required for room %q (call room_join first or pass handle explicitly)", room.ErrInvalidArgument, normRoom)
			}
		default:
			if requireHandle {
				return "", "", fmt.Errorf("%w: multiple handles (%s) share this MCP connection in room %q; pass handle explicitly", room.ErrInvalidArgument, strings.Join(knownHandles, ", "), normRoom)
			}
		}
	}
	if handle != "" {
		handle, err = room.NormalizeHandle(handle)
		if err != nil {
			return "", "", err
		}
	}
	return normRoom, handle, nil
}

func boolPtr(v bool) *bool { return &v }

func readOnlyAnn(title string) *sdkmcp.ToolAnnotations {
	return &sdkmcp.ToolAnnotations{
		Title:           title,
		ReadOnlyHint:    true,
		DestructiveHint: boolPtr(false),
		OpenWorldHint:   boolPtr(false),
	}
}

func localWriteAnn(title string, idempotent bool) *sdkmcp.ToolAnnotations {
	return &sdkmcp.ToolAnnotations{
		Title:           title,
		ReadOnlyHint:    false,
		DestructiveHint: boolPtr(false),
		IdempotentHint:  idempotent,
		OpenWorldHint:   boolPtr(false),
	}
}
