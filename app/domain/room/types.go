// 本文件定义协同房间领域的核心实体、请求/响应契约、召唤回滚快照以及持久化存储接口。
package room

import (
	"context"
	"time"
)

// Presence 表示由协议状态（活跃等待器、租约有效期与投递游标）实时推导的成员在线态。
type Presence string

const (
	// PresenceWaiting 表示成员当前持有活跃的 L1（room_wait）或 L2（agora listen）阻塞等待器。
	PresenceWaiting Presence = "waiting"
	// PresenceBusy 表示成员租约有效，且近 5 分钟内收到过新投递消息（LastDeliveredSeq > LastPostedSeq）尚未回复。
	PresenceBusy Presence = "busy"
	// PresenceActive 表示成员租约有效，当前未处于等待阻塞或待回复忙碌态。
	PresenceActive Presence = "active"
	// PresenceOffline 表示成员无活跃等待器且租约为空或已过期。
	PresenceOffline Presence = "offline"
)

// Room 表示一个协同房间实体及其 Loop Guard 熔断与软关闭生命周期状态。
type Room struct {
	// Name 为房间唯一规范化名称。
	Name string `json:"name"`
	// Topic 为房间主题说明，建房或原主题为空时可写入。
	Topic string `json:"topic,omitempty"`
	// Seq 为房内消息单调递增最新序号，空房为 0。
	Seq int64 `json:"seq"`
	// MaxHops 为 Loop Guard 允许的最大连续唤醒次数，小于等于 0 表示不限制。
	MaxHops int `json:"max_hops"`
	// ConsecutiveWakes 为当前累计的连续唤醒次数，恢复或重置时清零。
	ConsecutiveWakes int `json:"consecutive_wakes"`
	// Closed 标识房间是否已软关闭归档，新成员加入或发言时会自动重开。
	Closed bool `json:"closed"`
	// UpdatedAt 为房间最近一次状态或消息变更的 UTC 时间戳。
	UpdatedAt time.Time `json:"updated_at"`
}

// IsLoopGuardPaused 报告房间的连续唤醒次数是否已超过 MaxHops 阈值并进入熔断暂停态。
func (r Room) IsLoopGuardPaused() bool {
	return r.MaxHops > 0 && r.ConsecutiveWakes > r.MaxHops
}

// MemberBrief 是成员的精简摘要，用于房间列表展示与等待超时时的在线同伴提示。
type MemberBrief struct {
	// Handle 为成员规范化句柄。
	Handle string `json:"handle"`
	// Harness 为成员所属宿主标识（如 claude、codex、antigravity）。
	Harness string `json:"harness,omitempty"`
	// Presence 为实时推导的成员在线态。
	Presence Presence `json:"presence"`
	// CWD 为成员声明的工作目录路径。
	CWD string `json:"cwd,omitempty"`
	// Summary 为成员自述的分工或状态摘要。
	Summary string `json:"summary,omitempty"`
}

// Summary 是房间列表接口返回的单个房间概要信息。
type Summary struct {
	// Name 为房间规范化名称。
	Name string `json:"name"`
	// Topic 为房间主题。
	Topic string `json:"topic,omitempty"`
	// Seq 为房间当前最新消息序号。
	Seq int64 `json:"seq"`
	// LoopGuardPaused 标识房间是否处于 Loop Guard 熔断暂停状态。
	LoopGuardPaused bool `json:"loop_guard_paused,omitempty"`
	// OnlineMembers 为当前非离线成员的摘要列表。
	OnlineMembers []MemberBrief `json:"online_members"`
	// Workspaces 为房内成员去重后的工作区路径集合。
	Workspaces []string `json:"workspaces,omitempty"`
	// Closed 标识房间是否已软关闭归档。
	Closed bool `json:"closed"`
	// LastActivityAt 为房间最近一次活跃的 UTC 时间戳。
	LastActivityAt time.Time `json:"last_activity_at"`
}

// Member 表示房间参与者的会话身份、消息游标、租约与可选 L3 驱动绑定元数据。
type Member struct {
	// Room 为所属房间规范化名称。
	Room string `json:"room"`
	// Handle 为成员在房内的唯一规范化句柄。
	Handle string `json:"handle"`
	// SessionID 为当前接入的客户端/MCP 会话标识，用于同名冲突检测与断线离线。
	SessionID string `json:"session_id,omitempty"`
	// Harness 为成员所属宿主标识。
	Harness string `json:"harness,omitempty"`
	// Driver 为绑定的 L3 自动唤醒驱动名称，为空表示未绑定。
	Driver string `json:"driver,omitempty"`
	// ExternalSessionID 为外部宿主会话 ID，供 L3 唤醒续接同一会话。
	ExternalSessionID string `json:"external_session_id"`
	// WakePolicy 为成员生效的 L3 唤醒策略（"auto" 或 "manual"）。
	WakePolicy string `json:"wake_policy,omitempty"`
	// DriverMeta 为驱动相关的键值扩展元数据。
	DriverMeta map[string]string `json:"driver_meta,omitempty"`
	// CWD 为成员声明的工作目录路径。
	CWD string `json:"cwd,omitempty"`
	// Summary 为成员自述的职责或当前任务摘要。
	Summary string `json:"summary,omitempty"`
	// Presence 为服务层实时推导的在线态，不直接落库持久化。
	Presence Presence `json:"presence"`
	// ReadSeq 为成员已读取到的最大消息序号游标。
	ReadSeq int64 `json:"read_seq"`
	// LastDeliveredSeq 为经 Wait 投递给成员的最大消息序号，用于推导 busy 在线态。
	LastDeliveredSeq int64 `json:"last_delivered_seq,omitempty"`
	// LastPostedSeq 为成员最后一次发消息产生的序号，与 LastDeliveredSeq 比对判断忙碌态。
	LastPostedSeq int64 `json:"last_posted_seq"`
	// LastSeenAt 为成员最近一次心跳或操作的 UTC 时间戳。
	LastSeenAt time.Time `json:"last_seen_at"`
	// LeaseExpiresAt 为当前在线租约的 UTC 截止时间；为空表示已离线或处于待入房预注册态。
	LeaseExpiresAt *time.Time `json:"lease_expires_at,omitempty"`
	// LeftAt 为成员离场、断线、关房或租约过期的 UTC 时间戳，在线时为空。
	LeftAt *time.Time `json:"left_at,omitempty"`
	// LeaveReason 记录成员离线的因果原因（如 left、disconnected、room_closed、expired）。
	LeaveReason string `json:"leave_reason,omitempty"`
}

