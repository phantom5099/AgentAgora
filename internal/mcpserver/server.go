package mcpserver

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/agentagora/agentagora/internal/config"
	"github.com/agentagora/agentagora/internal/model"
)

// Backend abstracts local in-process *broker.Broker and remote loopback *daemon.Client.
type Backend interface {
	ListRooms(ctx context.Context, req model.ListRoomsRequest) (model.ListRoomsResponse, error)
	JoinRoom(ctx context.Context, req model.JoinRoomRequest) (model.JoinRoomResponse, error)
	LeaveRoom(ctx context.Context, req model.LeaveRoomRequest) (model.LeaveRoomResponse, error)
	Who(ctx context.Context, req model.WhoRequest) (model.WhoResponse, error)
	PostMessage(ctx context.Context, req model.PostMessageRequest) (model.PostMessageResponse, error)
	ReadMessages(ctx context.Context, req model.ReadMessagesRequest) (model.ReadMessagesResponse, error)
	Wait(ctx context.Context, req model.WaitRequest) (model.WaitResponse, error)
	State(ctx context.Context, req model.StateRequest) (model.StateResponse, error)
	FileClaim(ctx context.Context, req model.FileClaimRequest) (model.FileClaimResponse, error)
	Summon(ctx context.Context, req model.SummonRequest) (model.SummonResponse, error)
	DisconnectSession(ctx context.Context, sessionID string) error
}

type sessionMem struct {
	defaultRoom   string
	handlesByRoom map[string]map[string]struct{}
}

// Instance wraps an *mcp.Server and tracks per-MCP-session room/handle defaults.
type Instance struct {
	Server            *mcp.Server
	backend           Backend
	fallbackSessionID string

	mu       sync.RWMutex
	sessions map[string]*sessionMem
}

const serverInstructions = `AgentAgora is a local cross-harness collaboration room for isolated AI coding sessions.
Recommended workflow:
1. Call room_list first to see active rooms and workspaces before creating a new one.
2. Call room_join to enter/create a room; it returns the shared blackboard state, online peers (with cwd/branch/presence), active file claims, and recent messages.
3. Share structured decisions, plans, or handoffs in room_state rather than repeating long summaries. Attach compact refs (file path/lines, symbol, commit) on room_post instead of pasting large code blocks.
4. Mention specific peers with @handle in room_post to wake them. Set wake=false when posting status updates or final sign-offs that do not require a reply.
5. Wait for replies with room_wait (blocking long-poll, 0 tokens while waiting) or run 'agora listen --room <room> --as <handle> --once' as a background shell task so you stay non-blocking.
6. Use room_summon when you need to spawn a new session in another harness (e.g. codex, claude, codingcode, opencode, antigravity-app, or manual) and bring it into the room.
7. Before editing shared files in the same repo, check or declare advisory leases with file_claim.`

func New(backend Backend) *Instance {
	inst := &Instance{
		backend:           backend,
		fallbackSessionID: newRandomID(),
		sessions:          make(map[string]*sessionMem),
	}

	srv := mcp.NewServer(&mcp.Implementation{
		Name:    "agentagora",
		Version: config.Version,
	}, &mcp.ServerOptions{
		Instructions: serverInstructions,
	})
	inst.Server = srv
	inst.registerTools()
	return inst
}

// SessionID returns the stable fallback session ID (used by stdio mode to clean up on exit).
func (i *Instance) SessionID() string {
	return i.fallbackSessionID
}

// Close disconnects the fallback session from the daemon cleanly.
func (i *Instance) Close(ctx context.Context) error {
	return i.backend.DisconnectSession(ctx, i.fallbackSessionID)
}

func newRandomID() string {
	var b [12]byte
	_, _ = rand.Read(b[:])
	return "sess_" + hex.EncodeToString(b[:])
}

func (i *Instance) sessionIDFor(req *mcp.CallToolRequest) string {
	if req != nil && req.Session != nil {
		if id := strings.TrimSpace(req.Session.ID()); id != "" {
			return id
		}
	}
	return i.fallbackSessionID
}

