package room_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/phantom5099/AgentAgora/app/domain/room"
	"github.com/phantom5099/AgentAgora/app/domain/room/sqlite"
)

func newTestService(t *testing.T) *room.Service {
	t.Helper()
	st, err := sqlite.Open(":memory:")
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return room.NewService(st)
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

func TestSummonStageDoesNotFakeActiveAndRollsBackCleanly(t *testing.T) {
	svc := newTestService(t)
	ctx := context.Background()

	if _, err := svc.Join(ctx, room.JoinRequest{Room: "test-summon", Handle: "tester", SessionID: "s_tester"}); err != nil {
		t.Fatalf("Join tester: %v", err)
	}

	staging, msg, err := svc.StageSummon(ctx, room.StageSummonParams{
		Room:         "test-summon",
		Handle:       "gemini",
		CallerHandle: "tester",
		Driver:       "antigravity-app",
		WakePolicy:   "auto",
		HandoffBody:  "@gemini round 1 task",
	})
	if err != nil {
		t.Fatalf("StageSummon: %v", err)
	}
	if msg.Seq != 1 {
		t.Fatalf("expected handoff seq=1, got %d", msg.Seq)
	}

	who, err := svc.Who(ctx, room.WhoRequest{Room: "test-summon", IncludeOffline: true})
	if err != nil {
		t.Fatalf("Who: %v", err)
	}
	for _, m := range who.Members {
		if m.Handle == "gemini" && m.Presence != room.PresenceOffline {
			t.Fatalf("staged un-connected member must be offline, got %s", m.Presence)
		}
	}

	if err := svc.RollbackSummon(ctx, staging); err != nil {
		t.Fatalf("RollbackSummon: %v", err)
	}

	detail, err := svc.Detail(ctx, room.DetailRequest{Room: "test-summon"})
	if err != nil {
		t.Fatalf("Detail: %v", err)
	}
	if detail.Room.Seq != 0 || len(detail.RecentMessages) != 0 {
		t.Fatalf("expected orphan handoff rolled back, got seq=%d msgs=%d", detail.Room.Seq, len(detail.RecentMessages))
	}
	for _, m := range detail.Members {
		if m.Handle == "gemini" {
			t.Fatalf("expected pre-registered ghost member removed on rollback")
		}
		if m.Handle == "tester" && (m.ReadSeq != 0 || m.LastPostedSeq != 0) {
			t.Fatalf("expected caller cursors restored to 0 on rollback, got read=%d posted=%d", m.ReadSeq, m.LastPostedSeq)
		}
	}

	// Verify tester still receives the next seq=1 message after rollback, and re-summon rollback on prior offline member works.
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
	resummonStage, _, err := svc.StageSummon(ctx, room.StageSummonParams{
		Room: "test-summon", Handle: "peer", CallerHandle: "@Tester",
		Driver: "codex", WakePolicy: "auto", HandoffBody: "@peer retry",
	})
	if err != nil {
		t.Fatalf("StageSummon prior member: %v", err)
	}
	if err := svc.RollbackSummon(ctx, resummonStage); err != nil {
		t.Fatalf("RollbackSummon prior member: %v", err)
	}
	detail2, _ := svc.Detail(ctx, room.DetailRequest{Room: "test-summon"})
	if detail2.Room.Seq != 1 || len(detail2.RecentMessages) != 1 {
		t.Fatalf("expected failed re-summon on offline prior member to roll back handoff cleanly, got seq=%d msgs=%d",
			detail2.Room.Seq, len(detail2.RecentMessages))
	}
}

func TestBlackboardOptimisticLock(t *testing.T) {
	svc := newTestService(t)
	ctx := context.Background()

	v0 := int64(0)
	st1, err := svc.State(ctx, room.StateRequest{
		Room: "ops", Handle: "a", Action: "set", Key: "plan", Value: "v1", ExpectedVersion: &v0,
	})
	if err != nil || st1.Entry == nil || st1.Entry.Version != 1 {
		t.Fatalf("set v1 failed: %v %+v", err, st1)
	}
	if _, err := svc.State(ctx, room.StateRequest{
		Room: "ops", Handle: "b", Action: "set", Key: "plan", Value: "conflict", ExpectedVersion: &v0,
	}); !errors.Is(err, room.ErrVersionConflict) {
		t.Fatalf("expected ErrVersionConflict, got %v", err)
	}
}

func TestLoopGuardDerivedPauseAndResume(t *testing.T) {
	svc := newTestService(t)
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
	if _, _, err := svc.CheckSummonTarget(ctx, "guard", "c"); err == nil {
		t.Fatalf("expected CheckSummonTarget rejected while loop guard is paused")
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
