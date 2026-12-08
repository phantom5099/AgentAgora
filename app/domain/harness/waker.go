// 本文件实现按 (room, handle) 维度串行执行、单飞合并与冷却限流的 L3 自动唤醒调度器。
package harness

import (
	"context"
	"log"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"
)

// wakeParams 封装执行单次 L3 外部会话唤醒所需的目标与上下文参数。
type wakeParams struct {
	// Driver 为目标成员绑定的规范驱动名。
	Driver string
	// Room 为触发唤醒的规范化房间名。
	Room string
	// Handle 为目标成员的规范化句柄名。
	Handle string
	// ExternalSessionID 为外部宿主会话的唯一标识，用于恢复对应对话。
	ExternalSessionID string
	// CWD 为目标成员的工作目录。
	CWD string
	// Sender 为最近一条触发消息的发送者句柄。
	Sender string
	// Seq 为当前触发唤醒的最新消息序号。
	Seq int64
	// Meta 为成员绑定的驱动扩展元数据（如 base_url、model）。
	Meta map[string]string
}

// wakeExecutor 隔离单飞调度逻辑与具体的子进程/HTTP 唤醒执行，便于测试替身注入。
type wakeExecutor interface {
	// wake 在给定上下文内同步执行一次目标外部会话唤醒。
	wake(ctx context.Context, p wakeParams) error
}

// TargetCheckSnapshot 保存 L3 唤醒实际触发前实时复核得到的房间与成员状态快照。
type TargetCheckSnapshot struct {
	// Waiting 表示目标成员当前已有活跃的 L1/L2 等待器，无需重复 L3 唤醒。
	Waiting bool
	// LoopGuardPaused 表示所在房间因触发循环熔断已暂停自动唤醒。
	LoopGuardPaused bool
	// Closed 表示所在房间已归档关闭。
	Closed bool
	// Driver 为目标成员当前绑定的驱动名。
	Driver string
	// ExternalSessionID 为目标成员当前绑定的外部会话 ID。
	ExternalSessionID string
	// WakePolicy 为成员唤醒策略（仅 "auto" 允许自动执行 L3 唤醒）。
	WakePolicy string
	// CWD 为目标成员登记的工作目录。
	CWD string
	// DriverMeta 为目标成员绑定的驱动扩展元数据。
	DriverMeta map[string]string
	// ReadSeq 为目标成员当前已读消息游标，用于跳过已读过时唤醒。
	ReadSeq int64
}

// wakeInspector 查询目标成员实时状态，使唤醒前可跳过已读、等待中或已关闭的过时触发。
type wakeInspector func(ctx context.Context, room, handle string) (TargetCheckSnapshot, error)

// ActiveWake 描述当前正在执行中的单条 L3 唤醒任务，用于前端实时状态展示。
type ActiveWake struct {
	// Room 为正在唤醒的房间名。
	Room string `json:"room"`
	// Handle 为正在被唤醒的目标成员句柄。
	Handle string `json:"handle"`
	// TargetSeq 为本轮唤醒追踪到的最新目标消息序号。
	TargetSeq int64 `json:"target_seq"`
	// Coalesced 表示运行期间是否合并了后续新消息，结束后需追加复核轮次。
	Coalesced bool `json:"coalesced"`
}

// memberFlight 记录单个 (room, handle) 的单飞唤醒状态与冷却时间，所有字段均受 waker.mu 保护。
type memberFlight struct {
	// room 为归属房间名。
	room string
	// handle 为归属成员句柄。
	handle string
	// running 表示当前是否已有在途执行协程负责该成员。
	running bool
	// dirty 表示在途执行期间收到了新的唤醒触发，当前轮次结束后需再次检查。
	dirty bool
	// lastSender 为最近一次触发该成员唤醒的发送者句柄。
	lastSender string
	// lastSeq 为合并记录到的最高消息序号。
	lastSeq int64
	// lastRunEnd 为上一轮唤醒执行结束时间，用于计算冷却等待窗口。
	lastRunEnd time.Time
}

// pendingWake 表示待由调度协程派发执行协程的成员唤醒项。
type pendingWake struct {
	// room 为目标房间名。
	room string
	// handle 为目标成员句柄。
	handle string
	// key 为对应 waker.flights 的复合键（"room/handle"）。
	key string
}

