package room_test

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"
	"time"

	_ "github.com/ncruces/go-sqlite3/driver"

	"github.com/phantom5099/AgentAgora/app/domain/room"
	"github.com/phantom5099/AgentAgora/app/domain/room/sqlite"
)

func newTestService(t *testing.T) *room.Service {
	t.Helper()
	st, err := sqlite.Open(t.Context(), ":memory:")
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
			if me, ok := ev.(room.MessageEvent); ok && me.Message.Seq == 1 {
				cp := me.Message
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
	if err := rawDB.Close(); err != nil {
		t.Fatalf("close legacy db: %v", err)
	}

	st, err := sqlite.Open(t.Context(), dbPath)
	if err != nil {
		t.Fatalf("sqlite.Open on legacy db: %v", err)
	}
	defer func() { _ = st.Close() }()

	svc := room.NewService(st)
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
	svc := newTestService(t)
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

	// Invalid caller handle on StageSummon must return ErrInvalidArgument instead of silently falling back to "summon".
	if _, _, err := svc.StageSummon(ctx, room.StageSummonParams{
		Room: "strict", Handle: "peer", CallerHandle: "bad caller!", Driver: "codex", HandoffBody: "@peer hi",
	}); !errors.Is(err, room.ErrInvalidArgument) {
		t.Fatalf("expected ErrInvalidArgument for invalid CallerHandle, got %v", err)
	}
}

func TestCloseInactiveAndInspectWakeMember(t *testing.T) {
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

	// InspectWakeMember returns consistent room + member + waiter snapshot in both idle and active-wait states.
	snap, err := svc.InspectWakeMember(ctx, "active", "alice")
	if err != nil || snap.Room.Name != "active" || snap.Member.Handle != "alice" || snap.Waiting || snap.Room.Closed {
		t.Fatalf("unexpected InspectWakeMember snapshot (not waiting): err=%v snap=%+v", err, snap)
	}
	waitCtx, cancelWait := context.WithCancel(ctx)
	waitDone := make(chan struct{})
	go func() {
		defer close(waitDone)
		_, _ = svc.Wait(waitCtx, room.WaitRequest{Room: "active", Handle: "alice", TimeoutSec: 5})
	}()
	deadline := time.Now().Add(1 * time.Second)
	sawWaiting := false
	for time.Now().Before(deadline) {
		ws, werr := svc.InspectWakeMember(ctx, "active", "alice")
		if werr == nil && ws.Waiting {
			sawWaiting = true
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancelWait()
	<-waitDone
	if !sawWaiting {
		t.Fatalf("expected InspectWakeMember to report Waiting=true while Wait is blocked")
	}

	res, err := svc.CloseInactive(ctx, room.CloseInactiveRequest{})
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
