// 本文件封装房间域内部使用的成员在线态推导、三阶段召入持久化辅助、
// L3 唤醒策略判定、提及目标展开及协作提示词构造纯函数（不含 Service 对外入口方法）。
package room

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
)

// computePresence 结合内存等待器状态、租约截止时间与投递/发言游标推导成员实时在线态。
func (s *Service) computePresence(m Member, now time.Time) Presence {
	if s.hub.isWaitingName(m.Room, m.Handle) {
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

// deriveSummonWakePolicy 根据显式指定的策略与驱动 L3 唤醒能力推导生效唤醒策略。
func deriveSummonWakePolicy(explicit *WakePolicy, supportsWake bool) WakePolicy {
	if explicit != nil {
		return *explicit
	}
	if supportsWake {
		return WakePolicyAuto
	}
	return WakePolicyManual
}

// evaluateL3Wake 结合驱动固有能力、成员唤醒策略与实时会话态判定 L3 唤醒处置结果，
// 决定是进入房间单飞唤醒队列、返回不可唤醒提示回执，还是回落至普通在线态排队回执。
func (s *Service) evaluateL3Wake(rn RoomName, rm Room, m Member, sender string, seq int64) (DeliveryReceipt, bool) {
	if rm.IsLoopGuardPaused() || s.drivers == nil || m.Driver == "" {
		return DeliveryReceipt{}, false
	}
	hasLiveSession := m.SessionID != "" && m.Presence != PresenceOffline
	caps, err := s.drivers.Inspect(m.Driver)
	if err != nil {
		if m.WakePolicy == WakePolicyAuto.String() {
			return DeliveryReceipt{
				Handle: m.Handle,
				Status: "wake_unsupported",
				Note:   err.Error(),
			}, true
		}
		return DeliveryReceipt{}, false
	}
	if !caps.SupportsWake {
		if m.WakePolicy == WakePolicyAuto.String() || !hasLiveSession {
			if !caps.SupportsSpawn {
				return DeliveryReceipt{
					Handle: m.Handle,
					Status: "manual_invite_required",
					Note:   "message queued; target uses manual driver",
				}, true
			}
			return DeliveryReceipt{
				Handle: m.Handle,
				Status: "wake_unsupported",
				Note:   fmt.Sprintf("driver %q does not support L3 wake; target must stay on room_wait/listen", caps.Canonical),
			}, true
		}
		return DeliveryReceipt{}, false
	}
	if m.WakePolicy != WakePolicyAuto.String() {
		return DeliveryReceipt{}, false
	}
	if strings.TrimSpace(m.ExternalSessionID) == "" {
		return DeliveryReceipt{
			Handle: m.Handle,
			Status: "uninitialized_session",
			Note:   fmt.Sprintf("message queued; target @%s has no bound external_session_id yet", m.Handle),
		}, true
	}
	h, herr := ParseHandle(m.Handle)
	if herr != nil {
		return DeliveryReceipt{}, false
	}
	status, ok := s.waker.trigger(rn, h, sender, seq)
	if !ok {
		return DeliveryReceipt{}, false
	}
	return DeliveryReceipt{
		Handle: m.Handle,
		Status: status,
		Note:   fmt.Sprintf("driver=%s session=%s", caps.Canonical, m.ExternalSessionID),
	}, true
}

// checkSummonTarget 在任何外部拉起副作用前预检目标房间 Loop Guard 熔断状态与活跃句柄占用冲突。
func (s *Service) checkSummonTarget(ctx context.Context, rn RoomName, h Handle) error {
	if rm, err := s.store.GetRoom(ctx, rn); err == nil {
		if rm.IsLoopGuardPaused() {
			return fmt.Errorf("%w: room %q loop guard is paused; run `agora resume %s` first", ErrRoomPaused, rn, rn)
		}
	} else if !errors.Is(err, ErrRoomNotFound) {
		return err
	}
	if existing, err := s.store.GetMember(ctx, rn, h); err == nil {
		now := time.Now().UTC()
		live := (existing.LeaseExpiresAt != nil && existing.LeaseExpiresAt.After(now)) || s.hub.isWaiting(rn, h)
		if live && existing.SessionID != "" {
			return fmt.Errorf("%w: handle %q is already active in room %q (harness=%q)", ErrHandleInUse, h, rn, existing.Harness)
		}
	} else if !errors.Is(err, ErrMemberNotFound) {
		return err
	}
	return nil
}

// stageSummon 在单事务内预注册无活跃租约的待入房成员并追加交接消息，同时广播消息与成员同步通知。
func (s *Service) stageSummon(ctx context.Context, in StagedSummonInput) (SummonStaging, Message, error) {
	st, msg, err := s.store.StageSummon(ctx, in)
	if err != nil {
		return SummonStaging{}, Message{}, err
	}
	s.hub.broadcastTail(msg)
	s.hub.notifySync(st.Room, "member")
	return st, msg, nil
}

// bindMemberDriver 回写更新目标成员的驱动名、外部会话 ID、唤醒策略与扩展元数据，并推送成员同步通知。
func (s *Service) bindMemberDriver(ctx context.Context, rn RoomName, h Handle, drv, extSessionID string, wakePol WakePolicy, meta map[string]string) error {
	if err := s.store.SetMemberDriverBinding(ctx, rn, h, strings.ToLower(strings.TrimSpace(drv)), strings.TrimSpace(extSessionID), &wakePol, meta); err != nil {
		return err
	}
	s.hub.notifySync(rn, "member")
	return nil
}

// inspectWakeMember 在单次调用中聚合查询房间、成员与 L1/L2 等待器状态，供内部单飞唤醒器执行前复检。
func (s *Service) inspectWakeMember(ctx context.Context, rn RoomName, h Handle) (wakeMemberSnapshot, error) {
	rm, err := s.store.GetRoom(ctx, rn)
	if err != nil {
		return wakeMemberSnapshot{}, err
	}
	mem, err := s.store.GetMember(ctx, rn, h)
	if err != nil {
		return wakeMemberSnapshot{}, err
	}
	return wakeMemberSnapshot{
		room:    rm,
		member:  mem,
		waiting: s.hub.isWaiting(rn, h),
	}, nil
}

// buildDriverMeta 构造需持久化到成员记录的驱动扩展元数据映射（仅包含非空项）。
func buildDriverMeta(baseURL, model string) map[string]string {
	meta := make(map[string]string)
	if baseURL != "" {
		meta["base_url"] = baseURL
	}
	if model != "" {
		meta["model"] = model
	}
	return meta
}

// buildSpawnPrompt 构造召入新会话时的房间协作引导提示词，指引目标 Agent 入房、读黑板并回报结果。
func buildSpawnPrompt(room, handle, cwd, task string) string {
	cwdPart := ""
	if strings.TrimSpace(cwd) != "" {
		cwdPart = fmt.Sprintf(", cwd=%q", cwd)
	}
	return fmt.Sprintf(
		"You have been summoned into local AgentAgora collaboration room #%s as @%s. "+
			"Immediately connect to the `agentagora` MCP tools (if tools are deferred/lazy-loaded, search/activate `agentagora` first), "+
			"call `room_join` with room=%q, handle=%q%s (returns page 1 of the blackboard index: 16 most recent entries in `state`; if `state_older_count > 0`, jump to older pages via `room_state(action=\"list\", page=2..state_total_pages)` at 32 entries/page), read relevant keys via `room_state(action=\"get\", key=...)` and unread messages, complete the task below, and report back in #%s via `room_post`.\n\nTask:\n%s",
		room, handle, room, handle, cwdPart, room, strings.TrimSpace(task),
	)
}

// buildWakePrompt 构造 L3 唤醒既有会话时的房间未读通知提示词，引导目标读取消息并响应。
func buildWakePrompt(room, handle, sender string, seq int64) string {
	from := "a peer"
	if sender != "" {
		from = "@" + sender
	}
	return fmt.Sprintf(
		"AgentAgora wake notice: you (@%s) have new unread message(s) up to #%d from %s in room #%s. "+
			"Call `agentagora` `room_read` (room=%q, handle=%q) to read and respond.",
		handle, seq, from, room, room, handle,
	)
}

// buildManualInvite 构造手动模式驱动的复制粘贴入房邀请提示词，供人工粘贴至目标宿主会话。
func buildManualInvite(room, handle, cwd string) string {
	cwdHint := ""
	if cwd != "" {
		cwdHint = fmt.Sprintf(" (cwd: %s)", cwd)
	}
	return fmt.Sprintf(
		"Join AgentAgora room %q with handle %q%s using the `agentagora` MCP tools (`room_join`, which returns page 1 of the blackboard index: 16 most recent entries; if `state_older_count > 0`, jump to older pages via `room_state(action=\"list\", page=2..state_total_pages)` at 32 entries/page), read queued messages and relevant keys via `room_state(action=\"get\", key=...)`, and collaborate in the room.",
		room, handle, cwdHint,
	)
}
