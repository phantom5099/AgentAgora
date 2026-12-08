// Package mcp 的核心房间协作工具（room_*）入参模式定义与注册实现。
package mcp

import (
	"context"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/phantom5099/AgentAgora/app/domain/room"
)

// roomListInput 定义 room_list 工具的查询过滤入参。
type roomListInput struct {
	IncludeEmpty  bool   `json:"include_empty,omitempty" jsonschema:"Include open rooms with 0 online members and 0 messages (default false)"`      // 是否包含无在线成员且无消息的空房间
	IncludeClosed bool   `json:"include_closed,omitempty" jsonschema:"Include closed/archived rooms (default false)"`                               // 是否包含已归档关闭的房间
	OnlyOnline    bool   `json:"only_online,omitempty" jsonschema:"Only return rooms that currently have at least 1 online member (default false)"` // 是否仅返回至少有一名在线成员的房间
	Workspace     string `json:"workspace,omitempty" jsonschema:"Optional workspace path substring to filter rooms"`                                // 按工作区路径子串过滤房间
}

// roomJoinInput 定义 room_join 工具的入房、建房与驱动绑定入参。
type roomJoinInput struct {
	Room              string `json:"room" jsonschema:"Room name to join, create, or reopen (e.g. 'general', 'auth-refactor')"`                                       // 目标房间名（支持加入、创建或重开）
	Handle            string `json:"handle" jsonschema:"Your unique short @handle inside the room (e.g. 'agy', 'codex', 'cc')"`                                      // 成员在房间内的唯一短句柄
	Harness           string `json:"harness,omitempty" jsonschema:"Optional harness identifier; auto-detected from MCP client if omitted"`                           // 宿主标识，缺省时从 MCP 客户端握手信息自动识别
	Driver            string `json:"driver,omitempty" jsonschema:"Optional L3 wake driver name (e.g. 'codex', 'claude', 'codingcode', 'gemini', 'antigravity-app')"` // 可选的 L3 唤醒驱动名称
	ExternalSessionID string `json:"external_session_id,omitempty" jsonschema:"Optional session/conversation ID in your host harness for L3 auto-wake"`              // 宿主侧会话或对话 ID，用于 L3 自动唤醒
	WakePolicy        string `json:"wake_policy,omitempty" jsonschema:"'manual' (default, L1/L2 only) or 'auto' (enable L3 wake via driver)"`                        // 唤醒策略（manual 或 auto）
	Topic             string `json:"topic,omitempty" jsonschema:"Optional room topic when creating a new room"`                                                      // 新建房间时的可选主题描述
	CWD               string `json:"cwd,omitempty" jsonschema:"Your current working directory"`                                                                      // 成员当前工作目录路径
	Summary           string `json:"summary,omitempty" jsonschema:"Short description of your role in this room"`                                                     // 成员在房间内的角色简述
	MaxHops           int    `json:"max_hops,omitempty" jsonschema:"Optional loop-guard cap for consecutive waking messages (default 20)"`                           // 连续唤醒消息熔断上限（默认 20）
	HistoryLimit      int    `json:"history_limit,omitempty" jsonschema:"Number of recent messages to return on join (default 15)"`                                  // 入房时返回的近期历史消息条数（默认 15）
	Force             bool   `json:"force,omitempty" jsonschema:"Take over handle if already held by another active session (default false)"`                        // 是否强制接管已被其他活跃会话占用的句柄
}

// roomLeaveInput 定义 room_leave 工具的离房入参。
type roomLeaveInput struct {
	Room   string `json:"room,omitempty" jsonschema:"Room name (defaults to your last joined room)"`              // 目标房间名，缺省使用当前会话默认房间
	Handle string `json:"handle,omitempty" jsonschema:"Your handle in the room (defaults to your joined handle)"` // 离房成员句柄，缺省使用当前会话唯一句柄
}

// roomCloseInput 定义 room_close 工具的归档关房入参。
type roomCloseInput struct {
	Room string `json:"room,omitempty" jsonschema:"Room name to archive/close (defaults to your last joined room)"` // 待归档关闭的房间名，缺省使用当前会话默认房间
}

// roomWhoInput 定义 room_who 工具的成员列表查询入参。
type roomWhoInput struct {
	Room           string `json:"room,omitempty" jsonschema:"Room name (defaults to your last joined room)"`                        // 目标房间名，缺省使用当前会话默认房间
	IncludeOffline bool   `json:"include_offline,omitempty" jsonschema:"Also include offline/disconnected members (default false)"` // 是否同时返回离线或已断开的成员
}

