// 本文件集中实现 room.Service 的全部对外业务入口方法（房间与成员管理、发帖/阅读、
// 双检长轮询等待、共享黑板、熔断恢复、三阶段召入与实时尾流订阅），
// 底层实时等待器与单飞唤醒调度分别委托给独立内部组件 notifier 与 waker。
package room

import (
	"context"
	"errors"
	"fmt"
	"log"
	"maps"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/phantom5099/AgentAgora/app/domain/driver"
	"github.com/phantom5099/AgentAgora/app/platform/paths"
)

// Service 协调房间持久化存储、实时通知中心、在线态推导、三阶段召入与单飞 L3 唤醒。
type Service struct {
	// store 为底层持久化存储接口（生产环境注入 room/sqlite）。
	store Store
	// startedAt 记录服务启动的 UTC 时间，供运行态查询与健康诊断使用。
	startedAt time.Time
	// drivers 为构造期可选注入的外部驱动运行时契约，未装配时服务以纯房间模式运行。
	drivers driver.Runtime
	// waker 为归属房间域的单飞合并 L3 唤醒调度器（仅在注入 drivers 时创建，于 Shutdown 回收）。
	waker *waker
	// hub 封装长轮询等待器与实时尾流订阅的并发状态与唤醒广播。
	hub *notifier
}

// NewService 使用给定服务级上下文、持久化存储及可选外部驱动运行时构造具体的房间领域服务实例；
// 当 drivers 非空时自动以 bgCtx 绑定并启动内部单飞 L3 唤醒调度器。
func NewService(bgCtx context.Context, st Store, drivers driver.Runtime) *Service {
	s := &Service{
		store:     st,
		startedAt: time.Now().UTC(),
		drivers:   drivers,
		hub:       newNotifier(),
	}
	if drivers != nil {
		s.waker = newWaker(bgCtx, drivers.Wake, s.inspectWakeMember, func(rn RoomName) {
			s.hub.notifySync(rn, "waker")
		})
	}
	return s
}

// Shutdown 取消并等待服务内部单飞 L3 唤醒调度器与全部在途唤醒协程安全退出。
func (s *Service) Shutdown() {
	if s.waker != nil {
		s.waker.close()
	}
}

