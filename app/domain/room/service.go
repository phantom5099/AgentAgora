package room

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/phantom5099/AgentAgora/app/platform/paths"
)

// Waiter tracks an active blocking L1 (room_wait) or L2 (agora listen) listener.
type Waiter struct {
	ID     uint64
	Room   string
	Handle string
	Filter string
	Ch     chan struct{}
}

// TailSub receives real-time published messages for CLI tail or SSE room streams.
type TailSub struct {
	ID   uint64
	Room string
	Ch   chan Message
}

// Service coordinates durable room storage with live waiters, presence, and SSE tail streams.
type Service struct {
	store     Store
	startedAt time.Time

	mu       sync.RWMutex
	waker    WakeDispatcher
	waiters  map[string]map[uint64]*Waiter
	tailSubs map[uint64]*TailSub
	nextID   atomic.Uint64
}

// NewService constructs a concrete room domain service backed by st.
func NewService(st Store) *Service {
	return &Service{
		store:     st,
		startedAt: time.Now().UTC(),
		waiters:   make(map[string]map[uint64]*Waiter),
		tailSubs:  make(map[uint64]*TailSub),
	}
}

// SetWakeDispatcher wires the optional L3 wake dispatcher at process assembly time.
func (s *Service) SetWakeDispatcher(d WakeDispatcher) {
	s.mu.Lock()
	s.waker = d
	s.mu.Unlock()
}

func (s *Service) wakeDispatcher() WakeDispatcher {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.waker
}

func (s *Service) StartedAt() time.Time { return s.startedAt }

// IsWaiting reports whether (room, handle) currently has an active L1/L2 waiter.
func (s *Service) IsWaiting(roomName, handle string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, w := range s.waiters[roomName] {
		if w.Handle == handle {
			return true
		}
	}
	return false
}

// ComputePresence derives accurate protocol presence from waiters and lease TTL.
func (s *Service) ComputePresence(m Member, now time.Time) Presence {
	if s.IsWaiting(m.Room, m.Handle) {
		return PresenceWaiting
	}
	if m.LeaseExpiresAt == nil || !m.LeaseExpiresAt.After(now) {
		return PresenceOffline
	}
	if m.LastDeliveredSeq > m.LastPostedSeq && now.Sub(m.LastSeenAt) < 5*time.Minute {
		return PresenceBusy
	}
	return PresenceActive
}

func (s *Service) enrichMembers(members []Member) []Member {
	now := time.Now().UTC()
	out := make([]Member, len(members))
	for i, m := range members {
		m.Presence = s.ComputePresence(m, now)
		out[i] = m
	}
	return out
}

func toBrief(m Member) MemberBrief {
	return MemberBrief{
		Handle:   m.Handle,
		Harness:  m.Harness,
		Presence: m.Presence,
		CWD:      m.CWD,
		Summary:  m.Summary,
	}
}

// List returns active collaboration rooms filtered by lifecycle and workspace criteria.
func (s *Service) List(ctx context.Context, req ListRequest) (ListResponse, error) {
	rooms, err := s.store.ListRooms(ctx)
	if err != nil {
		return ListResponse{}, err
	}
	wsFilter := strings.ToLower(NormalizePath(req.Workspace))
	summaries := make([]Summary, 0, len(rooms))

	for _, r := range rooms {
		if r.Closed && !req.IncludeClosed {
			continue
		}
		rawMembers, err := s.store.ListMembers(ctx, r.Name)
		if err != nil {
			return ListResponse{}, err
		}
		members := s.enrichMembers(rawMembers)

		online := make([]MemberBrief, 0)
		wsSet := make(map[string]struct{})
		var workspaces []string
		for _, m := range members {
			if m.CWD != "" {
				norm := strings.ToLower(NormalizePath(m.CWD))
				if _, ok := wsSet[norm]; !ok {
					wsSet[norm] = struct{}{}
					workspaces = append(workspaces, m.CWD)
				}
			}
			if m.Presence != PresenceOffline {
				online = append(online, toBrief(m))
			}
		}

		if req.OnlyOnline && len(online) == 0 {
			continue
		}
		if wsFilter != "" {
			matched := false
			for _, ws := range workspaces {
				normWS := strings.ToLower(NormalizePath(ws))
				if strings.Contains(normWS, wsFilter) || strings.Contains(wsFilter, normWS) {
					matched = true
					break
				}
			}
			if !matched {
				continue
			}
		}

		if !req.IncludeEmpty && len(online) == 0 && r.Seq == 0 {
			continue
		}

		summaries = append(summaries, Summary{
			Name:           r.Name,
			Topic:          r.Topic,
			Seq:            r.Seq,
			OnlineMembers:  online,
			Workspaces:     workspaces,
			Closed:         r.Closed,
			LastActivityAt: r.UpdatedAt,
		})
	}
	return ListResponse{DaemonVersion: paths.Version, Rooms: summaries}, nil
}

