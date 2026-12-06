package room

import (
	"context"
	"time"
)

// Presence represents the protocol-derived live status of a room member.
type Presence string

const (
	PresenceWaiting Presence = "waiting"
	PresenceBusy    Presence = "busy"
	PresenceActive  Presence = "active"
	PresenceOffline Presence = "offline"
)

// Room represents a collaboration space and its loop-guard / lifecycle state.
type Room struct {
	Name             string     `json:"name"`
	Topic            string     `json:"topic,omitempty"`
	Seq              int64      `json:"seq"`
	MaxHops          int        `json:"max_hops"`
	ConsecutiveWakes int        `json:"consecutive_wakes"`
	LoopGuardPaused  bool       `json:"loop_guard_paused"`
	Closed           bool       `json:"closed"`
	ClosedAt         *time.Time `json:"closed_at,omitempty"`
	ClosedBy         string     `json:"closed_by,omitempty"`
	CreatedAt        time.Time  `json:"created_at"`
	UpdatedAt        time.Time  `json:"updated_at"`
}

// MemberBrief is a compact summary used in room listings and wait timeout hints.
type MemberBrief struct {
	Handle   string   `json:"handle"`
	Harness  string   `json:"harness,omitempty"`
	Presence Presence `json:"presence"`
	CWD      string   `json:"cwd,omitempty"`
	Branch   string   `json:"branch,omitempty"`
	Summary  string   `json:"summary,omitempty"`
}

// Summary is returned in room_list responses.
type Summary struct {
	Name            string        `json:"name"`
	Topic           string        `json:"topic,omitempty"`
	Seq             int64         `json:"seq"`
	MessageCount    int64         `json:"message_count"`
	OnlineCount     int           `json:"online_count"`
	OnlineMembers   []MemberBrief `json:"online_members"`
	Workspaces      []string      `json:"workspaces,omitempty"`
	LoopGuardPaused bool          `json:"loop_guard_paused"`
	Closed          bool          `json:"closed"`
	LastActivityAt  time.Time     `json:"last_activity_at"`
}

// Member represents a participant's state, cursors, and optional L3 driver binding in a room.
type Member struct {
	Room              string            `json:"room"`
	Handle            string            `json:"handle"`
	SessionID         string            `json:"session_id,omitempty"`
	Harness           string            `json:"harness,omitempty"`
	Driver            string            `json:"driver,omitempty"`
	ExternalSessionID string            `json:"external_session_id"`
	WakePolicy        string            `json:"wake_policy,omitempty"`
	DriverMeta        map[string]string `json:"driver_meta,omitempty"`
	CWD               string            `json:"cwd,omitempty"`
	Branch            string            `json:"branch,omitempty"`
	Summary           string            `json:"summary,omitempty"`
	Presence          Presence          `json:"presence"`
	ReadSeq           int64             `json:"read_seq"`
	AckedSeq          int64             `json:"acked_seq"`
	LastDeliveredSeq  int64             `json:"last_delivered_seq,omitempty"`
	LastPostedSeq     int64             `json:"last_posted_seq"`
	JoinedAt          time.Time         `json:"joined_at"`
	LastSeenAt        time.Time         `json:"last_seen_at"`
	LeaseExpiresAt    time.Time         `json:"lease_expires_at"`
	Offline           bool              `json:"offline"`
}

// Ref attaches a lightweight code/commit/URL pointer to a room message.
type Ref struct {
	Kind   string `json:"kind"`
	Target string `json:"target"`
	Note   string `json:"note,omitempty"`
}

// Message is a durable room event ordered by per-room monotonic Seq.
type Message struct {
	Seq           int64     `json:"seq"`
	Room          string    `json:"room"`
	ThreadID      string    `json:"thread_id,omitempty"`
	SenderHandle  string    `json:"sender_handle"`
	SenderHarness string    `json:"sender_harness,omitempty"`
	Kind          string    `json:"kind"`
	Body          string    `json:"body"`
	Mentions      []string  `json:"mentions,omitempty"`
	Refs          []Ref     `json:"refs,omitempty"`
	Wake          bool      `json:"wake"`
	CreatedAt     time.Time `json:"created_at"`
}

