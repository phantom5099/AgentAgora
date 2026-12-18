package room_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	_ "github.com/ncruces/go-sqlite3/driver"

	"github.com/phantom5099/AgentAgora/app/domain/driver"
	"github.com/phantom5099/AgentAgora/app/domain/room"
	"github.com/phantom5099/AgentAgora/app/domain/room/sqlite"
)

type fakeDriverRuntime struct {
	inspectFn func(name string) (driver.Capabilities, error)
	prepareFn func(ctx context.Context, in driver.SpawnInput) (driver.SpawnPlan, error)
	wakeFn    func(ctx context.Context, in driver.WakeInput) error
}

func (f *fakeDriverRuntime) Inspect(name string) (driver.Capabilities, error) {
	if f.inspectFn != nil {
		return f.inspectFn(name)
	}
	switch name {
	case "manual":
		return driver.Capabilities{Canonical: "manual", SupportsSpawn: false, SupportsWake: false}, nil
	case "nowake":
		return driver.Capabilities{Canonical: "nowake", SupportsSpawn: true, SupportsWake: false}, nil
	case "gemini":
		return driver.Capabilities{Canonical: "antigravity-app", SupportsSpawn: true, SupportsWake: true}, nil
	default:
		return driver.Capabilities{Canonical: name, SupportsSpawn: true, SupportsWake: true}, nil
	}
}

func (f *fakeDriverRuntime) PrepareSpawn(ctx context.Context, in driver.SpawnInput) (driver.SpawnPlan, error) {
	if f.prepareFn != nil {
		return f.prepareFn(ctx, in)
	}
	caps, err := f.Inspect(in.Driver)
	if err != nil {
		return driver.SpawnPlan{}, err
	}
	if !caps.SupportsSpawn {
		return driver.SpawnPlan{Canonical: caps.Canonical, SupportsWake: caps.SupportsWake}, nil
	}
	return driver.SpawnPlan{
		Canonical:       caps.Canonical,
		SupportsWake:    caps.SupportsWake,
		ResolvedBaseURL: in.BaseURL,
		Start: func(_ context.Context, _ func(context.Context, string)) (string, error) {
			return "ext_sess_1", nil
		},
	}, nil
}

func (f *fakeDriverRuntime) Wake(ctx context.Context, in driver.WakeInput) error {
	if f.wakeFn != nil {
		return f.wakeFn(ctx, in)
	}
	return nil
}

func newTestService(t *testing.T) *room.Service {
	t.Helper()
	st, err := sqlite.Open(t.Context(), ":memory:")
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return room.NewService(t.Context(), st, nil)
}

func newTestServiceWithDrivers(t *testing.T, rt driver.Runtime) *room.Service {
	t.Helper()
	st, err := sqlite.Open(t.Context(), ":memory:")
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	svc := room.NewService(t.Context(), st, rt)
	t.Cleanup(svc.Shutdown)
	return svc
}

func TestParseMentionsSupportsNonASCIIBoundaries(t *testing.T) {
	svc := newTestService(t)
	ctx := t.Context()
	wake := false

	for _, tc := range []struct {
		body string
		want []string
	}{
		{"怎么没人说话讨论？@lead7", []string{"lead7"}},
		{"这点没告诉他们@lead5", []string{"lead5"}},
		{"掉了两个，@gamecodex @voicecoach3。@return6", []string{"gamecodex", "voicecoach3", "return6"}},
		{"（@Bob）!@Carol?@Dave", []string{"bob", "carol", "dave"}},
		{"我@alice 只叫自己不计入", nil},
		{"联系 dev@example.com 或看 `@ignored` 与 https://example.com/@nope", nil},
	} {
		resp, err := svc.Post(ctx, room.PostRequest{
			Room:   "mentions",
			Handle: "alice",
			Body:   tc.body,
			Wake:   &wake,
		})
		if err != nil {
			t.Fatalf("Post %q: %v", tc.body, err)
		}
		if !slices.Equal(resp.Message.Mentions, tc.want) {
			t.Errorf("Post %q: mentions = %v, want %v", tc.body, resp.Message.Mentions, tc.want)
		}
	}
}

func TestWaitWakesOnMentionAndRoomClose(t *testing.T) {
	svc := newTestService(t)
	ctx := context.Background()

	if _, err := svc.Join(ctx, room.JoinRequest{Room: "dev", Handle: "alice", SessionID: "s1"}); err != nil {
		t.Fatalf("Join alice: %v", err)
	}
	if _, err := svc.Join(ctx, room.JoinRequest{Room: "dev", Handle: "bob", SessionID: "s2"}); err != nil {
		t.Fatalf("Join bob: %v", err)
	}

	waitCh := make(chan room.WaitResponse, 1)
	go func() {
		resp, _ := svc.Wait(ctx, room.WaitRequest{Room: "dev", Handle: "bob", TimeoutSec: 5})
		waitCh <- resp
	}()

	time.Sleep(40 * time.Millisecond)
	postResp, err := svc.Post(ctx, room.PostRequest{
		Room:   "dev",
		Handle: "alice",
		Body:   "@bob ready for review",
	})
	if err != nil {
		t.Fatalf("Post: %v", err)
	}
	if len(postResp.Receipts) != 1 || postResp.Receipts[0].Status != "woken" {
		t.Fatalf("expected woken receipt, got %+v", postResp.Receipts)
	}

	gotWait := <-waitCh
	if gotWait.Status != "messages" || len(gotWait.Messages) != 1 {
		t.Fatalf("unexpected wait response: %+v", gotWait)
	}

	// Verify Close unblocks active waiters with status=room_closed and hides room from default List.
	closeWaitCh := make(chan room.WaitResponse, 1)
	go func() {
		resp, _ := svc.Wait(ctx, room.WaitRequest{Room: "dev", Handle: "bob", TimeoutSec: 10})
		closeWaitCh <- resp
	}()
	time.Sleep(40 * time.Millisecond)

	closeResp, err := svc.Close(ctx, room.CloseRequest{Room: "dev"})
	if err != nil {
		t.Fatalf("Close: %v", err)
	}
	if !closeResp.Room.Closed {
		t.Fatalf("expected room Closed=true")
	}

	closedWait := <-closeWaitCh
	if closedWait.Status != "room_closed" {
		t.Fatalf("expected room_closed wake, got %+v", closedWait)
	}

	listOpen, err := svc.List(ctx, room.ListRequest{})
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	if len(listOpen.Rooms) != 0 {
		t.Fatalf("expected closed room hidden from default List, got %+v", listOpen.Rooms)
	}

	listAll, err := svc.List(ctx, room.ListRequest{IncludeClosed: true})
	if err != nil || len(listAll.Rooms) != 1 {
		t.Fatalf("expected closed room visible when IncludeClosed=true, got %+v", listAll.Rooms)
	}

	// Calling Wait on an already-closed room must return status=room_closed immediately without reopening or reviving members.
	afterCloseWait, err := svc.Wait(ctx, room.WaitRequest{Room: "dev", Handle: "bob", TimeoutSec: 5})
	if err != nil || afterCloseWait.Status != "room_closed" {
		t.Fatalf("expected immediate room_closed on closed room Wait, got err=%v %+v", err, afterCloseWait)
	}
	whoClosed, _ := svc.Who(ctx, room.WhoRequest{Room: "dev", IncludeOffline: true})
	if !whoClosed.Room.Closed {
		t.Fatalf("Wait on closed room must not reopen the room")
	}
	for _, m := range whoClosed.Members {
		if m.Presence != room.PresenceOffline {
			t.Fatalf("Wait on closed room must not revive member %s to %s", m.Handle, m.Presence)
		}
	}

	// Re-joining reopens the closed room while preserving prior message history.
	rejoin, err := svc.Join(ctx, room.JoinRequest{Room: "dev", Handle: "alice", SessionID: "s3"})
	if err != nil {
		t.Fatalf("rejoin closed room: %v", err)
	}
	if rejoin.Room.Closed || rejoin.Room.Seq != 1 || len(rejoin.RecentMessages) != 1 {
		t.Fatalf("unexpected reopened room state: %+v", rejoin)
	}
}