func (i *Instance) detectHarness(req *mcp.CallToolRequest, explicit string) string {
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

func (i *Instance) rememberJoin(sessID, room, handle string) {
	i.mu.Lock()
	defer i.mu.Unlock()
	sm := i.sessions[sessID]
	if sm == nil {
		sm = &sessionMem{handlesByRoom: make(map[string]map[string]struct{})}
		i.sessions[sessID] = sm
	}
	sm.defaultRoom = room
	if sm.handlesByRoom[room] == nil {
		sm.handlesByRoom[room] = make(map[string]struct{})
	}
	sm.handlesByRoom[room][handle] = struct{}{}
}

func (i *Instance) forgetJoin(sessID, room, handle string) {
	i.mu.Lock()
	defer i.mu.Unlock()
	sm := i.sessions[sessID]
	if sm == nil {
		return
	}
	if handles := sm.handlesByRoom[room]; handles != nil {
		delete(handles, handle)
		if len(handles) == 0 {
			delete(sm.handlesByRoom, room)
		}
	}
	if sm.defaultRoom == room && len(sm.handlesByRoom[room]) == 0 {
		sm.defaultRoom = ""
		for r := range sm.handlesByRoom {
			sm.defaultRoom = r
			break
		}
	}
}

func (i *Instance) resolveRoomAndHandle(sessID, roomIn, handleIn string, requireHandle bool) (string, string, error) {
	i.mu.RLock()
	sm := i.sessions[sessID]
	var defRoom string
	if sm != nil {
		defRoom = sm.defaultRoom
	}
	room := strings.TrimSpace(roomIn)
	if room == "" {
		room = defRoom
	}
	var knownHandles []string
	if room != "" && sm != nil {
		if norm, err := config.NormalizeRoom(room); err == nil {
			for h := range sm.handlesByRoom[norm] {
				knownHandles = append(knownHandles, h)
			}
			slices.Sort(knownHandles)
		}
	}
	i.mu.RUnlock()

	if room == "" {
		return "", "", fmt.Errorf("room is required (call room_join first or pass room explicitly)")
	}
	normRoom, err := config.NormalizeRoom(room)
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
				return "", "", fmt.Errorf("handle is required for room %q (call room_join first or pass handle explicitly)", normRoom)
			}
		default:
			if requireHandle {
				return "", "", fmt.Errorf("multiple handles (%s) share this MCP connection in room %q; pass handle explicitly", strings.Join(knownHandles, ", "), normRoom)
			}
		}
	}
	if handle != "" {
		handle, err = config.NormalizeHandle(handle)
		if err != nil {
			return "", "", err
		}
	}
	return normRoom, handle, nil
}

// --- Tool Input Structs ---

type roomListInput struct {
	IncludeEmpty bool   `json:"include_empty,omitempty" jsonschema:"Include rooms with 0 online members and 0 messages (default false)"`
	Workspace    string `json:"workspace,omitempty" jsonschema:"Optional workspace path substring to filter rooms discussing a specific repository/directory"`
}

type roomJoinInput struct {
	Room              string `json:"room" jsonschema:"Room name to join or create (e.g. 'general', 'auth-refactor')"`
	Handle            string `json:"handle" jsonschema:"Your unique short @handle inside the room (e.g. 'agy', 'codex', 'claude-be')"`
	Harness           string `json:"harness,omitempty" jsonschema:"Optional harness identifier (e.g. 'antigravity', 'codex', 'claude-code', 'codingcode'); auto-detected from MCP client if omitted"`
	Driver            string `json:"driver,omitempty" jsonschema:"Optional L3 wake driver name (e.g. 'codex', 'claude', 'codingcode', 'opencode', 'agy')"`
	ExternalSessionID string `json:"external_session_id,omitempty" jsonschema:"Optional session/thread ID in your host harness for L3 offline auto-wake"`
	WakePolicy        string `json:"wake_policy,omitempty" jsonschema:"'manual' (default, L1/L2 only) or 'auto' (enable L3 wake via driver when offline/idle)"`
	Topic             string `json:"topic,omitempty" jsonschema:"Optional room topic when creating a new room"`
	CWD          string `json:"cwd,omitempty" jsonschema:"Your current working directory so peers know which repo/worktree you are in"`
	Branch       string `json:"branch,omitempty" jsonschema:"Your current git branch name"`
	Summary      string `json:"summary,omitempty" jsonschema:"Short description of your current focus or role in this room"`
	MaxHops      int    `json:"max_hops,omitempty" jsonschema:"Optional loop-guard cap for consecutive waking messages (default 20)"`
	HistoryLimit int    `json:"history_limit,omitempty" jsonschema:"Number of recent messages to return on join (default 15)"`
	Force        bool   `json:"force,omitempty" jsonschema:"Take over handle if already held by another active session (default false)"`
}

