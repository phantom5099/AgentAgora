package mcp

import (
	"context"
	"strings"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/phantom5099/AgentAgora/app/domain/room"
)

type roomListInput struct {
	IncludeEmpty  bool   `json:"include_empty,omitempty" jsonschema:"Include open rooms with 0 online members and 0 messages (default false)"`
	IncludeClosed bool   `json:"include_closed,omitempty" jsonschema:"Include closed/archived rooms (default false)"`
	OnlyOnline    bool   `json:"only_online,omitempty" jsonschema:"Only return rooms that currently have at least 1 online member (default false)"`
	Workspace     string `json:"workspace,omitempty" jsonschema:"Optional workspace path substring to filter rooms"`
}

type roomJoinInput struct {
	Room              string `json:"room" jsonschema:"Room name to join, create, or reopen (e.g. 'general', 'auth-refactor')"`
	Handle            string `json:"handle" jsonschema:"Your unique short @handle inside the room (e.g. 'agy', 'codex', 'cc')"`
	Harness           string `json:"harness,omitempty" jsonschema:"Optional harness identifier; auto-detected from MCP client if omitted"`
	Driver            string `json:"driver,omitempty" jsonschema:"Optional L3 wake driver name (e.g. 'codex', 'claude', 'codingcode', 'gemini', 'antigravity-app')"`
	ExternalSessionID string `json:"external_session_id,omitempty" jsonschema:"Optional session/conversation ID in your host harness for L3 auto-wake"`
	WakePolicy        string `json:"wake_policy,omitempty" jsonschema:"'manual' (default, L1/L2 only) or 'auto' (enable L3 wake via driver)"`
	Topic             string `json:"topic,omitempty" jsonschema:"Optional room topic when creating a new room"`
	CWD               string `json:"cwd,omitempty" jsonschema:"Your current working directory"`
	Branch            string `json:"branch,omitempty" jsonschema:"Your current git branch name"`
	Summary           string `json:"summary,omitempty" jsonschema:"Short description of your role in this room"`
	MaxHops           int    `json:"max_hops,omitempty" jsonschema:"Optional loop-guard cap for consecutive waking messages (default 20)"`
	HistoryLimit      int    `json:"history_limit,omitempty" jsonschema:"Number of recent messages to return on join (default 15)"`
	Force             bool   `json:"force,omitempty" jsonschema:"Take over handle if already held by another active session (default false)"`
}

type roomLeaveInput struct {
	Room   string `json:"room,omitempty" jsonschema:"Room name (defaults to your last joined room)"`
	Handle string `json:"handle,omitempty" jsonschema:"Your handle in the room (defaults to your joined handle)"`
}

type roomCloseInput struct {
	Room   string `json:"room,omitempty" jsonschema:"Room name to archive/close (defaults to your last joined room)"`
	Handle string `json:"handle,omitempty" jsonschema:"Optional caller handle recorded as closed_by"`
}

type roomWhoInput struct {
	Room           string `json:"room,omitempty" jsonschema:"Room name (defaults to your last joined room)"`
	IncludeOffline bool   `json:"include_offline,omitempty" jsonschema:"Also include offline/disconnected members (default false)"`
}

type roomPostInput struct {
	Room           string     `json:"room,omitempty" jsonschema:"Room name (defaults to your last joined room)"`
	Handle         string     `json:"handle,omitempty" jsonschema:"Your handle (defaults to your joined handle)"`
	Body           string     `json:"body" jsonschema:"Message content. Include @handle or @all to target and wake peers."`
	Mentions       []string   `json:"mentions,omitempty" jsonschema:"Optional explicit target handles (merged with @mentions parsed from body)"`
	ThreadID       string     `json:"thread_id,omitempty" jsonschema:"Optional thread/subtopic identifier"`
	Kind           string     `json:"kind,omitempty" jsonschema:"Message kind: 'chat' (default), 'decision', 'handoff', or 'system'"`
	Refs           []room.Ref `json:"refs,omitempty" jsonschema:"Lightweight file/symbol/commit pointers so peers read local source directly"`
	Wake           *bool      `json:"wake,omitempty" jsonschema:"Whether to wake mentioned/listening peers (default true). Set false for FYI updates or sign-offs."`
	ResetLoopGuard bool       `json:"reset_loop_guard,omitempty" jsonschema:"Reset loop guard counter ONLY when starting a fresh user-initiated task."`
}