func TestSummonPreflightRollbackLateBindAndWakePolicies(t *testing.T) {
	ctx := t.Context()
	preflightErr := errors.New("preflight failed")
	launchErr := errors.New("phase C launch failed")

	var (
		mu             sync.Mutex
		mode           = "preflight_fail"
		stagedPresence room.Presence
		asyncBindFn    func(context.Context, string)
		wakeBlock      = make(chan struct{})
		wakeCalls      atomic.Int32
		wakeStarted    = make(chan struct{}, 4)
	)
	var svc *room.Service
	rt := &fakeDriverRuntime{
		prepareFn: func(_ context.Context, in driver.SpawnInput) (driver.SpawnPlan, error) {
			if in.Driver == "manual" {
				return driver.SpawnPlan{Canonical: "manual", SupportsWake: false}, nil
			}
			mu.Lock()
			cur := mode
			mu.Unlock()
			switch cur {
			case "preflight_fail":
				return driver.SpawnPlan{}, preflightErr
			case "phase_c_fail":
				return driver.SpawnPlan{
					Canonical:    in.Driver,
					SupportsWake: true,
					Start: func(sctx context.Context, _ func(context.Context, string)) (string, error) {
						who, err := svc.Who(sctx, room.WhoRequest{Room: in.Room, IncludeOffline: true})
						if err == nil {
							for _, m := range who.Members {
								if m.Handle == in.Handle {
									mu.Lock()
									stagedPresence = m.Presence
									mu.Unlock()
								}
							}
						}
						return "", launchErr
					},
				}, nil
			case "async_spawning":
				return driver.SpawnPlan{
					Canonical:       in.Driver,
					SupportsWake:    true,
					ResolvedBaseURL: "http://127.0.0.1:23817",
					Start: func(_ context.Context, onLate func(context.Context, string)) (string, error) {
						mu.Lock()
						asyncBindFn = onLate
						mu.Unlock()
						return "", nil
					},
				}, nil
			default:
				return driver.SpawnPlan{
					Canonical:       in.Driver,
					SupportsWake:    true,
					PreAssignedID:   "pre_1",
					ResolvedBaseURL: in.BaseURL,
					Start: func(_ context.Context, _ func(context.Context, string)) (string, error) {
						return "pre_1", nil
					},
				}, nil
			}
		},
		wakeFn: func(_ context.Context, _ driver.WakeInput) error {
			wakeCalls.Add(1)
			select {
			case wakeStarted <- struct{}{}:
			default:
			}
			<-wakeBlock
			return nil
		},
	}
	svc = newTestServiceWithDrivers(t, rt)

	if _, err := svc.Join(ctx, room.JoinRequest{Room: "test-summon", Handle: "tester", SessionID: "s_tester"}); err != nil {
		t.Fatalf("Join tester: %v", err)
	}

	// 1. Phase A preflight failure leaves 0 DB writes.
	if _, err := svc.Summon(ctx, room.SummonRequest{
		Room: "test-summon", Handle: "gemini", CallerHandle: "tester", Driver: "gemini", Prompt: "round 1",
	}); !errors.Is(err, preflightErr) {
		t.Fatalf("expected preflightErr, got %v", err)
	}
	det0, err := svc.Detail(ctx, room.DetailRequest{Room: "test-summon"})
	if err != nil || det0.Room.Seq != 0 || len(det0.RecentMessages) != 0 || len(det0.Members) != 1 {
		t.Fatalf("expected 0 DB writes on Phase A failure, got err=%v seq=%d msgs=%d members=%d",
			err, det0.Room.Seq, len(det0.RecentMessages), len(det0.Members))
	}

	// 2. Phase C failure stages member as offline (no fake active lease) then rolls back member, message, and caller cursors.
	mu.Lock()
	mode = "phase_c_fail"
	mu.Unlock()
	if _, err := svc.Summon(ctx, room.SummonRequest{
		Room: "test-summon", Handle: "gemini", CallerHandle: "tester", Driver: "gemini", Prompt: "round 1 task",
	}); !errors.Is(err, launchErr) {
		t.Fatalf("expected launchErr, got %v", err)
	}
	if stagedPresence != room.PresenceOffline {
		t.Fatalf("staged un-connected member must be offline, got %s", stagedPresence)
	}
	detail, err := svc.Detail(ctx, room.DetailRequest{Room: "test-summon"})
	if err != nil || detail.Room.Seq != 0 || len(detail.RecentMessages) != 0 {
		t.Fatalf("expected orphan handoff rolled back, got err=%v seq=%d msgs=%d", err, detail.Room.Seq, len(detail.RecentMessages))
	}
	for _, m := range detail.Members {
		if m.Handle == "gemini" {
			t.Fatalf("expected pre-registered ghost member removed on rollback")
		}
		if m.Handle == "tester" && (m.ReadSeq != 0 || m.LastPostedSeq != 0) {
			t.Fatalf("expected caller cursors restored to 0 on rollback, got read=%d posted=%d", m.ReadSeq, m.LastPostedSeq)
		}
	}

	// Verify tester still receives seq=1 message after rollback, and re-summon rollback on prior offline member works.
	if _, err := svc.Join(ctx, room.JoinRequest{Room: "test-summon", Handle: "peer", SessionID: "s_peer"}); err != nil {
		t.Fatalf("Join peer: %v", err)
	}
	if _, err := svc.Post(ctx, room.PostRequest{Room: "test-summon", Handle: "peer", Body: "@tester ping after rollback"}); err != nil {
		t.Fatalf("Post after rollback: %v", err)
	}
	readAfter, err := svc.Read(ctx, room.ReadRequest{Room: "test-summon", Handle: "tester"})
	if err != nil || len(readAfter.Messages) != 1 || readAfter.Messages[0].Seq != 1 {
		t.Fatalf("expected tester to read seq=1 message after rollback, got err=%v %+v", err, readAfter)
	}
	if _, err := svc.Leave(ctx, room.LeaveRequest{Room: "test-summon", Handle: "peer"}); err != nil {
		t.Fatalf("Leave peer: %v", err)
	}
	if _, err := svc.Summon(ctx, room.SummonRequest{
		Room: "test-summon", Handle: "peer", CallerHandle: "@Tester", Driver: "codex", Prompt: "retry",
	}); !errors.Is(err, launchErr) {
		t.Fatalf("expected launchErr on prior offline member re-summon, got %v", err)
	}
	detail2, _ := svc.Detail(ctx, room.DetailRequest{Room: "test-summon"})
	if detail2.Room.Seq != 1 || len(detail2.RecentMessages) != 1 {
		t.Fatalf("expected failed re-summon on offline prior member to roll back handoff cleanly, got seq=%d msgs=%d",
			detail2.Room.Seq, len(detail2.RecentMessages))
	}

	// 3. Async spawning returns status="spawning", uninitialized_session before late bind, then waking_l3 + ActiveWakes after late bind.
	mu.Lock()
	mode = "async_spawning"
	mu.Unlock()
	sumResp, err := svc.Summon(ctx, room.SummonRequest{
		Room: "test-summon", Handle: "cc", CallerHandle: "tester", Driver: "localhttp", Prompt: "review",
	})
	if err != nil || sumResp.Status != "spawning" || sumResp.ExternalSessionID != "" || sumResp.MessageSeq != 2 {
		t.Fatalf("unexpected async summon response: err=%v %+v", err, sumResp)
	}
	uninitPost, err := svc.Post(ctx, room.PostRequest{Room: "test-summon", Handle: "tester", Body: "@cc ping before bind"})
	if err != nil || len(uninitPost.Receipts) != 1 || uninitPost.Receipts[0].Status != "uninitialized_session" {
		t.Fatalf("expected uninitialized_session before late bind, got err=%v %+v", err, uninitPost.Receipts)
	}

	// Simulate late session ID emission -> persists external_session_id -> Post triggers waking_l3 & Detail.ActiveWakes.
	mu.Lock()
	cb := asyncBindFn
	mu.Unlock()
	cb(ctx, "sess_late_99")

	wakingPost, err := svc.Post(ctx, room.PostRequest{Room: "test-summon", Handle: "tester", Body: "@cc ping after bind"})
	if err != nil || len(wakingPost.Receipts) != 1 || wakingPost.Receipts[0].Status != "waking_l3" {
		t.Fatalf("expected waking_l3 after late bind, got err=%v %+v", err, wakingPost.Receipts)
	}
	select {
	case <-wakeStarted:
	case <-time.After(2 * time.Second):
		t.Fatalf("expected L3 wake worker to invoke runtime.Wake")
	}
	coalescedPost, err := svc.Post(ctx, room.PostRequest{Room: "test-summon", Handle: "tester", Body: "@cc second ping"})
	if err != nil || len(coalescedPost.Receipts) != 1 || coalescedPost.Receipts[0].Status != "coalesced_l3" {
		t.Fatalf("expected coalesced_l3 while wake in flight, got err=%v %+v", err, coalescedPost.Receipts)
	}
	detActive, err := svc.Detail(ctx, room.DetailRequest{Room: "test-summon"})
	if err != nil || len(detActive.ActiveWakes) != 1 || detActive.ActiveWakes[0].Handle != "cc" || !detActive.ActiveWakes[0].Coalesced {
		t.Fatalf("expected ActiveWakes in DetailResponse, got err=%v %+v", err, detActive.ActiveWakes)
	}
	// Mark @cc as having read up to latest seq before releasing first wake -> coalesced re-check skips second wake.
	if _, err := svc.Read(ctx, room.ReadRequest{Room: "test-summon", Handle: "cc"}); err != nil {
		t.Fatalf("Read cc: %v", err)
	}
	close(wakeBlock)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		d, _ := svc.Detail(ctx, room.DetailRequest{Room: "test-summon"})
		if len(d.ActiveWakes) == 0 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if wakeCalls.Load() != 1 {
		t.Fatalf("expected coalesced wake skipped after Read, got %d wake calls", wakeCalls.Load())
	}

	// 4. Manual driver returns manual_invite_required before Join, then falls back to normal Presence once joined.
	manResp, err := svc.Summon(ctx, room.SummonRequest{
		Room: "test-summon", Handle: "mpeer", CallerHandle: "tester", Driver: "manual", Prompt: "inspect",
	})
	if err != nil || manResp.Status != "manual_invite_required" || manResp.InvitePrompt == "" {
		t.Fatalf("unexpected manual summon: err=%v %+v", err, manResp)
	}
	manOffline, err := svc.Post(ctx, room.PostRequest{Room: "test-summon", Handle: "tester", Body: "@mpeer round 2"})
	if err != nil || len(manOffline.Receipts) != 1 || manOffline.Receipts[0].Status != "manual_invite_required" {
		t.Fatalf("expected manual_invite_required before join, got err=%v %+v", err, manOffline.Receipts)
	}
	if _, err := svc.Join(ctx, room.JoinRequest{Room: "test-summon", Handle: "mpeer", SessionID: "s_manual"}); err != nil {
		t.Fatalf("Join mpeer: %v", err)
	}
	manOnline, err := svc.Post(ctx, room.PostRequest{Room: "test-summon", Handle: "tester", Body: "@mpeer round 3"})
	if err != nil || len(manOnline.Receipts) != 1 || manOnline.Receipts[0].Status != "queued_active" {
		t.Fatalf("expected live manual peer to fall through to queued_active, got err=%v %+v", err, manOnline.Receipts)
	}
}

