// 本文件实现协同房间领域核心服务 Service，编排持久化存储、内存等待器、实时在线态推导与事件流广播。
//
// 独占设计秘密：
//   - 实时在线态推导与超时租约离场回填口径（waiting / busy / active / offline）；
//   - Wait 双检注册（checkQueued -> addWaiter -> checkQueued）与关房全量唤醒联动；
//   - 闲置房间归档判定、消息投递回执拼装与 L3 外部唤醒派发协调。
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

// Waiter 记录一个处于阻塞等待中的 L1（room_wait）或 L2（agora listen）监听器。
type Waiter struct {
	// ID 为服务内单调递增的等待器唯一编号，用作 waiters 映射主键。
	ID uint64
	// Room 为等待器订阅的规范化房间名。
	Room RoomName
	// Handle 为等待器所属成员的规范化句柄。
	Handle Handle
	// Filter 为唤醒过滤模式（"mentions" 或 "all"）。
	Filter string
	// Ch 为容量为 1 的非阻塞唤醒信号通道，收到信号或关房广播时解除阻塞。
	Ch chan struct{}
}

// SyncNotice 表示非消息类的房间状态变更提示，供 UI 订阅者去抖刷新快照。
type SyncNotice struct {
	// Room 为发生状态变更的房间名称。
	Room string `json:"room"`
	// Reason 为变更类别标识（如 "room"、"member"、"waiter"、"state"）。
	Reason string `json:"reason"`
}

// StreamEvent 是经 SubscribeTail 推送的闭合联合事件接口（仅允许 MessageEvent 或 SyncEvent 实现）。
type StreamEvent interface {
	// EventRoom 返回该事件所属的房间名称，供订阅过滤使用。
	EventRoom() string
	// isStreamEvent 为包内未导出闭合标记方法，防止外部包扩展未知事件变体。
	isStreamEvent()
}

// MessageEvent 封装经 SubscribeTail 实时广播的已持久化房间消息。
type MessageEvent struct {
	// Message 为刚落库并附带回执的房间消息快照。
	Message Message
}

// EventRoom 返回消息所属的房间名称。
func (e MessageEvent) EventRoom() string { return e.Message.Room }

// isStreamEvent 标记 MessageEvent 为合法的 StreamEvent 闭合变体。
func (MessageEvent) isStreamEvent() {}

// SyncEvent 封装经 SubscribeTail 广播的轻量级房间状态变更通知。
type SyncEvent struct {
	// Notice 为携带房间名与变更类别的同步提示载荷。
	Notice SyncNotice
}

// EventRoom 返回状态同步通知所属的房间名称。
func (e SyncEvent) EventRoom() string { return e.Notice.Room }

// isStreamEvent 标记 SyncEvent 为合法的 StreamEvent 闭合变体。
func (SyncEvent) isStreamEvent() {}

// TailSub 表示一个面向 CLI tail 或 SSE 流的实时房间事件订阅句柄。
type TailSub struct {
	// ID 为订阅句柄唯一编号，用于取消订阅时从 tailSubs 映射摘除。
	ID uint64
	// Room 为过滤的目标房间名；零值表示订阅全部房间的事件。
	Room RoomName
	// Ch 为带缓冲的事件推送通道，慢消费者溢出时采用非阻塞丢弃以避免阻塞写路径。
	Ch chan StreamEvent
}

// Service 协调房间持久化存储、内存等待器、实时在线态推导与 SSE 尾流广播。
type Service struct {
	// store 为底层持久化存储接口（生产环境注入 room/sqlite）。
	store Store
	// startedAt 记录服务启动的 UTC 时间，供运行态查询与健康诊断使用。
	startedAt time.Time

	// mu 保护 waker、waiters 与 tailSubs 的并发读写；持锁期间严禁执行任何 I/O 或阻塞操作。
	mu sync.RWMutex
	// waker 为可选的 L3 自动唤醒派发器，由组合根在启动时注入（受 mu 保护）。
	waker WakeDispatcher
	// waiters 按房间与等待器 ID 索引当前阻塞中的 L1/L2 等待器（受 mu 保护）。
	waiters map[RoomName]map[uint64]*Waiter
	// tailSubs 按订阅 ID 索引当前活跃的 CLI/SSE 实时事件订阅者（受 mu 保护）。
	tailSubs map[uint64]*TailSub
	// nextID 为等待器与事件订阅分配无锁单调递增编号。
	nextID atomic.Uint64
}

// NewService 使用给定持久化存储构造具体的房间领域服务实例。
func NewService(st Store) *Service {
	return &Service{
		store:     st,
		startedAt: time.Now().UTC(),
		waiters:   make(map[RoomName]map[uint64]*Waiter),
		tailSubs:  make(map[uint64]*TailSub),
	}
}

// SetWakeDispatcher 在进程装配阶段注入可选的 L3 自动唤醒派发器。
func (s *Service) SetWakeDispatcher(d WakeDispatcher) {
	s.mu.Lock()
	s.waker = d
	s.mu.Unlock()
}