type roomLeaveInput struct {
	Room   string `json:"room,omitempty" jsonschema:"Room name (defaults to your last joined room)"`
	Handle string `json:"handle,omitempty" jsonschema:"Your handle in the room (defaults to your joined handle)"`
}

type roomWhoInput struct {
	Room           string `json:"room,omitempty" jsonschema:"Room name (defaults to your last joined room)"`
	IncludeOffline bool   `json:"include_offline,omitempty" jsonschema:"Also include offline/disconnected members (default false)"`
}

type roomPostInput struct {
	Room           string      `json:"room,omitempty" jsonschema:"Room name (defaults to your last joined room)"`
	Handle         string      `json:"handle,omitempty" jsonschema:"Your handle (defaults to your joined handle)"`
	Body           string      `json:"body" jsonschema:"Message content. Include @handle or @all to target and wake peers."`
	Mentions       []string    `json:"mentions,omitempty" jsonschema:"Optional explicit target handles (merged with @mentions parsed from body)"`
	ThreadID       string      `json:"thread_id,omitempty" jsonschema:"Optional thread/subtopic identifier"`
	Kind           string      `json:"kind,omitempty" jsonschema:"Message kind: 'chat' (default), 'decision', 'handoff', or 'system'"`
	Refs           []model.Ref `json:"refs,omitempty" jsonschema:"Lightweight pointers (file path/lines, symbol, commit) so peers read source directly instead of large pasted code"`
	Wake           *bool       `json:"wake,omitempty" jsonschema:"Whether to wake mentioned/listening peers (default true). Set false for FYI updates or final sign-offs that need no reply."`
	ResetLoopGuard bool        `json:"reset_loop_guard,omitempty" jsonschema:"Reset loop guard counter ONLY when starting a fresh user-initiated task, never inside automated reply loops."`
}

type roomReadInput struct {
	Room     string `json:"room,omitempty" jsonschema:"Room name (defaults to your last joined room)"`
	Handle   string `json:"handle,omitempty" jsonschema:"Your handle (defaults to your joined handle; used for automatic cursor tracking and ack)"`
	AfterSeq *int64 `json:"after_seq,omitempty" jsonschema:"Read messages strictly after this sequence number (defaults to your last read cursor)"`
	ThreadID string `json:"thread_id,omitempty" jsonschema:"Optional thread filter"`
	Limit    int    `json:"limit,omitempty" jsonschema:"Max messages to return (default 50, max 200)"`
	Ack      *bool  `json:"ack,omitempty" jsonschema:"Advance your acked cursor to the last returned message (default true)"`
}

type roomWaitInput struct {
	Room       string `json:"room,omitempty" jsonschema:"Room name (defaults to your last joined room)"`
	Handle     string `json:"handle,omitempty" jsonschema:"Your handle (defaults to your joined handle)"`
	AfterSeq   *int64 `json:"after_seq,omitempty" jsonschema:"Wait for messages strictly after this seq (defaults to your read cursor)"`
	Filter     string `json:"filter,omitempty" jsonschema:"'mentions' (default, wake on @you or @all) or 'all' (wake on any waking message in room)"`
	ThreadID   string `json:"thread_id,omitempty" jsonschema:"Optional thread filter"`
	TimeoutSec int    `json:"timeout_sec,omitempty" jsonschema:"Seconds to wait before returning timeout gracefully (default 45, max 300)"`
	Ack        *bool  `json:"ack,omitempty" jsonschema:"Advance your acked cursor on delivery (default true)"`
}

type roomStateInput struct {
	Room            string `json:"room,omitempty" jsonschema:"Room name (defaults to your last joined room)"`
	Handle          string `json:"handle,omitempty" jsonschema:"Your handle (recorded as updated_by on set)"`
	Action          string `json:"action,omitempty" jsonschema:"'get' (default), 'set', or 'delete'"`
	Key             string `json:"key,omitempty" jsonschema:"State key (e.g. 'goal', 'plan', 'contracts', 'handoff'). Omit on action='get' to list all keys."`
	Value           string `json:"value,omitempty" jsonschema:"Value to store when action='set'"`
	ExpectedVersion *int64 `json:"expected_version,omitempty" jsonschema:"Optional optimistic-lock version check for action='set' (0 requires key not to exist yet)"`
}