// Join enters or creates/reopens a room and returns a cold-start context snapshot.
func (s *Service) Join(ctx context.Context, req JoinRequest) (JoinResponse, error) {
	rm, member, err := s.store.JoinMember(ctx, req, s.IsWaiting)
	if err != nil {
		return JoinResponse{}, err
	}
	member.Presence = s.ComputePresence(member, time.Now().UTC())

	allMembers, err := s.store.ListMembers(ctx, rm.Name)
	if err != nil {
		return JoinResponse{}, err
	}
	enriched := s.enrichMembers(allMembers)
	peers := make([]Member, 0, len(enriched))
	for _, m := range enriched {
		if m.Handle != member.Handle {
			peers = append(peers, m)
		}
	}

	entries, err := s.store.ListState(ctx, rm.Name)
	if err != nil {
		return JoinResponse{}, err
	}
	if entries == nil {
		entries = []StateEntry{}
	}

	histLimit := req.HistoryLimit
	if histLimit <= 0 {
		histLimit = 15
	}
	recent, err := s.store.RecentMessages(ctx, rm.Name, histLimit)
	if err != nil {
		return JoinResponse{}, err
	}
	if recent == nil {
		recent = []Message{}
	}

	return JoinResponse{
		DaemonVersion:  paths.Version,
		Room:           rm,
		Member:         member,
		Peers:          peers,
		State:          entries,
		RecentMessages: recent,
	}, nil
}

// Leave marks a member offline cleanly.
func (s *Service) Leave(ctx context.Context, req LeaveRequest) (LeaveResponse, error) {
	rn, err := NormalizeRoom(req.Room)
	if err != nil {
		return LeaveResponse{}, err
	}
	h, err := NormalizeHandle(req.Handle)
	if err != nil {
		return LeaveResponse{}, err
	}
	if err := s.store.LeaveMember(ctx, rn, h); err != nil {
		return LeaveResponse{}, err
	}
	return LeaveResponse{Room: rn, Handle: h}, nil
}

// Close archives a room non-destructively: marks all members offline and wakes blocked waiters.
func (s *Service) Close(ctx context.Context, req CloseRequest) (CloseResponse, error) {
	rn, err := NormalizeRoom(req.Room)
	if err != nil {
		return CloseResponse{}, err
	}
	rm, err := s.store.CloseRoom(ctx, rn)
	if err != nil {
		return CloseResponse{}, err
	}
	s.notifyAllRoomWaiters(rn)
	return CloseResponse{
		DaemonVersion: paths.Version,
		Room:          rm,
	}, nil
}

// DisconnectSession marks all memberships bound to a closed MCP session offline.
func (s *Service) DisconnectSession(ctx context.Context, sessionID string) error {
	return s.store.DisconnectSession(ctx, sessionID)
}

// Who returns live room membership and presence state.
func (s *Service) Who(ctx context.Context, req WhoRequest) (WhoResponse, error) {
	rn, err := NormalizeRoom(req.Room)
	if err != nil {
		return WhoResponse{}, err
	}
	rm, err := s.store.GetRoom(ctx, rn)
	if err != nil {
		return WhoResponse{}, err
	}
	rawMembers, err := s.store.ListMembers(ctx, rn)
	if err != nil {
		return WhoResponse{}, err
	}
	enriched := s.enrichMembers(rawMembers)
	members := make([]Member, 0, len(enriched))
	for _, m := range enriched {
		if !req.IncludeOffline && m.Presence == PresenceOffline {
			continue
		}
		members = append(members, m)
	}
	return WhoResponse{
		DaemonVersion: paths.Version,
		Room:          rm,
		Members:       members,
	}, nil
}

