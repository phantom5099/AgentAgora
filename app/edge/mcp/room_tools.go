// Package mcp 的全部 10 个房间协作与跨宿主召入工具（room_*）入参模式定义与注册实现。
package mcp

import (
	"context"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/phantom5099/AgentAgora/app/domain/room"
)

// roomListInput 定义 room_list 工具的查询过滤入参。
type roomListInput struct {
	// IncludeEmpty 表示是否包含无在线成员且无消息的空房间。
	IncludeEmpty bool `json:"include_empty,omitempty" jsonschema:"Include open rooms with 0 online members and 0 messages (default false)"`
	// IncludeClosed 表示是否包含已归档关闭的房间。
	IncludeClosed bool `json:"include_closed,omitempty" jsonschema:"Include closed/archived rooms (default false)"`
	// OnlyOnline 表示是否仅返回至少有一名在线成员的房间。
	OnlyOnline bool `json:"only_online,omitempty" jsonschema:"Only return rooms that currently have at least 1 online member (default false)"`
	// Workspace 用于按工作区路径子串过滤房间。
	Workspace string `json:"workspace,omitempty" jsonschema:"Optional workspace path substring to filter rooms"`
}

// roomJoinInput 定义 room_join 工具的入房、建房与驱动绑定入参。
type roomJoinInput struct {
	// Room 为目标房间名（支持加入、创建或重开）。
	Room string `json:"room" jsonschema:"Room name to join, create, or reopen (e.g. 'general', 'auth-refactor')"`
	// Handle 为成员在房间内的唯一短句柄。
	Handle string `json:"handle" jsonschema:"Your unique short @handle inside the room (e.g. 'agy', 'codex', 'cc')"`
	// Harness 为宿主标识，缺省时从 MCP 客户端握手信息自动识别。
	Harness string `json:"harness,omitempty" jsonschema:"Optional harness identifier; auto-detected from MCP client if omitted"`
	// Driver 为可选的 L3 唤醒驱动名称。
	Driver string `json:"driver,omitempty" jsonschema:"Optional L3 wake driver name (e.g. 'codex', 'claude', 'gemini', 'antigravity-app')"`
	// ExternalSessionID 为宿主侧会话或对话 ID，用于 L3 自动唤醒。
	ExternalSessionID string `json:"external_session_id,omitempty" jsonschema:"Optional session/conversation ID in your host harness for L3 auto-wake"`
	// WakePolicy 为唤醒策略（manual 或 auto）。
	WakePolicy string `json:"wake_policy,omitempty" jsonschema:"'manual' (default, L1/L2 only) or 'auto' (enable L3 wake via driver)"`
	// Topic 为新建房间时的可选主题描述。
	Topic string `json:"topic,omitempty" jsonschema:"Optional room topic when creating a new room"`
	// CWD 为成员当前工作目录路径。
	CWD string `json:"cwd,omitempty" jsonschema:"Your current working directory"`
	// Summary 为成员在房间内的角色简述。
	Summary string `json:"summary,omitempty" jsonschema:"Short description of your role in this room"`
	// MaxHops 为连续唤醒消息熔断上限（新房间默认 50）。
	MaxHops int `json:"max_hops,omitempty" jsonschema:"Optional loop-guard cap for consecutive waking messages (default 50 for new rooms)"`
	// HistoryLimit 为入房时返回的近期历史消息条数（默认 15）。
	HistoryLimit int `json:"history_limit,omitempty" jsonschema:"Number of recent messages to return on join (default 15)"`
	// Force 表示是否强制接管已被其他活跃会话占用的句柄。
	Force bool `json:"force,omitempty" jsonschema:"Take over handle if already held by another active session (default false)"`
}

// roomLeaveInput 定义 room_leave 工具的离房入参。
type roomLeaveInput struct {
	// Room 为目标房间名，缺省使用当前会话默认房间。
	Room string `json:"room,omitempty" jsonschema:"Room name (defaults to your last joined room)"`
	// Handle 为离房成员句柄，缺省使用当前会话唯一句柄。
	Handle string `json:"handle,omitempty" jsonschema:"Your handle in the room (defaults to your joined handle)"`
}

// roomCloseInput 定义 room_close 工具的归档关房入参。
type roomCloseInput struct {
	// Room 为待归档关闭的房间名，缺省使用当前会话默认房间。
	Room string `json:"room,omitempty" jsonschema:"Room name to archive/close (defaults to your last joined room)"`
}