// StartedAt 返回房间服务的启动 UTC 时间戳。
func (s *Service) StartedAt() time.Time { return s.startedAt }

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
		wp, werr := parseWakePolicy(req.WakePolicy, WakePolicyManual)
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
	}, s.hub.isWaiting)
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

	statePage, err := s.store.ListStateMeta(ctx, rn, StateQueryPage(1))
	if err != nil {
		return JoinResponse{}, err
	}
	if statePage.Entries == nil {
		statePage.Entries = []StateMeta{}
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
	s.hub.notifySync(rn, "member")

	return JoinResponse{
		DaemonVersion:   paths.Version,
		Room:            rm,
		Member:          member,
		Peers:           peers,
		State:           statePage.Entries,
		StatePage:       statePage.Page,
		StateTotalPages: statePage.TotalPages,
		StateTotal:      statePage.TotalCount,
		StateOlderCount: statePage.OlderCount,
		RecentMessages:  recent,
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
	s.hub.notifySync(rn, "member")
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
	s.hub.notifyAllRoomWaiters(rn)
	s.hub.notifySync(rn, "room")
	return CloseResponse{
		DaemonVersion: paths.Version,
		Room:          rm,
	}, nil
}

// CloseInactive 批量归档当前所有零在线成员的开放房间，并唤醒可能残留的等待器。
func (s *Service) CloseInactive(ctx context.Context) (CloseInactiveResponse, error) {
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
		s.hub.notifyAllRoomWaiters(rn)
		s.hub.notifySync(rn, "room")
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
		s.hub.notifySync(rn, "member")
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

// detailBase 汇聚房间详情与 Web 控制台详情共享的基础只读快照，避免重复查询成员、消息、事件与活跃唤醒。
type detailBase struct {
	// rn 为规范化后的房间名。
	rn RoomName
	// rm 为房间元数据。
	rm Room
	// members 为补齐实时在线态后的成员列表。
	members []Member
	// recent 为当前窗口内按序号升序排列的历史消息。
	recent []Message
	// events 为与消息窗口对齐的成员生命周期事件。
	events []MemberEvent
	// hasMore 标识消息窗口前是否仍有更早历史。
	hasMore bool
	// activeWakes 为房间内正在执行的 L3 唤醒列表。
	activeWakes []ActiveWake
}

// loadDetailBase 统一加载房间元数据、成员、历史消息分页窗口、成员事件与活跃唤醒。
func (s *Service) loadDetailBase(ctx context.Context, rawRoom string, beforeSeqPtr *int64, historyLimit int) (detailBase, error) {
	rn, err := ParseRoomName(rawRoom)
	if err != nil {
		return detailBase{}, err
	}
	rm, err := s.store.GetRoom(ctx, rn)
	if err != nil {
		return detailBase{}, err
	}
	rawMembers, err := s.store.ListMembers(ctx, rn)
	if err != nil {
		return detailBase{}, err
	}
	members := s.enrichMembers(rawMembers)
	limit := historyLimit
	if limit <= 0 {
		limit = 50
	}
	var beforeSeq int64
	if beforeSeqPtr != nil {
		if *beforeSeqPtr <= 0 {
			return detailBase{}, fmt.Errorf("%w: before_seq must be positive", ErrInvalidArgument)
		}
		beforeSeq = *beforeSeqPtr
	}
	recent, hasMore, err := s.store.RecentMessages(ctx, rn, beforeSeq, limit)
	if err != nil {
		return detailBase{}, err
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
			return detailBase{}, err
		}
	}
	activeWakes := []ActiveWake{}
	if s.waker != nil {
		activeWakes = s.waker.activeWakes(rn)
	}
	return detailBase{
		rn:          rn,
		rm:          rm,
		members:     members,
		recent:      recent,
		events:      events,
		hasMore:     hasMore,
		activeWakes: activeWakes,
	}, nil
}

// Detail 返回指定房间的只读详情快照（面向 CLI 与 Agent 终端调用，黑板索引按固定 16/32 页码分页）。
func (s *Service) Detail(ctx context.Context, req DetailRequest) (DetailResponse, error) {
	statePageNum := 1
	if req.StatePage != nil {
		if *req.StatePage <= 0 {
			return DetailResponse{}, fmt.Errorf("%w: state_page must be positive", ErrInvalidArgument)
		}
		statePageNum = *req.StatePage
	}
	base, err := s.loadDetailBase(ctx, req.Room, req.BeforeSeq, req.HistoryLimit)
	if err != nil {
		return DetailResponse{}, err
	}
	statePage, err := s.store.ListStateMeta(ctx, base.rn, StateQueryPage(statePageNum))
	if err != nil {
		return DetailResponse{}, err
	}
	if statePage.Entries == nil {
		statePage.Entries = []StateMeta{}
	}
	return DetailResponse{
		DaemonVersion:   paths.Version,
		Room:            base.rm,
		Members:         base.members,
		State:           statePage.Entries,
		StatePage:       statePage.Page,
		StateTotalPages: statePage.TotalPages,
		StateTotal:      statePage.TotalCount,
		StateOlderCount: statePage.OlderCount,
		RecentMessages:  base.recent,
		Events:          base.events,
		HasMoreHistory:  base.hasMore,
		ActiveWakes:     base.activeWakes,
	}, nil
}

// ConsoleDetail 返回面向 Web 控制台的只读房间详情快照，附带全部轻量黑板索引（按 updated_seq 倒序、不含正文 Value）。
func (s *Service) ConsoleDetail(ctx context.Context, req ConsoleDetailRequest) (ConsoleDetailResponse, error) {
	base, err := s.loadDetailBase(ctx, req.Room, req.BeforeSeq, req.HistoryLimit)
	if err != nil {
		return ConsoleDetailResponse{}, err
	}
	statePage, err := s.store.ListStateMeta(ctx, base.rn, StateQueryAll())
	if err != nil {
		return ConsoleDetailResponse{}, err
	}
	if statePage.Entries == nil {
		statePage.Entries = []StateMeta{}
	}
	return ConsoleDetailResponse{
		DaemonVersion:  paths.Version,
		Room:           base.rm,
		Members:        base.members,
		State:          statePage.Entries,
		RecentMessages: base.recent,
		Events:         base.events,
		HasMoreHistory: base.hasMore,
		ActiveWakes:    base.activeWakes,
	}, nil
}

// MemberMessages 只读查询房内某成员的发言，允许浏览已归档房间和已离线成员。
func (s *Service) MemberMessages(ctx context.Context, rawRoom, rawSender string, beforeSeq int64, limit int) (MemberMessagesResponse, error) {
	rn, err := ParseRoomName(rawRoom)
	if err != nil {
		return MemberMessagesResponse{}, err
	}
	sender, err := ParseHandle(rawSender)
	if err != nil {
		return MemberMessagesResponse{}, err
	}
	if _, err := s.store.GetRoom(ctx, rn); err != nil {
		return MemberMessagesResponse{}, err
	}
	msgs, hasMore, err := s.store.RecentMessagesBySender(ctx, rn, sender, beforeSeq, limit)
	if err != nil {
		return MemberMessagesResponse{}, err
	}
	if msgs == nil {
		msgs = []Message{}
	}
	return MemberMessagesResponse{Messages: msgs, HasMoreHistory: hasMore}, nil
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

// Post 持久化房内消息，唤醒匹配的 L1/L2 等待器或按需触发房内单飞 L3 唤醒，并持久化投递回执。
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
		Mentions:       parseMentions(body, req.Mentions, h),
		Refs:           refs,
		Wake:           wake,
		ResetLoopGuard: req.ResetLoopGuard,
	})
	if err != nil {
		return PostResponse{}, err
	}

	rawMembers, err := s.store.ListMembers(ctx, rn)
	if err != nil {
		s.hub.broadcastTail(msg)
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
		for _, wh := range s.hub.allFilterWaiterHandles(rn, h) {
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
		wokenSet := s.hub.wakeMatchingWaiters(rn, msg)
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
			if rec, handled := s.evaluateL3Wake(rn, rm, m, msg.SenderHandle, msg.Seq); handled {
				receipts = append(receipts, rec)
				continue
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
			s.hub.broadcastTail(msg)
			return PostResponse{}, saveErr
		}
		msg.Receipts = receipts
	}
	s.hub.broadcastTail(msg)
	if suppressed || req.ResetLoopGuard {
		s.hub.notifySync(rn, "room")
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
			s.hub.notifySync(rn, "member")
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
	closedResp := func(latestSeq int64, cursor int64, peers []MemberBrief) WaitResponse {
		return WaitResponse{
			Status:      "room_closed",
			Room:        rn.String(),
			Messages:    []Message{},
			NextCursor:  cursor,
			LatestSeq:   latestSeq,
			OnlinePeers: peers,
			Hint:        fmt.Sprintf("Room %q has been closed.", rn),
		}
	}
	if rm.Closed {
		return closedResp(rm.Seq, 0, nil), nil
	}

	autoJoined := false
	member, err := s.store.GetMember(ctx, rn, handle)
	switch {
	case errors.Is(err, ErrMemberNotFound):
		_, member, err = s.store.JoinMember(ctx, JoinInput{
			Room:      rn,
			Handle:    handle,
			SessionID: req.SessionID,
		}, s.hub.isWaiting)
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
		s.hub.notifySync(rn, "member")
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

	w := s.hub.addWaiter(rn, handle, filter)
	s.hub.notifySync(rn, "waiter")
	roomClosed := false
	defer func() {
		s.hub.removeWaiter(w)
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
		s.hub.notifySync(rn, "waiter")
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
		return closedResp(rNow.Seq, afterSeq, nil), nil
	}

	timer := time.NewTimer(time.Duration(timeoutSec) * time.Second)
	defer timer.Stop()

	for {
		select {
		case <-w.ch:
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
				return closedResp(rNow.Seq, afterSeq, nil), nil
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
			if rNow.Closed {
				roomClosed = true
				return closedResp(rNow.Seq, afterSeq, peers), nil
			}
			status := "timeout"
			hint := "No matching messages yet. Call room_wait again if you are still expecting a reply, or check online_peers."
			if rNow.IsLoopGuardPaused() {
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

// State 列举轻量索引、按行分页读取单键、写入（含可选摘要与乐观锁）或删除房间共享黑板条目。
func (s *Service) State(ctx context.Context, req StateRequest) (StateResponse, error) {
	rn, err := ParseRoomName(req.Room)
	if err != nil {
		return StateResponse{}, err
	}
	var handle Handle
	if strings.TrimSpace(req.Handle) != "" {
		handle, err = ParseHandle(req.Handle)
		if err != nil {
			return StateResponse{}, err
		}
	}
	action, err := parseStateAction(req.Action)
	if err != nil {
		return StateResponse{}, err
	}
	key := strings.TrimSpace(req.Key)

	switch action {
	case stateActionList:
		if key != "" {
			return StateResponse{}, fmt.Errorf("%w: key is not allowed for action='list'; use action='get' to read a key", ErrInvalidArgument)
		}
		if req.Summary != "" || req.Value != "" || req.ExpectedVersion != nil || req.StartLine != 0 || req.MaxLines != 0 {
			return StateResponse{}, fmt.Errorf("%w: action='list' does not accept summary, value, expected_version, start_line, or max_lines", ErrInvalidArgument)
		}
		pageNum := 1
		if req.Page != nil {
			if *req.Page <= 0 {
				return StateResponse{}, fmt.Errorf("%w: page must be positive", ErrInvalidArgument)
			}
			pageNum = *req.Page
		}
		page, err := s.store.ListStateMeta(ctx, rn, StateQueryPage(pageNum))
		if err != nil {
			return StateResponse{}, err
		}
		if page.Entries == nil {
			page.Entries = []StateMeta{}
		}
		return StateResponse{
			Room:       rn.String(),
			Entries:    page.Entries,
			Page:       page.Page,
			TotalPages: page.TotalPages,
			TotalCount: page.TotalCount,
			OlderCount: page.OlderCount,
		}, nil

	case stateActionGet:
		if key == "" {
			return StateResponse{}, fmt.Errorf("%w: state key is required for action='get'; use action='list' to inspect all keys", ErrInvalidArgument)
		}
		if req.Summary != "" || req.Value != "" || req.ExpectedVersion != nil || req.Page != nil {
			return StateResponse{}, fmt.Errorf("%w: action='get' does not accept summary, value, expected_version, or page", ErrInvalidArgument)
		}
		if req.StartLine < 0 {
			return StateResponse{}, fmt.Errorf("%w: start_line must be non-negative", ErrInvalidArgument)
		}
		if req.MaxLines < 0 {
			return StateResponse{}, fmt.Errorf("%w: max_lines must be non-negative", ErrInvalidArgument)
		}
		entry, err := s.store.GetState(ctx, rn, key)
		if errors.Is(err, ErrStateNotFound) {
			return StateResponse{Room: rn.String(), Entry: nil}, nil
		}
		if err != nil {
			return StateResponse{}, err
		}
		sliced, startLine, endLine, hasMore := sliceStateLines(entry.Value, req.StartLine, req.MaxLines)
		entry.Value = sliced
		return StateResponse{
			Room:      rn.String(),
			Entry:     &entry,
			StartLine: startLine,
			EndLine:   endLine,
			HasMore:   hasMore,
		}, nil

	case stateActionSet:
		if key == "" {
			return StateResponse{}, fmt.Errorf("%w: state key cannot be empty", ErrInvalidArgument)
		}
		if req.StartLine != 0 || req.MaxLines != 0 || req.Page != nil {
			return StateResponse{}, fmt.Errorf("%w: action='set' does not accept start_line, max_lines, or page", ErrInvalidArgument)
		}
		summary := strings.TrimSpace(req.Summary)
		if len(summary) > MaxStateSummaryBytes {
			return StateResponse{}, fmt.Errorf("%w: summary exceeds %d bytes", ErrInvalidArgument, MaxStateSummaryBytes)
		}
		meta, err := s.store.SetState(ctx, rn, key, req.Value, summary, handle, req.ExpectedVersion)
		if err != nil {
			return StateResponse{}, err
		}
		s.hub.notifySync(rn, "state")
		return StateResponse{Room: rn.String(), Meta: &meta}, nil

	case stateActionDelete:
		if key == "" {
			return StateResponse{}, fmt.Errorf("%w: state key is required for action='delete'", ErrInvalidArgument)
		}
		if req.Summary != "" || req.Value != "" || req.ExpectedVersion != nil || req.StartLine != 0 || req.MaxLines != 0 || req.Page != nil {
			return StateResponse{}, fmt.Errorf("%w: action='delete' does not accept summary, value, expected_version, start_line, max_lines, or page", ErrInvalidArgument)
		}
		deleted, err := s.store.DeleteState(ctx, rn, key)
		if err != nil {
			return StateResponse{}, err
		}
		if deleted {
			s.hub.notifySync(rn, "state")
		}
		return StateResponse{Room: rn.String(), Deleted: deleted}, nil
	}
	return StateResponse{}, fmt.Errorf("%w: unsupported state action %q", ErrInvalidArgument, action.val)
}

// GetStateEntry 返回指定房间共享黑板单个键的完整只读条目（不截断正文），供 Web 控制台按需展开查看。
func (s *Service) GetStateEntry(ctx context.Context, roomName, rawKey string) (StateEntry, error) {
	rn, err := ParseRoomName(roomName)
	if err != nil {
		return StateEntry{}, err
	}
	key := strings.TrimSpace(rawKey)
	if key == "" {
		return StateEntry{}, fmt.Errorf("%w: state key cannot be empty", ErrInvalidArgument)
	}
	return s.store.GetState(ctx, rn, key)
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
	s.hub.notifySync(rn, "room")
	return ResumeResponse{Room: rm}, nil
}

// Summon 执行归属房间域的三阶段跨宿主会话召入流程：
// 阶段 A 校验房间熔断/句柄冲突并通过 driver.Runtime.PrepareSpawn 基于单次配置解析完成外部预检（失败零写库）；
// 阶段 B 根据 SpawnPlan 预注册无在线租约成员并写入交接消息；
// 阶段 C 启动外部回合，若同步窗口失败或取消则原子回滚阶段 B，同步返回与迟到外部会话 ID 回调严格互斥绑定。
func (s *Service) Summon(ctx context.Context, req SummonRequest) (SummonResponse, error) {
	if s.drivers == nil {
		return SummonResponse{}, fmt.Errorf("%w: no driver runtime configured", ErrDriverUnavailable)
	}
	drvInput := strings.TrimSpace(req.Driver)
	if drvInput == "" {
		return SummonResponse{}, fmt.Errorf("%w: driver is required", ErrInvalidArgument)
	}
	taskPrompt := strings.TrimSpace(req.Prompt)
	if taskPrompt == "" {
		return SummonResponse{}, fmt.Errorf("%w: prompt cannot be empty", ErrInvalidArgument)
	}
	rn, err := ParseRoomName(req.Room)
	if err != nil {
		return SummonResponse{}, err
	}
	h, err := ParseHandle(req.Handle)
	if err != nil {
		return SummonResponse{}, err
	}
	var caller Handle
	if rawCaller := strings.TrimSpace(req.CallerHandle); rawCaller != "" {
		parsedCaller, cerr := ParseHandle(rawCaller)
		if cerr != nil {
			return SummonResponse{}, cerr
		}
		if parsedCaller != h {
			caller = parsedCaller
		}
	}
	var explicitWakePolicy *WakePolicy
	if rawWP := strings.TrimSpace(req.WakePolicy); rawWP != "" {
		parsedWP, werr := parseWakePolicy(rawWP, WakePolicyManual)
		if werr != nil {
			return SummonResponse{}, werr
		}
		explicitWakePolicy = &parsedWP
	}

	if err := s.checkSummonTarget(ctx, rn, h); err != nil {
		return SummonResponse{}, err
	}

	cwd := strings.TrimSpace(req.CWD)
	if cwd == "" {
		if wd, werr := os.Getwd(); werr == nil {
			cwd = wd
		}
	}
	model := strings.TrimSpace(req.Model)
	reqBaseURL := strings.TrimSpace(req.BaseURL)
	handoffBody := fmt.Sprintf("@%s %s", h, taskPrompt)

	// 阶段 A：单次配置解析 + 外部预检（任一步失败零数据库写入）。
	plan, err := s.drivers.PrepareSpawn(ctx, driver.SpawnInput{
		Driver:  drvInput,
		Room:    rn.String(),
		Handle:  h.String(),
		Prompt:  buildSpawnPrompt(rn.String(), h.String(), cwd, taskPrompt),
		CWD:     cwd,
		Model:   model,
		BaseURL: reqBaseURL,
	})
	if err != nil {
		return SummonResponse{}, err
	}

	wakePol := deriveSummonWakePolicy(explicitWakePolicy, plan.SupportsWake)
	if plan.Start == nil {
		_, msg, err := s.stageSummon(ctx, StagedSummonInput{
			Room:          rn,
			Handle:        h,
			CallerHandle:  caller,
			Driver:        plan.Canonical,
			WakePolicy:    wakePol,
			DriverMeta:    buildDriverMeta(reqBaseURL, model),
			CWD:           cwd,
			HandoffBody:   handoffBody,
			ReceiptStatus: "manual_invite_required",
		})
		if err != nil {
			return SummonResponse{}, err
		}
		return SummonResponse{
			DaemonVersion: paths.Version,
			Status:        "manual_invite_required",
			Room:          rn.String(),
			Handle:        h.String(),
			Driver:        plan.Canonical,
			MessageSeq:    msg.Seq,
			InvitePrompt:  buildManualInvite(rn.String(), h.String(), cwd),
			Note:          fmt.Sprintf("driver %q does not support programmatic spawn; paste invite_prompt into the target harness", plan.Canonical),
		}, nil
	}

	baseURL := plan.ResolvedBaseURL
	if baseURL == "" {
		baseURL = reqBaseURL
	}
	meta := buildDriverMeta(baseURL, model)

	// 阶段 B：房间独占预注册无在线租约成员并写入交接消息。
	staged, msg, err := s.stageSummon(ctx, StagedSummonInput{
		Room:              rn,
		Handle:            h,
		CallerHandle:      caller,
		Driver:            plan.Canonical,
		ExternalSessionID: plan.PreAssignedID,
		WakePolicy:        wakePol,
		DriverMeta:        maps.Clone(meta),
		CWD:               cwd,
		HandoffBody:       handoffBody,
		ReceiptStatus:     "summoned",
	})
	if err != nil {
		return SummonResponse{}, err
	}

	// 阶段 C：启动已预检外部回合；同步失败/取消则回滚阶段 B，迟到 ID 与同步返回严格互斥绑定。
	sessionID, err := plan.Start(ctx, func(cbCtx context.Context, sid string) {
		bindCtx, cancelBind := context.WithTimeout(cbCtx, 3*time.Second)
		defer cancelBind()
		if berr := s.bindMemberDriver(bindCtx, rn, h, plan.Canonical, sid, wakePol, maps.Clone(meta)); berr != nil && cbCtx.Err() == nil {
			log.Printf("[room] async bind external_session_id for @%s in #%s failed: %v", h, rn, berr)
		}
	})
	if err != nil {
		rbCtx, cancelRB := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
		defer cancelRB()
		if rbErr := s.store.RollbackSummon(rbCtx, staged); rbErr != nil {
			return SummonResponse{}, errors.Join(err, fmt.Errorf("rollback staged summon: %w", rbErr))
		}
		s.hub.notifySync(staged.Room, "room")
		return SummonResponse{}, err
	}

	if sessionID != "" && sessionID != plan.PreAssignedID {
		if err := s.bindMemberDriver(ctx, rn, h, plan.Canonical, sessionID, wakePol, maps.Clone(meta)); err != nil {
			return SummonResponse{}, fmt.Errorf("bind member driver: %w", err)
		}
	}

	status := "spawning"
	note := "process started in background; external_session_id will bind automatically when emitted"
	if sessionID != "" {
		status = "spawned"
		note = ""
	}
	return SummonResponse{
		DaemonVersion:     paths.Version,
		Status:            status,
		Room:              rn.String(),
		Handle:            h.String(),
		Driver:            plan.Canonical,
		ExternalSessionID: sessionID,
		MessageSeq:        msg.Seq,
		Note:              note,
	}, nil
}

// SubscribeTail 注册实时消息与同步通知订阅句柄，供 CLI tail 或 SSE 推送消费。
// 传入零值 RoomName 时订阅全部房间的事件。
func (s *Service) SubscribeTail(rn RoomName) (*TailSub, func()) {
	return s.hub.subscribeTail(rn)
}