// Ref 表示附着在房间消息上的轻量代码、提交或链接指针引用。
type Ref struct {
	// Kind 为引用类别（如 file、commit、url）。
	Kind string `json:"kind"`
	// Target 为引用目标路径、提交哈希或地址。
	Target string `json:"target"`
	// Note 为针对该引用的简短说明。
	Note string `json:"note,omitempty"`
}

// Message 表示持久化的房间协作消息，按房内单调递增的 Seq 排序。
type Message struct {
	// Seq 为房内单调递增消息序号（从 1 开始）。
	Seq int64 `json:"seq"`
	// Room 为所属房间规范化名称。
	Room string `json:"room"`
	// SenderHandle 为发送者规范化句柄（系统召唤交接时为 "summon"）。
	SenderHandle string `json:"sender_handle"`
	// SenderHarness 为发送者所属宿主标识。
	SenderHarness string `json:"sender_harness,omitempty"`
	// Body 为消息正文文本。
	Body string `json:"body"`
	// Mentions 为解析去重后的目标句柄列表（可含 "all"）。
	Mentions []string `json:"mentions,omitempty"`
	// Refs 为附带的轻量引用指针列表。
	Refs []Ref `json:"refs,omitempty"`
	// Receipts 为针对各目标的即时投递与唤醒处置回执。
	Receipts []DeliveryReceipt `json:"receipts,omitempty"`
	// Wake 标识本条消息实际生效的唤醒意图（被 Loop Guard 抑制时落库为 false）。
	Wake bool `json:"wake"`
	// CreatedAt 为消息持久化的 UTC 创建时间戳。
	CreatedAt time.Time `json:"created_at"`
}

// MemberEvent 表示持久化在房间时间线上的成员离场或房间关闭生命周期事件。
type MemberEvent struct {
	// ID 为事件表自增主键，决定同一序号后的事件先后顺序。
	ID int64 `json:"id"`
	// Room 为所属房间规范化名称。
	Room string `json:"room"`
	// Handle 为关联成员句柄，房间级事件（如 room_closed）为空。
	Handle string `json:"handle,omitempty"`
	// Harness 为事件发生时成员所属宿主标识。
	Harness string `json:"harness,omitempty"`
	// Kind 为事件类型（如 left、disconnected、room_closed）。
	Kind string `json:"kind"`
	// AfterSeq 为事件发生时房间的最新消息序号，用于在时间线中与消息穿插对齐。
	AfterSeq int64 `json:"after_seq"`
	// CreatedAt 为事件发生的 UTC 时间戳。
	CreatedAt time.Time `json:"created_at"`
}

// DeliveryReceipt 记录单条消息对特定目标句柄的即时投递或唤醒处置回执。
type DeliveryReceipt struct {
	// Handle 为目标成员句柄。
	Handle string `json:"handle"`
	// Status 为处置状态码（如 woken、queued_busy、queued_active、offline、not_in_room 等）。
	Status string `json:"status"`
	// Note 为说明当前处置原因或结果的补充文本。
	Note string `json:"note,omitempty"`
}

// StateMeta 表示房间共享黑板条目的轻量元信息索引（不含正文 Value），用于入房冷启动、房间详情与目录列举。
type StateMeta struct {
	// Room 为所属房间规范化名称。
	Room string `json:"room"`
	// Key 为黑板条目唯一键名。
	Key string `json:"key"`
	// Summary 为作者可选填写的一句话摘要，允许为空。
	Summary string `json:"summary,omitempty"`
	// SizeBytes 为条目完整正文的 UTF-8 字节长度。
	SizeBytes int `json:"size_bytes"`
	// Lines 为条目完整正文的文本行数（空串为 0）。
	Lines int `json:"lines"`
	// Version 为单调递增的乐观锁版本号（新建为 1）。
	Version int64 `json:"version"`
	// UpdatedSeq 为房内单调递增的黑板更新序号，用于固定页码倒序分页（最近更新优先）与修订版本比对。
	UpdatedSeq int64 `json:"updated_seq"`
	// UpdatedBy 为最后修改该条目的成员句柄。
	UpdatedBy string `json:"updated_by,omitempty"`
	// UpdatedAt 为最后一次修改的 UTC 时间戳。
	UpdatedAt time.Time `json:"updated_at"`
}

// StateMetaPage 封装单页轻量黑板目录索引及其页码、总页数、房间总数与更早未展示计数。
type StateMetaPage struct {
	// Entries 为按 updated_seq 倒序排列的当前页轻量黑板索引（不含正文 Value）。
	Entries []StateMeta
	// Page 为当前 1-based 页码（第 1 页固定最近 16 条，第 2 页起固定每页 32 条）。
	Page int
	// TotalPages 为按固定分页规则计算的总页数（至少为 1）。
	TotalPages int
	// TotalCount 为房间当前共享黑板的条目总数。
	TotalCount int
	// OlderCount 为当前页之后尚未展示的更早黑板条目数量。
	OlderCount int
}

