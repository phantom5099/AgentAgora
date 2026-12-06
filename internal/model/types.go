package model

import "time"

// Presence represents the protocol-derived live status of a room member.
type Presence string

const (
	PresenceWaiting Presence = "waiting" // Actively blocked in room_wait (L1) or agora listen (L2)
	PresenceBusy    Presence = "busy"    // Received a targeted message recently and has not yet replied/waited
	PresenceActive  Presence = "active"  // Online within lease TTL
	PresenceOffline Presence = "offline" // Explicitly left, disconnected, or lease expired
)

// Room represents a shared collaboration space.
type Room struct {
	Name             string    `json:"name"`
	Topic            string    `json:"topic,omitempty"`
	Seq              int64     `json:"seq"`
	MaxHops          int       `json:"max_hops"`
	ConsecutiveWakes int       `json:"consecutive_wakes"`
	LoopGuardPaused  bool      `json:"loop_guard_paused"`
	CreatedAt        time.Time `json:"created_at"`
	UpdatedAt        time.Time `json:"updated_at"`
}

// MemberBrief is a compact member summary used in room listings and bootstrap responses.
type MemberBrief struct {
	Handle   string   `json:"handle"`
	Harness  string   `json:"harness,omitempty"`
	Presence Presence `json:"presence"`
	CWD      string   `json:"cwd,omitempty"`
	Branch   string   `json:"branch,omitempty"`
	Summary  string   `json:"summary,omitempty"`
}

// RoomSummary is returned by room_list.
type RoomSummary struct {
	Name            string        `json:"name"`
	Topic           string        `json:"topic,omitempty"`
	Seq             int64         `json:"seq"`
	MessageCount    int64         `json:"message_count"`
	OnlineCount     int           `json:"online_count"`
	OnlineMembers   []MemberBrief `json:"online_members"`
	Workspaces      []string      `json:"workspaces,omitempty"`
	LoopGuardPaused bool          `json:"loop_guard_paused"`
	LastActivityAt  time.Time     `json:"last_activity_at"`
}

// Member represents a session's membership inside a room.
type Member struct {
	Room              string            `json:"room"`
	Handle            string            `json:"handle"`
	SessionID         string            `json:"session_id,omitempty"`
	Harness           string            `json:"harness,omitempty"`
	Driver            string            `json:"driver,omitempty"`
	ExternalSessionID string            `json:"external_session_id,omitempty"`
	WakePolicy        string            `json:"wake_policy,omitempty"` // "manual" (default) or "auto"
	DriverMeta        map[string]string `json:"driver_meta,omitempty"`
	CWD               string            `json:"cwd,omitempty"`
	Branch            string            `json:"branch,omitempty"`
	Summary           string            `json:"summary,omitempty"`
	Presence          Presence          `json:"presence"`
	ReadSeq           int64             `json:"read_seq"`
	AckedSeq          int64             `json:"acked_seq"`
	LastDeliveredSeq  int64             `json:"last_delivered_seq,omitempty"`
	LastPostedSeq     int64             `json:"last_posted_seq,omitempty"`
	JoinedAt          time.Time         `json:"joined_at"`
	LastSeenAt        time.Time         `json:"last_seen_at"`
	LeaseExpiresAt    time.Time         `json:"lease_expires_at"`
	Offline           bool              `json:"offline"`
}

// Ref is a lightweight pointer attached to a message so peers can read local files directly
// instead of pasting large code blobs into chat.
type Ref struct {
	Kind   string `json:"kind"`             // file, symbol, commit, diff, url, other
	Target string `json:"target"`           // e.g. "internal/auth/jwt.go:12-48" or commit SHA
	Note   string `json:"note,omitempty"`   // short context for why this ref matters
}

// Message is a durable room message ordered by monotonic per-room Seq.
type Message struct {
	Seq           int64     `json:"seq"`
	Room          string    `json:"room"`
	ThreadID      string    `json:"thread_id,omitempty"`
	SenderHandle  string    `json:"sender_handle"`
	SenderHarness string    `json:"sender_harness,omitempty"`
	Kind          string    `json:"kind"` // chat, decision, handoff, system
	Body          string    `json:"body"`
	Mentions      []string  `json:"mentions,omitempty"`
	Refs          []Ref     `json:"refs,omitempty"`
	Wake          bool      `json:"wake"`
	CreatedAt     time.Time `json:"created_at"`
}

// DeliveryReceipt reports immediate delivery/wake feedback for each target of room_post.
type DeliveryReceipt struct {
	Handle string `json:"handle"`
	Status string `json:"status"` // woken, queued_busy, queued_active, offline, not_in_room, suppressed_loop_guard, no_wake
	Note   string `json:"note,omitempty"`
}

