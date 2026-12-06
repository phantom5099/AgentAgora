package broker

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/agentagora/agentagora/internal/config"
	"github.com/agentagora/agentagora/internal/driver"
	"github.com/agentagora/agentagora/internal/model"
	"github.com/agentagora/agentagora/internal/store"
)

// Waiter represents an active L1 (room_wait) or L2 (agora listen) blocking listener.
type Waiter struct {
	ID       uint64
	Room     string
	Handle   string
	Filter   string // "mentions" or "all"
	ThreadID string
	Ch       chan struct{}
}

// TailSub receives real-time message events for read-only CLI tail / future SSE UI.
type TailSub struct {
	ID   uint64
	Room string // empty string means all rooms
	Ch   chan model.Message
}

// Broker coordinates durable SQLite storage with live in-memory wakeup waiters and presence.
type Broker struct {
	store     *store.Store
	drivers   *driver.Registry
	waker     *Waker
	bgCtx     context.Context
	cancelBG  context.CancelFunc
	mu        sync.RWMutex
	waiters   map[string]map[uint64]*Waiter // room -> waiterID -> waiter
	tailSubs  map[uint64]*TailSub
	nextID    atomic.Uint64
	startedAt time.Time
}

func New(st *store.Store) *Broker {
	return NewWithDrivers(st, driver.NewRegistry(""))
}

func NewWithDrivers(st *store.Store, drv *driver.Registry) *Broker {
	if drv == nil {
		drv = driver.NewRegistry("")
	}
	bgCtx, cancelBG := context.WithCancel(context.Background())
	b := &Broker{
		store:     st,
		drivers:   drv,
		bgCtx:     bgCtx,
		cancelBG:  cancelBG,
		waiters:   make(map[string]map[uint64]*Waiter),
		tailSubs:  make(map[uint64]*TailSub),
		startedAt: time.Now().UTC(),
	}
	b.waker = NewWaker(st, drv, b.IsWaiting)
	return b
}

func (b *Broker) Close() {
	b.cancelBG()
	if b.waker != nil {
		b.waker.Close()
	}
}

func (b *Broker) Store() *store.Store          { return b.store }
func (b *Broker) Drivers() *driver.Registry    { return b.drivers }
func (b *Broker) StartedAt() time.Time         { return b.startedAt }

// IsWaiting reports whether (room, handle) currently has an active L1/L2 waiter.
func (b *Broker) IsWaiting(room, handle string) bool {
	b.mu.RLock()
	defer b.mu.RUnlock()
	for _, w := range b.waiters[room] {
		if w.Handle == handle {
			return true
		}
	}
	return false
}

// ComputePresence derives accurate protocol-level presence without any OS screen scraping.
func (b *Broker) ComputePresence(m model.Member, now time.Time) model.Presence {
	if b.IsWaiting(m.Room, m.Handle) {
		return model.PresenceWaiting
	}
	if m.Offline || m.LeaseExpiresAt.Before(now) {
		return model.PresenceOffline
	}
	if m.LastDeliveredSeq > m.LastPostedSeq && now.Sub(m.LastSeenAt) < 5*time.Minute {
		return model.PresenceBusy
	}
	return model.PresenceActive
}

func (b *Broker) enrichMembers(members []model.Member) []model.Member {
	now := time.Now().UTC()
	out := make([]model.Member, len(members))
	for i, m := range members {
		m.Presence = b.ComputePresence(m, now)
		out[i] = m
	}
	return out
}

func toBrief(m model.Member) model.MemberBrief {
	return model.MemberBrief{
		Handle:   m.Handle,
		Harness:  m.Harness,
		Presence: m.Presence,
		CWD:      m.CWD,
		Branch:   m.Branch,
		Summary:  m.Summary,
	}
}