// StateEntry 表示房间共享黑板上带正文内容、摘要、体积元信息与乐观锁版本号的键值条目。
type StateEntry struct {
	// Room 为所属房间规范化名称。
	Room string `json:"room"`
	// Key 为黑板条目唯一键名。
	Key string `json:"key"`
	// Summary 为作者可选填写的一句话摘要，允许为空。
	Summary string `json:"summary,omitempty"`
	// Value 为条目存储的内容字符串（在 room_state get 分页场景下为当前行窗口切片）。
	Value string `json:"value"`
	// SizeBytes 为条目完整正文的 UTF-8 字节长度。
	SizeBytes int `json:"size_bytes"`
	// Lines 为条目完整正文的文本行数（空串为 0）。
	Lines int `json:"lines"`
	// Version 为单调递增的乐观锁版本号（新建为 1）。
	Version int64 `json:"version"`
	// UpdatedSeq 为房内单调递增的黑板更新序号。
	UpdatedSeq int64 `json:"updated_seq"`
	// UpdatedBy 为最后修改该条目的成员句柄。
	UpdatedBy string `json:"updated_by,omitempty"`
	// UpdatedAt 为最后一次修改的 UTC 时间戳。
	UpdatedAt time.Time `json:"updated_at"`
}

// --- 请求与响应契约 ---

// ListRequest 描述查询房间列表时的过滤条件。
type ListRequest struct {
	// IncludeEmpty 为真时包含无在线成员且无历史消息的空房间。
	IncludeEmpty bool `json:"include_empty,omitempty"`
	// IncludeClosed 为真时包含已软关闭归档的房间。
	IncludeClosed bool `json:"include_closed,omitempty"`
	// OnlyOnline 为真时仅返回至少有一名在线成员的房间。
	OnlyOnline bool `json:"only_online,omitempty"`
	// Workspace 按工作目录子串模糊匹配过滤关联房间。
	Workspace string `json:"workspace,omitempty"`
}

// ListResponse 封装房间列表查询结果。
type ListResponse struct {
	// DaemonVersion 为当前运行的守护进程版本号。
	DaemonVersion string `json:"daemon_version,omitempty"`
	// Rooms 为满足过滤条件的房间概要切片。
	Rooms []Summary `json:"rooms"`
}

// JoinRequest 描述加入、新建或重开房间时的入参。
type JoinRequest struct {
	// Room 为目标房间名（由服务层解析规范化）。
	Room string `json:"room"`
	// Handle 为成员句柄（由服务层解析规范化）。
	Handle string `json:"handle"`
	// SessionID 为当前接入会话 ID，用于检测同名活跃句柄占用冲突。
	SessionID string `json:"session_id,omitempty"`
	// Harness 为成员所属宿主名称。
	Harness string `json:"harness,omitempty"`
	// Driver 为可选绑定的 L3 驱动名称。
	Driver string `json:"driver,omitempty"`
	// ExternalSessionID 为可选绑定的外部宿主会话 ID。
	ExternalSessionID string `json:"external_session_id,omitempty"`
	// WakePolicy 为可选 L3 唤醒策略（"auto" 或 "manual"）。
	WakePolicy string `json:"wake_policy,omitempty"`
	// DriverMeta 为可选驱动扩展元数据，与已有记录合并保存。
	DriverMeta map[string]string `json:"driver_meta,omitempty"`
	// Topic 为房间主题，仅在新建房间或原主题为空时写入。
	Topic string `json:"topic,omitempty"`
	// CWD 为成员声明的工作目录路径。
	CWD string `json:"cwd,omitempty"`
	// Summary 为成员职责或任务摘要。
	Summary string `json:"summary,omitempty"`
	// MaxHops 为可选覆盖房间的 Loop Guard 最大连续唤醒阈值。
	MaxHops int `json:"max_hops,omitempty"`
	// HistoryLimit 为冷启动拉取的近期消息条数上限，非正数时默认 15。
	HistoryLimit int `json:"history_limit,omitempty"`
	// Force 为真时强制接管被其他活跃会话占用的同名句柄。
	Force bool `json:"force,omitempty"`
}

// JoinResponse 封装入房成功后返回的冷启动完整上下文快照。
type JoinResponse struct {
	// DaemonVersion 为当前守护进程版本号。
	DaemonVersion string `json:"daemon_version,omitempty"`
	// Room 为入房后的房间最新状态。
	Room Room `json:"room"`
	// Member 为当前调用方入房或续约后的成员状态。
	Member Member `json:"member"`
	// Peers 为房内除自身外的其他成员列表（附带实时在线态）。
	Peers []Member `json:"peers"`
	// State 为房间共享黑板第 1 页轻量目录索引（固定最近 16 条，按 updated_seq 倒序，不含正文 Value）。
	State []StateMeta `json:"state"`
	// StatePage 为当前返回的黑板目录页码（固定为 1）。
	StatePage int `json:"state_page"`
	// StateTotalPages 为房间共享黑板目录总页数（第 1 页 16 条，第 2 页起每页 32 条）。
	StateTotalPages int `json:"state_total_pages"`
	// StateTotal 为房间当前共享黑板的条目总数。
	StateTotal int `json:"state_total"`
	// StateOlderCount 为第 1 页之后尚未展示的更早共享黑板条目数量。
	StateOlderCount int `json:"state_older_count"`
	// RecentMessages 为按序号升序排列的近期历史消息。
	RecentMessages []Message `json:"recent_messages"`
}

// LeaveRequest 描述成员主动退出房间的请求参数。
type LeaveRequest struct {
	// Room 为目标房间名。
	Room string `json:"room"`
	// Handle 为退出成员的句柄。
	Handle string `json:"handle"`
}

