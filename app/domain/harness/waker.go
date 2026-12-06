package harness

import (
	"context"
	"log"
	"sync"
	"time"
)

// WakeParams carries the external session metadata required to execute an L3 wake turn.
type WakeParams struct {
	Driver            string
	Room              string
	Handle            string
	ExternalSessionID string
	CWD               string
	Sender            string
	Seq               int64
	Meta              map[string]string
}

// WakeExecutor isolates single-flight coalescing from concrete OS/HTTP process execution in tests.
type WakeExecutor interface {
	Wake(ctx context.Context, p WakeParams) error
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

// WakeInspector fetches live target state so stale or already-read wakes are skipped cleanly.
type WakeInspector func(ctx context.Context, room, handle string) (TargetCheckSnapshot, error)

type memberFlight struct {
	running    bool
	dirty      bool
	lastSender string
	lastSeq    int64
	lastRunEnd time.Time
}

// Waker coordinates single-flight, coalesced L3 wakeups per (room, handle).
type Waker struct {
	exec    WakeExecutor
	inspect WakeInspector
	stopCh  chan struct{}
	once    sync.Once

	Cooldown   time.Duration
	RunTimeout time.Duration

	mu      sync.Mutex
	flights map[string]*memberFlight
}

// NewWaker creates a single-flight L3 wakeup coordinator.
func NewWaker(exec WakeExecutor, inspect WakeInspector) *Waker {
	return &Waker{
		exec:       exec,
		inspect:    inspect,
		stopCh:     make(chan struct{}),
		Cooldown:   1500 * time.Millisecond,
		RunTimeout: 10 * time.Minute,
		flights:    make(map[string]*memberFlight),
	}
}

func (w *Waker) Close() {
	w.once.Do(func() { close(w.stopCh) })
}

func (w *Waker) stopped() bool {
	select {
	case <-w.stopCh:
		return true
	default:
		return false
	}
}

// Trigger schedules or coalesces an L3 wake, returning "waking_l3" or "coalesced_l3".
func (w *Waker) Trigger(ctx context.Context, room, handle, sender string, seq int64) string {
	key := room + "/" + handle
	w.mu.Lock()
	if len(w.flights) > 256 {
		cutoff := time.Now().Add(-2*w.Cooldown - time.Minute)
		for k, item := range w.flights {
			if !item.running && !item.lastRunEnd.IsZero() && item.lastRunEnd.Before(cutoff) {
				delete(w.flights, k)
			}
		}
	}
	fl := w.flights[key]
	if fl == nil {
		fl = &memberFlight{}
		w.flights[key] = fl
	}
	fl.lastSender = sender
	if seq > fl.lastSeq {
		fl.lastSeq = seq
	}
	if fl.running {
		fl.dirty = true
		w.mu.Unlock()
		return "coalesced_l3"
	}
	fl.running = true
	fl.dirty = false
	w.mu.Unlock()

	bgCtx := context.WithoutCancel(ctx)
	go w.runLoop(bgCtx, room, handle, key)
	return "waking_l3"
}

func (w *Waker) runLoop(bgCtx context.Context, room, handle, key string) {
	loopCtx, cancelLoop := context.WithCancel(bgCtx)
	defer cancelLoop()
	go func() {
		select {
		case <-w.stopCh:
			cancelLoop()
		case <-loopCtx.Done():
		}
	}()

	for {
		w.mu.Lock()
		fl := w.flights[key]
		sender := fl.lastSender
		seq := fl.lastSeq
		waitCooldown := time.Duration(0)
		if !fl.lastRunEnd.IsZero() && w.Cooldown > 0 {
			if elapsed := time.Since(fl.lastRunEnd); elapsed < w.Cooldown {
				waitCooldown = w.Cooldown - elapsed
			}
		}
		w.mu.Unlock()

		if waitCooldown > 0 {
			select {
			case <-loopCtx.Done():
				w.finishFlight(key)
				return
			case <-time.After(waitCooldown):
			}
		}

		if snap, ok := w.shouldRun(loopCtx, room, handle, seq); ok {
			runCtx, cancel := context.WithTimeout(loopCtx, w.RunTimeout)
			err := w.exec.Wake(runCtx, WakeParams{
				Driver:            snap.Driver,
				Room:              room,
				Handle:            handle,
				ExternalSessionID: snap.ExternalSessionID,
				CWD:               snap.CWD,
				Sender:            sender,
				Seq:               seq,
				Meta:              snap.DriverMeta,
			})
			cancel()
			if err != nil && loopCtx.Err() == nil {
				log.Printf("[waker] L3 wake failed for @%s in #%s (driver=%s): %v", handle, room, snap.Driver, err)
			}
		}

		w.mu.Lock()
		fl = w.flights[key]
		fl.lastRunEnd = time.Now()
		if !fl.dirty || loopCtx.Err() != nil {
			fl.running = false
			w.mu.Unlock()
			return
		}
		fl.dirty = false
		nextSeq := fl.lastSeq
		w.mu.Unlock()

		if _, ok := w.shouldRun(loopCtx, room, handle, nextSeq); !ok {
			w.finishFlight(key)
			return
		}
	}
}

func (w *Waker) finishFlight(key string) {
	w.mu.Lock()
	if fl := w.flights[key]; fl != nil {
		fl.running = false
		fl.dirty = false
	}
	w.mu.Unlock()
}

func (w *Waker) shouldRun(ctx context.Context, room, handle string, targetSeq int64) (TargetCheckSnapshot, bool) {
	if w.stopped() || ctx.Err() != nil || w.inspect == nil {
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