// ListRooms returns active (and optionally empty/offline) rooms with live member summaries.
func (b *Broker) ListRooms(ctx context.Context, req model.ListRoomsRequest) (model.ListRoomsResponse, error) {
	rooms, err := b.store.ListRooms(ctx)
	if err != nil {
		return model.ListRoomsResponse{}, err
	}
	wsFilter := strings.ToLower(config.NormalizePattern(req.Workspace))
	summaries := make([]model.RoomSummary, 0, len(rooms))

	for _, r := range rooms {
		rawMembers, err := b.store.ListMembers(ctx, r.Name)
		if err != nil {
			return model.ListRoomsResponse{}, err
		}
		members := b.enrichMembers(rawMembers)

		var online []model.MemberBrief
		wsSet := make(map[string]struct{})
		var workspaces []string
		for _, m := range members {
			if m.CWD != "" {
				norm := config.NormalizePattern(m.CWD)
				if _, ok := wsSet[strings.ToLower(norm)]; !ok {
					wsSet[strings.ToLower(norm)] = struct{}{}
					workspaces = append(workspaces, m.CWD)
				}
			}
			if m.Presence != model.PresenceOffline {
				online = append(online, toBrief(m))
			}
		}

		if wsFilter != "" {
			matched := false
			for _, ws := range workspaces {
				normWS := strings.ToLower(config.NormalizePattern(ws))
				if strings.Contains(normWS, wsFilter) || strings.Contains(wsFilter, normWS) {
					matched = true
					break
				}
			}
			if !matched {
				continue
			}
		}

		msgCount, err := b.store.CountMessages(ctx, r.Name)
		if err != nil {
			return model.ListRoomsResponse{}, err
		}
		if !req.IncludeEmpty && len(online) == 0 && msgCount == 0 {
			continue
		}

		if online == nil {
			online = []model.MemberBrief{}
		}
		summaries = append(summaries, model.RoomSummary{
			Name:            r.Name,
			Topic:           r.Topic,
			Seq:             r.Seq,
			MessageCount:    msgCount,
			OnlineCount:     len(online),
			OnlineMembers:   online,
			Workspaces:      workspaces,
			LoopGuardPaused: r.LoopGuardPaused,
			LastActivityAt:  r.UpdatedAt,
		})
	}
	return model.ListRoomsResponse{Rooms: summaries}, nil
}

// JoinRoom joins or creates a room and returns a full cold-start context bundle.
func (b *Broker) JoinRoom(ctx context.Context, req model.JoinRoomRequest) (model.JoinRoomResponse, error) {
	room, member, err := b.store.JoinRoom(ctx, req, b.IsWaiting)
	if err != nil {
		return model.JoinRoomResponse{}, err
	}
	now := time.Now().UTC()
	member.Presence = b.ComputePresence(member, now)

	allMembers, err := b.store.ListMembers(ctx, room.Name)
	if err != nil {
		return model.JoinRoomResponse{}, err
	}
	enriched := b.enrichMembers(allMembers)
	peers := make([]model.Member, 0, len(enriched))
	for _, m := range enriched {
		if m.Handle != member.Handle {
			peers = append(peers, m)
		}
	}

	stateEntries, err := b.store.ListState(ctx, room.Name)
	if err != nil {
		return model.JoinRoomResponse{}, err
	}
	if stateEntries == nil {
		stateEntries = []model.StateEntry{}
	}

	histLimit := req.HistoryLimit
	if histLimit <= 0 {
		histLimit = 15
	}
	recent, err := b.store.RecentMessages(ctx, room.Name, histLimit)
	if err != nil {
		return model.JoinRoomResponse{}, err
	}
	if recent == nil {
		recent = []model.Message{}
	}

	claims, err := b.store.ListFileClaims(ctx, room.Name)
	if err != nil {
		return model.JoinRoomResponse{}, err
	}
	if claims == nil {
		claims = []model.FileClaim{}
	}

	return model.JoinRoomResponse{
		Room:           room,
		Member:         member,
		Peers:          peers,
		State:          stateEntries,
		RecentMessages: recent,
		FileClaims:     claims,
		Cursor:         member.ReadSeq,
	}, nil
}

// LeaveRoom marks a member offline, releases their claims, and unblocks any active waiters.
func (b *Broker) LeaveRoom(ctx context.Context, req model.LeaveRoomRequest) (model.LeaveRoomResponse, error) {
	rn, err := config.NormalizeRoom(req.Room)
	if err != nil {
		return model.LeaveRoomResponse{}, fmt.Errorf("%w: %v", store.ErrInvalidArgument, err)
	}
	h, err := config.NormalizeHandle(req.Handle)
	if err != nil {
		return model.LeaveRoomResponse{}, fmt.Errorf("%w: %v", store.ErrInvalidArgument, err)
	}
	released, err := b.store.LeaveRoom(ctx, rn, h)
	if err != nil {
		return model.LeaveRoomResponse{}, err
	}
	return model.LeaveRoomResponse{
		Room:           rn,
		Handle:         h,
		ReleasedClaims: released,
	}, nil
}

// DisconnectSession marks all memberships for a closed MCP session offline.
func (b *Broker) DisconnectSession(ctx context.Context, sessionID string) error {
	_, err := b.store.DisconnectSession(ctx, sessionID)
	return err
}