// Detail returns a complete read-only room snapshot for inspection and Web UI views.
func (s *Service) Detail(ctx context.Context, req DetailRequest) (DetailResponse, error) {
	rn, err := NormalizeRoom(req.Room)
	if err != nil {
		return DetailResponse{}, err
	}
	rm, err := s.store.GetRoom(ctx, rn)
	if err != nil {
		return DetailResponse{}, err
	}
	rawMembers, err := s.store.ListMembers(ctx, rn)
	if err != nil {
		return DetailResponse{}, err
	}
	members := s.enrichMembers(rawMembers)
	entries, err := s.store.ListState(ctx, rn)
	if err != nil {
		return DetailResponse{}, err
	}
	if entries == nil {
		entries = []StateEntry{}
	}
	limit := req.HistoryLimit
	if limit <= 0 {
		limit = 50
	}
	recent, err := s.store.RecentMessages(ctx, rn, limit)
	if err != nil {
		return DetailResponse{}, err
	}
	if recent == nil {
		recent = []Message{}
	}
	return DetailResponse{
		DaemonVersion:  paths.Version,
		Room:           rm,
		Members:        members,
		State:          entries,
		RecentMessages: recent,
	}, nil
}

// Post persists a message, wakes matching L1/L2 waiters or delegates to WakeDispatcher, and returns receipts.
func (s *Service) Post(ctx context.Context, req PostRequest) (PostResponse, error) {
	msg, rm, suppressed, err := s.store.PostMessage(ctx, req)
	if err != nil {
		return PostResponse{}, err
	}
	s.broadcastTail(msg)

	rawMembers, err := s.store.ListMembers(ctx, rm.Name)
	if err != nil {
		return PostResponse{}, err
	}
	now := time.Now().UTC()
	byHandle := make(map[string]Member, len(rawMembers))
	for _, m := range rawMembers {
		m.Presence = s.ComputePresence(m, now)
		byHandle[m.Handle] = m
	}

	var receipts []DeliveryReceipt
	var warning string
	dispatcher := s.wakeDispatcher()

	switch {
	case suppressed:
		warning = fmt.Sprintf("Loop guard paused wakes in room %q after %d consecutive waking messages (max_hops=%d). Run `agora resume %s` or start a new user-directed message with reset_loop_guard=true.",
			rm.Name, rm.ConsecutiveWakes, rm.MaxHops, rm.Name)
		for _, target := range resolveTargets(msg, rawMembers) {
			receipts = append(receipts, DeliveryReceipt{
				Handle: target,
				Status: "suppressed_loop_guard",
				Note:   "message persisted, but wake suppressed by loop guard",
			})
		}

	case !msg.Wake:
		for _, target := range resolveTargets(msg, rawMembers) {
			receipts = append(receipts, DeliveryReceipt{
				Handle: target,
				Status: "no_wake",
				Note:   "message persisted with wake=false",
			})
		}

	default:
		wokenSet := s.wakeMatchingWaiters(msg)
		targets := resolveTargets(msg, rawMembers)
		if len(targets) == 0 {
			wokenHandles := make([]string, 0, len(wokenSet))
			for h := range wokenSet {
				wokenHandles = append(wokenHandles, h)
			}
			slices.Sort(wokenHandles)
			for _, h := range wokenHandles {
				receipts = append(receipts, DeliveryReceipt{
					Handle: h,
					Status: "woken",
					Note:   "subscribed with filter=all",
				})
			}
			break
		}

		for _, h := range targets {
			if _, ok := wokenSet[h]; ok {
				receipts = append(receipts, DeliveryReceipt{Handle: h, Status: "woken"})
				continue
			}
			m, exists := byHandle[h]
			if !exists {
				receipts = append(receipts, DeliveryReceipt{
					Handle: h,
					Status: "not_in_room",
					Note:   "target handle has not joined this room",
				})
				continue
			}
			if !rm.IsLoopGuardPaused() && dispatcher != nil && m.Driver != "" {
				if rec, handled := dispatcher.DispatchWake(WakeDispatchRequest{
					Room:           rm.Name,
					Member:         m,
					HasLiveSession: m.SessionID != "" && m.Presence != PresenceOffline,
					Sender:         msg.SenderHandle,
					Seq:            msg.Seq,
				}); handled {
					receipts = append(receipts, rec)
					continue
				}
			}
			switch m.Presence {
			case PresenceOffline:
				receipts = append(receipts, DeliveryReceipt{
					Handle: h,
					Status: "offline",
					Note:   "message queued; target is currently offline",
				})
			case PresenceBusy:
				receipts = append(receipts, DeliveryReceipt{
					Handle: h,
					Status: "queued_busy",
					Note:   "message queued; target is busy and will receive on next read/wait",
				})
			case PresenceWaiting:
				receipts = append(receipts, DeliveryReceipt{
					Handle: h,
					Status: "queued_active",
					Note:   "target is waiting with a non-matching filter; message queued",
				})
			default:
				receipts = append(receipts, DeliveryReceipt{
					Handle: h,
					Status: "queued_active",
					Note:   "message queued; target is active and will receive on next read/wait",
				})
			}
		}
	}

	if receipts == nil {
		receipts = []DeliveryReceipt{}
	}
	return PostResponse{
		Message:          msg,
		Receipts:         receipts,
		ConsecutiveWakes: rm.ConsecutiveWakes,
		MaxHops:          rm.MaxHops,
		Warning:          warning,
	}, nil
}