// StateEntry is a versioned key-value item on a room's shared blackboard.
type StateEntry struct {
	Room      string    `json:"room"`
	Key       string    `json:"key"`
	Value     string    `json:"value"`
	Version   int64     `json:"version"`
	UpdatedBy string    `json:"updated_by,omitempty"`
	UpdatedAt time.Time `json:"updated_at"`
}

// FileClaim is an advisory TTL-bound lease signaling that a member is editing matching paths.
type FileClaim struct {
	ID        int64     `json:"id"`
	Room      string    `json:"room"`
	Handle    string    `json:"handle"`
	Pattern   string    `json:"pattern"`
	Reason    string    `json:"reason,omitempty"`
	CreatedAt time.Time `json:"created_at"`
	ExpiresAt time.Time `json:"expires_at"`
}

// --- API Request / Response DTOs ---

type ListRoomsRequest struct {
	IncludeEmpty bool   `json:"include_empty,omitempty"`
	Workspace    string `json:"workspace,omitempty"`
}

type ListRoomsResponse struct {
	Rooms []RoomSummary `json:"rooms"`
}

type JoinRoomRequest struct {
	Room              string            `json:"room"`
	Handle            string            `json:"handle"`
	SessionID         string            `json:"session_id,omitempty"`
	Harness           string            `json:"harness,omitempty"`
	Driver            string            `json:"driver,omitempty"`
	ExternalSessionID string            `json:"external_session_id,omitempty"`
	WakePolicy        string            `json:"wake_policy,omitempty"`
	DriverMeta        map[string]string `json:"driver_meta,omitempty"`
	Topic             string            `json:"topic,omitempty"`
	CWD               string            `json:"cwd,omitempty"`
	Branch            string            `json:"branch,omitempty"`
	Summary           string            `json:"summary,omitempty"`
	MaxHops           int               `json:"max_hops,omitempty"`
	HistoryLimit      int               `json:"history_limit,omitempty"`
	Force             bool              `json:"force,omitempty"`
}

type JoinRoomResponse struct {
	Room           Room         `json:"room"`
	Member         Member       `json:"member"`
	Peers          []Member     `json:"peers"`
	State          []StateEntry `json:"state"`
	RecentMessages []Message    `json:"recent_messages"`
	FileClaims     []FileClaim  `json:"file_claims"`
	Cursor         int64        `json:"cursor"`
}

type LeaveRoomRequest struct {
	Room      string `json:"room"`
	Handle    string `json:"handle"`
	SessionID string `json:"session_id,omitempty"`
}

type LeaveRoomResponse struct {
	Room           string `json:"room"`
	Handle         string `json:"handle"`
	ReleasedClaims int    `json:"released_claims"`
}

type WhoRequest struct {
	Room           string `json:"room"`
	IncludeOffline bool   `json:"include_offline,omitempty"`
}

type WhoResponse struct {
	Room       Room        `json:"room"`
	Members    []Member    `json:"members"`
	FileClaims []FileClaim `json:"file_claims"`
}

type PostMessageRequest struct {
	Room           string   `json:"room"`
	Handle         string   `json:"handle"`
	SessionID      string   `json:"session_id,omitempty"`
	Harness        string   `json:"harness,omitempty"`
	ThreadID       string   `json:"thread_id,omitempty"`
	Kind           string   `json:"kind,omitempty"`
	Body           string   `json:"body"`
	Mentions       []string `json:"mentions,omitempty"`
	Refs           []Ref    `json:"refs,omitempty"`
	Wake           *bool    `json:"wake,omitempty"`
	ResetLoopGuard bool     `json:"reset_loop_guard,omitempty"`
}

type PostMessageResponse struct {
	Message          Message           `json:"message"`
	Receipts         []DeliveryReceipt `json:"receipts"`
	LoopGuardPaused  bool              `json:"loop_guard_paused"`
	ConsecutiveWakes int               `json:"consecutive_wakes"`
	MaxHops          int               `json:"max_hops"`
	Warning          string            `json:"warning,omitempty"`
}

type ReadMessagesRequest struct {
	Room     string `json:"room"`
	Handle   string `json:"handle,omitempty"`
	AfterSeq *int64 `json:"after_seq,omitempty"`
	ThreadID string `json:"thread_id,omitempty"`
	Limit    int    `json:"limit,omitempty"`
	Ack      *bool  `json:"ack,omitempty"`
}

type ReadMessagesResponse struct {
	Room       string    `json:"room"`
	Messages   []Message `json:"messages"`
	NextCursor int64     `json:"next_cursor"`
	LatestSeq  int64     `json:"latest_seq"`
	HasMore    bool      `json:"has_more"`
}