// Who returns live room membership and active advisory file claims.
func (b *Broker) Who(ctx context.Context, req model.WhoRequest) (model.WhoResponse, error) {
	rn, err := config.NormalizeRoom(req.Room)
	if err != nil {
		return model.WhoResponse{}, fmt.Errorf("%w: %v", store.ErrInvalidArgument, err)
	}
	room, err := b.store.GetRoom(ctx, rn)
	if err != nil {
		return model.WhoResponse{}, err
	}
	rawMembers, err := b.store.ListMembers(ctx, rn)
	if err != nil {
		return model.WhoResponse{}, err
	}
	enriched := b.enrichMembers(rawMembers)
	members := make([]model.Member, 0, len(enriched))
	for _, m := range enriched {
		if !req.IncludeOffline && m.Presence == model.PresenceOffline {
			continue
		}
		members = append(members, m)
	}
	claims, err := b.store.ListFileClaims(ctx, rn)
	if err != nil {
		return model.WhoResponse{}, err
	}
	if claims == nil {
		claims = []model.FileClaim{}
	}
	return model.WhoResponse{
		Room:       room,
		Members:    members,
		FileClaims: claims,
	}, nil
}

// PostMessage persists a message, wakes matching waiters, broadcasts to tail subscribers,
// and returns per-target delivery receipts.
func (b *Broker) PostMessage(ctx context.Context, req model.PostMessageRequest) (model.PostMessageResponse, error) {
	msg, room, suppressed, err := b.store.PostMessage(ctx, req)
	if err != nil {
		return model.PostMessageResponse{}, err
	}

	// Always notify read-only tail/SSE subscribers.
	b.broadcastTail(msg)

	rawMembers, err := b.store.ListMembers(ctx, room.Name)
	if err != nil {
		return model.PostMessageResponse{}, err
	}
	now := time.Now().UTC()
	memberByHandle := make(map[string]model.Member, len(rawMembers))
	for _, m := range rawMembers {
		m.Presence = b.ComputePresence(m, now)
		memberByHandle[m.Handle] = m
	}

	var receipts []model.DeliveryReceipt
	var warning string

	if suppressed {
		warning = fmt.Sprintf("Loop guard paused wakes in room %q after %d consecutive waking messages (max_hops=%d). Run `agora resume %s` or start a new user-directed message with reset_loop_guard=true.",
			room.Name, room.ConsecutiveWakes, room.MaxHops, room.Name)
		for _, target := range resolveTargets(msg, rawMembers) {
			receipts = append(receipts, model.DeliveryReceipt{
				Handle: target,
				Status: "suppressed_loop_guard",
				Note:   "message persisted, but wake suppressed by loop guard",
			})
		}
	} else if !msg.Wake {
		for _, target := range resolveTargets(msg, rawMembers) {
			receipts = append(receipts, model.DeliveryReceipt{
				Handle: target,
				Status: "no_wake",
				Note:   "message persisted with wake=false",
			})
		}
	} else {
		// Wake matching active waiters and collect delivery receipts.
		wokenSet := b.wakeMatchingWaiters(msg)
		targets := resolveTargets(msg, rawMembers)

		if len(targets) > 0 {
			for _, h := range targets {
				if _, ok := wokenSet[h]; ok {
					receipts = append(receipts, model.DeliveryReceipt{
						Handle: h,
						Status: "woken",
					})
					continue
				}
				m, exists := memberByHandle[h]
				if !exists {
					receipts = append(receipts, model.DeliveryReceipt{
						Handle: h,
						Status: "not_in_room",
						Note:   "target handle has not joined this room",
					})
					continue
				}
				// L3 auto-wake when target is NOT waiting on L1/L2 and opted into wake_policy=auto.
				if !room.LoopGuardPaused && m.WakePolicy == "auto" && m.Driver != "" {
					if spec, derr := b.drivers.GetSpec(m.Driver); derr == nil {
						if spec.Wake != nil && m.ExternalSessionID != "" {
							l3Status := b.waker.Trigger(room.Name, h, msg.SenderHandle, msg.Seq)
							receipts = append(receipts, model.DeliveryReceipt{
								Handle: h,
								Status: l3Status,
								Note:   fmt.Sprintf("driver=%s session=%s", m.Driver, m.ExternalSessionID),
							})
							continue
						}
						if spec.Mode == driver.ModeManual {
							receipts = append(receipts, model.DeliveryReceipt{
								Handle: h,
								Status: "manual_invite_required",
								Note:   "message queued; target uses manual driver",
							})
							continue
						}
					}
				}
				switch m.Presence {
				case model.PresenceOffline:
					receipts = append(receipts, model.DeliveryReceipt{
						Handle: h,
						Status: "offline",
						Note:   "message queued; target is currently offline",
					})
				case model.PresenceBusy:
					receipts = append(receipts, model.DeliveryReceipt{
						Handle: h,
						Status: "queued_busy",
						Note:   "message queued; target is busy and will receive on next read/wait",
					})
				case model.PresenceWaiting:
					receipts = append(receipts, model.DeliveryReceipt{
						Handle: h,
						Status: "queued_active",
						Note:   "target is waiting on a different thread/filter; message queued",
					})
				default:
					receipts = append(receipts, model.DeliveryReceipt{
						Handle: h,
						Status: "queued_active",
						Note:   "message queued; target is active and will receive on next read/wait",
					})
				}
			}
		} else {
			// No explicit @mentions: report any filter=all waiters that got woken.
			var wokenHandles []string
			for h := range wokenSet {
				wokenHandles = append(wokenHandles, h)
			}
			slices.Sort(wokenHandles)
			for _, h := range wokenHandles {
				receipts = append(receipts, model.DeliveryReceipt{
					Handle: h,
					Status: "woken",
					Note:   "subscribed with filter=all",
				})
			}
		}
	}

	if receipts == nil {
		receipts = []model.DeliveryReceipt{}
	}
	return model.PostMessageResponse{
		Message:          msg,
		Receipts:         receipts,
		LoopGuardPaused:  room.LoopGuardPaused,
		ConsecutiveWakes: room.ConsecutiveWakes,
		MaxHops:          room.MaxHops,
		Warning:          warning,
	}, nil
}