// Read incrementally reads room messages after a sequence cursor and advances read state.
func (s *Service) Read(ctx context.Context, req ReadRequest) (ReadResponse, error) {
	rn, err := NormalizeRoom(req.Room)
	if err != nil {
		return ReadResponse{}, err
	}
	var handle string
	if strings.TrimSpace(req.Handle) != "" {
		handle, err = NormalizeHandle(req.Handle)
		if err != nil {
			return ReadResponse{}, err
		}
	}

	var afterSeq int64
	if req.AfterSeq != nil {
		afterSeq = *req.AfterSeq
	} else if handle != "" {
		if m, err := s.store.GetMember(ctx, rn, handle); err == nil {
			afterSeq = m.ReadSeq
		}
	}

	msgs, latestSeq, hasMore, err := s.store.ReadMessages(ctx, rn, afterSeq, req.Limit)
	if err != nil {
		return ReadResponse{}, err
	}
	if msgs == nil {
		msgs = []Message{}
	}

	nextCursor := afterSeq
	if len(msgs) > 0 {
		nextCursor = msgs[len(msgs)-1].Seq
	} else if latestSeq > nextCursor {
		nextCursor = latestSeq
	}

	if handle != "" {
		if len(msgs) > 0 {
			if err := s.store.AdvanceCursor(ctx, rn, handle, nextCursor, false); err != nil {
				return ReadResponse{}, err
			}
		} else {
			if err := s.store.TouchMember(ctx, rn, handle); err != nil {
				return ReadResponse{}, err
			}
		}
	}

	return ReadResponse{
		Room:       rn,
		Messages:   msgs,
		NextCursor: nextCursor,
		LatestSeq:  latestSeq,
		HasMore:    hasMore,
	}, nil
}

