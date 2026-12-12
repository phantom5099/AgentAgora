// 本文件实现归属房间域的单飞合并 L3 自动唤醒调度器：
// 统一掌控按 (room, handle) 串行执行、冷却节流、延后执行前的房间状态复检与订阅刷新。
package room

import (
	"context"
	"log"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/phantom5099/AgentAgora/app/domain/driver"
	"github.com/phantom5099/AgentAgora/app/platform/lockscope"
)

// wakeMemberSnapshot 聚合目标房间、成员持久化记录与 L1/L2 等待器状态，供单飞唤醒执行前复检。
type wakeMemberSnapshot struct {
	// room 为目标房间当前状态。
	room Room
	// member 为目标成员持久化记录。
	member Member
	// waiting 标识目标成员当前是否持有活跃的 L1/L2 阻塞等待器。
	waiting bool
}

// wakeExecFunc 执行一次同步的外部会话 L3 唤醒投递，隔离调度状态机与底层外部驱动 I/O。
type wakeExecFunc func(ctx context.Context, in driver.WakeInput) error

// wakeInspectFunc 查询目标房间与成员的实时状态快照，供单飞调度器在延后执行前复核是否仍需唤醒。
type wakeInspectFunc func(ctx context.Context, rn RoomName, h Handle) (wakeMemberSnapshot, error)

// memberFlight 记录单个 (room, handle) 的单飞唤醒状态与冷却时间，所有字段均受 waker.mu 保护。
type memberFlight struct {
	// room 为归属的规范化房间名。
	room RoomName
	// handle 为归属的规范化成员句柄。
	handle Handle
	// running 表示当前是否已有在途执行协程负责该成员。
	running bool
	// dirty 表示在途执行期间收到了新的唤醒触发，当前轮次结束后需追加复核轮次。
	dirty bool
	// lastSender 为最近一次触发该成员唤醒的消息发送者句柄。
	lastSender string
	// lastSeq 为合并记录到的最高目标消息序号。
	lastSeq int64
	// lastRunEnd 为上一轮唤醒执行结束时间，用于计算冷却等待窗口。
	lastRunEnd time.Time
}

// pendingWake 表示待由分发协程派发至成员执行协程的单飞唤醒项。
type pendingWake struct {
	// room 为目标规范化房间名。
	room RoomName
	// handle 为目标规范化成员句柄。
	handle Handle
	// key 为对应 waker.flights 的复合键（"room/handle"）。
	key string
}

// waker 按 (room, handle) 维度协调单飞合并、冷却节流、延后复检与优雅停机的 L3 唤醒调度器。
type waker struct {
	// exec 执行实际外部驱动层的单次 L3 唤醒调用。
	exec wakeExecFunc
	// inspect 在每轮延后执行前向房间存储与等待表复核成员最新状态。
	inspect wakeInspectFunc
	// onChange 在唤醒槽位状态变化时于释放锁后通知房间订阅者刷新实时视图。
	onChange func(RoomName)
	// cancel 取消内部后台上下文，通知分发循环与全部在途唤醒安全收敛退出。
	cancel context.CancelFunc
	// dispatchCh 容量为 1 的非阻塞信号通道，用于驱动分发协程消费 pending 队列。
	dispatchCh chan struct{}
	// wg 追踪分发协程与全部运行中的成员唤醒协程，确保 close 完整回收。
	wg sync.WaitGroup

	// cooldown 为同一成员连续两轮唤醒之间的最小冷却间隔。
	cooldown time.Duration
	// runTimeout 为单轮外部 L3 唤醒调用的硬超时上界。
	runTimeout time.Duration

	// mu 保护 closed、pending 与 flights 的并发读写；持锁期间严禁做任何阻塞 I/O。
	mu sync.Mutex
	// closed 标记调度器已关闭，关闭后拒绝接纳新的唤醒触发。
	closed bool
	// pending 暂存已入队但尚未派生工作协程的成员唤醒项。
	pending []pendingWake
	// flights 按 "room/handle" 索引每个成员的单飞状态槽位，超阈值时惰性淘汰并缩容重建。
	flights map[string]*memberFlight
}

// newWaker 创建绑定到 parentCtx 生命周期的单飞 L3 唤醒调度器并启动后台分发循环。
func newWaker(parentCtx context.Context, exec wakeExecFunc, inspect wakeInspectFunc, onChange func(RoomName)) *waker {
	bgCtx, cancel := context.WithCancel(parentCtx)
	w := &waker{
		exec:       exec,
		inspect:    inspect,
		onChange:   onChange,
		cancel:     cancel,
		dispatchCh: make(chan struct{}, 1),
		cooldown:   1500 * time.Millisecond,
		runTimeout: 10 * time.Minute,
		flights:    make(map[string]*memberFlight),
	}
	w.wg.Add(1)
	go func() {
		defer w.wg.Done()
		w.dispatchLoop(bgCtx)
	}()
	return w
}