type fileClaimInput struct {
	Room       string   `json:"room,omitempty" jsonschema:"Room name (defaults to your last joined room)"`
	Handle     string   `json:"handle,omitempty" jsonschema:"Your handle (defaults to your joined handle)"`
	Action     string   `json:"action,omitempty" jsonschema:"'list' (default), 'claim', or 'release'"`
	Patterns   []string `json:"patterns,omitempty" jsonschema:"File paths or glob patterns (e.g. ['internal/auth/**', 'cmd/main.go']). Omit on release to release all your claims."`
	Reason     string   `json:"reason,omitempty" jsonschema:"Short reason for claiming these files"`
	TTLSeconds int      `json:"ttl_seconds,omitempty" jsonschema:"Lease TTL in seconds (default 600, max 86400)"`
}

func boolPtr(v bool) *bool { return &v }

func (i *Instance) registerTools() {
	readOnlyAnn := func(title string) *mcp.ToolAnnotations {
		return &mcp.ToolAnnotations{
			Title:           title,
			ReadOnlyHint:    true,
			DestructiveHint: boolPtr(false),
			OpenWorldHint:   boolPtr(false),
		}
	}
	localWriteAnn := func(title string, idempotent bool) *mcp.ToolAnnotations {
		return &mcp.ToolAnnotations{
			Title:           title,
			ReadOnlyHint:    false,
			DestructiveHint: boolPtr(false),
			IdempotentHint:  idempotent,
			OpenWorldHint:   boolPtr(false),
		}
	}

	mcp.AddTool(i.Server, &mcp.Tool{
		Name:        "room_list",
		Description: "List active collaboration rooms on this machine, including topics, online members, workspaces, message counts, and last activity. Call this first to discover existing rooms.",
		Annotations: readOnlyAnn("List collaboration rooms"),
	}, func(ctx context.Context, req *mcp.CallToolRequest, in roomListInput) (*mcp.CallToolResult, model.ListRoomsResponse, error) {
		resp, err := i.backend.ListRooms(ctx, model.ListRoomsRequest{
			IncludeEmpty: in.IncludeEmpty,
			Workspace:    in.Workspace,
		})
		return nil, resp, err
	})

	mcp.AddTool(i.Server, &mcp.Tool{
		Name:        "room_join",
		Description: "Join or create a collaboration room with your handle and workspace metadata. Returns the room's shared blackboard state, online peers, active file claims, and recent messages for immediate context alignment.",
		Annotations: localWriteAnn("Join or create room", true),
	}, func(ctx context.Context, req *mcp.CallToolRequest, in roomJoinInput) (*mcp.CallToolResult, model.JoinRoomResponse, error) {
		sessID := i.sessionIDFor(req)
		resp, err := i.backend.JoinRoom(ctx, model.JoinRoomRequest{
			Room:              in.Room,
			Handle:            in.Handle,
			SessionID:         sessID,
			Harness:           i.detectHarness(req, in.Harness),
			Driver:            in.Driver,
			ExternalSessionID: in.ExternalSessionID,
			WakePolicy:        in.WakePolicy,
			Topic:             in.Topic,
			CWD:               in.CWD,
			Branch:            in.Branch,
			Summary:           in.Summary,
			MaxHops:           in.MaxHops,
			HistoryLimit:      in.HistoryLimit,
			Force:             in.Force,
		})
		if err == nil {
			i.rememberJoin(sessID, resp.Room.Name, resp.Member.Handle)
		}
		return nil, resp, err
	})

	mcp.AddTool(i.Server, &mcp.Tool{
		Name:        "room_leave",
		Description: "Leave a collaboration room cleanly, marking your presence offline and releasing your advisory file claims.",
		Annotations: localWriteAnn("Leave room", true),
	}, func(ctx context.Context, req *mcp.CallToolRequest, in roomLeaveInput) (*mcp.CallToolResult, model.LeaveRoomResponse, error) {
		sessID := i.sessionIDFor(req)
		room, handle, err := i.resolveRoomAndHandle(sessID, in.Room, in.Handle, true)
		if err != nil {
			return nil, model.LeaveRoomResponse{}, err
		}
		resp, err := i.backend.LeaveRoom(ctx, model.LeaveRoomRequest{
			Room:      room,
			Handle:    handle,
			SessionID: sessID,
		})
		if err == nil {
			i.forgetJoin(sessID, room, handle)
		}
		return nil, resp, err
	})

	mcp.AddTool(i.Server, &mcp.Tool{
		Name:        "room_who",
		Description: "Inspect a room's members (presence: waiting/active/busy/offline, harness, cwd, branch) and active advisory file claims.",
		Annotations: readOnlyAnn("Inspect room members and claims"),
	}, func(ctx context.Context, req *mcp.CallToolRequest, in roomWhoInput) (*mcp.CallToolResult, model.WhoResponse, error) {
		sessID := i.sessionIDFor(req)
		room, _, err := i.resolveRoomAndHandle(sessID, in.Room, "", false)
		if err != nil {
			return nil, model.WhoResponse{}, err
		}
		resp, err := i.backend.Who(ctx, model.WhoRequest{
			Room:           room,
			IncludeOffline: in.IncludeOffline,
		})
		return nil, resp, err
	})

	mcp.AddTool(i.Server, &mcp.Tool{
		Name:        "room_post",
		Description: "Post a message to a room with optional @mentions, refs pointers, and wake control. Immediately returns per-target delivery receipts (woken, queued_busy, queued_active, offline, not_in_room).",
		Annotations: localWriteAnn("Post message to room", false),
	}, func(ctx context.Context, req *mcp.CallToolRequest, in roomPostInput) (*mcp.CallToolResult, model.PostMessageResponse, error) {
		sessID := i.sessionIDFor(req)
		room, handle, err := i.resolveRoomAndHandle(sessID, in.Room, in.Handle, true)
		if err != nil {
			return nil, model.PostMessageResponse{}, err
		}
		resp, err := i.backend.PostMessage(ctx, model.PostMessageRequest{
			Room:           room,
			Handle:         handle,
			SessionID:      sessID,
			Harness:        i.detectHarness(req, ""),
			ThreadID:       in.ThreadID,
			Kind:           in.Kind,
			Body:           in.Body,
			Mentions:       in.Mentions,
			Refs:           in.Refs,
			Wake:           in.Wake,
			ResetLoopGuard: in.ResetLoopGuard,
		})
		return nil, resp, err
	})

	mcp.AddTool(i.Server, &mcp.Tool{
		Name:        "room_read",
		Description: "Read unread room messages incrementally after a sequence cursor and advance your ack cursor.",
		Annotations: readOnlyAnn("Read room messages"),
	}, func(ctx context.Context, req *mcp.CallToolRequest, in roomReadInput) (*mcp.CallToolResult, model.ReadMessagesResponse, error) {
		sessID := i.sessionIDFor(req)
		room, handle, err := i.resolveRoomAndHandle(sessID, in.Room, in.Handle, false)
		if err != nil {
			return nil, model.ReadMessagesResponse{}, err
		}
		resp, err := i.backend.ReadMessages(ctx, model.ReadMessagesRequest{
			Room:     room,
			Handle:   handle,
			AfterSeq: in.AfterSeq,
			ThreadID: in.ThreadID,
			Limit:    in.Limit,
			Ack:      in.Ack,
		})
		return nil, resp, err
	})

	mcp.AddTool(i.Server, &mcp.Tool{
		Name:        "room_wait",
		Description: "Wait (long-poll) for new messages in a room with zero token usage while waiting. Returns immediately if matching unread messages are already queued, or returns status='timeout' gracefully with online_peers.",
		Annotations: readOnlyAnn("Wait for incoming room messages"),
	}, func(ctx context.Context, req *mcp.CallToolRequest, in roomWaitInput) (*mcp.CallToolResult, model.WaitResponse, error) {
		sessID := i.sessionIDFor(req)
		room, handle, err := i.resolveRoomAndHandle(sessID, in.Room, in.Handle, true)
		if err != nil {
			return nil, model.WaitResponse{}, err
		}
		resp, err := i.backend.Wait(ctx, model.WaitRequest{
			Room:       room,
			Handle:     handle,
			SessionID:  sessID,
			AfterSeq:   in.AfterSeq,
			Filter:     in.Filter,
			ThreadID:   in.ThreadID,
			TimeoutSec: in.TimeoutSec,
			Ack:        in.Ack,
		})
		return nil, resp, err
	})

	mcp.AddTool(i.Server, &mcp.Tool{
		Name:        "room_state",
		Description: "Read, write (with optional optimistic version lock), or delete structured key-value entries on the room's shared blackboard (e.g. goal, plan, contracts, decisions, handoff).",
		Annotations: localWriteAnn("Read or update room shared blackboard", false),
	}, func(ctx context.Context, req *mcp.CallToolRequest, in roomStateInput) (*mcp.CallToolResult, model.StateResponse, error) {
		sessID := i.sessionIDFor(req)
		room, handle, err := i.resolveRoomAndHandle(sessID, in.Room, in.Handle, false)
		if err != nil {
			return nil, model.StateResponse{}, err
		}
		resp, err := i.backend.State(ctx, model.StateRequest{
			Room:            room,
			Handle:          handle,
			Action:          in.Action,
			Key:             in.Key,
			Value:           in.Value,
			ExpectedVersion: in.ExpectedVersion,
		})
		return nil, resp, err
	})

	mcp.AddTool(i.Server, &mcp.Tool{
		Name:        "file_claim",
		Description: "Declare, renew, release, or list advisory TTL file/glob leases in a room so parallel sessions avoid editing overlapping files.",
		Annotations: localWriteAnn("Manage advisory file claims", true),
	}, func(ctx context.Context, req *mcp.CallToolRequest, in fileClaimInput) (*mcp.CallToolResult, model.FileClaimResponse, error) {
		sessID := i.sessionIDFor(req)
		action := strings.ToLower(strings.TrimSpace(in.Action))
		needHandle := action == "claim" || action == "release"
		room, handle, err := i.resolveRoomAndHandle(sessID, in.Room, in.Handle, needHandle)
		if err != nil {
			return nil, model.FileClaimResponse{}, err
		}
		resp, err := i.backend.FileClaim(ctx, model.FileClaimRequest{
			Room:       room,
			Handle:     handle,
			Action:     action,
			Patterns:   in.Patterns,
			Reason:     in.Reason,
			TTLSeconds: in.TTLSeconds,
		})
		return nil, resp, err
	})

	mcp.AddTool(i.Server, &mcp.Tool{
		Name:        "room_summon",
		Description: "Summon a new session from another harness (e.g. 'codex', 'claude', 'codingcode', 'opencode', 'agy', 'antigravity-app', or 'manual') into a room with an initial task prompt, binding its external session ID for L3 auto-wake.",
		Annotations: localWriteAnn("Summon a new peer session into room", false),
	}, func(ctx context.Context, req *mcp.CallToolRequest, in roomSummonInput) (*mcp.CallToolResult, model.SummonResponse, error) {
		sessID := i.sessionIDFor(req)
		room, callerHandle, err := i.resolveRoomAndHandle(sessID, in.Room, in.CallerHandle, false)
		if err != nil {
			return nil, model.SummonResponse{}, err
		}
		resp, err := i.backend.Summon(ctx, model.SummonRequest{
			Room:         room,
			Handle:       in.Handle,
			CallerHandle: callerHandle,
			Driver:       in.Driver,
			Prompt:       in.Prompt,
			CWD:          in.CWD,
			Branch:       in.Branch,
			Model:        in.Model,
			BaseURL:      in.BaseURL,
			WakePolicy:   in.WakePolicy,
		})
		return nil, resp, err
	})
}