// roomWhoInput 定义 room_who 工具的成员列表查询入参。
type roomWhoInput struct {
	// Room 为目标房间名，缺省使用当前会话默认房间。
	Room string `json:"room,omitempty" jsonschema:"Room name (defaults to your last joined room)"`
	// IncludeOffline 表示是否同时返回离线或已断开的成员。
	IncludeOffline bool `json:"include_offline,omitempty" jsonschema:"Also include offline/disconnected members (default false)"`
}

// roomPostInput 定义 room_post 工具的发帖、提及与唤醒控制入参。
type roomPostInput struct {
	// Room 为目标房间名，缺省使用当前会话默认房间。
	Room string `json:"room,omitempty" jsonschema:"Room name (defaults to your last joined room)"`
	// Handle 为发送者句柄，缺省使用当前会话唯一句柄。
	Handle string `json:"handle,omitempty" jsonschema:"Your handle (defaults to your joined handle)"`
	// Body 为消息正文，可包含 @handle 或 @all 提及。
	Body string `json:"body" jsonschema:"Message content. Include @handle or @all to target and wake peers."`
	// Mentions 为显式指定的目标句柄列表，与正文解析结果合并。
	Mentions []string `json:"mentions,omitempty" jsonschema:"Optional explicit target handles (merged with @mentions parsed from body)"`
	// Refs 为轻量代码位置或提交指针，避免在消息内贴大段源码。
	Refs []room.Ref `json:"refs,omitempty" jsonschema:"Lightweight file/symbol/commit pointers so peers read local source directly"`
	// Wake 表示是否唤醒目标与监听成员（默认 true）。
	Wake *bool `json:"wake,omitempty" jsonschema:"Whether to wake mentioned/listening peers (default true). Set false for FYI updates or sign-offs."`
	// ResetLoopGuard 表示是否重置循环熔断计数（仅限人类新指令启动时使用）。
	ResetLoopGuard bool `json:"reset_loop_guard,omitempty" jsonschema:"Reset loop guard counter ONLY when starting a fresh user-initiated task."`
}

// roomReadInput 定义 room_read 工具的增量消息拉取入参。
type roomReadInput struct {
	// Room 为目标房间名，缺省使用当前会话默认房间。
	Room string `json:"room,omitempty" jsonschema:"Room name (defaults to your last joined room)"`
	// Handle 为读取者句柄，用于自动追踪与推进已读游标。
	Handle string `json:"handle,omitempty" jsonschema:"Your handle (used for automatic read cursor tracking)"`
	// AfterSeq 表示仅返回严格大于该序号的消息，缺省沿用成员已读游标。
	AfterSeq *int64 `json:"after_seq,omitempty" jsonschema:"Read messages strictly after this sequence number (defaults to your read cursor)"`
	// Limit 为单次返回的最大消息条数（默认 50，上限 200）。
	Limit int `json:"limit,omitempty" jsonschema:"Max messages to return (default 50, max 200)"`
}

// roomWaitInput 定义 room_wait 工具的零 Token 长轮询等待入参。
type roomWaitInput struct {
	// Room 为目标房间名，缺省使用当前会话默认房间。
	Room string `json:"room,omitempty" jsonschema:"Room name (defaults to your last joined room)"`
	// Handle 为等待者句柄，缺省使用当前会话唯一句柄。
	Handle string `json:"handle,omitempty" jsonschema:"Your handle (defaults to your joined handle)"`
	// AfterSeq 表示等待严格大于该序号的新消息，缺省沿用成员已读游标。
	AfterSeq *int64 `json:"after_seq,omitempty" jsonschema:"Wait for messages strictly after this seq (defaults to your read cursor)"`
	// Filter 为唤醒过滤模式（mentions 或 all）。
	Filter string `json:"filter,omitempty" jsonschema:"'mentions' (default, wake on @you or @all) or 'all' (wake on any waking message)"`
	// TimeoutSec 为长轮询超时秒数（默认 45，上限 300）。
	TimeoutSec int `json:"timeout_sec,omitempty" jsonschema:"Seconds to wait before returning status='timeout' gracefully (default 45, max 300)"`
}

