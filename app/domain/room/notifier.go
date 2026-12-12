// 本文件封装房间域的内存实时通知中心 notifier，
// 独立管理 L1/L2 阻塞等待器与 CLI/SSE 尾流订阅者的并发状态、锁边界与非阻塞唤醒广播。
package room

import (
	"slices"
	"sync"
	"sync/atomic"
)

// waiter 记录一个处于阻塞等待中的 L1（room_wait）或 L2（agora listen）监听器。
type waiter struct {
	// id 为服务内单调递增的等待器唯一编号，用作 waiters 映射主键。
	id uint64
	// room 为等待器订阅的规范化房间名。
	room string
	// handle 为等待器所属成员的规范化句柄。
	handle string
	// filter 为唤醒过滤模式（"mentions" 或 "all"）。
	filter string
	// ch 为容量为 1 的非阻塞唤醒信号通道，收到信号或关房广播时解除阻塞。
	ch chan struct{}
}

// SyncNotice 表示非消息类的房间状态变更提示，供 UI 订阅者去抖刷新快照。
type SyncNotice struct {
	// Room 为发生状态变更的房间名称。
	Room string `json:"room"`
	// Reason 为变更类别标识（如 "room"、"member"、"waiter"、"state"）。
	Reason string `json:"reason"`
}

// TailEvent 表示经 SubscribeTail 推送的实时房间事件（Message 与 Sync 二选一非空）。
type TailEvent struct {
	// Message 为刚落库并附带回执的房间消息快照（同步事件时为 nil）。
	Message *Message
	// Sync 为轻量级房间状态变更通知（消息事件时为 nil）。
	Sync *SyncNotice
}

// TailSub 表示一个面向 CLI tail 或 SSE 流的实时房间事件订阅句柄。
type TailSub struct {
	// ID 为订阅句柄唯一编号，用于取消订阅时从 tailSubs 映射摘除。
	ID uint64
	// Room 为过滤的目标房间名；零值表示订阅全部房间的事件。
	Room RoomName
	// Ch 为带缓冲的事件推送通道，慢消费者溢出时采用非阻塞丢弃以避免阻塞写路径。
	Ch chan TailEvent
}

// notifier 独占管理房间 L1/L2 阻塞等待器与 SSE/CLI 尾流订阅者的并发状态与锁边界。
type notifier struct {
	// mu 保护 waiters 与 tailSubs 的并发读写；持锁期间严禁执行任何 I/O 或阻塞操作。
	mu sync.RWMutex
	// waiters 按规范化房间名与等待器 ID 索引当前阻塞中的 L1/L2 等待器。
	waiters map[string]map[uint64]*waiter
	// tailSubs 按订阅 ID 索引当前活跃的 CLI/SSE 实时事件订阅者。
	tailSubs map[uint64]*TailSub
	// nextID 为等待器与事件订阅分配无锁单调递增编号。
	nextID atomic.Uint64
}

// newNotifier 创建初始化后的内存实时通知中心。
func newNotifier() *notifier {
	return &notifier{
		waiters:  make(map[string]map[uint64]*waiter),
		tailSubs: make(map[uint64]*TailSub),
	}
}

// isWaiting 检查指定已铅封房间与成员当前是否至少持有一个活跃的 L1/L2 等待器。
func (n *notifier) isWaiting(rn RoomName, h Handle) bool {
	return n.isWaitingName(rn.String(), h.String())
}

// isWaitingName 按已规范化的房间名与成员句柄检查是否存在活跃等待器，避免热路径重复正则解析。
func (n *notifier) isWaitingName(roomName, handle string) bool {
	n.mu.RLock()
	defer n.mu.RUnlock()
	for _, w := range n.waiters[roomName] {
		if w.handle == handle {
			return true
		}
	}
	return false
}