type roomReadInput struct {
	Room     string `json:"room,omitempty" jsonschema:"Room name (defaults to your last joined room)"`
	Handle   string `json:"handle,omitempty" jsonschema:"Your handle (used for automatic cursor tracking and ack)"`
	AfterSeq *int64 `json:"after_seq,omitempty" jsonschema:"Read messages strictly after this sequence number (defaults to your read cursor)"`
	ThreadID string `json:"thread_id,omitempty" jsonschema:"Optional thread filter"`
	Limit    int    `json:"limit,omitempty" jsonschema:"Max messages to return (default 50, max 200)"`
	Ack      *bool  `json:"ack,omitempty" jsonschema:"Advance your acked cursor to the last returned message (default true)"`
}

type roomWaitInput struct {
	Room       string `json:"room,omitempty" jsonschema:"Room name (defaults to your last joined room)"`
	Handle     string `json:"handle,omitempty" jsonschema:"Your handle (defaults to your joined handle)"`
	AfterSeq   *int64 `json:"after_seq,omitempty" jsonschema:"Wait for messages strictly after this seq (defaults to your read cursor)"`
	Filter     string `json:"filter,omitempty" jsonschema:"'mentions' (default, wake on @you or @all) or 'all' (wake on any waking message)"`
	ThreadID   string `json:"thread_id,omitempty" jsonschema:"Optional thread filter"`
	TimeoutSec int    `json:"timeout_sec,omitempty" jsonschema:"Seconds to wait before returning status='timeout' gracefully (default 45, max 300)"`
	Ack        *bool  `json:"ack,omitempty" jsonschema:"Advance your acked cursor on delivery (default true)"`
}

type roomStateInput struct {
	Room            string `json:"room,omitempty" jsonschema:"Room name (defaults to your last joined room)"`
	Handle          string `json:"handle,omitempty" jsonschema:"Your handle (recorded as updated_by on set)"`
	Action          string `json:"action,omitempty" jsonschema:"'get' (default), 'set', or 'delete'"`
	Key             string `json:"key,omitempty" jsonschema:"State key (e.g. 'goal', 'plan', 'contracts'). Omit on action='get' to list all keys."`
	Value           string `json:"value,omitempty" jsonschema:"Value to store when action='set'"`
	ExpectedVersion *int64 `json:"expected_version,omitempty" jsonschema:"Optional optimistic-lock version check for action='set'"`
}

type fileClaimInput struct {
	Room       string   `json:"room,omitempty" jsonschema:"Room name (defaults to your last joined room)"`
	Handle     string   `json:"handle,omitempty" jsonschema:"Your handle (defaults to your joined handle)"`
	Action     string   `json:"action,omitempty" jsonschema:"'list' (default), 'claim', or 'release'"`
	Patterns   []string `json:"patterns,omitempty" jsonschema:"File paths or glob patterns. Omit on release to release all your claims."`
	Reason     string   `json:"reason,omitempty" jsonschema:"Short reason for claiming these files"`
	TTLSeconds int      `json:"ttl_seconds,omitempty" jsonschema:"Lease TTL in seconds (default 600, max 86400)"`
}