// waker 按 (room, handle) 维度协调单飞合并、冷却节流与优雅停机的 L3 自动唤醒调度器。
type waker struct {
	// exec 执行实际驱动层 L3 唤醒调用。
	exec wakeExecutor
	// inspect 在每轮执行前向房间域复核成员最新状态。
	inspect wakeInspector
	// cancel 取消内部后台上下文，通知调度循环与全部在途唤醒退出。
	cancel context.CancelFunc
	// dispatchCh 容量为 1 的信号通道，用于非阻塞唤醒调度协程消费 pending 队列。
	dispatchCh chan struct{}
	// wg 追踪调度协程与所有运行中的成员唤醒协程，确保 close 完整回收。
	wg sync.WaitGroup

	// cooldown 为同一成员连续两轮唤醒之间的最小冷却间隔。
	cooldown time.Duration
	// runTimeout 为单轮 L3 外部唤醒调用的硬超时上界。
	runTimeout time.Duration

	// mu 保护下方 onChange、closed、pending 与 flights 的并发读写；持锁期间禁做阻塞 I/O。
	mu sync.Mutex
	// onChange 为唤醒状态变化时的非阻塞观察者回调，固定在释放 mu 后调用。
	onChange func(room string)
	// closed 标记调度器已关闭，关闭后拒绝接纳新的唤醒触发。
	closed bool
	// pending 暂存已入队但尚未派生工作协程的唤醒项。
	pending []pendingWake
	// flights 按 "room/handle" 索引每个成员的单飞状态槽位，超阈值时惰性清理并重建缩容。
	flights map[string]*memberFlight
}

// newWaker 创建绑定到 parentCtx 生命周期的单飞 L3 唤醒调度器并启动后台分发循环。
func newWaker(parentCtx context.Context, exec wakeExecutor, inspect wakeInspector) *waker {
	bgCtx, cancel := context.WithCancel(parentCtx)
	w := &waker{
		exec:       exec,
		inspect:    inspect,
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
	w.mu.Lock()
	w.closed = true
	w.mu.Unlock()
	w.cancel()
	w.wg.Wait()
}

// setOnChange 注册唤醒状态变化观察者，回调始终在释放 w.mu 后触发。
func (w *waker) setOnChange(fn func(room string)) {
	w.mu.Lock()
	w.onChange = fn
	w.mu.Unlock()
}

// activeWakes 返回当前运行中的 L3 唤醒确定性快照；当 room 非空时仅返回对应房间记录。
func (w *waker) activeWakes(room string) []ActiveWake {
	filter := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(room), "#"))
	w.mu.Lock()
	out := make([]ActiveWake, 0)
	for _, fl := range w.flights {
		if !fl.running {
			continue
		}
		if filter != "" && fl.room != filter {
			continue
		}
		out = append(out, ActiveWake{
			Room:      fl.room,
			Handle:    fl.handle,
			TargetSeq: fl.lastSeq,
			Coalesced: fl.dirty,
		})
	}
	w.mu.Unlock()
	slices.SortFunc(out, func(a, b ActiveWake) int {
		if c := strings.Compare(a.Room, b.Room); c != 0 {
			return c
		}
		return strings.Compare(a.Handle, b.Handle)
	})
	return out
}

// notifyChange 在锁外读取并触发 onChange 回调，通知订阅方刷新指定房间的实时唤醒视图。
func (w *waker) notifyChange(room string) {
	w.mu.Lock()
	fn := w.onChange
	w.mu.Unlock()
	if fn != nil && room != "" {
		fn(room)
	}
}

// trigger 调度或合并一次 L3 唤醒：新派发返回 ("waking_l3", true)，
// 合并到在途任务返回 ("coalesced_l3", true)，调度器已关闭时返回 ("", false)。
func (w *waker) trigger(room, handle, sender string, seq int64) (string, bool) {
	key := room + "/" + handle
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return "", false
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
		fl = &memberFlight{room: room, handle: handle}
		w.flights[key] = fl
	} else {
		fl.room = room
		fl.handle = handle
	}
	fl.lastSender = sender
	seqChanged := false
	if seq > fl.lastSeq {
		fl.lastSeq = seq
		seqChanged = true
	}
	if fl.running {
		wasDirty := fl.dirty
		fl.dirty = true
		w.mu.Unlock()
		if !wasDirty || seqChanged {
			w.notifyChange(room)
		}
		return "coalesced_l3", true
	}
	fl.running = true
	fl.dirty = false
	w.pending = append(w.pending, pendingWake{room: room, handle: handle, key: key})
	w.mu.Unlock()

	select {
	case w.dispatchCh <- struct{}{}:
	default:
	}
	w.notifyChange(room)
	return "waking_l3", true
}