// addWaiter 在写锁保护下登记一个新等待器并返回其句柄。
func (n *notifier) addWaiter(rn RoomName, h Handle, filter string) *waiter {
	roomStr := rn.String()
	w := &waiter{
		id:     n.nextID.Add(1),
		room:   roomStr,
		handle: h.String(),
		filter: filter,
		ch:     make(chan struct{}, 1),
	}
	n.mu.Lock()
	if n.waiters[roomStr] == nil {
		n.waiters[roomStr] = make(map[uint64]*waiter)
	}
	n.waiters[roomStr][w.id] = w
	n.mu.Unlock()
	return w
}

// removeWaiter 从房间等待表移除已结束的等待器，并在子映射为空时删除顶层房间键以防内存滞留。
func (n *notifier) removeWaiter(w *waiter) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if m := n.waiters[w.room]; m != nil {
		delete(m, w.id)
		if len(m) == 0 {
			delete(n.waiters, w.room)
		}
	}
}

// wakeMatchingWaiters 向房内所有匹配消息唤醒条件的等待器发送非阻塞信号，并返回被唤醒句柄集合。
func (n *notifier) wakeMatchingWaiters(rn RoomName, msg Message) map[string]struct{} {
	woken := make(map[string]struct{})
	n.mu.RLock()
	defer n.mu.RUnlock()
	for _, w := range n.waiters[rn.String()] {
		if messageTriggersWaiter(msg, w.handle, w.filter) {
			select {
			case w.ch <- struct{}{}:
			default:
			}
			woken[w.handle] = struct{}{}
		}
	}
	return woken
}

// allFilterWaiterHandles 收集房内除发送者外所有以 filter=all 挂起的等待者句柄并排序去重。
func (n *notifier) allFilterWaiterHandles(rn RoomName, excludeSender Handle) []string {
	exclude := excludeSender.String()
	n.mu.RLock()
	seen := make(map[string]struct{})
	for _, w := range n.waiters[rn.String()] {
		if w.filter == "all" && w.handle != exclude {
			seen[w.handle] = struct{}{}
		}
	}
	n.mu.RUnlock()
	out := make([]string, 0, len(seen))
	for h := range seen {
		out = append(out, h)
	}
	slices.Sort(out)
	return out
}

// notifyAllRoomWaiters 向指定房间内全部挂起等待器发送非阻塞信号（用于关房时立即解除等待）。
func (n *notifier) notifyAllRoomWaiters(rn RoomName) {
	n.mu.RLock()
	defer n.mu.RUnlock()
	for _, w := range n.waiters[rn.String()] {
		select {
		case w.ch <- struct{}{}:
		default:
		}
	}
}

// subscribeTail 注册实时消息与同步通知订阅句柄并返回取消函数。
func (n *notifier) subscribeTail(rn RoomName) (*TailSub, func()) {
	sub := &TailSub{
		ID:   n.nextID.Add(1),
		Room: rn,
		Ch:   make(chan TailEvent, 64),
	}
	n.mu.Lock()
	n.tailSubs[sub.ID] = sub
	n.mu.Unlock()
	cancel := func() {
		n.mu.Lock()
		delete(n.tailSubs, sub.ID)
		n.mu.Unlock()
	}
	return sub, cancel
}

// notifySync 向指定房间的尾流订阅者发送轻量级状态同步通知。
func (n *notifier) notifySync(rn RoomName, reason string) {
	roomStr := rn.String()
	n.broadcastEvent(roomStr, TailEvent{Sync: &SyncNotice{Room: roomStr, Reason: reason}})
}

// broadcastTail 将新落库的消息封装为 TailEvent 并广播给匹配的尾流订阅者。
func (n *notifier) broadcastTail(msg Message) {
	m := msg
	n.broadcastEvent(msg.Room, TailEvent{Message: &m})
}

// broadcastEvent 在读锁保护下非阻塞投递事件至所有匹配房间（或全房订阅）的尾流通道。
func (n *notifier) broadcastEvent(evRoom string, ev TailEvent) {
	n.mu.RLock()
	defer n.mu.RUnlock()
	for _, sub := range n.tailSubs {
		if sub.Room.IsZero() || sub.Room.String() == evRoom {
			select {
			case sub.Ch <- ev:
			default:
			}
		}
	}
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