// close 标记调度器关闭、取消后台上下文，并阻塞等待分发协程与全部在途唤醒协程退出。
func (w *waker) close() {
	lockscope.Do(&w.mu, func() { w.closed = true })
	w.cancel()
	w.wg.Wait()
}

// activeWakes 返回当前运行中的 L3 唤醒确定性快照；当 filter 非零时仅返回该房间的活跃记录。
func (w *waker) activeWakes(filter RoomName) []ActiveWake {
	out := make([]ActiveWake, 0)
	lockscope.Do(&w.mu, func() {
		for _, fl := range w.flights {
			if !fl.running {
				continue
			}
			if !filter.IsZero() && fl.room != filter {
				continue
			}
			out = append(out, ActiveWake{
				Room:      fl.room.String(),
				Handle:    fl.handle.String(),
				TargetSeq: fl.lastSeq,
				Coalesced: fl.dirty,
			})
		}
	})
	slices.SortFunc(out, func(a, b ActiveWake) int {
		if c := strings.Compare(a.Room, b.Room); c != 0 {
			return c
		}
		return strings.Compare(a.Handle, b.Handle)
	})
	return out
}

// notifyChange 在锁外触发状态变化观察者，通知房间尾流订阅方刷新实时唤醒视图。
func (w *waker) notifyChange(rn RoomName) {
	w.onChange(rn)
}

// trigger 调度或合并一次 L3 唤醒：新派发返回 ("waking_l3", true)，
// 合并到在途任务返回 ("coalesced_l3", true)，调度器已关闭时返回 ("", false)。
func (w *waker) trigger(rn RoomName, h Handle, sender string, seq int64) (string, bool) {
	key := rn.String() + "/" + h.String()
	var (
		closed     bool
		coalesced  bool
		wasDirty   bool
		seqChanged bool
	)
	lockscope.Do(&w.mu, func() {
		if w.closed {
			closed = true
			return
		}
		if len(w.flights) > 256 {
			cutoff := time.Now().Add(-2*w.cooldown - time.Minute)
			swept := false
			for k, item := range w.flights {
				if !item.running && !item.lastRunEnd.IsZero() && item.lastRunEnd.Before(cutoff) {
					delete(w.flights, k)
					swept = true
				}
			}
			if swept {
				compacted := make(map[string]*memberFlight, len(w.flights))
				maps.Copy(compacted, w.flights)
				w.flights = compacted
			}
		}
		fl := w.flights[key]
		if fl == nil {
			fl = &memberFlight{room: rn, handle: h}
			w.flights[key] = fl
		}
		fl.lastSender = sender
		if seq > fl.lastSeq {
			fl.lastSeq = seq
			seqChanged = true
		}
		if fl.running {
			wasDirty = fl.dirty
			fl.dirty = true
			coalesced = true
			return
		}
		fl.running = true
		fl.dirty = false
		w.pending = append(w.pending, pendingWake{room: rn, handle: h, key: key})
	})
	if closed {
		return "", false
	}
	if coalesced {
		if !wasDirty || seqChanged {
			w.notifyChange(rn)
		}
		return "coalesced_l3", true
	}

	select {
	case w.dispatchCh <- struct{}{}:
	default:
	}
	w.notifyChange(rn)
	return "waking_l3", true
}

// dispatchLoop 监听后台取消与派发信号，将 pending 中的成员唤醒任务逐一派发到独立协程执行。
func (w *waker) dispatchLoop(bgCtx context.Context) {
	for {
		select {
		case <-bgCtx.Done():
			w.abandonPending(w.takePending())
			return
		case <-w.dispatchCh:
			w.dispatchPending(bgCtx, w.takePending())
		}
	}
}

// takePending 在锁内取走并清空待派发的成员唤醒队列。
func (w *waker) takePending() []pendingWake {
	var items []pendingWake
	lockscope.Do(&w.mu, func() {
		items = w.pending
		w.pending = nil
	})
	return items
}

// abandonPending 在调度器关闭时把已取走的待派发唤醒逐项复位为空闲单飞槽位。
func (w *waker) abandonPending(items []pendingWake) {
	for _, it := range items {
		w.finishFlight(it.key)
	}
}