// Wait blocks using check-register-recheck until a matching message arrives, the room closes, or timeout elapses.
func (s *Service) Wait(ctx context.Context, req WaitRequest) (WaitResponse, error) {
	rn, err := NormalizeRoom(req.Room)
	if err != nil {
		return WaitResponse{}, err
	}
	handle, err := NormalizeHandle(req.Handle)
	if err != nil {
		return WaitResponse{}, err
	}
	filter := strings.ToLower(strings.TrimSpace(req.Filter))
	if filter == "" {
		filter = "mentions"
	}
	if filter != "mentions" && filter != "all" {
		return WaitResponse{}, fmt.Errorf("%w: filter must be 'mentions' or 'all'", ErrInvalidArgument)
	}

	timeoutSec := req.TimeoutSec
	if timeoutSec <= 0 {
		timeoutSec = 45
	} else if timeoutSec > 300 {
		timeoutSec = 300
	}

	rm, err := s.store.GetRoom(ctx, rn)
	if errors.Is(err, ErrRoomNotFound) {
		rm, err = s.store.EnsureRoom(ctx, rn, "", 0, false)
	}
	if err != nil {
		return WaitResponse{}, err
	}
	if rm.Closed {
		return WaitResponse{
			Status:    "room_closed",
			Room:      rn,
			Messages:  []Message{},
			LatestSeq: rm.Seq,
			Hint:      fmt.Sprintf("Room %q has been closed.", rn),
		}, nil
	}

	autoJoined := false
	member, err := s.store.GetMember(ctx, rn, handle)
	switch {
	case errors.Is(err, ErrMemberNotFound):
		_, member, err = s.store.JoinMember(ctx, JoinRequest{
			Room:      rn,
			Handle:    handle,
			SessionID: req.SessionID,
		}, s.IsWaiting)
		if err != nil {
			return WaitResponse{}, err
		}
		autoJoined = true
	case err != nil:
		return WaitResponse{}, err
	default:
		if err := s.store.TouchMember(ctx, rn, handle); err != nil {
			return WaitResponse{}, err
		}
	}

	afterSeq := member.ReadSeq
	if autoJoined {
		afterSeq = 0
	}
	if req.AfterSeq != nil {
		afterSeq = *req.AfterSeq
	}

	checkQueued := func() (*WaitResponse, error) {
		msgs, latestSeq, _, err := s.store.ReadMessages(ctx, rn, afterSeq, 100)
		if err != nil {
			return nil, err
		}
		triggered := false
		for _, m := range msgs {
			if messageTriggersWaiter(m, handle, filter) {
				triggered = true
				break
			}
		}
		if !triggered {
			return nil, nil
		}
		nextCursor := msgs[len(msgs)-1].Seq
		if err := s.store.AdvanceCursor(ctx, rn, handle, nextCursor, true); err != nil {
			return nil, err
		}
		return &WaitResponse{
			Status:     "messages",
			Room:       rn,
			Messages:   msgs,
			NextCursor: nextCursor,
			LatestSeq:  latestSeq,
		}, nil
	}

	if resp, err := checkQueued(); err != nil {
		return WaitResponse{}, err
	} else if resp != nil {
		return *resp, nil
	}

	w := &Waiter{
		ID:     s.nextID.Add(1),
		Room:   rn,
		Handle: handle,
		Filter: filter,
		Ch:     make(chan struct{}, 1),
	}
	s.addWaiter(w)
	roomClosed := false
	defer func() {
		s.removeWaiter(w)
		if !roomClosed {
			cleanCtx, cancelClean := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
			defer cancelClean()
			if rNow, err := s.store.GetRoom(cleanCtx, rn); err == nil && !rNow.Closed {
				_ = s.store.TouchMember(cleanCtx, rn, handle)
			}
		}
	}()

	// Re-check queued messages and room-close state after waiter registration to close TOCTOU windows.
	if resp, err := checkQueued(); err != nil {
		return WaitResponse{}, err
	} else if resp != nil {
		return *resp, nil
	}
	if rNow, err := s.store.GetRoom(ctx, rn); err == nil && rNow.Closed {
		roomClosed = true
		return WaitResponse{
			Status:     "room_closed",
			Room:       rn,
			Messages:   []Message{},
			NextCursor: afterSeq,
			LatestSeq:  rNow.Seq,
			Hint:       fmt.Sprintf("Room %q has been closed.", rn),
		}, nil
	}

	timer := time.NewTimer(time.Duration(timeoutSec) * time.Second)
	defer timer.Stop()

	for {
		select {
		case <-w.Ch:
			if resp, err := checkQueued(); err != nil {
				return WaitResponse{}, err
			} else if resp != nil {
				return *resp, nil
			}
			if rNow, err := s.store.GetRoom(ctx, rn); err == nil && rNow.Closed {
				roomClosed = true
				return WaitResponse{
					Status:     "room_closed",
					Room:       rn,
					Messages:   []Message{},
					NextCursor: afterSeq,
					LatestSeq:  rNow.Seq,
					Hint:       fmt.Sprintf("Room %q has been closed.", rn),
				}, nil
			}
		case <-timer.C:
			rNow, _ := s.store.GetRoom(ctx, rn)
			status := "timeout"
			hint := "No matching messages yet. Call room_wait again if you are still expecting a reply, or check online_peers."
			if rNow.Closed {
				roomClosed = true
				status = "room_closed"
				hint = fmt.Sprintf("Room %q has been closed.", rn)
			} else if rNow.IsLoopGuardPaused() {
				status = "loop_guard_paused"
				hint = fmt.Sprintf("Room %q loop guard is paused; wakes are suspended until resumed via `agora resume %s`.", rn, rn)
			}
			return WaitResponse{
				Status:      status,
				Room:        rn,
				Messages:    []Message{},
				NextCursor:  afterSeq,
				LatestSeq:   rNow.Seq,
				OnlinePeers: s.onlinePeers(ctx, rn, handle),
				Hint:        hint,
			}, nil
		case <-ctx.Done():
			return WaitResponse{}, ctx.Err()
		}
	}
}

