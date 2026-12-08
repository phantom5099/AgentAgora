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
	Name             string    `json:"name"`
	Topic            string    `json:"topic,omitempty"`
	Seq              int64     `json:"seq"`
	MaxHops          int       `json:"max_hops"`
	ConsecutiveWakes int       `json:"consecutive_wakes"`
	Closed           bool      `json:"closed"`
	UpdatedAt        time.Time `json:"updated_at"`
}

// IsLoopGuardPaused reports whether consecutive waking messages have tripped MaxHops.
func (r Room) IsLoopGuardPaused() bool {
	return r.MaxHops > 0 && r.ConsecutiveWakes > r.MaxHops
}

// MemberBrief is a compact summary used in room listings and wait timeout hints.
type MemberBrief struct {
	Handle   string   `json:"handle"`
	Harness  string   `json:"harness,omitempty"`
	Presence Presence `json:"presence"`
	CWD      string   `json:"cwd,omitempty"`
	Summary  string   `json:"summary,omitempty"`
}

// Summary is returned in room_list responses.
type Summary struct {
	Name            string        `json:"name"`
	Topic           string        `json:"topic,omitempty"`
	Seq             int64         `json:"seq"`
	LoopGuardPaused bool          `json:"loop_guard_paused,omitempty"`
	OnlineMembers   []MemberBrief `json:"online_members"`
	Workspaces      []string      `json:"workspaces,omitempty"`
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
	Summary           string            `json:"summary,omitempty"`
	Presence          Presence          `json:"presence"`
	ReadSeq           int64             `json:"read_seq"`
	LastDeliveredSeq  int64             `json:"last_delivered_seq,omitempty"`
	LastPostedSeq     int64             `json:"last_posted_seq"`
	LastSeenAt        time.Time         `json:"last_seen_at"`
	LeaseExpiresAt    *time.Time        `json:"lease_expires_at,omitempty"`
	LeftAt            *time.Time        `json:"left_at,omitempty"`
	LeaveReason       string            `json:"leave_reason,omitempty"`
}

// Ref attaches a lightweight code/commit/URL pointer to a room message.
type Ref struct {
	Kind   string `json:"kind"`
	Target string `json:"target"`
	Note   string `json:"note,omitempty"`
}

// Message is a durable room event ordered by per-room monotonic Seq.
type Message struct {
	Seq           int64             `json:"seq"`
	Room          string            `json:"room"`
	SenderHandle  string            `json:"sender_handle"`
	SenderHarness string            `json:"sender_harness,omitempty"`
	Body          string            `json:"body"`
	Mentions      []string          `json:"mentions,omitempty"`
	Refs          []Ref             `json:"refs,omitempty"`
	Receipts      []DeliveryReceipt `json:"receipts,omitempty"`
	Wake          bool              `json:"wake"`
	CreatedAt     time.Time         `json:"created_at"`
}

// MemberEvent records a durable membership or room lifecycle transition on the room timeline.
type MemberEvent struct {
	ID        int64     `json:"id"`
	Room      string    `json:"room"`
	Handle    string    `json:"handle,omitempty"`
	Harness   string    `json:"harness,omitempty"`
	Kind      string    `json:"kind"`
	AfterSeq  int64     `json:"after_seq"`
	CreatedAt time.Time `json:"created_at"`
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
}

type LeaveRequest struct {
	Room   string `json:"room"`
	Handle string `json:"handle"`
}

type LeaveResponse struct {
	Room   string `json:"room"`
	Handle string `json:"handle"`
}

type CloseRequest struct {
	Room string `json:"room"`
}

type CloseResponse struct {
	DaemonVersion string `json:"daemon_version,omitempty"`
	Room          Room   `json:"room"`
}

// CloseInactiveRequest archives all open rooms that currently have zero online members.
type CloseInactiveRequest struct{}

// CloseInactiveResponse reports the rooms archived by CloseInactive.
type CloseInactiveResponse struct {
	DaemonVersion string   `json:"daemon_version,omitempty"`
	Closed        []string `json:"closed"`
}