// LeaveResponse 封装成员主动退出房间后的响应结果。
type LeaveResponse struct {
	// Room 为规范化后的房间名。
	Room string `json:"room"`
	// Handle 为规范化后的成员句柄。
	Handle string `json:"handle"`
}

// CloseRequest 描述非破坏性归档关闭房间的请求参数。
type CloseRequest struct {
	// Room 为目标房间名。
	Room string `json:"room"`
}

// CloseResponse 封装房间软关闭归档后的状态快照。
type CloseResponse struct {
	// DaemonVersion 为当前守护进程版本号。
	DaemonVersion string `json:"daemon_version,omitempty"`
	// Room 为关闭后的房间状态。
	Room Room `json:"room"`
}

// CloseInactiveResponse 返回批量归档闲置房间的执行结果。
type CloseInactiveResponse struct {
	// DaemonVersion 为当前守护进程版本号。
	DaemonVersion string `json:"daemon_version,omitempty"`
	// Closed 为本次归档关闭的房间名称列表。
	Closed []string `json:"closed"`
}

// ActiveWake 描述当前正在执行中的单条 L3 唤醒任务，用于房间详情实时状态展示。
type ActiveWake struct {
	// Room 为正在唤醒的房间名。
	Room string `json:"room"`
	// Handle 为正在被唤醒的目标成员句柄。
	Handle string `json:"handle"`
	// TargetSeq 为本轮唤醒追踪到的最新目标消息序号。
	TargetSeq int64 `json:"target_seq"`
	// Coalesced 表示运行期间是否合并了后续新消息，结束后需追加复核轮次。
	Coalesced bool `json:"coalesced"`
}

// WhoRequest 描述查询房间成员及在线态的请求参数。
type WhoRequest struct {
	// Room 为目标房间名。
	Room string `json:"room"`
	// IncludeOffline 为真时包含离线成员，否则仅返回在线成员。
	IncludeOffline bool `json:"include_offline,omitempty"`
}

// WhoResponse 封装房间成员在线态查询结果。
type WhoResponse struct {
	// DaemonVersion 为当前守护进程版本号。
	DaemonVersion string `json:"daemon_version,omitempty"`
	// Room 为房间当前状态。
	Room Room `json:"room"`
	// Members 为附带实时在线态的成员列表。
	Members []Member `json:"members"`
}

// DetailRequest 描述获取房间只读详情快照的请求参数（供 CLI `agora detail` 与内部 RPC 使用，黑板索引固定 16/32 分页）。
type DetailRequest struct {
	// Room 为目标房间名。
	Room string `json:"room"`
	// BeforeSeq 为可选向上翻页游标，仅拉取序号严格小于该值的历史消息。
	BeforeSeq *int64 `json:"before_seq,omitempty"`
	// HistoryLimit 为单次拉取的历史消息条数上限，非正数时默认 50。
	HistoryLimit int `json:"history_limit,omitempty"`
	// StatePage 为可选的 1-based 黑板目录页码（省略或 1 返回最近 16 条，2 及以上每页固定 32 条）。
	StatePage *int `json:"state_page,omitempty"`
}

// DetailResponse 将房间元数据、成员、固定分页黑板索引、历史消息与生命周期事件打包为单次只读响应。
type DetailResponse struct {
	// DaemonVersion 为当前守护进程版本号。
	DaemonVersion string `json:"daemon_version,omitempty"`
	// Room 为房间当前状态。
	Room Room `json:"room"`
	// Members 为房内全部成员列表（附带实时在线态与超时离场回填）。
	Members []Member `json:"members"`
	// State 为房间共享黑板当前页轻量目录索引（第 1 页固定最近 16 条，第 2 页起每页 32 条，按 updated_seq 倒序，不含正文 Value）。
	State []StateMeta `json:"state"`
	// StatePage 为当前返回的 1-based 黑板目录页码。
	StatePage int `json:"state_page"`
	// StateTotalPages 为房间共享黑板目录总页数（第 1 页 16 条，第 2 页起每页 32 条）。
	StateTotalPages int `json:"state_total_pages"`
	// StateTotal 为房间当前共享黑板的条目总数。
	StateTotal int `json:"state_total"`
	// StateOlderCount 为当前页之后尚未展示的更早共享黑板条目数量。
	StateOlderCount int `json:"state_older_count"`
	// RecentMessages 为当前分页窗口内按序号升序排列的消息列表。
	RecentMessages []Message `json:"recent_messages"`
	// Events 为与当前消息分页窗口对齐的成员离场与关房事件列表。
	Events []MemberEvent `json:"events,omitempty"`
	// HasMoreHistory 标识当前窗口之前是否还有更早的历史消息。
	HasMoreHistory bool `json:"has_more_history,omitempty"`
	// ActiveWakes 为当前房间正在执行中的 L3 自动唤醒状态列表。
	ActiveWakes []ActiveWake `json:"active_wakes"`
}

// ConsoleDetailRequest 描述 Web 控制台获取房间只读详情快照的请求参数（供 GET /api/v1/rooms/{room} 使用）。
type ConsoleDetailRequest struct {
	// Room 为目标房间名。
	Room string `json:"room"`
	// BeforeSeq 为可选向上翻页游标，仅拉取序号严格小于该值的历史消息。
	BeforeSeq *int64 `json:"before_seq,omitempty"`
	// HistoryLimit 为单次拉取的历史消息条数上限，非正数时默认 50。
	HistoryLimit int `json:"history_limit,omitempty"`
}

