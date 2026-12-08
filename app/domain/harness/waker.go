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

// wakeParams carries the external session metadata required to execute an L3 wake turn.
type wakeParams struct {
	Driver            string
	Room              string
	Handle            string
	ExternalSessionID string
	CWD               string
	Sender            string
	Seq               int64
	Meta              map[string]string
}

// wakeExecutor isolates single-flight coalescing from concrete OS/HTTP process execution in tests.
type wakeExecutor interface {
	wake(ctx context.Context, p wakeParams) error
}

// TargetCheckSnapshot holds the room/member state re-verified right before an L3 wake fires.
type TargetCheckSnapshot struct {
	Waiting           bool
	LoopGuardPaused   bool
	Closed            bool
	Driver            string
	ExternalSessionID string
	WakePolicy        string
	CWD               string
	DriverMeta        map[string]string
	ReadSeq           int64
}

// wakeInspector fetches live target state so stale or already-read wakes are skipped cleanly.
type wakeInspector func(ctx context.Context, room, handle string) (TargetCheckSnapshot, error)

// ActiveWake describes an in-flight L3 wakeup turn for live UI inspection.
type ActiveWake struct {
	Room      string `json:"room"`
	Handle    string `json:"handle"`
	TargetSeq int64  `json:"target_seq"`
	Coalesced bool   `json:"coalesced"`
}

type memberFlight struct {
	room       string
	handle     string
	running    bool
	dirty      bool
	lastSender string
	lastSeq    int64
	lastRunEnd time.Time
}

type pendingWake struct {
	room   string
	handle string
	key    string
}

// waker coordinates single-flight, coalesced L3 wakeups per (room, handle).
type waker struct {
	exec       wakeExecutor
	inspect    wakeInspector
	cancel     context.CancelFunc
	dispatchCh chan struct{}
	wg         sync.WaitGroup

	cooldown   time.Duration
	runTimeout time.Duration

	mu       sync.Mutex
	onChange func(room string)
	closed   bool
	pending  []pendingWake
	flights  map[string]*memberFlight
}

// newWaker creates a single-flight L3 wakeup coordinator bound to parentCtx.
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

// close cancels the waker lifecycle and waits for dispatch and in-flight worker goroutines to exit.
func (w *waker) close() {
	w.mu.Lock()
	w.closed = true
	w.mu.Unlock()
	w.cancel()
	w.wg.Wait()
}

// setOnChange registers a non-blocking observer notified outside w.mu whenever a wake flight starts or finishes.
func (w *waker) setOnChange(fn func(room string)) {
	w.mu.Lock()
	w.onChange = fn
	w.mu.Unlock()
}

// activeWakes returns a deterministic snapshot of currently running L3 wakes (filtered by room when non-empty).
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

func (w *waker) notifyChange(room string) {
	w.mu.Lock()
	fn := w.onChange
	w.mu.Unlock()
	if fn != nil && room != "" {
		fn(room)
	}
}

// trigger schedules or coalesces an L3 wake, returning ("waking_l3"|"coalesced_l3", true),
// or ("", false) when the waker is already shut down.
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