// WakeMemberSnapshot bundles live room, member, and waiter state in a single domain snapshot.
type WakeMemberSnapshot struct {
	Room    Room
	Member  Member
	Waiting bool
}

type WhoRequest struct {
	Room           string `json:"room"`
	IncludeOffline bool   `json:"include_offline,omitempty"`
}

type WhoResponse struct {
	DaemonVersion string   `json:"daemon_version,omitempty"`
	Room          Room     `json:"room"`
	Members       []Member `json:"members"`
}

// DetailRequest fetches a complete room snapshot (used by GET /api/v1/rooms/{room} and Web UI).
type DetailRequest struct {
	Room         string `json:"room"`
	BeforeSeq    *int64 `json:"before_seq,omitempty"`
	HistoryLimit int    `json:"history_limit,omitempty"`
}

// DetailResponse bundles all room entities in a single read-only payload.
type DetailResponse struct {
	DaemonVersion  string        `json:"daemon_version,omitempty"`
	Room           Room          `json:"room"`
	Members        []Member      `json:"members"`
	State          []StateEntry  `json:"state"`
	RecentMessages []Message     `json:"recent_messages"`
	Events         []MemberEvent `json:"events,omitempty"`
	HasMoreHistory bool          `json:"has_more_history,omitempty"`
}

// FeedResponse returns recent cross-room messages from open rooms for global Firehose initial load.
type FeedResponse struct {
	DaemonVersion string    `json:"daemon_version,omitempty"`
	Messages      []Message `json:"messages"`
}

type PostRequest struct {
	Room           string   `json:"room"`
	Handle         string   `json:"handle"`
	SessionID      string   `json:"session_id,omitempty"`
	Harness        string   `json:"harness,omitempty"`
	Body           string   `json:"body"`
	Mentions       []string `json:"mentions,omitempty"`
	Refs           []Ref    `json:"refs,omitempty"`
	Wake           *bool    `json:"wake,omitempty"`
	ResetLoopGuard bool     `json:"reset_loop_guard,omitempty"`
}

type PostResponse struct {
	Message          Message           `json:"message"`
	Receipts         []DeliveryReceipt `json:"receipts"`
	ConsecutiveWakes int               `json:"consecutive_wakes"`
	MaxHops          int               `json:"max_hops"`
	Warning          string            `json:"warning,omitempty"`
}

type ReadRequest struct {
	Room     string `json:"room"`
	Handle   string `json:"handle,omitempty"`
	AfterSeq *int64 `json:"after_seq,omitempty"`
	Limit    int    `json:"limit,omitempty"`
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
	TimeoutSec int    `json:"timeout_sec,omitempty"`
}

type WaitResponse struct {
	Status      string        `json:"status"`
	Room        string        `json:"room"`
	Messages    []Message     `json:"messages"`
	NextCursor  int64         `json:"next_cursor"`
	LatestSeq   int64         `json:"latest_seq"`
	OnlinePeers []MemberBrief `json:"online_peers,omitempty"`
	Hint        string        `json:"hint,omitempty"`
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

type ResumeRequest struct {
	Room    string `json:"room"`
	MaxHops int    `json:"max_hops,omitempty"`
}

type ResumeResponse struct {
	Room Room `json:"room"`
}

// SummonStaging captures pre-registration state so synchronous spawn failures can roll back cleanly.
// Unexported fields prevent constructing contradictory states (such as created=false with prevMember=nil).
type SummonStaging struct {
	room       RoomName
	handle     Handle
	messageSeq int64
	prevMember *Member
	prevCaller *Member
}

// NewSummonStaging constructs a valid SummonStaging snapshot (prevMember == nil means member was newly created).
func NewSummonStaging(rn RoomName, h Handle, messageSeq int64, prevMember, prevCaller *Member) SummonStaging {
	return SummonStaging{
		room:       rn,
		handle:     h,
		messageSeq: messageSeq,
		prevMember: prevMember,
		prevCaller: prevCaller,
	}
}

func (s SummonStaging) Room() RoomName      { return s.room }
func (s SummonStaging) Handle() Handle      { return s.handle }
func (s SummonStaging) MessageSeq() int64   { return s.messageSeq }
func (s SummonStaging) CreatedMember() bool { return s.prevMember == nil }
func (s SummonStaging) PrevMember() *Member { return s.prevMember }
func (s SummonStaging) PrevCaller() *Member { return s.prevCaller }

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
	HandoffBody       string
	ReceiptStatus     string
}