// dispatchPending 逐项把已取走的待派发唤醒派发到独立协程执行；后台上下文已取消时复位槽位。
func (w *waker) dispatchPending(bgCtx context.Context, items []pendingWake) {
	for _, it := range items {
		if bgCtx.Err() != nil {
			w.finishFlight(it.key)
			continue
		}
		w.wg.Add(1)
		go func(pw pendingWake) {
			defer w.wg.Done()
			w.runLoop(bgCtx, pw.room, pw.handle, pw.key)
		}(it)
	}
}

// runLoop 负责单个成员的单飞执行循环：遵守冷却窗口、延后复检房间状态、调用外部驱动唤醒并在合并标记置位时续跑。
func (w *waker) runLoop(bgCtx context.Context, rn RoomName, h Handle, key string) {
	for {
		var (
			sender       string
			seq          int64
			waitCooldown time.Duration
		)
		lockscope.Do(&w.mu, func() {
			fl := w.flights[key]
			sender = fl.lastSender
			seq = fl.lastSeq
			if !fl.lastRunEnd.IsZero() && w.cooldown > 0 {
				if elapsed := time.Since(fl.lastRunEnd); elapsed < w.cooldown {
					waitCooldown = w.cooldown - elapsed
				}
			}
		})

		if waitCooldown > 0 {
			timer := time.NewTimer(waitCooldown)
			select {
			case <-bgCtx.Done():
				timer.Stop()
				w.finishFlight(key)
				return
			case <-timer.C:
			}
		}

		if snap, ok := w.shouldRun(bgCtx, rn, h, seq); ok {
			if err := w.execOneWake(bgCtx, snap, rn, h, sender, seq); err != nil && bgCtx.Err() == nil {
				log.Printf("[waker] L3 wake failed for @%s in #%s (driver=%s): %v", h, rn, snap.member.Driver, err)
			}
		}

		var (
			finished bool
			nextSeq  int64
		)
		lockscope.Do(&w.mu, func() {
			fl := w.flights[key]
			fl.lastRunEnd = time.Now()
			if !fl.dirty || bgCtx.Err() != nil {
				fl.running = false
				finished = true
				return
			}
			fl.dirty = false
			nextSeq = fl.lastSeq
		})
		if finished {
			w.notifyChange(rn)
			return
		}

		if _, ok := w.shouldRun(bgCtx, rn, h, nextSeq); !ok {
			w.finishFlight(key)
			return
		}
	}
}

// execOneWake 在单轮 runTimeout 硬超时约束下构造房间唤醒提示并调用外部驱动完成一次 L3 唤醒。
func (w *waker) execOneWake(bgCtx context.Context, snap wakeMemberSnapshot, rn RoomName, h Handle, sender string, seq int64) error {
	runCtx, cancel := context.WithTimeout(bgCtx, w.runTimeout)
	defer cancel()
	return w.exec(runCtx, driver.WakeInput{
		Driver:    snap.member.Driver,
		SessionID: snap.member.ExternalSessionID,
		Room:      rn.String(),
		Handle:    h.String(),
		CWD:       snap.member.CWD,
		Prompt:    buildWakePrompt(rn.String(), h.String(), sender, seq),
		Model:     snap.member.DriverMeta["model"],
		BaseURL:   snap.member.DriverMeta["base_url"],
	})
}

// finishFlight 将指定成员的单飞槽位复位为空闲，并在原先处于运行态时通知房间订阅者。
func (w *waker) finishFlight(key string) {
	var notifyRoom RoomName
	lockscope.Do(&w.mu, func() {
		fl := w.flights[key]
		if fl.running {
			notifyRoom = fl.room
		}
		fl.running = false
		fl.dirty = false
	})
	if !notifyRoom.IsZero() {
		w.notifyChange(notifyRoom)
	}
}

// shouldRun 在延后执行前复核房间与成员实时状态，过滤已取消、正在等待、已熔断、已关房或已读的过时触发。
func (w *waker) shouldRun(ctx context.Context, rn RoomName, h Handle, targetSeq int64) (wakeMemberSnapshot, bool) {
	if ctx.Err() != nil {
		return wakeMemberSnapshot{}, false
	}
	snap, err := w.inspect(ctx, rn, h)
	if err != nil || snap.waiting || snap.room.IsLoopGuardPaused() || snap.room.Closed {
		return wakeMemberSnapshot{}, false
	}
	if snap.member.WakePolicy != WakePolicyAuto.String() || snap.member.Driver == "" || snap.member.ExternalSessionID == "" {
		return wakeMemberSnapshot{}, false
	}
	if snap.member.ReadSeq >= targetSeq {
		return wakeMemberSnapshot{}, false
	}
	return snap, true
}