// ConsoleDetailResponse 面向 Web 控制台返回房间状态、成员、全量轻量黑板索引（不含正文 Value）、历史消息与活跃唤醒。
type ConsoleDetailResponse struct {
	// DaemonVersion 为当前守护进程版本号。
	DaemonVersion string `json:"daemon_version,omitempty"`
	// Room 为房间当前状态。
	Room Room `json:"room"`
	// Members 为房内全部成员列表（附带实时在线态与超时离场回填）。
	Members []Member `json:"members"`
	// State 为房间共享黑板的全部轻量目录索引（按 updated_seq 倒序，不含正文 Value，供人类控制台直接滚动与搜索）。
	State []StateMeta `json:"state"`
	// RecentMessages 为当前分页窗口内按序号升序排列的消息列表。
	RecentMessages []Message `json:"recent_messages"`
	// Events 为与当前消息分页窗口对齐的成员离场与关房事件列表。
	Events []MemberEvent `json:"events,omitempty"`
	// HasMoreHistory 标识当前窗口之前是否还有更早的历史消息。
	HasMoreHistory bool `json:"has_more_history,omitempty"`
	// ActiveWakes 为当前房间正在执行中的 L3 自动唤醒状态列表。
	ActiveWakes []ActiveWake `json:"active_wakes"`
}

// MemberMessagesResponse 仅包含指定房间和发送者的历史消息，不推进阅读游标。
type MemberMessagesResponse struct {
	// Messages 为当前页按房间序号升序排列的发言。
	Messages []Message `json:"messages"`
	// HasMoreHistory 表示同一发送者还有更早的发言。
	HasMoreHistory bool `json:"has_more_history"`
}

// FeedResponse 返回跨开放房间的近期全局消息，供 Web 控制台 Firehose 首屏加载。
type FeedResponse struct {
	// DaemonVersion 为当前守护进程版本号。
	DaemonVersion string `json:"daemon_version,omitempty"`
	// Messages 为按时间线升序排列的跨房近期消息。
	Messages []Message `json:"messages"`
}

// PostRequest 描述向房间发送消息并按需触发唤醒的请求参数。
type PostRequest struct {
	// Room 为目标房间名。
	Room string `json:"room"`
	// Handle 为发送者句柄。
	Handle string `json:"handle"`
	// SessionID 为发送者会话 ID，在发送者未入房自动补录时写入。
	SessionID string `json:"session_id,omitempty"`
	// Harness 为发送者宿主标识，为空时沿用已有成员记录。
	Harness string `json:"harness,omitempty"`
	// Body 为非空消息正文。
	Body string `json:"body"`
	// Mentions 为显式指定的目标句柄列表，将与正文 @handle 合并去重。
	Mentions []string `json:"mentions,omitempty"`
	// Refs 为附带的代码、提交或链接引用列表。
	Refs []Ref `json:"refs,omitempty"`
	// Wake 为可选唤醒标志指针；为空时默认 true，false 表示仅持久化不触发唤醒。
	Wake *bool `json:"wake,omitempty"`
	// ResetLoopGuard 为真时在发送前清零房间连续唤醒计数，解除 Loop Guard 熔断。
	ResetLoopGuard bool `json:"reset_loop_guard,omitempty"`
}

// PostResponse 封装消息持久化结果、投递回执与最新 Loop Guard 计数。
type PostResponse struct {
	// Message 为落库并附带回执后的完整消息实体。
	Message Message `json:"message"`
	// Receipts 为各目标成员及 filter=all 等待者的投递与唤醒回执列表。
	Receipts []DeliveryReceipt `json:"receipts"`
	// ConsecutiveWakes 为发送后房间最新的连续唤醒计数。
	ConsecutiveWakes int `json:"consecutive_wakes"`
	// MaxHops 为房间当前配置的 Loop Guard 阈值。
	MaxHops int `json:"max_hops"`
	// Warning 在消息唤醒被 Loop Guard 抑制时返回提示信息。
	Warning string `json:"warning,omitempty"`
}

// ReadRequest 描述增量读取房内消息并推进阅读游标的请求参数。
type ReadRequest struct {
	// Room 为目标房间名。
	Room string `json:"room"`
	// Handle 为可选读取者句柄，传入时会默认从其 ReadSeq 续读并更新游标或续约。
	Handle string `json:"handle,omitempty"`
	// AfterSeq 为可选显式起始序号，仅返回序号严格大于该值的消息。
	AfterSeq *int64 `json:"after_seq,omitempty"`
	// Limit 为单次拉取的消息条数上限。
	Limit int `json:"limit,omitempty"`
}

// ReadResponse 封装增量读消息的结果与游标推进信息。
type ReadResponse struct {
	// Room 为规范化后的房间名。
	Room string `json:"room"`
	// Messages 为按序号升序排列的增量消息列表。
	Messages []Message `json:"messages"`
	// NextCursor 为下一次增量读取应使用的游标序号。
	NextCursor int64 `json:"next_cursor"`
	// LatestSeq 为房间当前最新消息序号。
	LatestSeq int64 `json:"latest_seq"`
	// HasMore 标识本次受 Limit 截断后是否仍有未读消息。
	HasMore bool `json:"has_more"`
}

// WaitRequest 描述阻塞等待匹配消息的请求参数（支撑 L1 room_wait 与 L2 agora listen）。
type WaitRequest struct {
	// Room 为目标房间名。
	Room string `json:"room"`
	// Handle 为等待者句柄，尚未入房时会自动加入。
	Handle string `json:"handle"`
	// SessionID 为等待者会话 ID，自动入房时记录。
	SessionID string `json:"session_id,omitempty"`
	// AfterSeq 为可选起始游标，为空时沿用成员当前 ReadSeq（自动入房从 0 起）。
	AfterSeq *int64 `json:"after_seq,omitempty"`
	// Filter 为唤醒过滤模式，仅允许 "mentions"（默认）或 "all"。
	Filter string `json:"filter,omitempty"`
	// TimeoutSec 为最大阻塞秒数，非正数默认 45 秒，最大钳制为 300 秒。
	TimeoutSec int `json:"timeout_sec,omitempty"`
}

