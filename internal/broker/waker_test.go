package broker

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/agentagora/agentagora/internal/driver"
	"github.com/agentagora/agentagora/internal/model"
)

type fakeWakeExec struct {
	calls   atomic.Int32
	onWake  func(p driver.WakeParams)
	blockCh chan struct{}
}

func (f *fakeWakeExec) Wake(_ context.Context, p driver.WakeParams) error {
	f.calls.Add(1)
	if f.blockCh != nil {
		<-f.blockCh
	}
	if f.onWake != nil {
		f.onWake(p)
	}
	return nil
}

func TestSingleFlightWakerCoalescesBurstAndStopsOnceRead(t *testing.T) {
	ctx := context.Background()
	b := newTestBroker(t)
	defer b.Close()

	// Register member with wake_policy=auto and codex driver
	_, err := b.JoinRoom(ctx, model.JoinRoomRequest{
		Room:              "l3-room",
		Handle:            "worker",
		Driver:            "codex",
		ExternalSessionID: "sess-xyz",
		WakePolicy:        "auto",
	})
	if err != nil {
		t.Fatalf("join worker: %v", err)
	}

	unblock := make(chan struct{})
	fake := &fakeWakeExec{
		blockCh: unblock,
		onWake: func(p driver.WakeParams) {
			// Simulate woken agent calling room_read and catching up to all messages!
			_, _ = b.ReadMessages(context.Background(), model.ReadMessagesRequest{
				Room:   p.Room,
				Handle: p.Handle,
			})
		},
	}
	b.waker.Close()
	b.waker = NewWaker(b.store, fake, b.IsWaiting)
	b.waker.Cooldown = 10 * time.Millisecond

	// 1st message triggers waking_l3
	r1, err := b.PostMessage(ctx, model.PostMessageRequest{
		Room:   "l3-room",
		Handle: "planner",
		Body:   "@worker msg 1",
	})
	if err != nil || len(r1.Receipts) != 1 || r1.Receipts[0].Status != "waking_l3" {
		t.Fatalf("expected waking_l3 on msg 1, got err=%v receipts=%+v", err, r1.Receipts)
	}

	// 2nd and 3rd messages arrive while 1st L3 run is still executing -> coalesced_l3!
	r2, err := b.PostMessage(ctx, model.PostMessageRequest{
		Room:   "l3-room",
		Handle: "planner",
		Body:   "@worker msg 2",
	})
	if err != nil || len(r2.Receipts) != 1 || r2.Receipts[0].Status != "coalesced_l3" {
		t.Fatalf("expected coalesced_l3 on msg 2, got err=%v receipts=%+v", err, r2.Receipts)
	}

	// Unblock run #1; during run #1 worker reads up to seq 2, so NO redundant 2nd wake should run!
	close(unblock)
	time.Sleep(80 * time.Millisecond)

	if got := fake.calls.Load(); got != 1 {
		t.Fatalf("expected exactly 1 coalesced L3 wake invocation after worker caught up, got %d", got)
	}
}
