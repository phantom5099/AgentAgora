package room

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/phantom5099/AgentAgora/app/domain/driver"
)

func TestWakerSingleFlightCoalescingAndClosedGuard(t *testing.T) {
	block := make(chan struct{})
	var execCalls atomic.Int32
	exec := func(_ context.Context, _ driver.WakeInput) error {
		execCalls.Add(1)
		<-block
		return nil
	}

	var seqRead atomic.Int64
	inspect := func(_ context.Context, _ RoomName, _ Handle) (wakeMemberSnapshot, error) {
		return wakeMemberSnapshot{
			member: Member{
				Driver:            "codex",
				ExternalSessionID: "th_1",
				WakePolicy:        WakePolicyAuto.String(),
				ReadSeq:           seqRead.Load(),
			},
		}, nil
	}

	rn, _ := ParseRoomName("r")
	otherRN, _ := ParseRoomName("other")
	h, _ := ParseHandle("bot")

	var changeCalls atomic.Int32
	w := newWaker(t.Context(), exec, inspect, func(changed RoomName) {
		if changed == rn {
			changeCalls.Add(1)
		}
	})
	w.cooldown = 10 * time.Millisecond
	defer w.close()

	if s1, ok := w.trigger(rn, h, "alice", 1); !ok || s1 != "waking_l3" {
		t.Fatalf("expected waking_l3, got ok=%v %s", ok, s1)
	}
	if s2, ok := w.trigger(rn, h, "alice", 2); !ok || s2 != "coalesced_l3" {
		t.Fatalf("expected coalesced_l3, got ok=%v %s", ok, s2)
	}
	if s3, ok := w.trigger(rn, h, "alice", 3); !ok || s3 != "coalesced_l3" {
		t.Fatalf("expected coalesced_l3, got ok=%v %s", ok, s3)
	}

	active := w.activeWakes(rn)
	if len(active) != 1 || active[0].Handle != "bot" || active[0].TargetSeq != 3 || !active[0].Coalesced {
		t.Fatalf("unexpected activeWakes snapshot while running: %+v", active)
	}
	if other := w.activeWakes(otherRN); len(other) != 0 {
		t.Fatalf("expected 0 activeWakes for other room, got %+v", other)
	}

	// Target reads up to seq 3 during first turn -> coalesced follow-up re-check must skip cleanly.
	time.Sleep(25 * time.Millisecond)
	seqRead.Store(3)
	close(block)
	time.Sleep(40 * time.Millisecond)

	if got := execCalls.Load(); got != 1 {
		t.Fatalf("expected exactly 1 wake call when coalesced messages were read during turn, got %d", got)
	}
	if postActive := w.activeWakes(rn); len(postActive) != 0 {
		t.Fatalf("expected activeWakes cleared after flight completes, got %+v", postActive)
	}
	if changeCalls.Load() < 2 {
		t.Fatalf("expected onChange notifications on start and completion, got %d", changeCalls.Load())
	}

	// Closed waker must return ok=false rather than fake coalesced_l3.
	w.close()
	if st, ok := w.trigger(rn, h, "alice", 4); ok || st != "" {
		t.Fatalf("expected closed waker trigger to return ok=false, got ok=%v status=%q", ok, st)
	}
}

func TestWakerShouldRunRechecksRoomInvariants(t *testing.T) {
	rn, _ := ParseRoomName("r")
	h, _ := ParseHandle("bot")
	base := wakeMemberSnapshot{
		room: Room{Name: "r", MaxHops: 5, ConsecutiveWakes: 1},
		member: Member{
			Driver:            "codex",
			ExternalSessionID: "sess_1",
			WakePolicy:        WakePolicyAuto.String(),
			ReadSeq:           2,
		},
	}

	cases := []struct {
		name string
		snap wakeMemberSnapshot
		seq  int64
		want bool
	}{
		{"eligible unread auto member", base, 3, true},
		{"already waiting L1/L2", func() wakeMemberSnapshot { s := base; s.waiting = true; return s }(), 3, false},
		{"room closed", func() wakeMemberSnapshot { s := base; s.room.Closed = true; return s }(), 3, false},
		{"loop guard paused", func() wakeMemberSnapshot { s := base; s.room.ConsecutiveWakes = 6; return s }(), 3, false},
		{"already read target seq", base, 2, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := &waker{
				inspect: func(_ context.Context, _ RoomName, _ Handle) (wakeMemberSnapshot, error) {
					return tc.snap, nil
				},
			}
			_, got := w.shouldRun(t.Context(), rn, h, tc.seq)
			if got != tc.want {
				t.Fatalf("shouldRun(%s) = %v, want %v", tc.name, got, tc.want)
			}
		})
	}
}