// wakeDispatcher 在读锁保护下读取当前已装配的 L3 唤醒派发器。
func (s *Service) wakeDispatcher() WakeDispatcher {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.waker
}

// StartedAt 返回房间服务的启动 UTC 时间戳。
func (s *Service) StartedAt() time.Time { return s.startedAt }

// isWaiting 检查指定房间与成员当前是否至少持有一个活跃的 L1/L2 等待器。
func (s *Service) isWaiting(rn RoomName, h Handle) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, w := range s.waiters[rn] {
		if w.Handle == h {
			return true
		}
	}
	return false
}

// computePresence 结合内存等待器状态、租约截止时间与投递/发言游标推导成员实时在线态。
func (s *Service) computePresence(m Member, now time.Time) Presence {
	if rn, rerr := ParseRoomName(m.Room); rerr == nil {
		if h, herr := ParseHandle(m.Handle); herr == nil && s.isWaiting(rn, h) {
			return PresenceWaiting
		}
	}
	if m.LeaseExpiresAt == nil || !m.LeaseExpiresAt.After(now) {
		return PresenceOffline
	}
	if m.LastDeliveredSeq > m.LastPostedSeq && now.Sub(m.LastSeenAt) < 5*time.Minute {
		return PresenceBusy
	}
	return PresenceActive
}

// enrichMembers 为成员列表填充实时推导的 Presence，并对已过期但未落库离场的成员回填离场时间与原因。
func (s *Service) enrichMembers(members []Member) []Member {
	now := time.Now().UTC()
	out := make([]Member, len(members))
	for i, m := range members {
		m.Presence = s.computePresence(m, now)
		if m.Presence == PresenceOffline && m.LeftAt == nil && m.LeaseExpiresAt != nil && !m.LeaseExpiresAt.After(now) {
			exp := *m.LeaseExpiresAt
			m.LeftAt = &exp
			m.LeaveReason = "expired"
		}
		out[i] = m
	}
	return out
}

// toBrief 将完整成员实体裁剪为用于列表与等待提示的精简摘要。
func toBrief(m Member) MemberBrief {
	return MemberBrief{
		Handle:   m.Handle,
		Harness:  m.Harness,
		Presence: m.Presence,
		CWD:      m.CWD,
		Summary:  m.Summary,
	}
}

// List 按关闭状态、在线人数、空房策略与工作区路径过滤条件返回协同房间概要列表。
func (s *Service) List(ctx context.Context, req ListRequest) (ListResponse, error) {
	rooms, err := s.store.ListRooms(ctx)
	if err != nil {
		return ListResponse{}, err
	}
	wsFilter := strings.ToLower(normalizePath(req.Workspace))
	summaries := make([]Summary, 0, len(rooms))

	for _, r := range rooms {
		if r.Closed && !req.IncludeClosed {
			continue
		}
		rn, err := ParseRoomName(r.Name)
		if err != nil {
			return ListResponse{}, err
		}
		rawMembers, err := s.store.ListMembers(ctx, rn)
		if err != nil {
			return ListResponse{}, err
		}
		members := s.enrichMembers(rawMembers)

		online := make([]MemberBrief, 0)
		wsSet := make(map[string]struct{})
		var workspaces []string
		for _, m := range members {
			if m.CWD != "" {
				norm := strings.ToLower(normalizePath(m.CWD))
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
				normWS := strings.ToLower(normalizePath(ws))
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
			Name:            r.Name,
			Topic:           r.Topic,
			Seq:             r.Seq,
			LoopGuardPaused: r.IsLoopGuardPaused(),
			OnlineMembers:   online,
			Workspaces:      workspaces,
			Closed:          r.Closed,
			LastActivityAt:  r.UpdatedAt,
		})
	}
	return ListResponse{DaemonVersion: paths.Version, Rooms: summaries}, nil
}

// Join 加入、新建或重开房间，并返回包含同伴列表、黑板状态与近期历史消息的冷启动快照。
func (s *Service) Join(ctx context.Context, req JoinRequest) (JoinResponse, error) {
	rn, err := ParseRoomName(req.Room)
	if err != nil {
		return JoinResponse{}, err
	}
	h, err := ParseHandle(req.Handle)
	if err != nil {
		return JoinResponse{}, err
	}
	var wpPtr *WakePolicy
	if strings.TrimSpace(req.WakePolicy) != "" {
		wp, werr := ParseWakePolicy(req.WakePolicy, WakePolicyManual)
		if werr != nil {
			return JoinResponse{}, werr
		}
		wpPtr = &wp
	}

	rm, member, err := s.store.JoinMember(ctx, JoinInput{
		Room:              rn,
		Handle:            h,
		SessionID:         req.SessionID,
		Harness:           req.Harness,
		Driver:            strings.ToLower(strings.TrimSpace(req.Driver)),
		ExternalSessionID: strings.TrimSpace(req.ExternalSessionID),
		WakePolicy:        wpPtr,
		DriverMeta:        req.DriverMeta,
		Topic:             strings.TrimSpace(req.Topic),
		CWD:               req.CWD,
		Summary:           req.Summary,
		MaxHops:           req.MaxHops,
		Force:             req.Force,
	}, s.isWaiting)
	if err != nil {
		return JoinResponse{}, err
	}
	member.Presence = s.computePresence(member, time.Now().UTC())

	allMembers, err := s.store.ListMembers(ctx, rn)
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

	entries, err := s.store.ListState(ctx, rn)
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
	recent, _, err := s.store.RecentMessages(ctx, rn, 0, histLimit)
	if err != nil {
		return JoinResponse{}, err
	}
	if recent == nil {
		recent = []Message{}
	}
	s.notifySync(rn, "member")

	return JoinResponse{
		DaemonVersion:  paths.Version,
		Room:           rm,
		Member:         member,
		Peers:          peers,
		State:          entries,
		RecentMessages: recent,
	}, nil
}

