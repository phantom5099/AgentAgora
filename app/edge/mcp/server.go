// Package mcp 通过 stdio 与 Streamable HTTP 两种传输协议向异构 AI 宿主暴露 AgentAgora 工具。
// 独占设计秘密：按 MCP 会话追踪默认房间与句柄集合、共享连接多句柄歧义拦截以及工具安全注解封装。
package mcp

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/phantom5099/AgentAgora/app/domain/room"
	"github.com/phantom5099/AgentAgora/app/platform/paths"
)

// RoomBackend 定义核心 MCP 房间工具消费的窄后端接口，兼容进程内服务与回环 HTTP 客户端双实现。
type RoomBackend interface {
	// List 按过滤条件查询本地协作房间列表。
	List(ctx context.Context, req room.ListRequest) (room.ListResponse, error)
	// Join 加入、创建或重开协作房间并返回黑板与近期消息快照。
	Join(ctx context.Context, req room.JoinRequest) (room.JoinResponse, error)
	// Leave 退出指定协作房间并将当前成员标记为离线。
	Leave(ctx context.Context, req room.LeaveRequest) (room.LeaveResponse, error)
	// Close 非破坏性地归档关闭协作房间并唤醒全部阻塞等待者。
	Close(ctx context.Context, req room.CloseRequest) (room.CloseResponse, error)
	// Who 查询指定房间内的在线或全量成员状态。
	Who(ctx context.Context, req room.WhoRequest) (room.WhoResponse, error)
	// Post 向房间发送消息、解析 @ 提及并触发对应成员唤醒与投递回执。
	Post(ctx context.Context, req room.PostRequest) (room.PostResponse, error)
	// Read 增量读取指定游标之后的房间消息并推进成员已读游标。
	Read(ctx context.Context, req room.ReadRequest) (room.ReadResponse, error)
	// Wait 零 Token 长轮询等待新消息、关房通知或超时返回。
	Wait(ctx context.Context, req room.WaitRequest) (room.WaitResponse, error)
	// State 读取、写入或删除房间共享黑板上的键值条目。
	State(ctx context.Context, req room.StateRequest) (room.StateResponse, error)
	// Summon 经三阶段预检与回滚保障将另一个宿主的新会话召入协作房间。
	Summon(ctx context.Context, req room.SummonRequest) (room.SummonResponse, error)
	// DisconnectSession 在 MCP 会话断开时将该会话关联的全部成员标记为离线。
	DisconnectSession(ctx context.Context, sessionID string) error
}

// sessionMem 记录单个 MCP 会话的默认房间与已加入句柄集合，用于安全省略重复参数。
type sessionMem struct {
	// defaultRoom 为最近一次入房的默认房间名（受 Instance.mu 保护）。
	defaultRoom string
	// handlesByRoom 为按规范化房间名索引的已加入句柄集合（受 Instance.mu 保护）。
	handlesByRoom map[string]map[string]struct{}
	// lastSeenUnixNano 为最近一次活跃访问的 Unix 纳秒时间戳，用于空闲淘汰。
	lastSeenUnixNano atomic.Int64
}

// Instance 封装 *sdkmcp.Server，并线程安全地维护各 MCP 会话的房间与句柄默认态。
type Instance struct {
	// Server 为底层官方 Go MCP SDK 服务端实例。
	Server *sdkmcp.Server
	// rooms 为房间核心能力后端（涵盖全部 room_* 工具与会话断线注销）。
	rooms RoomBackend
	// fallbackSessionID 为 stdio 模式等无原生会话 ID 传输使用的进程级兜底会话标识。
	fallbackSessionID string

	// mu 保护 sessions 映射及各 sessionMem 内默认房间与句柄集合。
	mu sync.RWMutex
	// sessions 为按 MCP 会话 ID 索引的会话上下文缓存。
	sessions map[string]*sessionMem
}

// serverInstructions 为接入 MCP 客户端提供推荐协作流程说明（保持英文提示词与协议约定一致）。
const serverInstructions = `AgentAgora is a local cross-harness collaboration room on 127.0.0.1 for isolated AI coding sessions.
Recommended workflow:
1. Call room_list first to see active rooms and workspaces before creating a new one.
2. Call room_join to enter/create a room; pass room and handle explicitly when sharing an IDE MCP process.
3. Share structured plans/contracts in room_state with a concise summary; room_join and room_state(action='list') return page 1 (the 16 most recent lightweight indexes) plus page/total_pages/total_count/older_count (pass page=2..total_pages to jump to older pages at 32 entries/page) — call room_state(action='get', key=...) to read specific entries, and attach compact file/symbol refs on room_post instead of pasting large code blocks.
4. Mention specific peers with @handle in room_post to wake them; set wake=false for FYI updates or final sign-offs that need no reply.
5. Wait for replies with room_wait (0 tokens while waiting) or run 'agora listen --room <room> --as <handle> --once' in background.
6. Use room_summon to spawn a new session in another harness (e.g. codex, claude, opencode, gemini/antigravity-app, or manual) and bind its external_session_id for L3 auto-wake.
7. Call room_close when a task room is finished to archive it cleanly.`