// State reads, writes (with optional optimistic version lock), or deletes blackboard entries.
func (s *Service) State(ctx context.Context, req StateRequest) (StateResponse, error) {
	rn, err := NormalizeRoom(req.Room)
	if err != nil {
		return StateResponse{}, err
	}
	action := strings.ToLower(strings.TrimSpace(req.Action))
	if action == "" {
		action = "get"
	}
	switch action {
	case "get":
		if strings.TrimSpace(req.Key) == "" {
			entries, err := s.store.ListState(ctx, rn)
			if err != nil {
				return StateResponse{}, err
			}
			if entries == nil {
				entries = []StateEntry{}
			}
			return StateResponse{Room: rn, Entries: entries}, nil
		}
		entry, err := s.store.GetState(ctx, rn, req.Key)
		if err != nil {
			return StateResponse{}, err
		}
		return StateResponse{Room: rn, Entry: entry}, nil
	case "set":
		entry, err := s.store.SetState(ctx, rn, req.Key, req.Value, req.Handle, req.ExpectedVersion)
		if err != nil {
			return StateResponse{}, err
		}
		return StateResponse{Room: rn, Entry: &entry}, nil
	case "delete":
		deleted, err := s.store.DeleteState(ctx, rn, req.Key)
		if err != nil {
			return StateResponse{}, err
		}
		return StateResponse{Room: rn, Deleted: deleted}, nil
	default:
		return StateResponse{}, fmt.Errorf("%w: action must be 'get', 'set', or 'delete'", ErrInvalidArgument)
	}
}

// Resume resets loop guard state for a room.
func (s *Service) Resume(ctx context.Context, req ResumeRequest) (ResumeResponse, error) {
	rm, err := s.store.ResumeRoom(ctx, req.Room, req.MaxHops)
	if err != nil {
		return ResumeResponse{}, err
	}
	return ResumeResponse{Room: rm}, nil
}

// --- Summon & L3 Wake Coordination Primitives (consumed via narrow port in cmd/agora) ---

// CheckSummonTarget validates room/handle invariants before any external spawn side effects run.
func (s *Service) CheckSummonTarget(ctx context.Context, roomName, handle string) (string, string, error) {
	rn, err := NormalizeRoom(roomName)
	if err != nil {
		return "", "", err
	}
	h, err := NormalizeHandle(handle)
	if err != nil {
		return "", "", err
	}
	if rm, err := s.store.GetRoom(ctx, rn); err == nil {
		if rm.IsLoopGuardPaused() {
			return "", "", fmt.Errorf("%w: room %q loop guard is paused; run `agora resume %s` first", ErrRoomPaused, rn, rn)
		}
	} else if !errors.Is(err, ErrRoomNotFound) {
		return "", "", err
	}
	if existing, err := s.store.GetMember(ctx, rn, h); err == nil {
		now := time.Now().UTC()
		live := (existing.LeaseExpiresAt != nil && existing.LeaseExpiresAt.After(now)) || s.IsWaiting(rn, h)
		if live && existing.SessionID != "" {
			return "", "", fmt.Errorf("%w: handle %q is already active in room %q (harness=%q)", ErrHandleInUse, h, rn, existing.Harness)
		}
	} else if !errors.Is(err, ErrMemberNotFound) {
		return "", "", err
	}
	return rn, h, nil
}