func TestBlackboardOptimisticLock(t *testing.T) {
	svc := newTestService(t)
	ctx := context.Background()

	v0 := int64(0)
	st1, err := svc.State(ctx, room.StateRequest{
		Room: "ops", Handle: "a", Action: "set", Key: "plan", Summary: "第一版计划", Value: "v1\nline2", ExpectedVersion: &v0,
	})
	if err != nil || st1.Meta == nil || st1.Meta.Version != 1 || st1.Meta.Summary != "第一版计划" || st1.Meta.SizeBytes != len("v1\nline2") || st1.Meta.Lines != 2 {
		t.Fatalf("set v1 failed: %v %+v", err, st1)
	}
	if _, err := svc.State(ctx, room.StateRequest{
		Room: "ops", Handle: "b", Action: "set", Key: "plan", Value: "conflict", ExpectedVersion: &v0,
	}); !errors.Is(err, room.ErrVersionConflict) {
		t.Fatalf("expected ErrVersionConflict, got %v", err)
	}
}

func TestDefaultLoopGuardLimit(t *testing.T) {
	svc := newTestService(t)
	ctx := t.Context()
	joined, err := svc.Join(ctx, room.JoinRequest{Room: "joined", Handle: "a"})
	if err != nil || joined.Room.MaxHops != 50 {
		t.Fatalf("Join: max_hops=%d, want 50, err=%v", joined.Room.MaxHops, err)
	}

	// A first post can also create a room without an explicit join.
	for hop := 1; hop <= 51; hop++ {
		resp, err := svc.Post(ctx, room.PostRequest{Room: "posted", Handle: "a", Body: "hop"})
		if err != nil {
			t.Fatalf("Post %d: %v", hop, err)
		}
		if resp.MaxHops != 50 || resp.Message.Wake != (hop <= 50) {
			t.Fatalf("hop %d: max_hops=%d, wake=%t", hop, resp.MaxHops, resp.Message.Wake)
		}
	}
}

func TestLoopGuardDerivedPauseAndResume(t *testing.T) {
	svc := newTestServiceWithDrivers(t, &fakeDriverRuntime{})
	ctx := context.Background()

	if _, err := svc.Join(ctx, room.JoinRequest{Room: "guard", Handle: "a", SessionID: "s1", MaxHops: 2}); err != nil {
		t.Fatalf("Join a: %v", err)
	}
	if _, err := svc.Join(ctx, room.JoinRequest{Room: "guard", Handle: "b", SessionID: "s2"}); err != nil {
		t.Fatalf("Join b: %v", err)
	}

	for i := 0; i < 2; i++ {
		resp, err := svc.Post(ctx, room.PostRequest{Room: "guard", Handle: "a", Body: "@b hop"})
		if err != nil {
			t.Fatalf("Post %d: %v", i+1, err)
		}
		if resp.Receipts[0].Status == "suppressed_loop_guard" {
			t.Fatalf("hop %d should not be suppressed yet", i+1)
		}
	}

	// 3rd consecutive waking message exceeds MaxHops=2 and trips derived IsLoopGuardPaused().
	tripped, err := svc.Post(ctx, room.PostRequest{Room: "guard", Handle: "a", Body: "@b hop 3"})
	if err != nil {
		t.Fatalf("Post 3: %v", err)
	}
	if len(tripped.Receipts) != 1 || tripped.Receipts[0].Status != "suppressed_loop_guard" {
		t.Fatalf("expected suppressed_loop_guard on 3rd hop, got %+v", tripped.Receipts)
	}
	if _, err := svc.Summon(ctx, room.SummonRequest{Room: "guard", Handle: "c", Driver: "manual", Prompt: "blocked"}); !errors.Is(err, room.ErrRoomPaused) {
		t.Fatalf("expected Summon rejected with ErrRoomPaused while loop guard is paused, got %v", err)
	}

	// Resume clears ConsecutiveWakes so subsequent waking messages deliver normally again.
	resumed, err := svc.Resume(ctx, room.ResumeRequest{Room: "guard"})
	if err != nil || resumed.Room.IsLoopGuardPaused() {
		t.Fatalf("expected Resume to clear derived pause state, err=%v room=%+v", err, resumed.Room)
	}
	afterResume, err := svc.Post(ctx, room.PostRequest{Room: "guard", Handle: "a", Body: "@b hop after resume"})
	if err != nil || afterResume.Receipts[0].Status == "suppressed_loop_guard" {
		t.Fatalf("expected post after Resume to succeed without suppression, err=%v %+v", err, afterResume)
	}
}

func TestPersistedWakeReceiptsAndMemberExitEvents(t *testing.T) {
	svc := newTestService(t)
	ctx := t.Context()

	for _, j := range []room.JoinRequest{
		{Room: "obs", Handle: "alice", SessionID: "s1", Harness: "codex"},
		{Room: "obs", Handle: "bob", SessionID: "s2", Harness: "claude"},
		{Room: "obs", Handle: "watcher", SessionID: "s3", Harness: "antigravity"},
	} {
		if _, err := svc.Join(ctx, j); err != nil {
			t.Fatalf("Join %s: %v", j.Handle, err)
		}
	}

	obsRoom, err := room.ParseRoomName("obs")
	if err != nil {
		t.Fatalf("ParseRoomName: %v", err)
	}
	sub, cancelSub := svc.SubscribeTail(obsRoom)
	defer cancelSub()

	// Both @bob (mentions) and @watcher (filter=all) block on Wait; @alice only mentions @bob.
	bobCh := make(chan room.WaitResponse, 1)
	watchCh := make(chan room.WaitResponse, 1)
	go func() {
		r, _ := svc.Wait(ctx, room.WaitRequest{Room: "obs", Handle: "bob", Filter: "mentions", TimeoutSec: 5})
		bobCh <- r
	}()
	go func() {
		r, _ := svc.Wait(ctx, room.WaitRequest{Room: "obs", Handle: "watcher", Filter: "all", TimeoutSec: 5})
		watchCh <- r
	}()
	time.Sleep(50 * time.Millisecond)

	postResp, err := svc.Post(ctx, room.PostRequest{Room: "obs", Handle: "alice", Body: "@bob please inspect"})
	if err != nil {
		t.Fatalf("Post: %v", err)
	}
	<-bobCh
	<-watchCh

	if len(postResp.Message.Receipts) != 2 {
		t.Fatalf("expected persisted receipts for both mentioned @bob and filter=all @watcher, got %+v", postResp.Message.Receipts)
	}
	gotStatuses := make(map[string]string, len(postResp.Message.Receipts))
	for _, r := range postResp.Message.Receipts {
		gotStatuses[r.Handle] = r.Status
	}
	if gotStatuses["bob"] != "woken" || gotStatuses["watcher"] != "woken" {
		t.Fatalf("unexpected woken receipt map: %+v", gotStatuses)
	}

	// Verify SSE tail event received the message WITH receipts attached.
	var sseMsg *room.Message
	deadline := time.After(time.Second)
	for sseMsg == nil {
		select {
		case ev := <-sub.Ch:
			if ev.Message != nil && ev.Message.Seq == 1 {
				cp := *ev.Message
				sseMsg = &cp
			}
		case <-deadline:
			t.Fatalf("timed out waiting for SSE message with receipts")
		}
	}
	if len(sseMsg.Receipts) != 2 {
		t.Fatalf("expected SSE message to include 2 receipts, got %+v", sseMsg.Receipts)
	}

	// Explicit leave records a durable left event and member left_at/leave_reason; duplicate leave is idempotent.
	if _, err := svc.Leave(ctx, room.LeaveRequest{Room: "obs", Handle: "bob"}); err != nil {
		t.Fatalf("Leave bob: %v", err)
	}
	detAfterLeave, err := svc.Detail(ctx, room.DetailRequest{Room: "obs"})
	if err != nil {
		t.Fatalf("Detail after leave: %v", err)
	}
	var bobLeftAt time.Time
	for _, m := range detAfterLeave.Members {
		if m.Handle == "bob" {
			if m.LeaveReason != "left" || m.LeftAt == nil {
				t.Fatalf("expected bob leave_reason=left and non-nil left_at, got %+v", m)
			}
			bobLeftAt = *m.LeftAt
		}
	}
	time.Sleep(15 * time.Millisecond)
	if _, err := svc.Leave(ctx, room.LeaveRequest{Room: "obs", Handle: "bob"}); err != nil {
		t.Fatalf("second Leave bob: %v", err)
	}

	// Session disconnect records a disconnected event for @watcher.
	if err := svc.DisconnectSession(ctx, "s3"); err != nil {
		t.Fatalf("DisconnectSession s3: %v", err)
	}

	// Subsequent message to offline @bob persists offline receipt.
	if _, err := svc.Post(ctx, room.PostRequest{Room: "obs", Handle: "alice", Body: "@bob follow-up"}); err != nil {
		t.Fatalf("Post 2: %v", err)
	}

	det, err := svc.Detail(ctx, room.DetailRequest{Room: "obs"})
	if err != nil {
		t.Fatalf("Detail: %v", err)
	}
	if len(det.RecentMessages) != 2 || len(det.RecentMessages[0].Receipts) != 2 || len(det.RecentMessages[1].Receipts) != 1 || det.RecentMessages[1].Receipts[0].Status != "offline" {
		t.Fatalf("unexpected persisted message receipts in Detail: %+v", det.RecentMessages)
	}
	if len(det.Events) != 2 {
		t.Fatalf("expected exactly 2 exit events (bob left once + watcher disconnected), got %+v", det.Events)
	}
	if det.Events[0].Handle != "bob" || det.Events[0].Kind != "left" || det.Events[0].AfterSeq != 1 {
		t.Fatalf("unexpected first exit event: %+v", det.Events[0])
	}
	if det.Events[1].Handle != "watcher" || det.Events[1].Kind != "disconnected" || det.Events[1].AfterSeq != 1 {
		t.Fatalf("unexpected second exit event: %+v", det.Events[1])
	}
	for _, m := range det.Members {
		if m.Handle == "bob" && (m.LeftAt == nil || !m.LeftAt.Equal(bobLeftAt)) {
			t.Fatalf("duplicate Leave overwrote bob left_at: want %v got %v", bobLeftAt, m.LeftAt)
		}
		if m.Handle == "watcher" && (m.LeaveReason != "disconnected" || m.LeftAt == nil) {
			t.Fatalf("expected watcher disconnected metadata, got %+v", m)
		}
	}

	// Rejoining clears left_at and leave_reason while historical exit events stay intact.
	if _, err := svc.Join(ctx, room.JoinRequest{Room: "obs", Handle: "bob", SessionID: "s2b"}); err != nil {
		t.Fatalf("Rejoin bob: %v", err)
	}
	detRejoin, err := svc.Detail(ctx, room.DetailRequest{Room: "obs"})
	if err != nil {
		t.Fatalf("Detail after rejoin: %v", err)
	}
	for _, m := range detRejoin.Members {
		if m.Handle == "bob" && (m.LeftAt != nil || m.LeaveReason != "") {
			t.Fatalf("expected rejoin to clear bob left_at/leave_reason, got %+v", m)
		}
	}

	// Closing the room records room_closed event and preserves prior watcher disconnect metadata.
	if _, err := svc.Close(ctx, room.CloseRequest{Room: "obs"}); err != nil {
		t.Fatalf("Close: %v", err)
	}
	detClosed, err := svc.Detail(ctx, room.DetailRequest{Room: "obs"})
	if err != nil {
		t.Fatalf("Detail after close: %v", err)
	}
	if len(detClosed.Events) != 3 || detClosed.Events[2].Kind != "room_closed" || detClosed.Events[2].AfterSeq != 2 {
		t.Fatalf("expected room_closed event after seq 2, got %+v", detClosed.Events)
	}
	for _, m := range detClosed.Members {
		if m.Handle == "watcher" && m.LeaveReason != "disconnected" {
			t.Fatalf("CloseRoom overwrote prior disconnected reason on watcher: %+v", m)
		}
		if m.Handle == "bob" && m.LeaveReason != "room_closed" {
			t.Fatalf("expected active member bob to receive leave_reason=room_closed, got %+v", m)
		}
	}
}