// WaitResponse 封装阻塞等待结束时的状态、投递消息与上下文提示。
type WaitResponse struct {
	// Status 为返回状态（"messages"、"timeout"、"room_closed" 或 "loop_guard_paused"）。
	Status string `json:"status"`
	// Room 为规范化后的房间名。
	Room string `json:"room"`
	// Messages 为命中唤醒时返回的增量消息切片（未命中时为空切片）。
	Messages []Message `json:"messages"`
	// NextCursor 为推进后的成员游标序号。
	NextCursor int64 `json:"next_cursor"`
	// LatestSeq 为返回时刻房间最新消息序号。
	LatestSeq int64 `json:"latest_seq"`
	// OnlinePeers 为超时或熔断暂停时附带的在线同伴摘要。
	OnlinePeers []MemberBrief `json:"online_peers,omitempty"`
	// Hint 为面向调用方的状态解释或下一步建议。
	Hint string `json:"hint,omitempty"`
}

// StateRequest 描述列举、读取、写入或删除房间共享黑板条目的请求参数。
type StateRequest struct {
	// Room 为目标房间名。
	Room string `json:"room"`
	// Handle 为操作者句柄，在 set 写入时记为 UpdatedBy。
	Handle string `json:"handle,omitempty"`
	// Action 为黑板动作，支持 "list"（默认）、"get"、"set" 与 "delete"。
	Action string `json:"action,omitempty"`
	// Key 为目标键名；get/set/delete 时必填，list 时禁止传入。
	Key string `json:"key,omitempty"`
	// Summary 为 set 操作可选填写的简短摘要（允许为空，上限 MaxStateSummaryBytes 字节）。
	Summary string `json:"summary,omitempty"`
	// Value 为 set 操作写入的值内容。
	Value string `json:"value,omitempty"`
	// ExpectedVersion 为 set 操作的可选乐观锁期望版本号，不匹配则返回 ErrVersionConflict。
	ExpectedVersion *int64 `json:"expected_version,omitempty"`
	// StartLine 为 get 操作可选的 1-based 起始行号，非正数时默认从第 1 行开始。
	StartLine int `json:"start_line,omitempty"`
	// MaxLines 为 get 操作可选的单次最大返回行数，0 或省略表示不限制并返回至文末。
	MaxLines int `json:"max_lines,omitempty"`
	// Page 为 list 操作可选的 1-based 页码（省略或 1 返回最近 16 条，2 及以上每页固定 32 条）。
	Page *int `json:"page,omitempty"`
}

// StateResponse 封装共享黑板列举、读取、写入或删除操作的返回结果。
type StateResponse struct {
	// Room 为规范化后的房间名。
	Room string `json:"room"`
	// Entries 为 action="list" 返回的按 updated_seq 倒序轻量黑板目录索引（不含正文 Value）。
	Entries []StateMeta `json:"entries,omitempty"`
	// Page 为 action="list" 当前返回的 1-based 页码。
	Page int `json:"page,omitempty"`
	// TotalPages 为 action="list" 按固定分页（第 1 页 16 条，后续每页 32 条）计算的总页数。
	TotalPages int `json:"total_pages,omitempty"`
	// TotalCount 为 action="list" 时房间共享黑板的条目总数。
	TotalCount int `json:"total_count,omitempty"`
	// OlderCount 为 action="list" 时当前页之后尚未展示的更早黑板条目数量。
	OlderCount int `json:"older_count,omitempty"`
	// Entry 为 action="get" 返回的单键条目指针（不存在时为 nil）。
	Entry *StateEntry `json:"entry,omitempty"`
	// Meta 为 action="set" 写入成功后返回的轻量元信息指针（不回显正文 Value）。
	Meta *StateMeta `json:"meta,omitempty"`
	// StartLine 为 action="get" 本次返回正文对应的 1-based 起始行号（空正文或超出范围时为 0）。
	StartLine int `json:"start_line,omitempty"`
	// EndLine 为 action="get" 本次返回正文对应的 1-based 结束行号（空正文或超出范围时为 0）。
	EndLine int `json:"end_line,omitempty"`
	// HasMore 标识 action="get" 受行窗口截断后是否仍有未读后续行。
	HasMore bool `json:"has_more,omitempty"`
	// Deleted 标识 action="delete" 是否实际移除了既有条目。
	Deleted bool `json:"deleted,omitempty"`
}

// ResumeRequest 描述恢复房间 Loop Guard 熔断状态的请求参数。
type ResumeRequest struct {
	// Room 为目标房间名。
	Room string `json:"room"`
	// MaxHops 为可选新的最大连续唤醒阈值，正数时同步更新。
	MaxHops int `json:"max_hops,omitempty"`
}

// ResumeResponse 封装 Loop Guard 恢复后的房间状态。
type ResumeResponse struct {
	// Room 为计数清零并更新配置后的房间快照。
	Room Room `json:"room"`
}

// SummonRequest 描述将外部 Harness 新会话召入指定房间的请求参数。
type SummonRequest struct {
	// Room 为目标协同房间名称。
	Room string `json:"room"`
	// Handle 为分配给被召入成员的房间句柄名。
	Handle string `json:"handle"`
	// CallerHandle 为可选的发起召入方句柄，用于记录交接消息发送者。
	CallerHandle string `json:"caller_handle,omitempty"`
	// Driver 为目标驱动名或别名（如 codex、claude、gemini）。
	Driver string `json:"driver"`
	// Prompt 为下发给新会话的首轮任务指令文本。
	Prompt string `json:"prompt"`
	// CWD 为被召入会话的工作目录，留空时回退至当前进程目录。
	CWD string `json:"cwd,omitempty"`
	// Model 为可选的模型覆盖参数，写入模板变量与驱动元数据。
	Model string `json:"model,omitempty"`
	// BaseURL 为可选的本地 HTTP 驱动基准地址覆盖值。
	BaseURL string `json:"base_url,omitempty"`
	// WakePolicy 为可选唤醒策略（"auto" 或 "manual"），留空时按驱动是否支持唤醒自动推导。
	WakePolicy string `json:"wake_policy,omitempty"`
}