// StageSummon pre-registers an offline pending member and appends the handoff message atomically.
func (s *Service) StageSummon(ctx context.Context, p StageSummonParams) (SummonStaging, Message, error) {
	st, msg, err := s.store.StageSummon(ctx, p)
	if err != nil {
		return SummonStaging{}, Message{}, err
	}
	s.broadcastTail(msg)
	return st, msg, nil
}

// RollbackSummon cleans up pre-registration and orphan handoff message if synchronous startup fails before handshake.
func (s *Service) RollbackSummon(ctx context.Context, st SummonStaging) error {
	return s.store.RollbackSummon(ctx, st)
}

// BindMemberDriver updates driver/session binding metadata on an existing member.
func (s *Service) BindMemberDriver(ctx context.Context, roomName, handle, drv, extSessionID, wakePolicy string, meta map[string]string) error {
	return s.store.SetMemberDriverBinding(ctx, roomName, handle, drv, extSessionID, wakePolicy, meta)
}

// GetRoomAndMember fetches live room and member state for pre-wake verification.
func (s *Service) GetRoomAndMember(ctx context.Context, roomName, handle string) (Room, Member, error) {
	rm, err := s.store.GetRoom(ctx, roomName)
	if err != nil {
		return Room{}, Member{}, err
	}
	mem, err := s.store.GetMember(ctx, roomName, handle)
	if err != nil {
		return Room{}, Member{}, err
	}
	return rm, mem, nil
}

// SubscribeTail registers a live message subscriber for CLI tail or SSE streaming.
func (s *Service) SubscribeTail(roomName string) (*TailSub, func()) {
	sub := &TailSub{
		ID:   s.nextID.Add(1),
		Room: roomName,
		Ch:   make(chan Message, 64),
	}
	s.mu.Lock()
	s.tailSubs[sub.ID] = sub
	s.mu.Unlock()
	cancel := func() {
		s.mu.Lock()
		delete(s.tailSubs, sub.ID)
		s.mu.Unlock()
	}
	return sub, cancel
}

func (s *Service) broadcastTail(msg Message) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, sub := range s.tailSubs {
		if sub.Room == "" || sub.Room == msg.Room {
			select {
			case sub.Ch <- msg:
			default:
			}
		}
	}
}

func (s *Service) onlinePeers(ctx context.Context, roomName, excludeHandle string) []MemberBrief {
	raw, err := s.store.ListMembers(ctx, roomName)
	if err != nil {
		return nil
	}
	enriched := s.enrichMembers(raw)
	var out []MemberBrief
	for _, m := range enriched {
		if m.Handle != excludeHandle && m.Presence != PresenceOffline {
			out = append(out, toBrief(m))
		}
	}
	return out
}

func (s *Service) addWaiter(w *Waiter) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.waiters[w.Room] == nil {
		s.waiters[w.Room] = make(map[uint64]*Waiter)
	}
	s.waiters[w.Room][w.ID] = w
}

func (s *Service) removeWaiter(w *Waiter) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if m := s.waiters[w.Room]; m != nil {
		delete(m, w.ID)
		if len(m) == 0 {
			delete(s.waiters, w.Room)
		}
	}
}

func (s *Service) wakeMatchingWaiters(msg Message) map[string]struct{} {
	woken := make(map[string]struct{})
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, w := range s.waiters[msg.Room] {
		if messageTriggersWaiter(msg, w.Handle, w.Filter) {
			select {
			case w.Ch <- struct{}{}:
			default:
			}
			woken[w.Handle] = struct{}{}
		}
	}
	return woken
}

func (s *Service) notifyAllRoomWaiters(roomName string) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, w := range s.waiters[roomName] {
		select {
		case w.Ch <- struct{}{}:
		default:
		}
	}
}

func resolveTargets(msg Message, members []Member) []string {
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

func messageTriggersWaiter(msg Message, handle, filter string) bool {
	if !msg.Wake || msg.SenderHandle == handle {
		return false
	}
	if filter == "all" {
		return true
	}
	for _, m := range msg.Mentions {
		if m == handle || m == "all" {
			return true
		}
	}
	return false
}