// dispatchLoop 监听后台取消与派发信号，将 pending 中的成员唤醒任务逐一派发到独立协程执行。
func (w *waker) dispatchLoop(bgCtx context.Context) {
	for {
		select {
		case <-bgCtx.Done():
			w.mu.Lock()
			items := w.pending
			w.pending = nil
			w.mu.Unlock()
			for _, it := range items {
				w.finishFlight(it.key)
			}
			return
		case <-w.dispatchCh:
			w.mu.Lock()
			items := w.pending
			w.pending = nil
			w.mu.Unlock()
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
	}
}

// runLoop 负责单个成员的单飞执行循环：遵守冷却窗口、复核实时状态、执行唤醒并在合并标记置位时续跑。
func (w *waker) runLoop(bgCtx context.Context, room, handle, key string) {
	for {
		w.mu.Lock()
		fl := w.flights[key]
		sender := fl.lastSender
		seq := fl.lastSeq
		waitCooldown := time.Duration(0)
		if !fl.lastRunEnd.IsZero() && w.cooldown > 0 {
			if elapsed := time.Since(fl.lastRunEnd); elapsed < w.cooldown {
				waitCooldown = w.cooldown - elapsed
			}
		}
		w.mu.Unlock()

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

		if snap, ok := w.shouldRun(bgCtx, room, handle, seq); ok {
			if err := w.execOneWake(bgCtx, snap, room, handle, sender, seq); err != nil && bgCtx.Err() == nil {
				log.Printf("[waker] L3 wake failed for @%s in #%s (driver=%s): %v", handle, room, snap.Driver, err)
			}
		}

		w.mu.Lock()
		fl = w.flights[key]
		fl.lastRunEnd = time.Now()
		if !fl.dirty || bgCtx.Err() != nil {
			fl.running = false
			w.mu.Unlock()
			w.notifyChange(room)
			return
		}
		fl.dirty = false
		nextSeq := fl.lastSeq
		w.mu.Unlock()

		if _, ok := w.shouldRun(bgCtx, room, handle, nextSeq); !ok {
			w.finishFlight(key)
			return
		}
	}
}

// execOneWake 在单轮 runTimeout 硬超时约束下调用底层执行器完成一次 L3 唤醒。
func (w *waker) execOneWake(bgCtx context.Context, snap TargetCheckSnapshot, room, handle, sender string, seq int64) error {
	runCtx, cancel := context.WithTimeout(bgCtx, w.runTimeout)
	defer cancel()
	return w.exec.wake(runCtx, wakeParams{
		Driver:            snap.Driver,
		Room:              room,
		Handle:            handle,
		ExternalSessionID: snap.ExternalSessionID,
		CWD:               snap.CWD,
		Sender:            sender,
		Seq:               seq,
		Meta:              snap.DriverMeta,
	})
}

// finishFlight 将指定成员的单飞槽位复位为空闲，并在原先处于运行态时通知观察者。
func (w *waker) finishFlight(key string) {
	var notifyRoom string
	w.mu.Lock()
	if fl := w.flights[key]; fl != nil {
		if fl.running {
			notifyRoom = fl.room
		}
		fl.running = false
		fl.dirty = false
	}
	w.mu.Unlock()
	if notifyRoom != "" {
		w.notifyChange(notifyRoom)
	}
}

// shouldRun 通过 wakeInspector 复核目标实时状态，过滤已取消、正在等待、已暂停、已关房或已读的无效唤醒。
func (w *waker) shouldRun(ctx context.Context, room, handle string, targetSeq int64) (TargetCheckSnapshot, bool) {
	if ctx.Err() != nil || w.inspect == nil {
		return TargetCheckSnapshot{}, false
	}
	snap, err := w.inspect(ctx, room, handle)
	if err != nil || snap.Waiting || snap.LoopGuardPaused || snap.Closed {
		return TargetCheckSnapshot{}, false
	}
	if snap.WakePolicy != "auto" || snap.Driver == "" || snap.ExternalSessionID == "" {
		return TargetCheckSnapshot{}, false
	}
	if snap.ReadSeq >= targetSeq {
		return TargetCheckSnapshot{}, false
	}
	return snap, true
}