func resolveTargets(msg model.Message, members []model.Member) []string {
	if len(msg.Mentions) == 0 {
		return nil
	}
	seen := make(map[string]struct{})
	var targets []string
	for _, m := range msg.Mentions {
		if m == "all" {
			for _, mem := range members {
				if mem.Handle == msg.SenderHandle {
					continue
				}
				if _, ok := seen[mem.Handle]; !ok {
					seen[mem.Handle] = struct{}{}
					targets = append(targets, mem.Handle)
				}
			}
			continue
		}
		if _, ok := seen[m]; !ok {
			seen[m] = struct{}{}
			targets = append(targets, m)
		}
	}
	return targets
}

func messageTriggersWaiter(msg model.Message, handle, filter, threadID string) bool {
	if !msg.Wake {
		return false
	}
	if msg.SenderHandle == handle {
		return false
	}
	if threadID != "" && msg.ThreadID != threadID {
		return false
	}
	if filter == "all" {
		return true
	}
	// Default filter: "mentions"
	for _, m := range msg.Mentions {
		if m == handle || m == "all" {
			return true
		}
	}
	return false
}

func (b *Broker) wakeMatchingWaiters(msg model.Message) map[string]struct{} {
	woken := make(map[string]struct{})
	b.mu.RLock()
	defer b.mu.RUnlock()
	for _, w := range b.waiters[msg.Room] {
		if messageTriggersWaiter(msg, w.Handle, w.Filter, w.ThreadID) {
			select {
			case w.Ch <- struct{}{}:
			default:
			}
			woken[w.Handle] = struct{}{}
		}
	}
	return woken
}

// ReadMessages performs cursor-based incremental read and optional ack.
func (b *Broker) ReadMessages(ctx context.Context, req model.ReadMessagesRequest) (model.ReadMessagesResponse, error) {
	rn, err := config.NormalizeRoom(req.Room)
	if err != nil {
		return model.ReadMessagesResponse{}, fmt.Errorf("%w: %v", store.ErrInvalidArgument, err)
	}
	var handle string
	if strings.TrimSpace(req.Handle) != "" {
		handle, err = config.NormalizeHandle(req.Handle)
		if err != nil {
			return model.ReadMessagesResponse{}, fmt.Errorf("%w: %v", store.ErrInvalidArgument, err)
		}
	}

	var afterSeq int64
	if req.AfterSeq != nil {
		afterSeq = *req.AfterSeq
	} else if handle != "" {
		if m, err := b.store.GetMember(ctx, rn, handle); err == nil {
			afterSeq = m.ReadSeq
		}
	}

	msgs, latestSeq, hasMore, err := b.store.ReadMessages(ctx, rn, afterSeq, req.ThreadID, req.Limit)
	if err != nil {
		return model.ReadMessagesResponse{}, err
	}
	if msgs == nil {
		msgs = []model.Message{}
	}

	nextCursor := afterSeq
	if len(msgs) > 0 {
		nextCursor = msgs[len(msgs)-1].Seq
	} else if latestSeq > nextCursor && req.ThreadID == "" {
		nextCursor = latestSeq
	}

	ack := true
	if req.Ack != nil {
		ack = *req.Ack
	}
	if handle != "" {
		if len(msgs) > 0 {
			_ = b.store.AdvanceCursor(ctx, rn, handle, nextCursor, ack, false)
		} else {
			_ = b.store.TouchMember(ctx, rn, handle)
		}
	}

	return model.ReadMessagesResponse{
		Room:       rn,
		Messages:   msgs,
		NextCursor: nextCursor,
		LatestSeq:  latestSeq,
		HasMore:    hasMore,
	}, nil
}