func TestSQLiteLegacySchemaMigrationAndExpiredLeaseEnrichment(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "legacy.db")
	rawDB, err := sql.Open("sqlite3", dbPath)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	expiredAt := time.Now().UTC().Add(-20 * time.Minute).Truncate(time.Second)
	seenAt := expiredAt.Add(-15 * time.Minute)
	const legacySchema = `
CREATE TABLE rooms (
	name TEXT PRIMARY KEY,
	topic TEXT NOT NULL DEFAULT '',
	seq INTEGER NOT NULL DEFAULT 0,
	max_hops INTEGER NOT NULL DEFAULT 20,
	consecutive_wakes INTEGER NOT NULL DEFAULT 0,
	closed INTEGER NOT NULL DEFAULT 0,
	updated_at TEXT NOT NULL
);
CREATE TABLE members (
	room TEXT NOT NULL,
	handle TEXT NOT NULL,
	session_id TEXT NOT NULL DEFAULT '',
	harness TEXT NOT NULL DEFAULT '',
	driver TEXT NOT NULL DEFAULT '',
	external_session_id TEXT NOT NULL DEFAULT '',
	wake_policy TEXT NOT NULL DEFAULT 'manual',
	driver_meta_json TEXT NOT NULL DEFAULT '{}',
	cwd TEXT NOT NULL DEFAULT '',
	summary TEXT NOT NULL DEFAULT '',
	read_seq INTEGER NOT NULL DEFAULT 0,
	last_delivered_seq INTEGER NOT NULL DEFAULT 0,
	last_posted_seq INTEGER NOT NULL DEFAULT 0,
	last_seen_at TEXT NOT NULL,
	lease_expires_at TEXT NOT NULL,
	PRIMARY KEY (room, handle)
);
CREATE TABLE messages (
	room TEXT NOT NULL,
	seq INTEGER NOT NULL,
	sender_handle TEXT NOT NULL,
	sender_harness TEXT NOT NULL DEFAULT '',
	body TEXT NOT NULL,
	mentions_json TEXT NOT NULL DEFAULT '[]',
	refs_json TEXT NOT NULL DEFAULT '[]',
	wake INTEGER NOT NULL DEFAULT 1,
	created_at TEXT NOT NULL,
	PRIMARY KEY (room, seq)
);
CREATE TABLE room_state (
	room TEXT NOT NULL,
	key TEXT NOT NULL,
	value TEXT NOT NULL,
	version INTEGER NOT NULL DEFAULT 1,
	updated_by TEXT NOT NULL DEFAULT '',
	updated_at TEXT NOT NULL,
	PRIMARY KEY (room, key)
);
`
	if _, err := rawDB.Exec(legacySchema); err != nil {
		_ = rawDB.Close()
		t.Fatalf("create legacy schema: %v", err)
	}
	if _, err := rawDB.Exec(`INSERT INTO rooms VALUES ('old-room', 'legacy', 1, 20, 0, 0, ?)`, seenAt.Format(time.RFC3339Nano)); err != nil {
		_ = rawDB.Close()
		t.Fatalf("seed room: %v", err)
	}
	if _, err := rawDB.Exec(`INSERT INTO members VALUES ('old-room', 'codex', 's1', 'codex', '', '', 'manual', '{}', '', '', 1, 0, 1, ?, ?)`,
		seenAt.Format(time.RFC3339Nano), expiredAt.Format(time.RFC3339Nano)); err != nil {
		_ = rawDB.Close()
		t.Fatalf("seed member: %v", err)
	}
	if _, err := rawDB.Exec(`INSERT INTO messages VALUES ('old-room', 1, 'codex', 'codex', 'legacy msg', '[]', '[]', 1, ?)`,
		seenAt.Format(time.RFC3339Nano)); err != nil {
		_ = rawDB.Close()
		t.Fatalf("seed message: %v", err)
	}
	legacyVal := "旧黑板第一行\n第二行\n"
	// Deliberately use variable-length RFC3339Nano strings within the same second where naive text sort fails ('Z' > '.').
	tOldest := "2026-12-10T06:36:35Z"
	tMiddle := "2026-12-10T06:36:35.5Z"
	tNewest := "2026-12-10T06:36:35.51Z"
	for _, seed := range []struct {
		key, val, ts string
		ver          int
	}{
		{"legacy-oldest", "a", tOldest, 1},
		{"legacy-newest", legacyVal, tNewest, 2},
		{"legacy-middle", "b", tMiddle, 1},
	} {
		if _, err := rawDB.Exec(`INSERT INTO room_state VALUES ('old-room', ?, ?, ?, 'codex', ?)`,
			seed.key, seed.val, seed.ver, seed.ts); err != nil {
			_ = rawDB.Close()
			t.Fatalf("seed room_state %s: %v", seed.key, err)
		}
	}
	if err := rawDB.Close(); err != nil {
		t.Fatalf("close legacy db: %v", err)
	}

	st, err := sqlite.Open(t.Context(), dbPath)
	if err != nil {
		t.Fatalf("sqlite.Open on legacy db: %v", err)
	}
	defer func() { _ = st.Close() }()

	svc := room.NewService(t.Context(), st, nil)
	det, err := svc.Detail(t.Context(), room.DetailRequest{Room: "old-room"})
	if err != nil {
		t.Fatalf("Detail migrated room: %v", err)
	}
	if len(det.RecentMessages) != 1 || det.RecentMessages[0].Body != "legacy msg" || len(det.RecentMessages[0].Receipts) != 0 {
		t.Fatalf("unexpected migrated legacy messages: %+v", det.RecentMessages)
	}
	if len(det.Members) != 1 || det.Members[0].LeaveReason != "expired" || det.Members[0].LeftAt == nil || !det.Members[0].LeftAt.Equal(expiredAt) {
		t.Fatalf("expected expired lease enrichment on migrated member, got %+v", det.Members)
	}
	if det.StatePage != 1 || det.StateTotalPages != 1 || det.StateTotal != 3 || det.StateOlderCount != 0 || len(det.State) != 3 {
		t.Fatalf("unexpected migrated legacy state counts: page=%d/%d total=%d older=%d len=%d", det.StatePage, det.StateTotalPages, det.StateTotal, det.StateOlderCount, len(det.State))
	}
	// Backfilled updated_seq must follow true chronological time.Time order (not broken RFC3339Nano string order) and return newest first.
	if det.State[0].Key != "legacy-newest" || det.State[0].UpdatedSeq != 3 ||
		det.State[1].Key != "legacy-middle" || det.State[1].UpdatedSeq != 2 ||
		det.State[2].Key != "legacy-oldest" || det.State[2].UpdatedSeq != 1 {
		t.Fatalf("unexpected migrated legacy state order/seq: %+v", det.State)
	}
	if det.State[0].Summary != "" || det.State[0].SizeBytes != len(legacyVal) || det.State[0].Lines != 2 || det.State[0].Version != 2 {
		t.Fatalf("unexpected migrated legacy state meta: %+v", det.State[0])
	}
	fullLegacy, err := svc.GetStateEntry(t.Context(), "old-room", "legacy-newest")
	if err != nil || fullLegacy.Value != legacyVal || fullLegacy.Summary != "" || fullLegacy.SizeBytes != len(legacyVal) || fullLegacy.Lines != 2 || fullLegacy.UpdatedSeq != 3 {
		t.Fatalf("unexpected migrated legacy state entry: err=%v entry=%+v", err, fullLegacy)
	}
	// Subsequent write must advance rooms.state_seq past backfilled max (3 -> 4).
	nextSet, err := svc.State(t.Context(), room.StateRequest{Room: "old-room", Handle: "codex", Action: "set", Key: "after-mig", Value: "v"})
	if err != nil || nextSet.Meta == nil || nextSet.Meta.UpdatedSeq != 4 {
		t.Fatalf("expected post-migration set updated_seq=4, got err=%v resp=%+v", err, nextSet)
	}
}