// StagedSummonInput is the parsed, boundary-validated payload consumed by Store.StageSummon.
type StagedSummonInput struct {
	Room              RoomName
	Handle            Handle
	CallerHandle      Handle
	Driver            string
	ExternalSessionID string
	WakePolicy        WakePolicy
	DriverMeta        map[string]string
	CWD               string
	HandoffBody       string
	ReceiptStatus     string
}

// JoinInput is the parsed, boundary-validated payload consumed by Store.JoinMember.
type JoinInput struct {
	Room              RoomName
	Handle            Handle
	SessionID         string
	Harness           string
	Driver            string
	ExternalSessionID string
	WakePolicy        *WakePolicy
	DriverMeta        map[string]string
	Topic             string
	CWD               string
	Summary           string
	MaxHops           int
	Force             bool
}

// PostInput is the parsed, boundary-validated payload consumed by Store.PostMessage.
type PostInput struct {
	Room           RoomName
	Handle         Handle
	SessionID      string
	Harness        string
	Body           string
	Mentions       []string
	Refs           []Ref
	Wake           bool
	ResetLoopGuard bool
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
	DispatchWake(req WakeDispatchRequest) (DeliveryReceipt, bool)
}

// Store is the persistence contract required by room.Service (implemented by room/sqlite).
// All identifiers arrive pre-parsed as sealed RoomName/Handle/WakePolicy values.
type Store interface {
	EnsureRoom(ctx context.Context, rn RoomName, topic string, maxHops int, reopen bool) (Room, error)
	GetRoom(ctx context.Context, rn RoomName) (Room, error)
	ListRooms(ctx context.Context) ([]Room, error)
	CloseRoom(ctx context.Context, rn RoomName) (Room, error)
	ResumeRoom(ctx context.Context, rn RoomName, maxHops int) (Room, error)

	JoinMember(ctx context.Context, in JoinInput, isWaiting func(rn RoomName, h Handle) bool) (Room, Member, error)
	GetMember(ctx context.Context, rn RoomName, h Handle) (Member, error)
	ListMembers(ctx context.Context, rn RoomName) ([]Member, error)
	TouchMember(ctx context.Context, rn RoomName, h Handle) error
	LeaveMember(ctx context.Context, rn RoomName, h Handle) error
	DisconnectSession(ctx context.Context, sessionID string) ([]RoomName, error)
	SetMemberDriverBinding(ctx context.Context, rn RoomName, h Handle, drv, extSessionID string, wakePolicy *WakePolicy, meta map[string]string) error
	ListMemberEvents(ctx context.Context, rn RoomName, minSeq, maxSeq int64, limit int) ([]MemberEvent, error)

	StageSummon(ctx context.Context, in StagedSummonInput) (SummonStaging, Message, error)
	RollbackSummon(ctx context.Context, st SummonStaging) error

	PostMessage(ctx context.Context, in PostInput) (Message, Room, bool, error)
	UpdateMessageReceipts(ctx context.Context, rn RoomName, seq int64, receipts []DeliveryReceipt) error
	ReadMessages(ctx context.Context, rn RoomName, afterSeq int64, limit int) ([]Message, int64, bool, error)
	RecentMessages(ctx context.Context, rn RoomName, beforeSeq int64, limit int) ([]Message, bool, error)
	RecentGlobalMessages(ctx context.Context, limit int) ([]Message, error)
	AdvanceCursor(ctx context.Context, rn RoomName, h Handle, seq int64, delivered bool) error

	ListState(ctx context.Context, rn RoomName) ([]StateEntry, error)
	GetState(ctx context.Context, rn RoomName, key string) (StateEntry, error)
	SetState(ctx context.Context, rn RoomName, key, value, updatedBy string, expectedVersion *int64) (StateEntry, error)
	DeleteState(ctx context.Context, rn RoomName, key string) (bool, error)
}