// Wait blocks until a matching message arrives (L1 room_wait / L2 agora listen) or timeout elapses.
func (b *Broker) Wait(ctx context.Context, req model.WaitRequest) (model.WaitResponse, error) {
	rn, err := config.NormalizeRoom(req.Room)
	if err != nil {
		return model.WaitResponse{}, fmt.Errorf("%w: %v", store.ErrInvalidArgument, err)
	}
	handle, err := config.NormalizeHandle(req.Handle)
	if err != nil {
		return model.WaitResponse{}, fmt.Errorf("%w: %v", store.ErrInvalidArgument, err)
	}

	filter := strings.ToLower(strings.TrimSpace(req.Filter))
	if filter == "" {
		filter = "mentions"
	}
	if filter != "mentions" && filter != "all" {
		return model.WaitResponse{}, fmt.Errorf("%w: filter must be 'mentions' or 'all'", store.ErrInvalidArgument)
	}
	threadID := strings.TrimSpace(req.ThreadID)

	timeoutSec := req.TimeoutSec
	if timeoutSec <= 0 {
		timeoutSec = 45 // safe default below common 60s MCP client timeouts
	}
	if timeoutSec > 300 {
		timeoutSec = 300
	}

	ack := true
	if req.Ack != nil {
		ack = *req.Ack
	}

	// Ensure room & member exist so CLI `agora listen` works even before explicit room_join.
	if _, err := b.store.GetRoom(ctx, rn); errors.Is(err, store.ErrRoomNotFound) {
		_, err = b.store.EnsureRoom(ctx, rn, "", 0)
		if err != nil {
			return model.WaitResponse{}, err
		}
	} else if err != nil {
		return model.WaitResponse{}, err
	}

	autoJoined := false
	member, err := b.store.GetMember(ctx, rn, handle)
	if errors.Is(err, store.ErrMemberNotFound) {
		_, member, err = b.store.JoinRoom(ctx, model.JoinRoomRequest{
			Room:      rn,
			Handle:    handle,
			SessionID: req.SessionID,
		}, b.IsWaiting)
		if err != nil {
			return model.WaitResponse{}, err
		}
		autoJoined = true
	} else if err != nil {
		return model.WaitResponse{}, err
	} else {
		_ = b.store.TouchMember(ctx, rn, handle)
	}

	afterSeq := member.ReadSeq
	if autoJoined {
		// Member never called room_join/room_read yet; inspect prior messages so mentions
		// sent right before `agora listen` started are delivered immediately.
		afterSeq = 0
	}
	if req.AfterSeq != nil {
		afterSeq = *req.AfterSeq
	}

	checkQueued := func() (*model.WaitResponse, error) {
		msgs, latestSeq, _, err := b.store.ReadMessages(ctx, rn, afterSeq, threadID, 100)
		if err != nil {
			return nil, err
		}
		triggered := false
		for _, m := range msgs {
			if messageTriggersWaiter(m, handle, filter, threadID) {
				triggered = true
				break
			}
		}
		if !triggered {
			return nil, nil
		}
		// Return all unread messages up to the latest seq so context from non-waking messages isn't lost.
		nextCursor := msgs[len(msgs)-1].Seq
		_ = b.store.AdvanceCursor(ctx, rn, handle, nextCursor, ack, true)
		rNow, _ := b.store.GetRoom(ctx, rn)
		return &model.WaitResponse{
			Status:          "messages",
			Room:            rn,
			Messages:        msgs,
			NextCursor:      nextCursor,
			LatestSeq:       latestSeq,
			LoopGuardPaused: rNow.LoopGuardPaused,
		}, nil
	}

	// Fast path: check queued messages before registering waiter.
	if resp, err := checkQueued(); err != nil {
		return model.WaitResponse{}, err
	} else if resp != nil {
		return *resp, nil
	}

	// Register waiter so presence immediately shows "waiting".
	w := &Waiter{
		ID:       b.nextID.Add(1),
		Room:     rn,
		Handle:   handle,
		Filter:   filter,
		ThreadID: threadID,
		Ch:       make(chan struct{}, 1),
	}
	b.addWaiter(w)
	defer func() {
		b.removeWaiter(w)
		_ = b.store.TouchMember(context.Background(), rn, handle)
	}()

	// Re-check after registering to avoid TOCTOU race with concurrent PostMessage.
	if resp, err := checkQueued(); err != nil {
		return model.WaitResponse{}, err
	} else if resp != nil {
		return *resp, nil
	}

	timer := time.NewTimer(time.Duration(timeoutSec) * time.Second)
	defer timer.Stop()

	for {
		select {
		case <-w.Ch:
			if resp, err := checkQueued(); err != nil {
				return model.WaitResponse{}, err
			} else if resp != nil {
				return *resp, nil
			}
		case <-timer.C:
			rNow, _ := b.store.GetRoom(ctx, rn)
			peers := b.onlinePeers(ctx, rn, handle)
			status := "timeout"
			hint := "No matching messages yet. Call room_wait again if you are still expecting a reply, or check online_peers."
			if rNow.LoopGuardPaused {
				status = "loop_guard_paused"
				hint = fmt.Sprintf("Room %q loop guard is paused; wakes are suspended until resumed via `agora resume %s`.", rn, rn)
			}
			return model.WaitResponse{
				Status:          status,
				Room:            rn,
				Messages:        []model.Message{},
				NextCursor:      afterSeq,
				LatestSeq:       rNow.Seq,
				OnlinePeers:     peers,
				LoopGuardPaused: rNow.LoopGuardPaused,
				Hint:            hint,
			}, nil
		case <-ctx.Done():
			return model.WaitResponse{}, ctx.Err()
		}
	}
}