// roomStateInput 定义 room_state 工具的共享黑板列举、按行分页读取、写入与删除入参。
type roomStateInput struct {
	// Room 为目标房间名，缺省使用当前会话默认房间。
	Room string `json:"room,omitempty" jsonschema:"Room name (defaults to your last joined room)"`
	// Handle 为操作者句柄，在写入时记为 updated_by。
	Handle string `json:"handle,omitempty" jsonschema:"Your handle (recorded as updated_by on set)"`
	// Action 为操作类型（list 默认、get、set 或 delete）。
	Action string `json:"action,omitempty" jsonschema:"'list' (default, returns lightweight index newest-first without values: page 1 returns the 16 most recent entries, page 2+ returns 32 entries per page), 'get' (read one key's value with optional line slicing), 'set', or 'delete'"`
	// Key 为黑板条目键名；get/set/delete 必填，list 禁止传入。
	Key string `json:"key,omitempty" jsonschema:"State key (e.g. 'goal', 'plan', 'contracts'). Required for 'get', 'set', and 'delete'; omit for 'list'."`
	// Summary 为 set 模式可选填写的简短摘要（允许为空，上限 512 字节）。
	Summary string `json:"summary,omitempty" jsonschema:"Optional concise summary for action='set' (max 512 bytes, shown first in indexes and Web UI; replaces stored summary, omit to leave empty)"`
	// Value 为 set 模式下写入的条目内容。
	Value string `json:"value,omitempty" jsonschema:"Value to store when action='set'"`
	// ExpectedVersion 为 set 模式可选的乐观锁期望版本号。
	ExpectedVersion *int64 `json:"expected_version,omitempty" jsonschema:"Optional optimistic-lock version check for action='set'"`
	// StartLine 为 get 模式可选的 1-based 起始行号（默认 1）。
	StartLine int `json:"start_line,omitempty" jsonschema:"Optional 1-based starting line for action='get' (default 1)"`
	// MaxLines 为 get 模式可选的单次最大返回行数（0 或省略表示返回至文末）。
	MaxLines int `json:"max_lines,omitempty" jsonschema:"Optional max lines to return for action='get' (omit or 0 for full content to end)"`
	// Page 为 list 模式可选的 1-based 页码（省略或 1 为最近 16 条，2 及以上每页固定 32 条）。
	Page *int `json:"page,omitempty" jsonschema:"Optional 1-based page number for action='list' (omitted or 1: 16 most recent entries; page >= 2: 32 entries per page)"`
}

// roomSummonInput 定义 room_summon 工具的跨宿主召入入参。
type roomSummonInput struct {
	// Room 为目标房间名，缺省使用当前会话默认房间。
	Room string `json:"room,omitempty" jsonschema:"Room name (defaults to your last joined room)"`
	// Handle 为分配给新召入会话的房间内句柄。
	Handle string `json:"handle" jsonschema:"Target @handle to assign to the newly summoned peer (e.g. 'gemini', 'claude', 'codex-rev')"`
	// CallerHandle 为发起召入的调用方句柄，缺省使用当前会话唯一句柄。
	CallerHandle string `json:"caller_handle,omitempty" jsonschema:"Your handle as the summoner (defaults to your joined handle)"`
	// Driver 为目标宿主驱动名或其声明式别名。
	Driver string `json:"driver" jsonschema:"Harness driver or alias: 'codex', 'claude', 'gemini' / 'antigravity' / 'antigravity-app', 'opencode', 'agy', or 'manual'"`
	// Prompt 为下发给新召入会话的初始任务提示。
	Prompt string `json:"prompt" jsonschema:"Initial task instructions for the summoned session"`
	// CWD 为新召入会话运行时的工作目录。
	CWD string `json:"cwd,omitempty" jsonschema:"Working directory for the summoned session"`
	// Model 为可选模型覆盖参数。
	Model string `json:"model,omitempty" jsonschema:"Optional model override (e.g. 'flash', 'pro')"`
	// BaseURL 为可选本地 HTTP 驱动端点覆盖值。
	BaseURL string `json:"base_url,omitempty" jsonschema:"Optional HTTP base URL override for HTTP-mode drivers"`
	// WakePolicy 为召入后成员的 L3 唤醒策略（auto 或 manual）。
	WakePolicy string `json:"wake_policy,omitempty" jsonschema:"'auto' (default when driver supports wake) or 'manual'"`
}