// New 创建具体的 MCP 服务端实例并注册全部房间协作与跨宿主召入工具。
func New(rooms RoomBackend) *Instance {
	inst := &Instance{
		rooms:             rooms,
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
	return inst
}

// HTTPHandler 返回可挂载到本地守护进程的有状态 Streamable HTTP MCP 处理器。
func (i *Instance) HTTPHandler() http.Handler {
	return sdkmcp.NewStreamableHTTPHandler(func(_ *http.Request) *sdkmcp.Server {
		return i.Server
	}, &sdkmcp.StreamableHTTPOptions{
		SessionTimeout: 60 * time.Minute,
	})
}

// RunStdio 通过标准输入输出运行 JSON-RPC MCP 服务，保障 stdout 零日志污染并在退出时优雅注销兜底会话。
func (i *Instance) RunStdio(ctx context.Context) error {
	// stdio JSON-RPC 帧协议要求 stdout 严禁输出任何无关日志。
	log.SetOutput(os.Stderr)
	return i.runTransport(ctx, &sdkmcp.StdioTransport{})
}

// runTransport 在指定传输通道上运行 MCP 主循环，并在退出时以短超时上下文注销兜底会话的在线成员状态。
func (i *Instance) runTransport(ctx context.Context, transport sdkmcp.Transport) error {
	cleanCtx := context.WithoutCancel(ctx)
	defer func() {
		dctx, cancel := context.WithTimeout(cleanCtx, 2*time.Second)
		defer cancel()
		if err := i.rooms.DisconnectSession(dctx, i.fallbackSessionID); err != nil {
			log.Printf("[mcp] disconnect fallback session on exit: %v", err)
		}
	}()
	err := i.Server.Run(ctx, transport)
	if errors.Is(err, context.Canceled) || errors.Is(err, io.EOF) {
		return nil
	}
	return err
}

// newSessionID 生成带 sess_ 前缀的 96 位密码学随机会话标识符。
func newSessionID() string {
	var b [12]byte
	_, _ = rand.Read(b[:])
	return "sess_" + hex.EncodeToString(b[:])
}

// sessionIDFor 从工具调用请求提取 MCP 会话 ID，缺失时回退至实例兜底会话 ID。
func (i *Instance) sessionIDFor(req *sdkmcp.CallToolRequest) string {
	if req != nil && req.Session != nil {
		if id := strings.TrimSpace(req.Session.ID()); id != "" {
			return id
		}
	}
	return i.fallbackSessionID
}

// detectHarness 优先返回显式传入的宿主标识，否则从 MCP 初始化握手信息中自动识别客户端名称。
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

// rememberJoin 记录当前 MCP 会话最近加入的房间与句柄，并在会话表超阈值时淘汰过期条目并缩容重建 map。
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

// forgetJoin 在成员主动离房后清理对应句柄记忆，必要时切换默认房间或删除空会话条目。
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

// forgetRoom 在房间归档关闭后，从全部 MCP 会话缓存中移除该房间的默认引用与句柄记录。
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

// resolveRoomAndHandle 解析并规范化房间名与句柄默认值，并在共享连接存在多个句柄时拦截歧义调用。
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
		if norm, err := room.ParseRoomName(roomRaw); err == nil {
			for h := range sm.handlesByRoom[norm.String()] {
				knownHandles = append(knownHandles, h)
			}
			slices.Sort(knownHandles)
		}
	}
	i.mu.RUnlock()

	if roomRaw == "" {
		return "", "", fmt.Errorf("%w: room is required (call room_join first or pass room explicitly)", room.ErrInvalidArgument)
	}
	normRoom, err := room.ParseRoomName(roomRaw)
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
		parsedHandle, herr := room.ParseHandle(handle)
		if herr != nil {
			return "", "", herr
		}
		handle = parsedHandle.String()
	}
	return normRoom.String(), handle, nil
}

// boolPtr 返回布尔值指针，用于填充 MCP ToolAnnotations 的可选布尔提示字段。
func boolPtr(v bool) *bool { return &v }

// readOnlyAnn 构造本地只读 MCP 工具注解（只读、非破坏、非开放外部世界）。
func readOnlyAnn(title string) *sdkmcp.ToolAnnotations {
	return &sdkmcp.ToolAnnotations{
		Title:           title,
		ReadOnlyHint:    true,
		DestructiveHint: boolPtr(false),
		OpenWorldHint:   boolPtr(false),
	}
}

// localWriteAnn 构造本地写入 MCP 工具注解（非只读、非破坏、非开放外部世界，并标明幂等性）。
func localWriteAnn(title string, idempotent bool) *sdkmcp.ToolAnnotations {
	return &sdkmcp.ToolAnnotations{
		Title:           title,
		ReadOnlyHint:    false,
		DestructiveHint: boolPtr(false),
		IdempotentHint:  idempotent,
		OpenWorldHint:   boolPtr(false),
	}
}