func (b *Broker) onlinePeers(ctx context.Context, roomName, excludeHandle string) []model.MemberBrief {
	raw, err := b.store.ListMembers(ctx, roomName)
	if err != nil {
		return nil
	}
	enriched := b.enrichMembers(raw)
	var out []model.MemberBrief
	for _, m := range enriched {
		if m.Handle != excludeHandle && m.Presence != model.PresenceOffline {
			out = append(out, toBrief(m))
		}
	}
	return out
}

func (b *Broker) addWaiter(w *Waiter) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.waiters[w.Room] == nil {
		b.waiters[w.Room] = make(map[uint64]*Waiter)
	}
	b.waiters[w.Room][w.ID] = w
}

func (b *Broker) removeWaiter(w *Waiter) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if m := b.waiters[w.Room]; m != nil {
		delete(m, w.ID)
		if len(m) == 0 {
			delete(b.waiters, w.Room)
		}
	}
}

// SubscribeTail creates a read-only live message stream for CLI `agora tail` or future SSE UI.
func (b *Broker) SubscribeTail(roomName string) (*TailSub, func()) {
	sub := &TailSub{
		ID:   b.nextID.Add(1),
		Room: roomName,
		Ch:   make(chan model.Message, 64),
	}
	b.mu.Lock()
	b.tailSubs[sub.ID] = sub
	b.mu.Unlock()

	cancel := func() {
		b.mu.Lock()
		delete(b.tailSubs, sub.ID)
		b.mu.Unlock()
	}
	return sub, cancel
}

func (b *Broker) broadcastTail(msg model.Message) {
	b.mu.RLock()
	defer b.mu.RUnlock()
	for _, sub := range b.tailSubs {
		if sub.Room == "" || sub.Room == msg.Room {
			select {
			case sub.Ch <- msg:
			default:
			}
		}
	}
}