func (i *Instance) registerRoomTools() {
	sdkmcp.AddTool(i.Server, &sdkmcp.Tool{
		Name:        "room_list",
		Description: "List open collaboration rooms on this machine (closed rooms excluded by default), including daemon_version, topics, online members, workspaces, and message counts.",
		Annotations: readOnlyAnn("List collaboration rooms"),
	}, func(ctx context.Context, _ *sdkmcp.CallToolRequest, in roomListInput) (*sdkmcp.CallToolResult, room.ListResponse, error) {
		resp, err := i.rooms.List(ctx, room.ListRequest{
			IncludeEmpty:  in.IncludeEmpty,
			IncludeClosed: in.IncludeClosed,
			OnlyOnline:    in.OnlyOnline,
			Workspace:     in.Workspace,
		})
		return nil, resp, err
	})

	sdkmcp.AddTool(i.Server, &sdkmcp.Tool{
		Name:        "room_join",
		Description: "Join, create, or reopen a collaboration room with your handle and workspace metadata. Returns daemon_version, blackboard state, peers, active file claims, and recent messages.",
		Annotations: localWriteAnn("Join or create room", true),
	}, func(ctx context.Context, req *sdkmcp.CallToolRequest, in roomJoinInput) (*sdkmcp.CallToolResult, room.JoinResponse, error) {
		sessID := i.sessionIDFor(req)
		resp, err := i.rooms.Join(ctx, room.JoinRequest{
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

	sdkmcp.AddTool(i.Server, &sdkmcp.Tool{
		Name:        "room_leave",
		Description: "Leave a collaboration room cleanly, marking your presence offline and releasing your advisory file claims.",
		Annotations: localWriteAnn("Leave room", true),
	}, func(ctx context.Context, req *sdkmcp.CallToolRequest, in roomLeaveInput) (*sdkmcp.CallToolResult, room.LeaveResponse, error) {
		sessID := i.sessionIDFor(req)
		rn, handle, err := i.resolveRoomAndHandle(sessID, in.Room, in.Handle, true)
		if err != nil {
			return nil, room.LeaveResponse{}, err
		}
		resp, err := i.rooms.Leave(ctx, room.LeaveRequest{
			Room:      rn,
			Handle:    handle,
			SessionID: sessID,
		})
		if err == nil {
			i.forgetJoin(sessID, rn, handle)
		}
		return nil, resp, err
	})

	sdkmcp.AddTool(i.Server, &sdkmcp.Tool{
		Name:        "room_close",
		Description: "Non-destructively close/archive a collaboration room: marks all members offline, releases file claims, wakes blocked waiters with status='room_closed', and hides the room from default room_list while preserving message history.",
		Annotations: localWriteAnn("Close and archive room", true),
	}, func(ctx context.Context, req *sdkmcp.CallToolRequest, in roomCloseInput) (*sdkmcp.CallToolResult, room.CloseResponse, error) {
		sessID := i.sessionIDFor(req)
		rn, handle, err := i.resolveRoomAndHandle(sessID, in.Room, in.Handle, false)
		if err != nil {
			return nil, room.CloseResponse{}, err
		}
		resp, err := i.rooms.Close(ctx, room.CloseRequest{
			Room:   rn,
			Handle: handle,
		})
		if err == nil {
			i.forgetRoom(rn)
		}
		return nil, resp, err
	})

	sdkmcp.AddTool(i.Server, &sdkmcp.Tool{
		Name:        "room_who",
		Description: "Inspect a room's members (presence, harness, driver, external_session_id, cursors, cwd, branch) and active advisory file claims.",
		Annotations: readOnlyAnn("Inspect room members and claims"),
	}, func(ctx context.Context, req *sdkmcp.CallToolRequest, in roomWhoInput) (*sdkmcp.CallToolResult, room.WhoResponse, error) {
		sessID := i.sessionIDFor(req)
		rn, _, err := i.resolveRoomAndHandle(sessID, in.Room, "", false)
		if err != nil {
			return nil, room.WhoResponse{}, err
		}
		resp, err := i.rooms.Who(ctx, room.WhoRequest{
			Room:           rn,
			IncludeOffline: in.IncludeOffline,
		})
		return nil, resp, err
	})

	sdkmcp.AddTool(i.Server, &sdkmcp.Tool{
		Name:        "room_post",
		Description: "Post a message to a room with optional @mentions, refs pointers, and wake control. Returns accurate per-target delivery receipts (woken, waking_l3, coalesced_l3, queued_active, queued_busy, uninitialized_session, wake_unsupported, offline, not_in_room).",
		Annotations: localWriteAnn("Post message to room", false),
	}, func(ctx context.Context, req *sdkmcp.CallToolRequest, in roomPostInput) (*sdkmcp.CallToolResult, room.PostResponse, error) {
		sessID := i.sessionIDFor(req)
		rn, handle, err := i.resolveRoomAndHandle(sessID, in.Room, in.Handle, true)
		if err != nil {
			return nil, room.PostResponse{}, err
		}
		resp, err := i.rooms.Post(ctx, room.PostRequest{
			Room:           rn,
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

	sdkmcp.AddTool(i.Server, &sdkmcp.Tool{
		Name:        "room_read",
		Description: "Read unread room messages incrementally after a sequence cursor and advance your ack cursor.",
		Annotations: readOnlyAnn("Read room messages"),
	}, func(ctx context.Context, req *sdkmcp.CallToolRequest, in roomReadInput) (*sdkmcp.CallToolResult, room.ReadResponse, error) {
		sessID := i.sessionIDFor(req)
		rn, handle, err := i.resolveRoomAndHandle(sessID, in.Room, in.Handle, false)
		if err != nil {
			return nil, room.ReadResponse{}, err
		}
		resp, err := i.rooms.Read(ctx, room.ReadRequest{
			Room:     rn,
			Handle:   handle,
			AfterSeq: in.AfterSeq,
			ThreadID: in.ThreadID,
			Limit:    in.Limit,
			Ack:      in.Ack,
		})
		return nil, resp, err
	})

	sdkmcp.AddTool(i.Server, &sdkmcp.Tool{
		Name:        "room_wait",
		Description: "Wait (long-poll) for new messages in a room with zero token usage while waiting. Returns status='messages', 'timeout', 'room_closed', or 'loop_guard_paused'.",
		Annotations: readOnlyAnn("Wait for incoming room messages"),
	}, func(ctx context.Context, req *sdkmcp.CallToolRequest, in roomWaitInput) (*sdkmcp.CallToolResult, room.WaitResponse, error) {
		sessID := i.sessionIDFor(req)
		rn, handle, err := i.resolveRoomAndHandle(sessID, in.Room, in.Handle, true)
		if err != nil {
			return nil, room.WaitResponse{}, err
		}
		resp, err := i.rooms.Wait(ctx, room.WaitRequest{
			Room:       rn,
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

	sdkmcp.AddTool(i.Server, &sdkmcp.Tool{
		Name:        "room_state",
		Description: "Read, write (with optional optimistic version lock), or delete structured key-value entries on the room's shared blackboard.",
		Annotations: localWriteAnn("Read or update room shared blackboard", false),
	}, func(ctx context.Context, req *sdkmcp.CallToolRequest, in roomStateInput) (*sdkmcp.CallToolResult, room.StateResponse, error) {
		sessID := i.sessionIDFor(req)
		rn, handle, err := i.resolveRoomAndHandle(sessID, in.Room, in.Handle, false)
		if err != nil {
			return nil, room.StateResponse{}, err
		}
		resp, err := i.rooms.State(ctx, room.StateRequest{
			Room:            rn,
			Handle:          handle,
			Action:          in.Action,
			Key:             in.Key,
			Value:           in.Value,
			ExpectedVersion: in.ExpectedVersion,
		})
		return nil, resp, err
	})

	sdkmcp.AddTool(i.Server, &sdkmcp.Tool{
		Name:        "file_claim",
		Description: "Declare, renew, release, or list advisory TTL file/glob leases in a room so parallel sessions avoid editing overlapping files.",
		Annotations: localWriteAnn("Manage advisory file claims", true),
	}, func(ctx context.Context, req *sdkmcp.CallToolRequest, in fileClaimInput) (*sdkmcp.CallToolResult, room.ClaimResponse, error) {
		sessID := i.sessionIDFor(req)
		action := strings.ToLower(strings.TrimSpace(in.Action))
		needHandle := action == "claim" || action == "release"
		rn, handle, err := i.resolveRoomAndHandle(sessID, in.Room, in.Handle, needHandle)
		if err != nil {
			return nil, room.ClaimResponse{}, err
		}
		resp, err := i.rooms.Claim(ctx, room.ClaimRequest{
			Room:       rn,
			Handle:     handle,
			Action:     action,
			Patterns:   in.Patterns,
			Reason:     in.Reason,
			TTLSeconds: in.TTLSeconds,
		})
		return nil, resp, err
	})
}