func TestWaitExitDoesNotReviveLeftOrDisconnectedMemberAndSuppressedFilterAll(t *testing.T) {
	svc := newTestService(t)
	ctx := t.Context()

	if _, err := svc.Join(ctx, room.JoinRequest{Room: "race", Handle: "alice", SessionID: "s_alice", MaxHops: 1}); err != nil {
		t.Fatalf("Join alice: %v", err)
	}
	if _, err := svc.Join(ctx, room.JoinRequest{Room: "race", Handle: "bob", SessionID: "s_bob"}); err != nil {
		t.Fatalf("Join bob: %v", err)
	}
	if _, err := svc.Join(ctx, room.JoinRequest{Room: "race", Handle: "watcher", SessionID: "s_watch"}); err != nil {
		t.Fatalf("Join watcher: %v", err)
	}

	// 1. No-mention message tripping loop guard must still record suppressed_loop_guard for filter=all waiters.
	watchCtx, cancelWatch := context.WithCancel(ctx)
	watchDone := make(chan struct{})
	go func() {
		defer close(watchDone)
		_, _ = svc.Wait(watchCtx, room.WaitRequest{Room: "race", Handle: "watcher", Filter: "all", TimeoutSec: 10})
	}()
	time.Sleep(40 * time.Millisecond)

	if _, err := svc.Post(ctx, room.PostRequest{Room: "race", Handle: "alice", Body: "hop 1 without mention"}); err != nil {
		t.Fatalf("Post 1: %v", err)
	}
	<-watchDone

	// Re-enter wait on watcher for hop 2 which trips MaxHops=1 without @mentions.
	watchCtx2, cancelWatch2 := context.WithCancel(ctx)
	watchDone2 := make(chan struct{})
	go func() {
		defer close(watchDone2)
		_, _ = svc.Wait(watchCtx2, room.WaitRequest{Room: "race", Handle: "watcher", Filter: "all", TimeoutSec: 10})
	}()
	time.Sleep(40 * time.Millisecond)

	tripped, err := svc.Post(ctx, room.PostRequest{Room: "race", Handle: "alice", Body: "hop 2 trips loop guard"})
	if err != nil {
		t.Fatalf("Post 2: %v", err)
	}
	if len(tripped.Receipts) != 1 || tripped.Receipts[0].Handle != "watcher" || tripped.Receipts[0].Status != "suppressed_loop_guard" {
		t.Fatalf("expected suppressed_loop_guard for filter=all watcher, got %+v", tripped.Receipts)
	}

	// 2. DisconnectSession while watcher is blocked in Wait + canceled ctx must NOT revive watcher.
	if err := svc.DisconnectSession(ctx, "s_watch"); err != nil {
		t.Fatalf("DisconnectSession s_watch: %v", err)
	}
	cancelWatch2()
	<-watchDone2

	// 3. Explicit Leave while bob is blocked in Wait (which exits via timeout) must NOT revive bob.
	bobDone := make(chan struct{})
	go func() {
		defer close(bobDone)
		_, _ = svc.Wait(ctx, room.WaitRequest{Room: "race", Handle: "bob", Filter: "mentions", TimeoutSec: 1})
	}()
	time.Sleep(40 * time.Millisecond)
	if _, err := svc.Leave(ctx, room.LeaveRequest{Room: "race", Handle: "bob"}); err != nil {
		t.Fatalf("Leave bob: %v", err)
	}
	<-bobDone
	cancelWatch()

	det, err := svc.Detail(ctx, room.DetailRequest{Room: "race"})
	if err != nil {
		t.Fatalf("Detail: %v", err)
	}
	for _, m := range det.Members {
		if m.Handle == "watcher" && (m.Presence != room.PresenceOffline || m.LeaveReason != "disconnected" || m.LeftAt == nil) {
			t.Fatalf("Wait defer revived disconnected watcher: %+v", m)
		}
		if m.Handle == "bob" && (m.Presence != room.PresenceOffline || m.LeaveReason != "left" || m.LeftAt == nil) {
			t.Fatalf("Wait defer revived left bob: %+v", m)
		}
	}
}

func TestStrictWakePolicyAndMissingBlackboardKey(t *testing.T) {
	svc := newTestServiceWithDrivers(t, &fakeDriverRuntime{})
	ctx := t.Context()

	if _, err := svc.Join(ctx, room.JoinRequest{Room: "strict", Handle: "alice", WakePolicy: "autoo"}); !errors.Is(err, room.ErrInvalidArgument) {
		t.Fatalf("expected ErrInvalidArgument for typo wake_policy, got %v", err)
	}
	if _, err := svc.Join(ctx, room.JoinRequest{Room: "strict", Handle: "alice", WakePolicy: "auto"}); err != nil {
		t.Fatalf("Join with valid wake_policy=auto: %v", err)
	}

	// Missing state key returns Entry=nil without error while store uses ErrStateNotFound (zero nil,nil).
	missing, err := svc.State(ctx, room.StateRequest{Room: "strict", Action: "get", Key: "nonexistent"})
	if err != nil || missing.Entry != nil {
		t.Fatalf("expected missing key Entry=nil err=nil, got err=%v resp=%+v", err, missing)
	}

	// Invalid caller handle and invalid wake_policy on Summon must return ErrInvalidArgument with zero DB writes.
	if _, err := svc.Summon(ctx, room.SummonRequest{
		Room: "strict", Handle: "peer", CallerHandle: "bad caller!", Driver: "codex", Prompt: "hi",
	}); !errors.Is(err, room.ErrInvalidArgument) {
		t.Fatalf("expected ErrInvalidArgument for invalid CallerHandle, got %v", err)
	}
	if _, err := svc.Summon(ctx, room.SummonRequest{
		Room: "strict", Handle: "peer", Driver: "codex", Prompt: "hi", WakePolicy: "autoo",
	}); !errors.Is(err, room.ErrInvalidArgument) {
		t.Fatalf("expected ErrInvalidArgument for invalid WakePolicy, got %v", err)
	}
}