// State executes get/set/delete on a room's shared blackboard.
func (b *Broker) State(ctx context.Context, req model.StateRequest) (model.StateResponse, error) {
	rn, err := config.NormalizeRoom(req.Room)
	if err != nil {
		return model.StateResponse{}, fmt.Errorf("%w: %v", store.ErrInvalidArgument, err)
	}
	action := strings.ToLower(strings.TrimSpace(req.Action))
	if action == "" {
		action = "get"
	}

	switch action {
	case "get":
		if strings.TrimSpace(req.Key) == "" {
			entries, err := b.store.ListState(ctx, rn)
			if err != nil {
				return model.StateResponse{}, err
			}
			if entries == nil {
				entries = []model.StateEntry{}
			}
			return model.StateResponse{Room: rn, Entries: entries}, nil
		}
		entry, err := b.store.GetState(ctx, rn, req.Key)
		if err != nil {
			return model.StateResponse{}, err
		}
		return model.StateResponse{Room: rn, Entry: entry}, nil

	case "set":
		entry, err := b.store.SetState(ctx, rn, req.Key, req.Value, req.Handle, req.ExpectedVersion)
		if err != nil {
			return model.StateResponse{}, err
		}
		return model.StateResponse{Room: rn, Entry: &entry}, nil

	case "delete":
		deleted, err := b.store.DeleteState(ctx, rn, req.Key)
		if err != nil {
			return model.StateResponse{}, err
		}
		return model.StateResponse{Room: rn, Deleted: deleted}, nil

	default:
		return model.StateResponse{}, fmt.Errorf("%w: action must be 'get', 'set', or 'delete'", store.ErrInvalidArgument)
	}
}

// FileClaim executes claim/release/list on advisory file reservations.
func (b *Broker) FileClaim(ctx context.Context, req model.FileClaimRequest) (model.FileClaimResponse, error) {
	rn, err := config.NormalizeRoom(req.Room)
	if err != nil {
		return model.FileClaimResponse{}, fmt.Errorf("%w: %v", store.ErrInvalidArgument, err)
	}
	action := strings.ToLower(strings.TrimSpace(req.Action))
	if action == "" {
		action = "list"
	}

	switch action {
	case "list":
		claims, err := b.store.ListFileClaims(ctx, rn)
		if err != nil {
			return model.FileClaimResponse{}, err
		}
		if claims == nil {
			claims = []model.FileClaim{}
		}
		return model.FileClaimResponse{Room: rn, Claims: claims}, nil

	case "claim":
		if len(req.Patterns) == 0 {
			return model.FileClaimResponse{}, fmt.Errorf("%w: patterns cannot be empty for action=claim", store.ErrInvalidArgument)
		}
		claims, conflicts, err := b.store.ClaimFiles(ctx, rn, req.Handle, req.Patterns, req.Reason, req.TTLSeconds)
		if err != nil {
			return model.FileClaimResponse{}, err
		}
		if claims == nil {
			claims = []model.FileClaim{}
		}
		return model.FileClaimResponse{Room: rn, Claims: claims, Conflicts: conflicts}, nil

	case "release":
		n, err := b.store.ReleaseFiles(ctx, rn, req.Handle, req.Patterns)
		if err != nil {
			return model.FileClaimResponse{}, err
		}
		claims, err := b.store.ListFileClaims(ctx, rn)
		if err != nil {
			return model.FileClaimResponse{}, err
		}
		if claims == nil {
			claims = []model.FileClaim{}
		}
		return model.FileClaimResponse{Room: rn, Claims: claims, Released: n}, nil

	default:
		return model.FileClaimResponse{}, fmt.Errorf("%w: action must be 'claim', 'release', or 'list'", store.ErrInvalidArgument)
	}
}

// ResumeRoom resets loop guard state for a room.
func (b *Broker) ResumeRoom(ctx context.Context, req model.ResumeRoomRequest) (model.ResumeRoomResponse, error) {
	room, err := b.store.ResumeRoom(ctx, req.Room, req.MaxHops)
	if err != nil {
		return model.ResumeRoomResponse{}, err
	}
	return model.ResumeRoomResponse{Room: room}, nil
}

// ListDrivers probes all built-in and user-configured harness drivers.
func (b *Broker) ListDrivers(ctx context.Context) (model.ListDriversResponse, error) {
	list, err := b.drivers.ProbeAll(ctx)
	if err != nil {
		return model.ListDriversResponse{}, err
	}
	return model.ListDriversResponse{Drivers: list}, nil
}

// SyncEnv caches whitelisted harness environment variables forwarded from MCP stdio bridges.
func (b *Broker) SyncEnv(vars map[string]string) {
	b.drivers.UpdateAmbientEnv(vars)
}

