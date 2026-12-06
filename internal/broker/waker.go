package broker

import (
	"context"
	"log"
	"sync"
	"time"

	"github.com/agentagora/agentagora/internal/driver"
	"github.com/agentagora/agentagora/internal/store"
)

// WakeExecutor abstracts *driver.Registry so single-flight coalescing can be tested deterministically.
type WakeExecutor interface {
	Wake(ctx context.Context, p driver.WakeParams) error
}

type memberFlight struct {
	running    bool
	dirty      bool
	lastSender string
	lastSeq    int64
	lastRunEnd time.Time
}

// Waker coordinates single-flight, coalesced L3 wakeups per (room, handle).
type Waker struct {
	store      *store.Store
	exec       WakeExecutor
	isWaiting  func(room, handle string) bool
	baseCtx    context.Context
	cancelBase context.CancelFunc

	Cooldown   time.Duration
	RunTimeout time.Duration

	mu      sync.Mutex
	flights map[string]*memberFlight // "room/handle" -> flight state
}

func NewWaker(st *store.Store, exec WakeExecutor, isWaiting func(room, handle string) bool) *Waker {
	ctx, cancel := context.WithCancel(context.Background())
	return &Waker{
		store:      st,
		exec:       exec,
		isWaiting:  isWaiting,
		baseCtx:    ctx,
		cancelBase: cancel,
		Cooldown:   1500 * time.Millisecond,
		RunTimeout: 10 * time.Minute,
		flights:    make(map[string]*memberFlight),
	}
}

func (w *Waker) Close() {
	w.cancelBase()
}

func flightKey(room, handle string) string {
	return room + "/" + handle
}

// Trigger schedules or coalesces an L3 wake for (room, handle), returning "waking_l3" or "coalesced_l3".
func (w *Waker) Trigger(room, handle, sender string, seq int64) string {
	key := flightKey(room, handle)
	w.mu.Lock()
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

	go w.runLoop(room, handle, key)
	return "waking_l3"
}

func (w *Waker) runLoop(room, handle, key string) {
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
			case <-w.baseCtx.Done():
				w.finishFlight(key)
				return
			case <-time.After(waitCooldown):
			}
		}

		// Re-verify live conditions before invoking external process/HTTP:
		// 1. Not waiting in L1/L2
		// 2. Room loop guard not paused
		// 3. Member still has unread waking mention > ReadSeq and wake_policy == "auto"
		if w.shouldRun(room, handle, seq) {
			mem, merr := w.store.GetMember(w.baseCtx, room, handle)
			if merr == nil && mem.Driver != "" && mem.ExternalSessionID != "" && mem.WakePolicy == "auto" {
				runCtx, cancel := context.WithTimeout(w.baseCtx, w.RunTimeout)
				err := w.exec.Wake(runCtx, driver.WakeParams{
					Driver:            mem.Driver,
					Room:              room,
					Handle:            handle,
					ExternalSessionID: mem.ExternalSessionID,
					CWD:               mem.CWD,
					Sender:            sender,
					Seq:               seq,
					Meta:              mem.DriverMeta,
				})
				cancel()
				if err != nil && w.baseCtx.Err() == nil {
					log.Printf("[waker] L3 wake failed for @%s in #%s (driver=%s): %v", handle, room, mem.Driver, err)
				}
			}
		}

		w.mu.Lock()
		fl = w.flights[key]
		fl.lastRunEnd = time.Now()
		if !fl.dirty || w.baseCtx.Err() != nil {
			fl.running = false
			w.mu.Unlock()
			return
		}
		// Dirty was set during execution: check if unread messages remain before re-running.
		fl.dirty = false
		nextSeq := fl.lastSeq
		w.mu.Unlock()

		if !w.shouldRun(room, handle, nextSeq) {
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

func (w *Waker) shouldRun(room, handle string, targetSeq int64) bool {
	if w.baseCtx.Err() != nil {
		return false
	}
	if w.isWaiting != nil && w.isWaiting(room, handle) {
		return false
	}
	rm, err := w.store.GetRoom(w.baseCtx, room)
	if err != nil || rm.LoopGuardPaused {
		return false
	}
	mem, err := w.store.GetMember(w.baseCtx, room, handle)
	if err != nil || mem.WakePolicy != "auto" || mem.ExternalSessionID == "" {
		return false
	}
	return mem.ReadSeq < targetSeq
}