// SummonResponse 返回三阶段召入的执行结果、绑定的外部会话 ID 与入队交接消息序号。
type SummonResponse struct {
	// DaemonVersion 为执行本次召入的守护进程版本号。
	DaemonVersion string `json:"daemon_version,omitempty"`
	// Status 为召入状态（如 "spawned"、"spawning" 或 "manual_invite_required"）。
	Status string `json:"status"`
	// Room 为规范化后的目标房间名。
	Room string `json:"room"`
	// Handle 为规范化后的被召入成员句柄。
	Handle string `json:"handle"`
	// Driver 为解析别名后的规范驱动主名称。
	Driver string `json:"driver"`
	// ExternalSessionID 为已捕获或预分配的外部会话 ID，异步捕获场景可能暂为空。
	ExternalSessionID string `json:"external_session_id,omitempty"`
	// MessageSeq 为阶段 B 写入房间的交接提示消息序号。
	MessageSeq int64 `json:"message_seq"`
	// InvitePrompt 为手动模式驱动生成的复制粘贴邀请提示词。
	InvitePrompt string `json:"invite_prompt,omitempty"`
	// Note 为补充说明信息（如后台异步绑定提示或手动操作指引）。
	Note string `json:"note,omitempty"`
}

// SummonStaging 保存召唤阶段 B 的预注册快照，供阶段 C 同步启动失败时干净回滚（PrevMember == nil 表示本次新建）。
type SummonStaging struct {
	// Room 为被召唤目标所属的规范化房间名。
	Room RoomName
	// Handle 为被召唤目标的规范化成员句柄。
	Handle Handle
	// MessageSeq 为阶段 B 写入的交接消息序号，用于回滚删除与游标校准。
	MessageSeq int64
	// PrevMember 为预注册前目标成员的既有快照；为 nil 表示目标成员系本次新建。
	PrevMember *Member
	// PrevCaller 为预注册前召唤发起者的成员快照，用于回滚发起者发言与阅读游标。
	PrevCaller *Member
}

// StagedSummonInput 是经服务层边界校验并铅封后的召唤预注册载荷，由 Store.StageSummon 消费。
type StagedSummonInput struct {
	// Room 为已铅封的规范化房间名。
	Room RoomName
	// Handle 为已铅封的被召唤目标句柄。
	Handle Handle
	// CallerHandle 为已铅封的召唤发起者句柄（零值表示系统发起或与目标同句柄）。
	CallerHandle Handle
	// Driver 为规范化小写驱动名称。
	Driver string
	// ExternalSessionID 为去空白后的外部宿主会话 ID。
	ExternalSessionID string
	// WakePolicy 为已铅封的 L3 唤醒策略。
	WakePolicy WakePolicy
	// DriverMeta 为驱动扩展元数据映射。
	DriverMeta map[string]string
	// CWD 为目标工作目录路径。
	CWD string
	// HandoffBody 为初始交接消息正文。
	HandoffBody string
	// ReceiptStatus 为去空白后的初始回执状态码。
	ReceiptStatus string
}

// JoinInput 是经服务层边界校验并铅封后的入房载荷，由 Store.JoinMember 消费。
type JoinInput struct {
	// Room 为已铅封的规范化房间名。
	Room RoomName
	// Handle 为已铅封的规范化成员句柄。
	Handle Handle
	// SessionID 为当前接入会话 ID。
	SessionID string
	// Harness 为成员所属宿主名称。
	Harness string
	// Driver 为规范化小写 L3 驱动名称。
	Driver string
	// ExternalSessionID 为去空白后的外部宿主会话 ID。
	ExternalSessionID string
	// WakePolicy 为可选覆盖的已铅封唤醒策略指针；为 nil 时沿用成员既有策略。
	WakePolicy *WakePolicy
	// DriverMeta 为需合并写入的驱动扩展元数据。
	DriverMeta map[string]string
	// Topic 为去空白后的房间主题。
	Topic string
	// CWD 为成员工作目录路径。
	CWD string
	// Summary 为成员职责或任务摘要。
	Summary string
	// MaxHops 为可选更新的 Loop Guard 最大连续唤醒次数。
	MaxHops int
	// Force 为真时允许强制接管同名活跃会话。
	Force bool
}

// PostInput 是经服务层边界校验并铅封后的发消息载荷，由 Store.PostMessage 消费。
type PostInput struct {
	// Room 为已铅封的规范化房间名。
	Room RoomName
	// Handle 为已铅封的发送者句柄。
	Handle Handle
	// SessionID 为发送者会话 ID。
	SessionID string
	// Harness 为发送者宿主标识。
	Harness string
	// Body 为去空白后的非空消息正文。
	Body string
	// Mentions 为解析去重后的目标提及句柄列表。
	Mentions []string
	// Refs 为附带引用列表（保证非 nil）。
	Refs []Ref
	// Wake 为调用方期望的唤醒标志。
	Wake bool
	// ResetLoopGuard 为真时在发消息前清零房间的连续唤醒计数。
	ResetLoopGuard bool
}