// Summon creates/binds a new session in a target harness (or prepares a manual invite ticket)
// and queues the initial task message in the room.
func (b *Broker) Summon(ctx context.Context, req model.SummonRequest) (model.SummonResponse, error) {
	rn, err := config.NormalizeRoom(req.Room)
	if err != nil {
		return model.SummonResponse{}, fmt.Errorf("%w: %v", store.ErrInvalidArgument, err)
	}
	handle, err := config.NormalizeHandle(req.Handle)
	if err != nil {
		return model.SummonResponse{}, fmt.Errorf("%w: %v", store.ErrInvalidArgument, err)
	}
	drvName := strings.ToLower(strings.TrimSpace(req.Driver))
	if drvName == "" {
		return model.SummonResponse{}, fmt.Errorf("%w: driver is required", store.ErrInvalidArgument)
	}
	taskPrompt := strings.TrimSpace(req.Prompt)
	if taskPrompt == "" {
		return model.SummonResponse{}, fmt.Errorf("%w: prompt cannot be empty", store.ErrInvalidArgument)
	}

	spec, err := b.drivers.GetSpec(drvName)
	if err != nil {
		return model.SummonResponse{}, fmt.Errorf("%w: %v", store.ErrInvalidArgument, err)
	}

	room, err := b.store.EnsureRoom(ctx, rn, "", 0)
	if err != nil {
		return model.SummonResponse{}, err
	}
	if room.LoopGuardPaused {
		return model.SummonResponse{}, fmt.Errorf("room %q loop guard is paused; run `agora resume %s` first", rn, rn)
	}

	wakePol := req.WakePolicy
	if wakePol == "" {
		if spec.Wake != nil {
			wakePol = "auto"
		} else {
			wakePol = "manual"
		}
	}

	meta := make(map[string]string)
	if strings.TrimSpace(req.BaseURL) != "" {
		meta["base_url"] = strings.TrimSpace(req.BaseURL)
	}
	if strings.TrimSpace(req.Model) != "" {
		meta["model"] = strings.TrimSpace(req.Model)
	}

	// Pre-register target member BEFORE posting the task message so its initial read_seq precedes the task message.
	_, _, err = b.store.JoinRoom(ctx, model.JoinRoomRequest{
		Room:       rn,
		Handle:     handle,
		Harness:    drvName,
		Driver:     drvName,
		WakePolicy: wakePol,
		DriverMeta: meta,
		CWD:        req.CWD,
		Branch:     req.Branch,
		Summary:    "summoned via " + drvName,
	}, b.IsWaiting)
	if err != nil {
		return model.SummonResponse{}, err
	}

	caller := strings.TrimSpace(req.CallerHandle)
	if caller == "" || caller == handle {
		caller = "summon"
	} else if normCaller, cerr := config.NormalizeHandle(caller); cerr == nil {
		caller = normCaller
	}

	// Persist the task message in the room timeline with wake=false because Summon spawns directly below.
	wakeFalse := false
	msgBody := fmt.Sprintf("@%s %s", handle, taskPrompt)
	postResp, err := b.PostMessage(ctx, model.PostMessageRequest{
		Room:     rn,
		Handle:   caller,
		Kind:     "handoff",
		Body:     msgBody,
		Mentions: []string{handle},
		Wake:     &wakeFalse,
	})
	if err != nil {
		return model.SummonResponse{}, err
	}

	outcome, err := b.drivers.Spawn(ctx, b.bgCtx, driver.SpawnParams{
		Driver:  drvName,
		Room:    rn,
		Handle:  handle,
		CWD:     req.CWD,
		Branch:  req.Branch,
		Model:   req.Model,
		BaseURL: req.BaseURL,
		Task:    taskPrompt,
	}, func(sid string) {
		bindMeta := make(map[string]string)
		if req.BaseURL != "" {
			bindMeta["base_url"] = req.BaseURL
		}
		if req.Model != "" {
			bindMeta["model"] = req.Model
		}
		_ = b.store.SetMemberDriverBinding(context.Background(), rn, handle, drvName, sid, wakePol, bindMeta)
	})
	if err != nil {
		return model.SummonResponse{}, err
	}

	if outcome.ResolvedBaseURL != "" || outcome.ExternalSessionID != "" {
		bindMeta := map[string]string{}
		if outcome.ResolvedBaseURL != "" {
			bindMeta["base_url"] = outcome.ResolvedBaseURL
		}
		_ = b.store.SetMemberDriverBinding(ctx, rn, handle, drvName, outcome.ExternalSessionID, wakePol, bindMeta)
	}

	return model.SummonResponse{
		Status:            outcome.Status,
		Room:              rn,
		Handle:            handle,
		Driver:            drvName,
		ExternalSessionID: outcome.ExternalSessionID,
		MessageSeq:        postResp.Message.Seq,
		InvitePrompt:      outcome.InvitePrompt,
		Note:              outcome.Note,
	}, nil
}