// DeliveryReceipt reports immediate per-target delivery or wake disposition for a posted message.
type DeliveryReceipt struct {
	Handle string `json:"handle"`
	Status string `json:"status"`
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

// FileClaim is a TTL-bound advisory path/glob reservation in a room.
type FileClaim struct {
	ID        int64     `json:"id"`
	Room      string    `json:"room"`
	Handle    string    `json:"handle"`
	Pattern   string    `json:"pattern"`
	Reason    string    `json:"reason,omitempty"`
	CreatedAt time.Time `json:"created_at"`
	ExpiresAt time.Time `json:"expires_at"`
}

// FileClaimConflict reports an overlap between a requested claim and another member's active claim.
type FileClaimConflict struct {
	RequestedPattern string    `json:"requested_pattern"`
	ExistingClaim    FileClaim `json:"existing_claim"`
}

// --- Request & Response Contracts ---

type ListRequest struct {
	IncludeEmpty  bool   `json:"include_empty,omitempty"`
	IncludeClosed bool   `json:"include_closed,omitempty"`
	OnlyOnline    bool   `json:"only_online,omitempty"`
	Workspace     string `json:"workspace,omitempty"`
}

type ListResponse struct {
	DaemonVersion string    `json:"daemon_version,omitempty"`
	Rooms         []Summary `json:"rooms"`
}

type JoinRequest struct {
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

type JoinResponse struct {
	DaemonVersion  string       `json:"daemon_version,omitempty"`
	Room           Room         `json:"room"`
	Member         Member       `json:"member"`
	Peers          []Member     `json:"peers"`
	State          []StateEntry `json:"state"`
	RecentMessages []Message    `json:"recent_messages"`
	FileClaims     []FileClaim  `json:"file_claims"`
	Cursor         int64        `json:"cursor"`
}

type LeaveRequest struct {
	Room      string `json:"room"`
	Handle    string `json:"handle"`
	SessionID string `json:"session_id,omitempty"`
}

type LeaveResponse struct {
	Room           string `json:"room"`
	Handle         string `json:"handle"`
	ReleasedClaims int    `json:"released_claims"`
}

type CloseRequest struct {
	Room   string `json:"room"`
	Handle string `json:"handle,omitempty"`
}

type CloseResponse struct {
	DaemonVersion  string `json:"daemon_version,omitempty"`
	Room           Room   `json:"room"`
	ReleasedClaims int    `json:"released_claims"`
}

type WhoRequest struct {
	Room           string `json:"room"`
	IncludeOffline bool   `json:"include_offline,omitempty"`
}

type WhoResponse struct {
	DaemonVersion string      `json:"daemon_version,omitempty"`
	Room          Room        `json:"room"`
	Members       []Member    `json:"members"`
	FileClaims    []FileClaim `json:"file_claims"`
}

// DetailRequest fetches a complete room snapshot (used by GET /api/v1/rooms/{room} and future Web UI).
type DetailRequest struct {
	Room         string `json:"room"`
	HistoryLimit int    `json:"history_limit,omitempty"`
}

// DetailResponse bundles all room entities in a single read-only payload.
type DetailResponse struct {
	DaemonVersion  string       `json:"daemon_version,omitempty"`
	Room           Room         `json:"room"`
	Members        []Member     `json:"members"`
	State          []StateEntry `json:"state"`
	FileClaims     []FileClaim  `json:"file_claims"`
	RecentMessages []Message    `json:"recent_messages"`
}

type PostRequest struct {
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

type PostResponse struct {
	Message          Message           `json:"message"`
	Receipts         []DeliveryReceipt `json:"receipts"`
	LoopGuardPaused  bool              `json:"loop_guard_paused"`
	ConsecutiveWakes int               `json:"consecutive_wakes"`
	MaxHops          int               `json:"max_hops"`
	Warning          string            `json:"warning,omitempty"`
}

type ReadRequest struct {
	Room     string `json:"room"`
	Handle   string `json:"handle,omitempty"`
	AfterSeq *int64 `json:"after_seq,omitempty"`
	ThreadID string `json:"thread_id,omitempty"`
	Limit    int    `json:"limit,omitempty"`
	Ack      *bool  `json:"ack,omitempty"`
}

type ReadResponse struct {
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
	Filter     string `json:"filter,omitempty"`
	ThreadID   string `json:"thread_id,omitempty"`
	TimeoutSec int    `json:"timeout_sec,omitempty"`
	Ack        *bool  `json:"ack,omitempty"`
}

type WaitResponse struct {
	Status          string        `json:"status"`
	Room            string        `json:"room"`
	Messages        []Message     `json:"messages"`
	NextCursor      int64         `json:"next_cursor"`
	LatestSeq       int64         `json:"latest_seq"`
	OnlinePeers     []MemberBrief `json:"online_peers,omitempty"`
	LoopGuardPaused bool          `json:"loop_guard_paused"`
	Hint            string        `json:"hint,omitempty"`
}

type StateRequest struct {
	Room            string `json:"room"`
	Handle          string `json:"handle,omitempty"`
	Action          string `json:"action,omitempty"`
	Key             string `json:"key,omitempty"`
	Value           string `json:"value,omitempty"`
	ExpectedVersion *int64 `json:"expected_version,omitempty"`
}

type StateResponse struct {
	Room    string       `json:"room"`
	Entry   *StateEntry  `json:"entry,omitempty"`
	Entries []StateEntry `json:"entries,omitempty"`
	Deleted bool         `json:"deleted,omitempty"`
}

type ClaimRequest struct {
	Room       string   `json:"room"`
	Handle     string   `json:"handle,omitempty"`
	Action     string   `json:"action,omitempty"`
	Patterns   []string `json:"patterns,omitempty"`
	Reason     string   `json:"reason,omitempty"`
	TTLSeconds int      `json:"ttl_seconds,omitempty"`
}

type ClaimResponse struct {
	Room      string              `json:"room"`
	Claims    []FileClaim         `json:"claims"`
	Conflicts []FileClaimConflict `json:"conflicts,omitempty"`
	Released  int                 `json:"released,omitempty"`
}

type ResumeRequest struct {
	Room    string `json:"room"`
	MaxHops int    `json:"max_hops,omitempty"`
}

type ResumeResponse struct {
	Room Room `json:"room"`
}

// SummonStaging captures pre-registration state so synchronous spawn failures can roll back cleanly.
type SummonStaging struct {
	Room          string
	Handle        string
	MessageSeq    int64
	CreatedMember bool
	PrevMember    *Member
	PrevCaller    *Member
}

// StageSummonParams describes pre-registration and handoff message inputs after preflight succeeds.
type StageSummonParams struct {
	Room              string
	Handle            string
	CallerHandle      string
	Driver            string
	ExternalSessionID string
	WakePolicy        string
	DriverMeta        map[string]string
	CWD               string
	Branch            string
	HandoffBody       string
}

// WakeDispatchRequest carries the room member snapshot needed by an optional L3 wake dispatcher.
type WakeDispatchRequest struct {
	Room           string
	Member         Member
	HasLiveSession bool
	Sender         string
	Seq            int64
}

// WakeDispatcher is a narrow consumer-owned seam for optional L3 auto-wake when a target is not in L1/L2 wait.
type WakeDispatcher interface {
	DispatchWake(ctx context.Context, req WakeDispatchRequest) (DeliveryReceipt, bool)
}

// Store is the persistence contract required by room.Service (implemented by room/sqlite).
type Store interface {
	EnsureRoom(ctx context.Context, roomName, topic string, maxHops int, reopen bool) (Room, error)
	GetRoom(ctx context.Context, roomName string) (Room, error)
	ListRooms(ctx context.Context) ([]Room, error)
	CountMessages(ctx context.Context, roomName string) (int64, error)
	CloseRoom(ctx context.Context, roomName, closedBy string) (Room, int, error)
	ResumeRoom(ctx context.Context, roomName string, maxHops int) (Room, error)

	JoinMember(ctx context.Context, req JoinRequest, isWaiting func(room, handle string) bool) (Room, Member, error)
	GetMember(ctx context.Context, roomName, handle string) (Member, error)
	ListMembers(ctx context.Context, roomName string) ([]Member, error)
	TouchMember(ctx context.Context, roomName, handle string) error
	LeaveMember(ctx context.Context, roomName, handle string) (int, error)
	DisconnectSession(ctx context.Context, sessionID string) error
	SetMemberDriverBinding(ctx context.Context, roomName, handle, drv, extSessionID, wakePolicy string, meta map[string]string) error

	StageSummon(ctx context.Context, p StageSummonParams) (SummonStaging, Message, error)
	RollbackSummon(ctx context.Context, st SummonStaging) error

	PostMessage(ctx context.Context, req PostRequest) (Message, Room, bool, error)
	ReadMessages(ctx context.Context, roomName string, afterSeq int64, threadID string, limit int) ([]Message, int64, bool, error)
	RecentMessages(ctx context.Context, roomName string, limit int) ([]Message, error)
	AdvanceCursor(ctx context.Context, roomName, handle string, seq int64, ack, delivered bool) error

	ListState(ctx context.Context, roomName string) ([]StateEntry, error)
	GetState(ctx context.Context, roomName, key string) (*StateEntry, error)
	SetState(ctx context.Context, roomName, key, value, updatedBy string, expectedVersion *int64) (StateEntry, error)
	DeleteState(ctx context.Context, roomName, key string) (bool, error)

	ListFileClaims(ctx context.Context, roomName string) ([]FileClaim, error)
	ClaimFiles(ctx context.Context, roomName, handle string, patterns []string, reason string, ttlSeconds int) ([]FileClaim, []FileClaimConflict, error)
	ReleaseFiles(ctx context.Context, roomName, handle string, patterns []string) (int, error)
}