type WaitRequest struct {
	Room       string `json:"room"`
	Handle     string `json:"handle"`
	SessionID  string `json:"session_id,omitempty"`
	AfterSeq   *int64 `json:"after_seq,omitempty"`
	Filter     string `json:"filter,omitempty"` // "mentions" (default) or "all"
	ThreadID   string `json:"thread_id,omitempty"`
	TimeoutSec int    `json:"timeout_sec,omitempty"`
	Ack        *bool  `json:"ack,omitempty"`
}

type WaitResponse struct {
	Status          string        `json:"status"` // "messages", "timeout", "loop_guard_paused"
	Room            string        `json:"room"`
	Messages        []Message     `json:"messages,omitempty"`
	NextCursor      int64         `json:"next_cursor"`
	LatestSeq       int64         `json:"latest_seq"`
	OnlinePeers     []MemberBrief `json:"online_peers,omitempty"`
	LoopGuardPaused bool          `json:"loop_guard_paused"`
	Hint            string        `json:"hint,omitempty"`
}

type StateRequest struct {
	Room            string `json:"room"`
	Handle          string `json:"handle,omitempty"`
	Action          string `json:"action"` // "get", "set", "delete"
	Key             string `json:"key,omitempty"`
	Value           string `json:"value,omitempty"`
	ExpectedVersion *int64 `json:"expected_version,omitempty"`
}

type StateResponse struct {
	Room    string       `json:"room"`
	Entries []StateEntry `json:"entries,omitempty"`
	Entry   *StateEntry  `json:"entry,omitempty"`
	Deleted bool         `json:"deleted,omitempty"`
}

type FileClaimRequest struct {
	Room       string   `json:"room"`
	Handle     string   `json:"handle,omitempty"`
	Action     string   `json:"action"` // "claim", "release", "list"
	Patterns   []string `json:"patterns,omitempty"`
	Reason     string   `json:"reason,omitempty"`
	TTLSeconds int      `json:"ttl_seconds,omitempty"`
}

type FileClaimConflict struct {
	RequestedPattern string    `json:"requested_pattern"`
	ExistingClaim    FileClaim `json:"existing_claim"`
}

type FileClaimResponse struct {
	Room      string              `json:"room"`
	Claims    []FileClaim         `json:"claims"`
	Conflicts []FileClaimConflict `json:"conflicts,omitempty"`
	Released  int                 `json:"released,omitempty"`
}

type ResumeRoomRequest struct {
	Room    string `json:"room"`
	MaxHops int    `json:"max_hops,omitempty"`
}

type ResumeRoomResponse struct {
	Room Room `json:"room"`
}

type DisconnectSessionRequest struct {
	SessionID string `json:"session_id"`
}

type DriverStatus struct {
	Name           string `json:"name"`
	Description    string `json:"description,omitempty"`
	Mode           string `json:"mode"` // "exec", "http", "manual"
	Available      bool   `json:"available"`
	ResolvedTarget string `json:"resolved_target,omitempty"`
	SupportsSpawn  bool   `json:"supports_spawn"`
	SupportsWake   bool   `json:"supports_wake"`
	Note           string `json:"note,omitempty"`
}

type ListDriversResponse struct {
	Drivers []DriverStatus `json:"drivers"`
}

type SummonRequest struct {
	Room         string `json:"room"`
	Handle       string `json:"handle"`
	CallerHandle string `json:"caller_handle,omitempty"`
	Driver       string `json:"driver"`
	Prompt       string `json:"prompt"`
	CWD          string `json:"cwd,omitempty"`
	Branch       string `json:"branch,omitempty"`
	Model        string `json:"model,omitempty"`
	BaseURL      string `json:"base_url,omitempty"`
	WakePolicy   string `json:"wake_policy,omitempty"` // default "auto" when driver supports wake
}

type SummonResponse struct {
	Status            string `json:"status"` // "spawned", "spawning", "manual_invite_required"
	Room              string `json:"room"`
	Handle            string `json:"handle"`
	Driver            string `json:"driver"`
	ExternalSessionID string `json:"external_session_id,omitempty"`
	MessageSeq        int64  `json:"message_seq"`
	InvitePrompt      string `json:"invite_prompt,omitempty"`
	Note              string `json:"note,omitempty"`
}

type SyncEnvRequest struct {
	Env map[string]string `json:"env"`
}

type StatusResponse struct {
	Version    string        `json:"version"`
	PID        int           `json:"pid"`
	StartedAt  time.Time     `json:"started_at"`
	DataDir    string        `json:"data_dir"`
	RoomCount  int           `json:"room_count"`
	OnlineCount int          `json:"online_count"`
	Rooms      []RoomSummary `json:"rooms"`
}