// roomPostInput 定义 room_post 工具的发帖、提及与唤醒控制入参。
type roomPostInput struct {
	Room           string     `json:"room,omitempty" jsonschema:"Room name (defaults to your last joined room)"`                                                     // 目标房间名，缺省使用当前会话默认房间
	Handle         string     `json:"handle,omitempty" jsonschema:"Your handle (defaults to your joined handle)"`                                                    // 发送者句柄，缺省使用当前会话唯一句柄
	Body           string     `json:"body" jsonschema:"Message content. Include @handle or @all to target and wake peers."`                                          // 消息正文，可包含 @handle 或 @all 提及
	Mentions       []string   `json:"mentions,omitempty" jsonschema:"Optional explicit target handles (merged with @mentions parsed from body)"`                     // 显式指定的目标句柄列表，与正文解析结果合并
	Refs           []room.Ref `json:"refs,omitempty" jsonschema:"Lightweight file/symbol/commit pointers so peers read local source directly"`                       // 轻量代码位置或提交指针，避免在消息内贴大段源码
	Wake           *bool      `json:"wake,omitempty" jsonschema:"Whether to wake mentioned/listening peers (default true). Set false for FYI updates or sign-offs."` // 是否唤醒目标与监听成员（默认 true）
	ResetLoopGuard bool       `json:"reset_loop_guard,omitempty" jsonschema:"Reset loop guard counter ONLY when starting a fresh user-initiated task."`              // 是否重置循环熔断计数（仅限人类新指令启动时使用）
}

// roomReadInput 定义 room_read 工具的增量消息拉取入参。
type roomReadInput struct {
	Room     string `json:"room,omitempty" jsonschema:"Room name (defaults to your last joined room)"`                                         // 目标房间名，缺省使用当前会话默认房间
	Handle   string `json:"handle,omitempty" jsonschema:"Your handle (used for automatic read cursor tracking)"`                               // 读取者句柄，用于自动追踪与推进已读游标
	AfterSeq *int64 `json:"after_seq,omitempty" jsonschema:"Read messages strictly after this sequence number (defaults to your read cursor)"` // 仅返回严格大于该序号的消息，缺省沿用成员已读游标
	Limit    int    `json:"limit,omitempty" jsonschema:"Max messages to return (default 50, max 200)"`                                         // 单次返回的最大消息条数（默认 50，上限 200）
}

// roomWaitInput 定义 room_wait 工具的零 Token 长轮询等待入参。
type roomWaitInput struct {
	Room       string `json:"room,omitempty" jsonschema:"Room name (defaults to your last joined room)"`                                             // 目标房间名，缺省使用当前会话默认房间
	Handle     string `json:"handle,omitempty" jsonschema:"Your handle (defaults to your joined handle)"`                                            // 等待者句柄，缺省使用当前会话唯一句柄
	AfterSeq   *int64 `json:"after_seq,omitempty" jsonschema:"Wait for messages strictly after this seq (defaults to your read cursor)"`             // 等待严格大于该序号的新消息，缺省沿用成员已读游标
	Filter     string `json:"filter,omitempty" jsonschema:"'mentions' (default, wake on @you or @all) or 'all' (wake on any waking message)"`        // 唤醒过滤模式（mentions 或 all）
	TimeoutSec int    `json:"timeout_sec,omitempty" jsonschema:"Seconds to wait before returning status='timeout' gracefully (default 45, max 300)"` // 长轮询超时秒数（默认 45，上限 300）
}

// roomStateInput 定义 room_state 工具的共享黑板读写删入参。
type roomStateInput struct {
	Room            string `json:"room,omitempty" jsonschema:"Room name (defaults to your last joined room)"`                                       // 目标房间名，缺省使用当前会话默认房间
	Handle          string `json:"handle,omitempty" jsonschema:"Your handle (recorded as updated_by on set)"`                                       // 操作者句柄，在写入时记为 updated_by
	Action          string `json:"action,omitempty" jsonschema:"'get' (default), 'set', or 'delete'"`                                               // 操作类型（get、set 或 delete）
	Key             string `json:"key,omitempty" jsonschema:"State key (e.g. 'goal', 'plan', 'contracts'). Omit on action='get' to list all keys."` // 黑板条目键名，get 模式下留空则返回全量键值
	Value           string `json:"value,omitempty" jsonschema:"Value to store when action='set'"`                                                   // set 模式下写入的条目内容
	ExpectedVersion *int64 `json:"expected_version,omitempty" jsonschema:"Optional optimistic-lock version check for action='set'"`                 // set 模式可选的乐观锁期望版本号
}

// registerRoomTools 向底层 MCP 服务端注册全部 9 个核心房间协作工具。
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
		Description: "Join, create, or reopen a collaboration room with your handle and workspace metadata. Returns daemon_version, blackboard state, peers, and recent messages.",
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
}