// Leave 将指定成员标记为主动离场离线，并广播成员变更通知。
func (s *Service) Leave(ctx context.Context, req LeaveRequest) (LeaveResponse, error) {
	rn, err := ParseRoomName(req.Room)
	if err != nil {
		return LeaveResponse{}, err
	}
	h, err := ParseHandle(req.Handle)
	if err != nil {
		return LeaveResponse{}, err
	}
	if err := s.store.LeaveMember(ctx, rn, h); err != nil {
		return LeaveResponse{}, err
	}
	s.notifySync(rn, "member")
	return LeaveResponse{Room: rn.String(), Handle: h.String()}, nil
}

// Close 非破坏性地归档关闭房间：清理成员在线租约、广播唤醒所有挂起等待器并推送房间变更通知。
func (s *Service) Close(ctx context.Context, req CloseRequest) (CloseResponse, error) {
	rn, err := ParseRoomName(req.Room)
	if err != nil {
		return CloseResponse{}, err
	}
	rm, err := s.store.CloseRoom(ctx, rn)
	if err != nil {
		return CloseResponse{}, err
	}
	s.notifyAllRoomWaiters(rn)
	s.notifySync(rn, "room")
	return CloseResponse{
		DaemonVersion: paths.Version,
		Room:          rm,
	}, nil
}

// CloseInactive 批量归档当前所有零在线成员的开放房间，并唤醒可能残留的等待器。
func (s *Service) CloseInactive(ctx context.Context, _ CloseInactiveRequest) (CloseInactiveResponse, error) {
	rooms, err := s.store.ListRooms(ctx)
	if err != nil {
		return CloseInactiveResponse{}, err
	}
	closed := make([]string, 0)
	for _, r := range rooms {
		if r.Closed {
			continue
		}
		rn, err := ParseRoomName(r.Name)
		if err != nil {
			return CloseInactiveResponse{}, err
		}
		rawMembers, err := s.store.ListMembers(ctx, rn)
		if err != nil {
			return CloseInactiveResponse{}, err
		}
		hasOnline := false
		for _, m := range s.enrichMembers(rawMembers) {
			if m.Presence != PresenceOffline {
				hasOnline = true
				break
			}
		}
		if hasOnline {
			continue
		}
		rm, err := s.store.CloseRoom(ctx, rn)
		if err != nil {
			return CloseInactiveResponse{}, err
		}
		s.notifyAllRoomWaiters(rn)
		s.notifySync(rn, "room")
		closed = append(closed, rm.Name)
	}
	return CloseInactiveResponse{
		DaemonVersion: paths.Version,
		Closed:        closed,
	}, nil
}

// DisconnectSession 将绑定到已关闭 MCP 会话的所有成员标记为断线离线，并通知受影响房间刷新。
func (s *Service) DisconnectSession(ctx context.Context, sessionID string) error {
	rooms, err := s.store.DisconnectSession(ctx, sessionID)
	if err != nil {
		return err
	}
	for _, rn := range rooms {
		s.notifySync(rn, "member")
	}
	return nil
}