// registerRoomTools 向底层 MCP 服务端注册全部 10 个房间协作与跨宿主召入工具。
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
		Description: "Join, create, or reopen a collaboration room with your handle and workspace metadata. Returns daemon_version, page 1 of lightweight blackboard indexes (fixed 16 most recent, with state_page, state_total_pages, state_total, state_older_count; use room_state(action='list', page=2..state_total_pages) for older pages at fixed 32 entries/page), peers, and recent messages.",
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
		Description: "Leave a collaboration room cleanly, marking your presence offline.",
		Annotations: localWriteAnn("Leave room", true),
	}, func(ctx context.Context, req *sdkmcp.CallToolRequest, in roomLeaveInput) (*sdkmcp.CallToolResult, room.LeaveResponse, error) {
		sessID := i.sessionIDFor(req)
		rn, handle, err := i.resolveRoomAndHandle(sessID, in.Room, in.Handle, true)
		if err != nil {
			return nil, room.LeaveResponse{}, err
		}
		resp, err := i.rooms.Leave(ctx, room.LeaveRequest{
			Room:   rn,
			Handle: handle,
		})
		if err == nil {
			i.forgetJoin(sessID, rn, handle)
		}
		return nil, resp, err
	})

	sdkmcp.AddTool(i.Server, &sdkmcp.Tool{
		Name:        "room_close",
		Description: "Non-destructively close/archive a collaboration room: marks all members offline, wakes blocked waiters with status='room_closed', and hides the room from default room_list while preserving message history.",
		Annotations: localWriteAnn("Close and archive room", true),
	}, func(ctx context.Context, req *sdkmcp.CallToolRequest, in roomCloseInput) (*sdkmcp.CallToolResult, room.CloseResponse, error) {
		sessID := i.sessionIDFor(req)
		rn, _, err := i.resolveRoomAndHandle(sessID, in.Room, "", false)
		if err != nil {
			return nil, room.CloseResponse{}, err
		}
		resp, err := i.rooms.Close(ctx, room.CloseRequest{
			Room: rn,
		})
		if err == nil {
			i.forgetRoom(rn)
		}
		return nil, resp, err
	})

	sdkmcp.AddTool(i.Server, &sdkmcp.Tool{
		Name:        "room_who",
		Description: "Inspect a room's members (presence, harness, driver, external_session_id, cursors, cwd).",
		Annotations: readOnlyAnn("Inspect room members"),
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
		Description: "Read unread room messages incrementally after a sequence cursor and advance your read cursor.",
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
			Limit:    in.Limit,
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
			TimeoutSec: in.TimeoutSec,
		})
		return nil, resp, err
	})

	sdkmcp.AddTool(i.Server, &sdkmcp.Tool{
		Name:        "room_state",
		Description: "List paginated lightweight blackboard indexes newest-first (action='list': page 1 returns 16 most recent entries, page >= 2 returns 32 entries per page, with page/total_pages/total_count/older_count), read a single key (action='get', full content by default with optional start_line/max_lines slicing), write with optional summary and optimistic version lock (action='set', returns lightweight meta), or delete a key (action='delete').",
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
			Summary:         in.Summary,
			Value:           in.Value,
			ExpectedVersion: in.ExpectedVersion,
			StartLine:       in.StartLine,
			MaxLines:        in.MaxLines,
			Page:            in.Page,
		})
		return nil, resp, err
	})

	sdkmcp.AddTool(i.Server, &sdkmcp.Tool{
		Name:        "room_summon",
		Description: "Summon a new session from another harness (e.g. 'codex', 'claude', 'gemini'/'antigravity-app', 'opencode', or 'manual') into a room with preflight validation (zero ghost state on failure) and automatic external_session_id binding for L3 wakeups.",
		Annotations: localWriteAnn("Summon a new peer session into room", false),
	}, func(ctx context.Context, req *sdkmcp.CallToolRequest, in roomSummonInput) (*sdkmcp.CallToolResult, room.SummonResponse, error) {
		sessID := i.sessionIDFor(req)
		rn, callerHandle, err := i.resolveRoomAndHandle(sessID, in.Room, in.CallerHandle, false)
		if err != nil {
			return nil, room.SummonResponse{}, err
		}
		resp, err := i.rooms.Summon(ctx, room.SummonRequest{
			Room:         rn,
			Handle:       in.Handle,
			CallerHandle: callerHandle,
			Driver:       in.Driver,
			Prompt:       in.Prompt,
			CWD:          in.CWD,
			Model:        in.Model,
			BaseURL:      in.BaseURL,
			WakePolicy:   in.WakePolicy,
		})
		return nil, resp, err
	})
}