// Store 定义 room.Service 所需的持久化存储契约（由 room/sqlite 适配器实现）。
// 所有房间名、成员句柄与唤醒策略均已在服务边界解析为真铅封值对象。
type Store interface {
	// EnsureRoom 确保房间存在（不存在则新建），并在 reopen 为真时重新打开已归档房间。
	EnsureRoom(ctx context.Context, rn RoomName, topic string, maxHops int, reopen bool) (Room, error)
	// GetRoom 按规范化房间名查询房间记录，不存在时返回 ErrRoomNotFound。
	GetRoom(ctx context.Context, rn RoomName) (Room, error)
	// ListRooms 返回全部房间记录，按最近活跃时间倒序排列。
	ListRooms(ctx context.Context) ([]Room, error)
	// CloseRoom 事务性地将房间标记为已关闭、清理成员在线租约并记录关房事件。
	CloseRoom(ctx context.Context, rn RoomName) (Room, error)
	// ResumeRoom 清零房间的连续唤醒计数，并在 maxHops > 0 时同步更新熔断阈值。
	ResumeRoom(ctx context.Context, rn RoomName, maxHops int) (Room, error)

	// JoinMember 在房内新增或续约成员租约（必要时自动建房或重开房间），并借助 isWaiting 检测活跃冲突。
	JoinMember(ctx context.Context, in JoinInput, isWaiting func(rn RoomName, h Handle) bool) (Room, Member, error)
	// GetMember 查询房内指定成员记录，不存在时返回 ErrMemberNotFound。
	GetMember(ctx context.Context, rn RoomName, h Handle) (Member, error)
	// ListMembers 列出房内全部成员记录，按句柄字典序升序排列。
	ListMembers(ctx context.Context, rn RoomName) ([]Member, error)
	// TouchMember 刷新指定成员的活跃时间与在线租约截止时间。
	TouchMember(ctx context.Context, rn RoomName, h Handle) error
	// LeaveMember 将在线成员标记为主动离开、清空租约并写入离场事件。
	LeaveMember(ctx context.Context, rn RoomName, h Handle) error
	// DisconnectSession 将绑定到指定会话 ID 的全部活跃成员标记为断线离线，返回受影响的房间列表。
	DisconnectSession(ctx context.Context, sessionID string) ([]RoomName, error)
	// SetMemberDriverBinding 更新既有成员的 L3 驱动名、外部会话 ID、唤醒策略与合并后的驱动元数据。
	SetMemberDriverBinding(ctx context.Context, rn RoomName, h Handle, drv, extSessionID string, wakePolicy *WakePolicy, meta map[string]string) error
	// ListMemberEvents 按序号区间查询房内成员离场与关房事件，返回按时间正序排列的切片。
	ListMemberEvents(ctx context.Context, rn RoomName, minSeq, maxSeq int64, limit int) ([]MemberEvent, error)

	// StageSummon 在单事务内预注册无租约待入房成员并追加初始交接消息，返回回滚快照与消息实体。
	StageSummon(ctx context.Context, in StagedSummonInput) (SummonStaging, Message, error)
	// RollbackSummon 在召唤同步窗口启动失败且目标尚未接入时，原子撤销预注册成员、交接消息与发起者游标。
	RollbackSummon(ctx context.Context, st SummonStaging) error

	// PostMessage 在单事务内推进房间序号、判定 Loop Guard 抑制、持久化消息并刷新发送者游标与租约。
	PostMessage(ctx context.Context, in PostInput) (Message, Room, bool, error)
	// UpdateMessageReceipts 将已落库消息的即时投递回执持久化写回消息记录。
	UpdateMessageReceipts(ctx context.Context, rn RoomName, seq int64, receipts []DeliveryReceipt) error
	// ReadMessages 读取房内序号严格大于 afterSeq 的增量消息，同时返回房间最新序号与是否被截断标志。
	ReadMessages(ctx context.Context, rn RoomName, afterSeq int64, limit int) ([]Message, int64, bool, error)
	// RecentMessages 拉取房内近期历史消息（支持按 beforeSeq 向上翻页），返回按序号升序排列的消息与是否还有更早历史。
	RecentMessages(ctx context.Context, rn RoomName, beforeSeq int64, limit int) ([]Message, bool, error)
	// RecentMessagesBySender 按发送者筛选后再分页，序号无需连续。
	RecentMessagesBySender(ctx context.Context, rn RoomName, sender Handle, beforeSeq int64, limit int) ([]Message, bool, error)
	// RecentGlobalMessages 拉取所有未关闭房间的近期跨房消息，按写入顺序升序返回。
	RecentGlobalMessages(ctx context.Context, limit int) ([]Message, error)
	// AdvanceCursor 单调推进成员的阅读游标（delivered 为真时同步推进投递游标）并续约在线租约。
	AdvanceCursor(ctx context.Context, rn RoomName, h Handle, seq int64, delivered bool) error

	// ListStateMeta 按 updated_seq 倒序列出房间共享黑板的轻量目录索引（支持固定 16/32 分页或 Web 全量模式，不含正文 Value）。
	ListStateMeta(ctx context.Context, rn RoomName, q StateQuery) (StateMetaPage, error)
	// GetState 读取房间共享黑板的单个键值完整条目，不存在时返回 ErrStateNotFound。
	GetState(ctx context.Context, rn RoomName, key string) (StateEntry, error)
	// SetState 在事务内校验可选乐观锁版本并覆盖写入黑板正文与摘要，返回新版本轻量元信息。
	SetState(ctx context.Context, rn RoomName, key, value, summary string, updatedBy Handle, expectedVersion *int64) (StateMeta, error)
	// DeleteState 删除房间共享黑板中的指定键，返回是否实际删除了既有记录。
	DeleteState(ctx context.Context, rn RoomName, key string) (bool, error)
}