func TestCloseInactiveAndWaitPresence(t *testing.T) {
	svc := newTestService(t)
	ctx := t.Context()

	// Room "active": alice stays online.
	if _, err := svc.Join(ctx, room.JoinRequest{Room: "active", Handle: "alice", SessionID: "s1"}); err != nil {
		t.Fatalf("Join active: %v", err)
	}
	// Room "idle": bob joins and leaves -> 0 online members, still open.
	if _, err := svc.Join(ctx, room.JoinRequest{Room: "idle", Handle: "bob", SessionID: "s2"}); err != nil {
		t.Fatalf("Join idle: %v", err)
	}
	if _, err := svc.Leave(ctx, room.LeaveRequest{Room: "idle", Handle: "bob"}); err != nil {
		t.Fatalf("Leave idle: %v", err)
	}
	// Room "already-closed": closed beforehand -> must not be re-reported by CloseInactive.
	if _, err := svc.Join(ctx, room.JoinRequest{Room: "already-closed", Handle: "carol", SessionID: "s3"}); err != nil {
		t.Fatalf("Join already-closed: %v", err)
	}
	if _, err := svc.Close(ctx, room.CloseRequest{Room: "already-closed"}); err != nil {
		t.Fatalf("Close already-closed: %v", err)
	}

	// Who reports PresenceWaiting while Wait is blocked and returns to PresenceActive after cancel.
	waitCtx, cancelWait := context.WithCancel(ctx)
	waitDone := make(chan struct{})
	go func() {
		defer close(waitDone)
		_, _ = svc.Wait(waitCtx, room.WaitRequest{Room: "active", Handle: "alice", TimeoutSec: 5})
	}()
	deadline := time.Now().Add(1 * time.Second)
	sawWaiting := false
	for time.Now().Before(deadline) {
		who, werr := svc.Who(ctx, room.WhoRequest{Room: "active"})
		if werr == nil && len(who.Members) == 1 && who.Members[0].Presence == room.PresenceWaiting {
			sawWaiting = true
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancelWait()
	<-waitDone
	if !sawWaiting {
		t.Fatalf("expected Who to report PresenceWaiting while Wait is blocked")
	}

	res, err := svc.CloseInactive(ctx)
	if err != nil {
		t.Fatalf("CloseInactive: %v", err)
	}
	if len(res.Closed) != 1 || res.Closed[0] != "idle" {
		t.Fatalf("expected only [idle] closed, got %+v", res.Closed)
	}
	activeDet, err := svc.Detail(ctx, room.DetailRequest{Room: "active"})
	if err != nil || activeDet.Room.Closed {
		t.Fatalf("expected active room to remain open, err=%v closed=%v", err, activeDet.Room.Closed)
	}
	idleDet, err := svc.Detail(ctx, room.DetailRequest{Room: "idle"})
	if err != nil || !idleDet.Room.Closed {
		t.Fatalf("expected idle room to be closed, err=%v closed=%v", err, idleDet.Room.Closed)
	}
}

func TestBlackboardProgressiveDisclosureAndLinePagination(t *testing.T) {
	svc := newTestService(t)
	ctx := t.Context()

	cases := []struct {
		key       string
		summary   string
		value     string
		wantLines int
	}{
		{key: "empty", summary: "", value: "", wantLines: 0},
		{key: "single", summary: "单行摘要", value: "你好世界", wantLines: 1},
		{key: "lf", summary: "Unix 换行", value: "L1\nL2\nL3", wantLines: 3},
		{key: "lf-tail", summary: "尾换行", value: "第一行\n第二行\n第三行\n", wantLines: 3},
		{key: "crlf", summary: "Windows CRLF", value: "A\r\nB\r\nC\r\n", wantLines: 3},
		{key: "newlines", summary: "", value: "\n\n", wantLines: 2},
	}
	for _, tc := range cases {
		setResp, err := svc.State(ctx, room.StateRequest{
			Room: "bb", Handle: "alice", Action: "set", Key: tc.key, Summary: tc.summary, Value: tc.value,
		})
		if err != nil {
			t.Fatalf("set %s: %v", tc.key, err)
		}
		if setResp.Meta == nil || setResp.Entry != nil {
			t.Fatalf("set %s expected Meta only, got %+v", tc.key, setResp)
		}
		if setResp.Meta.SizeBytes != len(tc.value) || setResp.Meta.Lines != tc.wantLines || setResp.Meta.Summary != tc.summary {
			t.Fatalf("set %s metrics mismatch: got %+v want bytes=%d lines=%d", tc.key, setResp.Meta, len(tc.value), tc.wantLines)
		}
	}

	// Join, Detail, and default action="" ("list") must all return identical lightweight StateMeta metrics matching SetState and GetStateEntry.
	joinResp, err := svc.Join(ctx, room.JoinRequest{Room: "bb", Handle: "bob", SessionID: "s-bob"})
	if err != nil {
		t.Fatalf("Join: %v", err)
	}
	listResp, err := svc.State(ctx, room.StateRequest{Room: "bb"})
	if err != nil {
		t.Fatalf("State default list: %v", err)
	}
	detResp, err := svc.Detail(ctx, room.DetailRequest{Room: "bb"})
	if err != nil {
		t.Fatalf("Detail: %v", err)
	}
	if len(joinResp.State) != len(cases) || len(listResp.Entries) != len(cases) || len(detResp.State) != len(cases) {
		t.Fatalf("state index counts mismatch: join=%d list=%d detail=%d", len(joinResp.State), len(listResp.Entries), len(detResp.State))
	}
	metaByKey := make(map[string]room.StateMeta, len(listResp.Entries))
	for i, m := range listResp.Entries {
		metaByKey[m.Key] = m
		if joinResp.State[i] != m || detResp.State[i] != m {
			t.Fatalf("index mismatch across Join/List/Detail at %d: join=%+v list=%+v detail=%+v", i, joinResp.State[i], m, detResp.State[i])
		}
	}
	for _, tc := range cases {
		m := metaByKey[tc.key]
		if m.SizeBytes != len(tc.value) || m.Lines != tc.wantLines || m.Summary != tc.summary {
			t.Fatalf("SQL ListStateMeta mismatch for %s: got %+v want bytes=%d lines=%d", tc.key, m, len(tc.value), tc.wantLines)
		}
		full, err := svc.GetStateEntry(ctx, "bb", tc.key)
		if err != nil {
			t.Fatalf("GetStateEntry(%s): %v", tc.key, err)
		}
		if full.Value != tc.value || full.SizeBytes != len(tc.value) || full.Lines != tc.wantLines || full.Summary != tc.summary {
			t.Fatalf("GetStateEntry(%s) mismatch: got %+v", tc.key, full)
		}
	}

	// Paginated get across every multi-line test case must concatenate byte-for-byte into the exact original value.
	for _, tc := range cases {
		if tc.wantLines == 0 {
			got, err := svc.State(ctx, room.StateRequest{Room: "bb", Action: "get", Key: tc.key})
			if err != nil || got.Entry == nil || got.Entry.Value != "" || got.StartLine != 0 || got.EndLine != 0 || got.HasMore {
				t.Fatalf("get empty value unexpected: err=%v resp=%+v", err, got)
			}
			continue
		}
		var rebuilt strings.Builder
		start := 1
		for {
			page, err := svc.State(ctx, room.StateRequest{Room: "bb", Action: "get", Key: tc.key, StartLine: start, MaxLines: 2})
			if err != nil || page.Entry == nil {
				t.Fatalf("get page %s start=%d: err=%v resp=%+v", tc.key, start, err, page)
			}
			if page.Entry.SizeBytes != len(tc.value) || page.Entry.Lines != tc.wantLines {
				t.Fatalf("get page %s must keep total metrics, got %+v", tc.key, page.Entry)
			}
			rebuilt.WriteString(page.Entry.Value)
			if !page.HasMore {
				break
			}
			start = page.EndLine + 1
		}
		if rebuilt.String() != tc.value {
			t.Fatalf("paginated concat mismatch for %s: got %q want %q", tc.key, rebuilt.String(), tc.value)
		}
	}

	// Out-of-range start_line returns empty slice with HasMore=false while preserving full entry metrics.
	oob, err := svc.State(ctx, room.StateRequest{Room: "bb", Action: "get", Key: "lf", StartLine: 99})
	if err != nil || oob.Entry == nil || oob.Entry.Value != "" || oob.StartLine != 0 || oob.EndLine != 0 || oob.HasMore || oob.Entry.Lines != 3 {
		t.Fatalf("unexpected out-of-range get: err=%v resp=%+v", err, oob)
	}

	// Overwriting without summary clears previous summary cleanly (no stale summary drift).
	v1 := int64(1)
	cleared, err := svc.State(ctx, room.StateRequest{
		Room: "bb", Handle: "bob", Action: "set", Key: "single", Value: "updated", ExpectedVersion: &v1,
	})
	if err != nil || cleared.Meta == nil || cleared.Meta.Summary != "" || cleared.Meta.Version != 2 {
		t.Fatalf("expected summary cleared on overwrite without summary: err=%v resp=%+v", err, cleared)
	}

	// Handle normalization & validation on State(set): "@Alice" -> "alice"; reserved/invalid handles rejected.
	normSet, err := svc.State(ctx, room.StateRequest{
		Room: "bb", Handle: " @Alice ", Action: "set", Key: "norm-handle", Value: "ok",
	})
	if err != nil || normSet.Meta == nil || normSet.Meta.UpdatedBy != "alice" {
		t.Fatalf("expected normalized updated_by='alice', got err=%v resp=%+v", err, normSet)
	}

	// Unbounded default get on large entries (1100 lines returns full content without truncation), plus explicit start_line / max_lines slicing.
	const bigTotalLines = 1100
	var bigBuf strings.Builder
	for i := 1; i <= bigTotalLines; i++ {
		bigBuf.WriteString("line\n")
	}
	bigVal := bigBuf.String()
	bigSet, err := svc.State(ctx, room.StateRequest{
		Room: "bb", Handle: "alice", Action: "set", Key: "huge", Summary: "超大黑板读取测试", Value: bigVal,
	})
	if err != nil || bigSet.Meta == nil || bigSet.Meta.Lines != bigTotalLines || bigSet.Meta.SizeBytes != len(bigVal) {
		t.Fatalf("set huge failed: err=%v resp=%+v", err, bigSet)
	}
	fullPage, err := svc.State(ctx, room.StateRequest{Room: "bb", Action: "get", Key: "huge"})
	if err != nil || fullPage.Entry == nil || fullPage.StartLine != 1 || fullPage.EndLine != bigTotalLines || fullPage.HasMore || fullPage.Entry.Value != bigVal {
		t.Fatalf("expected full unbounded content when max_lines omitted, got err=%v start=%d end=%d hasMore=%v", err, fullPage.StartLine, fullPage.EndLine, fullPage.HasMore)
	}
	headPage, err := svc.State(ctx, room.StateRequest{Room: "bb", Action: "get", Key: "huge", StartLine: 1, MaxLines: 1050})
	if err != nil || headPage.Entry == nil || headPage.StartLine != 1 || headPage.EndLine != 1050 || !headPage.HasMore {
		t.Fatalf("expected explicit 1050-line slice without 1000-line cap, got err=%v start=%d end=%d hasMore=%v", err, headPage.StartLine, headPage.EndLine, headPage.HasMore)
	}
	tailPage, err := svc.State(ctx, room.StateRequest{Room: "bb", Action: "get", Key: "huge", StartLine: 1051})
	if err != nil || tailPage.Entry == nil || tailPage.StartLine != 1051 || tailPage.EndLine != bigTotalLines || tailPage.HasMore {
		t.Fatalf("expected unbounded tail from start_line=1051 to %d, got err=%v start=%d end=%d hasMore=%v", bigTotalLines, err, tailPage.StartLine, tailPage.EndLine, tailPage.HasMore)
	}
	if headPage.Entry.Value+tailPage.Entry.Value != bigVal {
		t.Fatalf("expected head slice + unbounded tail slice to equal original huge value byte-for-byte")
	}
	maxIntPage, err := svc.State(ctx, room.StateRequest{Room: "bb", Action: "get", Key: "huge", StartLine: 1, MaxLines: math.MaxInt})
	if err != nil || maxIntPage.Entry == nil || maxIntPage.StartLine != 1 || maxIntPage.EndLine != bigTotalLines || maxIntPage.HasMore || maxIntPage.Entry.Value != bigVal {
		t.Fatalf("expected math.MaxInt max_lines to return full content without overflow panic, got err=%v start=%d end=%d hasMore=%v", err, maxIntPage.StartLine, maxIntPage.EndLine, maxIntPage.HasMore)
	}

	// Strict boundary validation: no legacy fallback and no cross-action parameter pollution.
	zeroPage := 0
	negPage := -2
	posPage := 2
	invalidReqs := []room.StateRequest{
		{Room: "bb", Action: "unknown"},
		{Room: "bb", Handle: "all", Action: "set", Key: "lf", Value: "x"},
		{Room: "bb", Handle: "bad handle!", Action: "set", Key: "lf", Value: "x"},
		{Room: "bb", Action: "list", Key: "lf"},
		{Room: "bb", Action: "list", MaxLines: 10},
		{Room: "bb", Action: "list", Page: &zeroPage},
		{Room: "bb", Action: "list", Page: &negPage},
		{Room: "bb", Action: "get"},
		{Room: "bb", Action: "get", Key: "lf", Page: &posPage},
		{Room: "bb", Action: "get", Key: "lf", StartLine: -1},
		{Room: "bb", Action: "get", Key: "lf", MaxLines: -5},
		{Room: "bb", Action: "get", Key: "lf", Summary: "bad"},
		{Room: "bb", Action: "set", Key: ""},
		{Room: "bb", Action: "set", Key: "lf", Value: "x", StartLine: 1},
		{Room: "bb", Action: "set", Key: "lf", Value: "x", Page: &posPage},
		{Room: "bb", Action: "set", Key: "lf", Value: "x", Summary: strings.Repeat("a", room.MaxStateSummaryBytes+1)},
		{Room: "bb", Action: "delete"},
		{Room: "bb", Action: "delete", Key: "lf", Value: "x"},
		{Room: "bb", Action: "delete", Key: "lf", Page: &posPage},
	}
	for _, req := range invalidReqs {
		if _, err := svc.State(ctx, req); !errors.Is(err, room.ErrInvalidArgument) {
			t.Fatalf("expected ErrInvalidArgument for %+v, got %v", req, err)
		}
	}

	// GetStateEntry error mapping: empty key -> ErrInvalidArgument, missing key -> ErrStateNotFound.
	if _, err := svc.GetStateEntry(ctx, "bb", "  "); !errors.Is(err, room.ErrInvalidArgument) {
		t.Fatalf("expected ErrInvalidArgument for empty GetStateEntry key, got %v", err)
	}
	if _, err := svc.GetStateEntry(ctx, "bb", "missing"); !errors.Is(err, room.ErrStateNotFound) {
		t.Fatalf("expected ErrStateNotFound for missing GetStateEntry key, got %v", err)
	}
}

func TestBlackboardIndexPaginationRecent16AndOlder32(t *testing.T) {
	// Table-driven boundary verification for fixed 16 / 32 page math (including math.MaxInt overflow safety).
	for _, tc := range []struct {
		total     int
		wantPages int
	}{
		{0, 1},
		{1, 1},
		{16, 1},
		{17, 2},
		{48, 2},
		{49, 3},
		{64, 3},
		{65, 3},
		{80, 3},
		{81, 4},
		{math.MaxInt, 2 + (math.MaxInt-room.StateRecentPageSize-1)/room.StateOlderPageSize},
	} {
		if got := room.StateTotalPages(tc.total); got != tc.wantPages {
			t.Fatalf("StateTotalPages(%d) = %d, want %d", tc.total, got, tc.wantPages)
		}
	}
	for _, wc := range []struct {
		page       int
		wantLimit  int
		wantOffset int
	}{
		{1, 16, 0},
		{2, 32, 16},
		{3, 32, 48},
		{4, 32, 80},
	} {
		gotLimit, gotOffset := room.StatePageWindow(wc.page)
		if gotLimit != wc.wantLimit || gotOffset != wc.wantOffset {
			t.Fatalf("StatePageWindow(%d) = (%d,%d), want (%d,%d)", wc.page, gotLimit, gotOffset, wc.wantLimit, wc.wantOffset)
		}
	}

	svc := newTestService(t)
	ctx := t.Context()

	// Empty room still reports page 1/1 with zero counts.
	emptyJoin, err := svc.Join(ctx, room.JoinRequest{Room: "empty-bb", Handle: "alice", SessionID: "s-empty"})
	if err != nil {
		t.Fatalf("Join empty-bb: %v", err)
	}
	if emptyJoin.StatePage != 1 || emptyJoin.StateTotalPages != 1 || emptyJoin.StateTotal != 0 || emptyJoin.StateOlderCount != 0 || len(emptyJoin.State) != 0 {
		t.Fatalf("unexpected empty room state pagination: page=%d/%d total=%d older=%d len=%d",
			emptyJoin.StatePage, emptyJoin.StateTotalPages, emptyJoin.StateTotal, emptyJoin.StateOlderCount, len(emptyJoin.State))
	}

	const total = 64
	for i := 1; i <= total; i++ {
		key := fmt.Sprintf("k%02d", i)
		res, err := svc.State(ctx, room.StateRequest{
			Room: "paged", Handle: "alice", Action: "set", Key: key, Summary: fmt.Sprintf("summary-%02d", i), Value: key,
		})
		if err != nil || res.Meta == nil || res.Meta.UpdatedSeq != int64(i) {
			t.Fatalf("set %s failed: err=%v resp=%+v", key, err, res)
		}
	}

	// 1. Join, CLI Detail, and default list must all return fixed page 1/3 (16 most recent: k64..k49, older_count=48);
	//    ConsoleDetail (Web UI) must return ALL 64 lightweight indexes newest-first without pagination cutoff.
	joinResp, err := svc.Join(ctx, room.JoinRequest{Room: "paged", Handle: "bob", SessionID: "s-bob"})
	if err != nil {
		t.Fatalf("Join: %v", err)
	}
	detResp, err := svc.Detail(ctx, room.DetailRequest{Room: "paged"})
	if err != nil {
		t.Fatalf("Detail: %v", err)
	}
	consoleDet, err := svc.ConsoleDetail(ctx, room.ConsoleDetailRequest{Room: "paged"})
	if err != nil {
		t.Fatalf("ConsoleDetail: %v", err)
	}
	if len(consoleDet.State) != 64 || consoleDet.State[0].Key != "k64" || consoleDet.State[0].UpdatedSeq != 64 || consoleDet.State[63].Key != "k01" || consoleDet.State[63].UpdatedSeq != 1 {
		t.Fatalf("expected ConsoleDetail to return all 64 lightweight entries newest-first, got len=%d first=%+v last=%+v",
			len(consoleDet.State), consoleDet.State[0], consoleDet.State[len(consoleDet.State)-1])
	}
	listResp, err := svc.State(ctx, room.StateRequest{Room: "paged"})
	if err != nil {
		t.Fatalf("State default list: %v", err)
	}
	if joinResp.StatePage != 1 || joinResp.StateTotalPages != 3 || joinResp.StateTotal != 64 || joinResp.StateOlderCount != 48 || len(joinResp.State) != 16 {
		t.Fatalf("unexpected Join state pagination: page=%d/%d total=%d older=%d len=%d",
			joinResp.StatePage, joinResp.StateTotalPages, joinResp.StateTotal, joinResp.StateOlderCount, len(joinResp.State))
	}
	if detResp.StatePage != 1 || detResp.StateTotalPages != 3 || detResp.StateTotal != 64 || detResp.StateOlderCount != 48 || len(detResp.State) != 16 {
		t.Fatalf("unexpected Detail state pagination: page=%d/%d total=%d older=%d len=%d",
			detResp.StatePage, detResp.StateTotalPages, detResp.StateTotal, detResp.StateOlderCount, len(detResp.State))
	}
	zeroStatePage := 0
	if _, err := svc.Detail(ctx, room.DetailRequest{Room: "paged", StatePage: &zeroStatePage}); !errors.Is(err, room.ErrInvalidArgument) {
		t.Fatalf("expected ErrInvalidArgument for Detail state_page=0, got %v", err)
	}
	detPage2Num := 2
	detPage2, err := svc.Detail(ctx, room.DetailRequest{Room: "paged", StatePage: &detPage2Num})
	if err != nil || detPage2.StatePage != 2 || detPage2.StateTotalPages != 3 || detPage2.StateTotal != 64 || detPage2.StateOlderCount != 16 || len(detPage2.State) != 32 || detPage2.State[0].Key != "k48" || detPage2.State[31].Key != "k17" {
		t.Fatalf("unexpected Detail state_page=2: err=%v page=%d/%d total=%d older=%d len=%d",
			err, detPage2.StatePage, detPage2.StateTotalPages, detPage2.StateTotal, detPage2.StateOlderCount, len(detPage2.State))
	}
	if listResp.Page != 1 || listResp.TotalPages != 3 || listResp.TotalCount != 64 || listResp.OlderCount != 48 || len(listResp.Entries) != 16 {
		t.Fatalf("unexpected list state pagination: page=%d/%d total=%d older=%d len=%d",
			listResp.Page, listResp.TotalPages, listResp.TotalCount, listResp.OlderCount, len(listResp.Entries))
	}
	if listResp.Entries[0].Key != "k64" || listResp.Entries[0].UpdatedSeq != 64 || listResp.Entries[15].Key != "k49" || listResp.Entries[15].UpdatedSeq != 49 {
		t.Fatalf("unexpected page 1 boundaries: first=%+v last=%+v", listResp.Entries[0], listResp.Entries[15])
	}

	// 2. Direct jump to page 3/3 (fixed 32/page, offset 48): returns k16..k01, older_count=0 without walking page 2.
	p3 := 3
	page3, err := svc.State(ctx, room.StateRequest{Room: "paged", Action: "list", Page: &p3})
	if err != nil {
		t.Fatalf("page 3: %v", err)
	}
	if page3.Page != 3 || page3.TotalPages != 3 || page3.TotalCount != 64 || page3.OlderCount != 0 || len(page3.Entries) != 16 {
		t.Fatalf("unexpected page 3: page=%d/%d total=%d older=%d len=%d",
			page3.Page, page3.TotalPages, page3.TotalCount, page3.OlderCount, len(page3.Entries))
	}
	if page3.Entries[0].Key != "k16" || page3.Entries[15].Key != "k01" {
		t.Fatalf("unexpected page 3 boundaries: first=%+v last=%+v", page3.Entries[0], page3.Entries[15])
	}

	// 3. Page 2/3 (fixed 32/page, offset 16): returns k48..k17, older_count=16.
	p2 := 2
	page2, err := svc.State(ctx, room.StateRequest{Room: "paged", Action: "list", Page: &p2})
	if err != nil {
		t.Fatalf("page 2: %v", err)
	}
	if page2.Page != 2 || page2.TotalPages != 3 || page2.TotalCount != 64 || page2.OlderCount != 16 || len(page2.Entries) != 32 {
		t.Fatalf("unexpected page 2: page=%d/%d total=%d older=%d len=%d",
			page2.Page, page2.TotalPages, page2.TotalCount, page2.OlderCount, len(page2.Entries))
	}
	if page2.Entries[0].Key != "k48" || page2.Entries[31].Key != "k17" {
		t.Fatalf("unexpected page 2 boundaries: first=%+v last=%+v", page2.Entries[0], page2.Entries[31])
	}

	// 4. Out-of-range page (including math.MaxInt) returns empty entries cleanly without integer overflow.
	for _, oob := range []int{4, math.MaxInt} {
		p := oob
		emptyPage, err := svc.State(ctx, room.StateRequest{Room: "paged", Action: "list", Page: &p})
		if err != nil || len(emptyPage.Entries) != 0 || emptyPage.Page != oob || emptyPage.TotalPages != 3 || emptyPage.TotalCount != 64 || emptyPage.OlderCount != 0 {
			t.Fatalf("unexpected out-of-range page=%d: err=%v resp=%+v", oob, err, emptyPage)
		}
	}

	// 5. Updating an older key advances its updated_seq to 65 (moves to top of page 1); deleting it and adding a new key gets 66 (never reused).
	updated, err := svc.State(ctx, room.StateRequest{Room: "paged", Handle: "bob", Action: "set", Key: "k05", Value: "bumped"})
	if err != nil || updated.Meta == nil || updated.Meta.UpdatedSeq != 65 {
		t.Fatalf("expected updated k05 seq=65, got err=%v resp=%+v", err, updated)
	}
	if _, err := svc.State(ctx, room.StateRequest{Room: "paged", Action: "delete", Key: "k05"}); err != nil {
		t.Fatalf("delete k05: %v", err)
	}
	created, err := svc.State(ctx, room.StateRequest{Room: "paged", Handle: "bob", Action: "set", Key: "k65", Value: "new"})
	if err != nil || created.Meta == nil || created.Meta.UpdatedSeq != 66 {
		t.Fatalf("expected new k65 seq=66 (never reusing deleted 65), got err=%v resp=%+v", err, created)
	}
	afterTop, err := svc.State(ctx, room.StateRequest{Room: "paged", Action: "list"})
	if err != nil || len(afterTop.Entries) != 16 || afterTop.Entries[0].Key != "k65" || afterTop.TotalPages != 3 || afterTop.OlderCount != 48 {
		t.Fatalf("unexpected page 1 after bump+delete+create: err=%v resp=%+v", err, afterTop)
	}
}

func TestSQLiteConcurrentBackfillStateSeqIsAtomicAndMonotonic(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "concurrent-backfill.db")
	rawDB, err := sql.Open("sqlite3", dbPath)
	if err != nil {
		t.Fatalf("open raw db: %v", err)
	}
	// Create migrated column layout with 20 unsequenced legacy rows (updated_seq=0, state_seq=0)
	// to race multiple sqlite.Open callers directly through backfillStateSeq.
	const seedDDL = `
PRAGMA journal_mode = WAL;
CREATE TABLE rooms (
	name TEXT PRIMARY KEY,
	topic TEXT NOT NULL DEFAULT '',
	seq INTEGER NOT NULL DEFAULT 0,
	state_seq INTEGER NOT NULL DEFAULT 0,
	max_hops INTEGER NOT NULL DEFAULT 20,
	consecutive_wakes INTEGER NOT NULL DEFAULT 0,
	closed INTEGER NOT NULL DEFAULT 0,
	updated_at TEXT NOT NULL
);
CREATE TABLE members (
	room TEXT NOT NULL,
	handle TEXT NOT NULL,
	session_id TEXT NOT NULL DEFAULT '',
	harness TEXT NOT NULL DEFAULT '',
	driver TEXT NOT NULL DEFAULT '',
	external_session_id TEXT NOT NULL DEFAULT '',
	wake_policy TEXT NOT NULL DEFAULT 'manual',
	driver_meta_json TEXT NOT NULL DEFAULT '{}',
	cwd TEXT NOT NULL DEFAULT '',
	summary TEXT NOT NULL DEFAULT '',
	read_seq INTEGER NOT NULL DEFAULT 0,
	last_delivered_seq INTEGER NOT NULL DEFAULT 0,
	last_posted_seq INTEGER NOT NULL DEFAULT 0,
	last_seen_at TEXT NOT NULL,
	lease_expires_at TEXT NOT NULL,
	left_at TEXT NOT NULL DEFAULT '',
	leave_reason TEXT NOT NULL DEFAULT '',
	PRIMARY KEY (room, handle)
);
CREATE TABLE messages (
	room TEXT NOT NULL,
	seq INTEGER NOT NULL,
	sender_handle TEXT NOT NULL,
	sender_harness TEXT NOT NULL DEFAULT '',
	body TEXT NOT NULL,
	mentions_json TEXT NOT NULL DEFAULT '[]',
	refs_json TEXT NOT NULL DEFAULT '[]',
	receipts_json TEXT NOT NULL DEFAULT '[]',
	wake INTEGER NOT NULL DEFAULT 1,
	created_at TEXT NOT NULL,
	PRIMARY KEY (room, seq)
);
CREATE TABLE member_events (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	room TEXT NOT NULL,
	handle TEXT NOT NULL DEFAULT '',
	harness TEXT NOT NULL DEFAULT '',
	kind TEXT NOT NULL,
	after_seq INTEGER NOT NULL DEFAULT 0,
	created_at TEXT NOT NULL
);
CREATE TABLE room_state (
	room TEXT NOT NULL,
	key TEXT NOT NULL,
	summary TEXT NOT NULL DEFAULT '',
	value TEXT NOT NULL,
	version INTEGER NOT NULL DEFAULT 1,
	updated_seq INTEGER NOT NULL DEFAULT 0,
	updated_by TEXT NOT NULL DEFAULT '',
	updated_at TEXT NOT NULL,
	PRIMARY KEY (room, key)
);
`
	if _, err := rawDB.Exec(seedDDL); err != nil {
		_ = rawDB.Close()
		t.Fatalf("seed ddl: %v", err)
	}
	baseTime := time.Date(2026, 12, 10, 6, 0, 0, 0, time.UTC)
	if _, err := rawDB.Exec(`INSERT INTO rooms VALUES ('race-mig', 'topic', 0, 0, 20, 0, 0, ?)`, baseTime.Format(time.RFC3339Nano)); err != nil {
		_ = rawDB.Close()
		t.Fatalf("seed room: %v", err)
	}
	const legacyCount = 20
	for i := 1; i <= legacyCount; i++ {
		ts := baseTime.Add(time.Duration(i) * time.Second).Format(time.RFC3339Nano)
		if _, err := rawDB.Exec(`INSERT INTO room_state VALUES ('race-mig', ?, '', 'v', 1, 0, 'alice', ?)`,
			fmt.Sprintf("k%02d", i), ts); err != nil {
			_ = rawDB.Close()
			t.Fatalf("seed row %d: %v", i, err)
		}
	}
	if err := rawDB.Close(); err != nil {
		t.Fatalf("close seed db: %v", err)
	}

	const workers = 6
	start := make(chan struct{})
	errCh := make(chan error, workers)
	firstStoreCh := make(chan *sqlite.Store, 1)
	var (
		pickOnce sync.Once
		wg       sync.WaitGroup
	)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			st, oerr := sqlite.Open(t.Context(), dbPath)
			if oerr != nil {
				errCh <- oerr
				return
			}
			picked := false
			pickOnce.Do(func() {
				firstStoreCh <- st
				picked = true
			})
			if !picked {
				_ = st.Close()
			}
		}()
	}
	close(start)
	var firstStore *sqlite.Store
	select {
	case firstStore = <-firstStoreCh:
	case oerr := <-errCh:
		wg.Wait()
		t.Fatalf("concurrent sqlite.Open failed: %v", oerr)
	}
	defer func() { _ = firstStore.Close() }()

	// Perform a real live write right after the first opener completes, while sibling openers may still be racing.
	svc := room.NewService(t.Context(), firstStore, nil)
	liveRes, err := svc.State(t.Context(), room.StateRequest{
		Room: "race-mig", Handle: "alice", Action: "set", Key: "k21-live", Value: "fresh",
	})
	if err != nil {
		t.Fatalf("live SetState during concurrent startup: %v", err)
	}

	wg.Wait()
	close(errCh)
	for oerr := range errCh {
		t.Fatalf("concurrent sqlite.Open failed: %v", oerr)
	}

	// Open once more after all workers finish and verify monotonic ordering: k21-live MUST stay newest (seq=21),
	// and k01..k20 MUST remain strictly 1..20 (never overwritten past 21).
	verifyStore, err := sqlite.Open(t.Context(), dbPath)
	if err != nil {
		t.Fatalf("verify sqlite.Open: %v", err)
	}
	defer func() { _ = verifyStore.Close() }()

	verifySvc := room.NewService(t.Context(), verifyStore, nil)
	p1, err := verifySvc.State(t.Context(), room.StateRequest{Room: "race-mig", Action: "list"})
	if err != nil {
		t.Fatalf("verify State list page 1: %v", err)
	}
	p2Num := 2
	p2, err := verifySvc.State(t.Context(), room.StateRequest{Room: "race-mig", Action: "list", Page: &p2Num})
	if err != nil {
		t.Fatalf("verify State list page 2: %v", err)
	}
	allEntries := append(append([]room.StateMeta(nil), p1.Entries...), p2.Entries...)
	if p1.TotalCount != legacyCount+1 || p1.TotalPages != 2 || len(p1.Entries) != 16 || len(p2.Entries) != 5 || len(allEntries) != legacyCount+1 {
		t.Fatalf("unexpected paged verify totals: p1=%+v p2=%+v", p1, p2)
	}
	if liveRes.Meta == nil || liveRes.Meta.UpdatedSeq != 21 || allEntries[0].Key != "k21-live" || allEntries[0].UpdatedSeq != 21 {
		t.Fatalf("live write was overwritten or misordered: live=%+v top=%+v", liveRes.Meta, allEntries[0])
	}
	for idx := 1; idx <= legacyCount; idx++ {
		wantSeq := int64(legacyCount + 1 - idx)
		wantKey := fmt.Sprintf("k%02d", wantSeq)
		got := allEntries[idx]
		if got.Key != wantKey || got.UpdatedSeq != wantSeq {
			t.Fatalf("entry[%d] mismatch: want %s@%d, got %s@%d", idx, wantKey, wantSeq, got.Key, got.UpdatedSeq)
		}
	}
}