// Who 查询房间当前成员列表及实时推导的在线态（默认过滤离线成员）。
func (s *Service) Who(ctx context.Context, req WhoRequest) (WhoResponse, error) {
	rn, err := ParseRoomName(req.Room)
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

// Detail 返回房间的完整只读快照（元数据、成员、黑板、分页消息与对齐事件），供详情接口与 Web 控制台使用。
func (s *Service) Detail(ctx context.Context, req DetailRequest) (DetailResponse, error) {
	rn, err := ParseRoomName(req.Room)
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
	var beforeSeq int64
	if req.BeforeSeq != nil {
		if *req.BeforeSeq <= 0 {
			return DetailResponse{}, fmt.Errorf("%w: before_seq must be positive", ErrInvalidArgument)
		}
		beforeSeq = *req.BeforeSeq
	}
	recent, hasMore, err := s.store.RecentMessages(ctx, rn, beforeSeq, limit)
	if err != nil {
		return DetailResponse{}, err
	}
	if recent == nil {
		recent = []Message{}
	}
	var events []MemberEvent
	if beforeSeq == 0 || len(recent) > 0 {
		var evMinSeq, evMaxSeq int64
		if beforeSeq > 0 {
			evMaxSeq = beforeSeq
			if hasMore {
				evMinSeq = recent[0].Seq
			}
		} else if hasMore && len(recent) > 0 {
			evMinSeq = recent[0].Seq
		}
		events, err = s.store.ListMemberEvents(ctx, rn, evMinSeq, evMaxSeq, 200)
		if err != nil {
			return DetailResponse{}, err
		}
	}
	return DetailResponse{
		DaemonVersion:  paths.Version,
		Room:           rm,
		Members:        members,
		State:          entries,
		RecentMessages: recent,
		Events:         events,
		HasMoreHistory: hasMore,
	}, nil
}

// RecentFeed 返回所有开放房间的近期跨房消息，用于全局 Firehose 视图首屏加载。
func (s *Service) RecentFeed(ctx context.Context, limit int) (FeedResponse, error) {
	msgs, err := s.store.RecentGlobalMessages(ctx, limit)
	if err != nil {
		return FeedResponse{}, err
	}
	if msgs == nil {
		msgs = []Message{}
	}
	return FeedResponse{
		DaemonVersion: paths.Version,
		Messages:      msgs,
	}, nil
}

// Post 持久化房内消息，唤醒匹配的 L1/L2 等待器或按需委派 WakeDispatcher 执行 L3 唤醒，并持久化投递回执。
func (s *Service) Post(ctx context.Context, req PostRequest) (PostResponse, error) {
	rn, err := ParseRoomName(req.Room)
	if err != nil {
		return PostResponse{}, err
	}
	h, err := ParseHandle(req.Handle)
	if err != nil {
		return PostResponse{}, err
	}
	body := strings.TrimSpace(req.Body)
	if body == "" {
		return PostResponse{}, fmt.Errorf("%w: message body cannot be empty", ErrInvalidArgument)
	}
	wake := true
	if req.Wake != nil {
		wake = *req.Wake
	}
	refs := req.Refs
	if refs == nil {
		refs = []Ref{}
	}
	msg, rm, suppressed, err := s.store.PostMessage(ctx, PostInput{
		Room:           rn,
		Handle:         h,
		SessionID:      req.SessionID,
		Harness:        req.Harness,
		Body:           body,
		Mentions:       ParseMentions(body, req.Mentions, h),
		Refs:           refs,
		Wake:           wake,
		ResetLoopGuard: req.ResetLoopGuard,
	})
	if err != nil {
		return PostResponse{}, err
	}

	rawMembers, err := s.store.ListMembers(ctx, rn)
	if err != nil {
		s.broadcastTail(msg)
		return PostResponse{}, err
	}
	now := time.Now().UTC()
	byHandle := make(map[string]Member, len(rawMembers))
	for _, m := range rawMembers {
		m.Presence = s.computePresence(m, now)
		byHandle[m.Handle] = m
	}

	var receipts []DeliveryReceipt
	var warning string
	dispatcher := s.wakeDispatcher()

	switch {
	case suppressed:
		warning = fmt.Sprintf("Loop guard paused wakes in room %q after %d consecutive waking messages (max_hops=%d). Run `agora resume %s` or start a new user-directed message with reset_loop_guard=true.",
			rm.Name, rm.ConsecutiveWakes, rm.MaxHops, rm.Name)
		targets := resolveTargets(msg, rawMembers)
		targetSet := make(map[string]struct{}, len(targets))
		for _, target := range targets {
			targetSet[target] = struct{}{}
			receipts = append(receipts, DeliveryReceipt{
				Handle: target,
				Status: "suppressed_loop_guard",
				Note:   "message persisted, but wake suppressed by loop guard",
			})
		}
		for _, wh := range s.allFilterWaiterHandles(rn, h) {
			if _, listed := targetSet[wh]; !listed {
				receipts = append(receipts, DeliveryReceipt{
					Handle: wh,
					Status: "suppressed_loop_guard",
					Note:   "message persisted, but wake suppressed by loop guard (filter=all)",
				})
			}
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
		wokenSet := s.wakeMatchingWaiters(rn, msg)
		targets := resolveTargets(msg, rawMembers)
		if len(targets) == 0 {
			wokenHandles := make([]string, 0, len(wokenSet))
			for wh := range wokenSet {
				wokenHandles = append(wokenHandles, wh)
			}
			slices.Sort(wokenHandles)
			for _, wh := range wokenHandles {
				receipts = append(receipts, DeliveryReceipt{
					Handle: wh,
					Status: "woken",
					Note:   "subscribed with filter=all",
				})
			}
			break
		}

		targetSet := make(map[string]struct{}, len(targets))
		for _, th := range targets {
			targetSet[th] = struct{}{}
			if _, ok := wokenSet[th]; ok {
				receipts = append(receipts, DeliveryReceipt{Handle: th, Status: "woken"})
				continue
			}
			m, exists := byHandle[th]
			if !exists {
				receipts = append(receipts, DeliveryReceipt{
					Handle: th,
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
					Handle: th,
					Status: "offline",
					Note:   "message queued; target is currently offline",
				})
			case PresenceBusy:
				receipts = append(receipts, DeliveryReceipt{
					Handle: th,
					Status: "queued_busy",
					Note:   "message queued; target is busy and will receive on next read/wait",
				})
			case PresenceWaiting:
				receipts = append(receipts, DeliveryReceipt{
					Handle: th,
					Status: "queued_active",
					Note:   "target is waiting with a non-matching filter; message queued",
				})
			case PresenceActive:
				receipts = append(receipts, DeliveryReceipt{
					Handle: th,
					Status: "queued_active",
					Note:   "message queued; target is active and will receive on next read/wait",
				})
			}
		}

		// 补充记录未被显式提及、但以 filter=all 订阅而被本消息一并唤醒的等待者。
		extraWoken := make([]string, 0)
		for wh := range wokenSet {
			if _, listed := targetSet[wh]; !listed {
				extraWoken = append(extraWoken, wh)
			}
		}
		slices.Sort(extraWoken)
		for _, wh := range extraWoken {
			receipts = append(receipts, DeliveryReceipt{
				Handle: wh,
				Status: "woken",
				Note:   "subscribed with filter=all",
			})
		}
	}

	if receipts == nil {
		receipts = []DeliveryReceipt{}
	}
	if len(receipts) > 0 {
		saveCtx, cancelSave := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
		defer cancelSave()
		if saveErr := s.store.UpdateMessageReceipts(saveCtx, rn, msg.Seq, receipts); saveErr != nil {
			s.broadcastTail(msg)
			return PostResponse{}, saveErr
		}
		msg.Receipts = receipts
	}
	s.broadcastTail(msg)
	if suppressed || req.ResetLoopGuard {
		s.notifySync(rn, "room")
	}

	return PostResponse{
		Message:          msg,
		Receipts:         receipts,
		ConsecutiveWakes: rm.ConsecutiveWakes,
		MaxHops:          rm.MaxHops,
		Warning:          warning,
	}, nil
}

// Read 增量拉取指定游标之后的新消息，并在提供成员句柄时推进其阅读游标或续约租约。
func (s *Service) Read(ctx context.Context, req ReadRequest) (ReadResponse, error) {
	rn, err := ParseRoomName(req.Room)
	if err != nil {
		return ReadResponse{}, err
	}
	var handle Handle
	if strings.TrimSpace(req.Handle) != "" {
		handle, err = ParseHandle(req.Handle)
		if err != nil {
			return ReadResponse{}, err
		}
	}

	var afterSeq int64
	if req.AfterSeq != nil {
		afterSeq = *req.AfterSeq
	} else if !handle.IsZero() {
		m, merr := s.store.GetMember(ctx, rn, handle)
		if merr == nil {
			afterSeq = m.ReadSeq
		} else if !errors.Is(merr, ErrMemberNotFound) {
			return ReadResponse{}, merr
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

	if !handle.IsZero() {
		if len(msgs) > 0 {
			if err := s.store.AdvanceCursor(ctx, rn, handle, nextCursor, false); err != nil {
				return ReadResponse{}, err
			}
			s.notifySync(rn, "member")
		} else {
			if err := s.store.TouchMember(ctx, rn, handle); err != nil {
				return ReadResponse{}, err
			}
		}
	}

	return ReadResponse{
		Room:       rn.String(),
		Messages:   msgs,
		NextCursor: nextCursor,
		LatestSeq:  latestSeq,
		HasMore:    hasMore,
	}, nil
}

// Wait 采用“先查—注册—复查”双检顺序阻塞等待匹配消息、房间关闭或超时返回，消除竞态漏唤醒窗口。
func (s *Service) Wait(ctx context.Context, req WaitRequest) (WaitResponse, error) {
	rn, err := ParseRoomName(req.Room)
	if err != nil {
		return WaitResponse{}, err
	}
	handle, err := ParseHandle(req.Handle)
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
			Room:      rn.String(),
			Messages:  []Message{},
			LatestSeq: rm.Seq,
			Hint:      fmt.Sprintf("Room %q has been closed.", rn),
		}, nil
	}

	autoJoined := false
	member, err := s.store.GetMember(ctx, rn, handle)
	switch {
	case errors.Is(err, ErrMemberNotFound):
		_, member, err = s.store.JoinMember(ctx, JoinInput{
			Room:      rn,
			Handle:    handle,
			SessionID: req.SessionID,
		}, s.isWaiting)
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

	checkQueued := func() (WaitResponse, bool, error) {
		msgs, latestSeq, _, err := s.store.ReadMessages(ctx, rn, afterSeq, 100)
		if err != nil {
			return WaitResponse{}, false, err
		}
		triggered := false
		for _, m := range msgs {
			if messageTriggersWaiter(m, handle.String(), filter) {
				triggered = true
				break
			}
		}
		if !triggered {
			return WaitResponse{}, false, nil
		}
		nextCursor := msgs[len(msgs)-1].Seq
		if err := s.store.AdvanceCursor(ctx, rn, handle, nextCursor, true); err != nil {
			return WaitResponse{}, false, err
		}
		s.notifySync(rn, "member")
		return WaitResponse{
			Status:     "messages",
			Room:       rn.String(),
			Messages:   msgs,
			NextCursor: nextCursor,
			LatestSeq:  latestSeq,
		}, true, nil
	}

	if resp, ok, err := checkQueued(); err != nil {
		return WaitResponse{}, err
	} else if ok {
		return resp, nil
	}

	w := &Waiter{
		ID:     s.nextID.Add(1),
		Room:   rn,
		Handle: handle,
		Filter: filter,
		Ch:     make(chan struct{}, 1),
	}
	s.addWaiter(w)
	s.notifySync(rn, "waiter")
	roomClosed := false
	defer func() {
		s.removeWaiter(w)
		if !roomClosed && ctx.Err() == nil {
			cleanCtx, cancelClean := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
			defer cancelClean()
			if rNow, rerr := s.store.GetRoom(cleanCtx, rn); rerr == nil && !rNow.Closed {
				// 仅在成员等待期间未主动离场或断线时才续约租约，避免复活已离线成员。
				if mNow, merr := s.store.GetMember(cleanCtx, rn, handle); merr == nil && mNow.LeaseExpiresAt != nil {
					_ = s.store.TouchMember(cleanCtx, rn, handle)
				}
			}
		}
		s.notifySync(rn, "waiter")
	}()

	// 注册等待器后立即复查已入队消息与关房状态，封堵检查与注册之间的 TOCTOU 竞态窗口。
	if resp, ok, err := checkQueued(); err != nil {
		return WaitResponse{}, err
	} else if ok {
		return resp, nil
	}
	rNow, err := s.store.GetRoom(ctx, rn)
	if err != nil {
		return WaitResponse{}, err
	}
	if rNow.Closed {
		roomClosed = true
		return WaitResponse{
			Status:     "room_closed",
			Room:       rn.String(),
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
			if resp, ok, err := checkQueued(); err != nil {
				return WaitResponse{}, err
			} else if ok {
				return resp, nil
			}
			rNow, err := s.store.GetRoom(ctx, rn)
			if err != nil {
				return WaitResponse{}, err
			}
			if rNow.Closed {
				roomClosed = true
				return WaitResponse{
					Status:     "room_closed",
					Room:       rn.String(),
					Messages:   []Message{},
					NextCursor: afterSeq,
					LatestSeq:  rNow.Seq,
					Hint:       fmt.Sprintf("Room %q has been closed.", rn),
				}, nil
			}
		case <-timer.C:
			rNow, err := s.store.GetRoom(ctx, rn)
			if err != nil {
				return WaitResponse{}, err
			}
			peers, err := s.onlinePeers(ctx, rn, handle)
			if err != nil {
				return WaitResponse{}, err
			}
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
				Room:        rn.String(),
				Messages:    []Message{},
				NextCursor:  afterSeq,
				LatestSeq:   rNow.Seq,
				OnlinePeers: peers,
				Hint:        hint,
			}, nil
		case <-ctx.Done():
			return WaitResponse{}, ctx.Err()
		}
	}
}

// State 读取、写入（支持可选乐观锁版本校验）或删除房间共享黑板条目。
func (s *Service) State(ctx context.Context, req StateRequest) (StateResponse, error) {
	rn, err := ParseRoomName(req.Room)
	if err != nil {
		return StateResponse{}, err
	}
	action := strings.ToLower(strings.TrimSpace(req.Action))
	if action == "" {
		action = "get"
	}
	switch action {
	case "get":
		key := strings.TrimSpace(req.Key)
		if key == "" {
			entries, err := s.store.ListState(ctx, rn)
			if err != nil {
				return StateResponse{}, err
			}
			if entries == nil {
				entries = []StateEntry{}
			}
			return StateResponse{Room: rn.String(), Entries: entries}, nil
		}
		entry, err := s.store.GetState(ctx, rn, key)
		if errors.Is(err, ErrStateNotFound) {
			return StateResponse{Room: rn.String(), Entry: nil}, nil
		}
		if err != nil {
			return StateResponse{}, err
		}
		return StateResponse{Room: rn.String(), Entry: &entry}, nil
	case "set":
		key := strings.TrimSpace(req.Key)
		if key == "" {
			return StateResponse{}, fmt.Errorf("%w: state key cannot be empty", ErrInvalidArgument)
		}
		entry, err := s.store.SetState(ctx, rn, key, req.Value, req.Handle, req.ExpectedVersion)
		if err != nil {
			return StateResponse{}, err
		}
		s.notifySync(rn, "state")
		return StateResponse{Room: rn.String(), Entry: &entry}, nil
	case "delete":
		deleted, err := s.store.DeleteState(ctx, rn, strings.TrimSpace(req.Key))
		if err != nil {
			return StateResponse{}, err
		}
		if deleted {
			s.notifySync(rn, "state")
		}
		return StateResponse{Room: rn.String(), Deleted: deleted}, nil
	default:
		return StateResponse{}, fmt.Errorf("%w: action must be 'get', 'set', or 'delete'", ErrInvalidArgument)
	}
}

// Resume 清零房间的 Loop Guard 连续唤醒计数，解除熔断并按需更新最大唤醒阈值。
func (s *Service) Resume(ctx context.Context, req ResumeRequest) (ResumeResponse, error) {
	rn, err := ParseRoomName(req.Room)
	if err != nil {
		return ResumeResponse{}, err
	}
	rm, err := s.store.ResumeRoom(ctx, rn, req.MaxHops)
	if err != nil {
		return ResumeResponse{}, err
	}
	s.notifySync(rn, "room")
	return ResumeResponse{Room: rm}, nil
}

// --- 召唤与 L3 唤醒协同原语（由 cmd/agora 通过窄接口桥接给 harness 域） ---

// CheckSummonTarget 在执行任何外部拉起副作用前，预检房间熔断状态与目标句柄占用冲突。
func (s *Service) CheckSummonTarget(ctx context.Context, roomName, handle string) (string, string, error) {
	rn, err := ParseRoomName(roomName)
	if err != nil {
		return "", "", err
	}
	h, err := ParseHandle(handle)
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
		live := (existing.LeaseExpiresAt != nil && existing.LeaseExpiresAt.After(now)) || s.isWaiting(rn, h)
		if live && existing.SessionID != "" {
			return "", "", fmt.Errorf("%w: handle %q is already active in room %q (harness=%q)", ErrHandleInUse, h, rn, existing.Harness)
		}
	} else if !errors.Is(err, ErrMemberNotFound) {
		return "", "", err
	}
	return rn.String(), h.String(), nil
}

// StageSummon 原子预注册无活跃租约的待入房成员，并追加初始任务交接消息。
func (s *Service) StageSummon(ctx context.Context, p StageSummonParams) (SummonStaging, Message, error) {
	rn, err := ParseRoomName(p.Room)
	if err != nil {
		return SummonStaging{}, Message{}, err
	}
	h, err := ParseHandle(p.Handle)
	if err != nil {
		return SummonStaging{}, Message{}, err
	}
	var caller Handle
	if rawCaller := strings.TrimSpace(p.CallerHandle); rawCaller != "" {
		parsedCaller, cerr := ParseHandle(rawCaller)
		if cerr != nil {
			return SummonStaging{}, Message{}, cerr
		}
		if parsedCaller != h {
			caller = parsedCaller
		}
	}
	wp, err := ParseWakePolicy(p.WakePolicy, WakePolicyManual)
	if err != nil {
		return SummonStaging{}, Message{}, err
	}
	st, msg, err := s.store.StageSummon(ctx, StagedSummonInput{
		Room:              rn,
		Handle:            h,
		CallerHandle:      caller,
		Driver:            strings.ToLower(strings.TrimSpace(p.Driver)),
		ExternalSessionID: strings.TrimSpace(p.ExternalSessionID),
		WakePolicy:        wp,
		DriverMeta:        p.DriverMeta,
		CWD:               p.CWD,
		HandoffBody:       p.HandoffBody,
		ReceiptStatus:     strings.TrimSpace(p.ReceiptStatus),
	})
	if err != nil {
		return SummonStaging{}, Message{}, err
	}
	s.broadcastTail(msg)
	s.notifySync(st.Room(), "member")
	return st, msg, nil
}

// RollbackSummon 在召唤同步启动窗口失败且目标尚未入房握手前，回滚预注册成员与孤儿交接消息。
func (s *Service) RollbackSummon(ctx context.Context, st SummonStaging) error {
	if err := s.store.RollbackSummon(ctx, st); err != nil {
		return err
	}
	s.notifySync(st.Room(), "room")
	return nil
}

// BindMemberDriver 更新既有成员绑定的 L3 驱动名、外部会话 ID、唤醒策略与扩展元数据。
func (s *Service) BindMemberDriver(ctx context.Context, roomName, handle, drv, extSessionID, wakePolicy string, meta map[string]string) error {
	rn, err := ParseRoomName(roomName)
	if err != nil {
		return err
	}
	h, err := ParseHandle(handle)
	if err != nil {
		return err
	}
	var wpPtr *WakePolicy
	if strings.TrimSpace(wakePolicy) != "" {
		wp, werr := ParseWakePolicy(wakePolicy, WakePolicyManual)
		if werr != nil {
			return werr
		}
		wpPtr = &wp
	}
	if err := s.store.SetMemberDriverBinding(ctx, rn, h, strings.ToLower(strings.TrimSpace(drv)), strings.TrimSpace(extSessionID), wpPtr, meta); err != nil {
		return err
	}
	s.notifySync(rn, "member")
	return nil
}

// InspectWakeMember 在单次领域调用中聚合返回目标房间、成员记录与 L1/L2 等待器状态快照。
func (s *Service) InspectWakeMember(ctx context.Context, roomName, handle string) (WakeMemberSnapshot, error) {
	rn, err := ParseRoomName(roomName)
	if err != nil {
		return WakeMemberSnapshot{}, err
	}
	h, err := ParseHandle(handle)
	if err != nil {
		return WakeMemberSnapshot{}, err
	}
	rm, err := s.store.GetRoom(ctx, rn)
	if err != nil {
		return WakeMemberSnapshot{}, err
	}
	mem, err := s.store.GetMember(ctx, rn, h)
	if err != nil {
		return WakeMemberSnapshot{}, err
	}
	return WakeMemberSnapshot{
		Room:    rm,
		Member:  mem,
		Waiting: s.isWaiting(rn, h),
	}, nil
}

// SubscribeTail 注册实时消息与同步通知订阅句柄，供 CLI tail 或 SSE 推送消费。
// 传入零值 RoomName 时订阅全部房间的事件。
func (s *Service) SubscribeTail(rn RoomName) (*TailSub, func()) {
	sub := &TailSub{
		ID:   s.nextID.Add(1),
		Room: rn,
		Ch:   make(chan StreamEvent, 64),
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

// NotifySync 供外部领域回调（如 L3 Waker）广播轻量级房间状态变更通知。
func (s *Service) NotifySync(rawRoom, reason string) {
	rn, err := ParseRoomName(rawRoom)
	if err != nil {
		return
	}
	s.notifySync(rn, reason)
}

// notifySync 向指定房间的尾流订阅者发送轻量级状态同步通知。
func (s *Service) notifySync(rn RoomName, reason string) {
	s.broadcastEvent(SyncEvent{Notice: SyncNotice{Room: rn.String(), Reason: reason}})
}

// broadcastTail 将新落库的消息封装为 MessageEvent 并广播给匹配的尾流订阅者。
func (s *Service) broadcastTail(msg Message) {
	s.broadcastEvent(MessageEvent{Message: msg})
}

// broadcastEvent 在读锁保护下非阻塞投递事件至所有匹配房间（或全房订阅）的尾流通道。
func (s *Service) broadcastEvent(ev StreamEvent) {
	evRoom := ev.EventRoom()
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, sub := range s.tailSubs {
		if sub.Room.IsZero() || sub.Room.String() == evRoom {
			select {
			case sub.Ch <- ev:
			default:
			}
		}
	}
}

// onlinePeers 返回房内除 excludeHandle 外所有当前在线成员的精简摘要。
func (s *Service) onlinePeers(ctx context.Context, rn RoomName, excludeHandle Handle) ([]MemberBrief, error) {
	raw, err := s.store.ListMembers(ctx, rn)
	if err != nil {
		return nil, err
	}
	enriched := s.enrichMembers(raw)
	exclude := excludeHandle.String()
	var out []MemberBrief
	for _, m := range enriched {
		if m.Handle != exclude && m.Presence != PresenceOffline {
			out = append(out, toBrief(m))
		}
	}
	return out, nil
}

// addWaiter 在写锁保护下将阻塞等待器登记到对应房间的等待表。
func (s *Service) addWaiter(w *Waiter) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.waiters[w.Room] == nil {
		s.waiters[w.Room] = make(map[uint64]*Waiter)
	}
	s.waiters[w.Room][w.ID] = w
}

// removeWaiter 从房间等待表移除已结束的等待器，并在子映射为空时删除顶层房间键以防内存滞留。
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

// wakeMatchingWaiters 向房内所有匹配消息唤醒条件的等待器发送非阻塞信号，并返回被唤醒句柄集合。
func (s *Service) wakeMatchingWaiters(rn RoomName, msg Message) map[string]struct{} {
	woken := make(map[string]struct{})
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, w := range s.waiters[rn] {
		h := w.Handle.String()
		if messageTriggersWaiter(msg, h, w.Filter) {
			select {
			case w.Ch <- struct{}{}:
			default:
			}
			woken[h] = struct{}{}
		}
	}
	return woken
}

// allFilterWaiterHandles 收集房内除发送者外所有以 filter=all 挂起的等待者句柄并排序去重。
func (s *Service) allFilterWaiterHandles(rn RoomName, excludeSender Handle) []string {
	s.mu.RLock()
	seen := make(map[string]struct{})
	for _, w := range s.waiters[rn] {
		if w.Filter == "all" && w.Handle != excludeSender {
			seen[w.Handle.String()] = struct{}{}
		}
	}
	s.mu.RUnlock()
	out := make([]string, 0, len(seen))
	for h := range seen {
		out = append(out, h)
	}
	slices.Sort(out)
	return out
}

// notifyAllRoomWaiters 向指定房间内全部挂起等待器发送非阻塞信号（用于关房时立即解除等待）。
func (s *Service) notifyAllRoomWaiters(rn RoomName) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, w := range s.waiters[rn] {
		select {
		case w.Ch <- struct{}{}:
		default:
		}
	}
}

// resolveTargets 将消息的 Mentions 展开并去重为具体目标句柄列表，其中 "all" 展开为除发送者外的全部成员。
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

// messageTriggersWaiter 判断单条消息按唤醒标志、发送者排除与过滤模式是否应触发指定等待者。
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