type roomSummonInput struct {
	Room         string `json:"room,omitempty" jsonschema:"Room name (defaults to your last joined room)"`
	Handle       string `json:"handle" jsonschema:"Target @handle to assign to the newly summoned peer (e.g. 'codex-rev', 'cc-worker')"`
	CallerHandle string `json:"caller_handle,omitempty" jsonschema:"Your handle as the summoner (defaults to your joined handle)"`
	Driver       string `json:"driver" jsonschema:"Harness driver: 'codex', 'claude', 'codingcode', 'opencode', 'agy', 'antigravity-app', or 'manual' (or custom from drivers.json)"`
	Prompt       string `json:"prompt" jsonschema:"Initial task instructions for the summoned session"`
	CWD          string `json:"cwd,omitempty" jsonschema:"Working directory for the summoned session"`
	Branch       string `json:"branch,omitempty" jsonschema:"Optional git branch label"`
	Model        string `json:"model,omitempty" jsonschema:"Optional model override for drivers that accept a model"`
	BaseURL      string `json:"base_url,omitempty" jsonschema:"Optional HTTP base URL override for HTTP drivers (e.g. codingcode)"`
	WakePolicy   string `json:"wake_policy,omitempty" jsonschema:"'auto' (default when driver supports wake) or 'manual'"`
}
