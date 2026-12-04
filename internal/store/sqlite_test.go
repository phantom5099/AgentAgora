package store

import (
	"context"
	"errors"
	"testing"

	"github.com/agentagora/agentagora/internal/model"
)

func openTestStore(t *testing.T) *Store {
	t.Helper()
	st, err := Open(t.TempDir() + "/test.db")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func TestStoreRoomLifecycleAndMentions(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)

	// Join creates room
	room, mem, err := st.JoinRoom(ctx, model.JoinRoomRequest{
		Room:      "#Auth-Refactor",
		Handle:    "@Agy",
		SessionID: "sess-1",
		Harness:   "antigravity",
		Topic:     "JWT migration",
		CWD:       `C:\repo\app`,
		Branch:    "feat/jwt",
	}, nil)
	if err != nil {
		t.Fatalf("join: %v", err)
	}
	if room.Name != "auth-refactor" || mem.Handle != "agy" {
		t.Fatalf("unexpected normalized names: room=%q handle=%q", room.Name, mem.Handle)
	}

	// Conflicting active handle from different session should fail without force
	_, _, err = st.JoinRoom(ctx, model.JoinRoomRequest{
		Room:      "auth-refactor",
		Handle:    "agy",
		SessionID: "sess-2",
		Harness:   "codex",
	}, nil)
	if !errors.Is(err, ErrHandleInUse) {
		t.Fatalf("expected ErrHandleInUse, got %v", err)
	}

	// Force takeover works
	_, mem2, err := st.JoinRoom(ctx, model.JoinRoomRequest{
		Room:      "auth-refactor",
		Handle:    "agy",
		SessionID: "sess-2",
		Harness:   "codex",
		Force:     true,
	}, nil)
	if err != nil || mem2.SessionID != "sess-2" {
		t.Fatalf("force takeover failed: err=%v sess=%q", err, mem2.SessionID)
	}

	// Mention parsing ignores email addresses and deduplicates
	mentions := ParseMentions("hi @Codex and @codex, email me at dev@example.com, cc @claude-be!", []string{"@agy"}, "agy")
	want := map[string]bool{"agy": true, "codex": true, "claude-be": true}
	if len(mentions) != len(want) {
		t.Fatalf("mentions=%v, want %v", mentions, want)
	}
	for _, m := range mentions {
		if !want[m] {
			t.Fatalf("unexpected mention %q in %v", m, mentions)
		}
	}
}

func TestStoreStateOptimisticLock(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)

	zero := int64(0)
	e1, err := st.SetState(ctx, "general", "plan", "step 1", "agy", &zero)
	if err != nil || e1.Version != 1 {
		t.Fatalf("initial set failed: err=%v entry=%+v", err, e1)
	}

	// Stale expected version should conflict
	_, err = st.SetState(ctx, "general", "plan", "step 2", "codex", &zero)
	if !errors.Is(err, ErrVersionConflict) {
		t.Fatalf("expected ErrVersionConflict, got %v", err)
	}

	// Matching version succeeds
	v1 := int64(1)
	e2, err := st.SetState(ctx, "general", "plan", "step 1 + 2", "codex", &v1)
	if err != nil || e2.Version != 2 || e2.UpdatedBy != "codex" {
		t.Fatalf("CAS update failed: err=%v entry=%+v", err, e2)
	}

	deleted, err := st.DeleteState(ctx, "general", "plan")
	if err != nil || !deleted {
		t.Fatalf("delete failed: err=%v deleted=%v", err, deleted)
	}
}

func TestStoreFileClaimsOverlap(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)

	_, conflicts, err := st.ClaimFiles(ctx, "backend", "codex", []string{`internal\auth\**`}, "refactor jwt", 600)
	if err != nil || len(conflicts) != 0 {
		t.Fatalf("first claim unexpected: err=%v conflicts=%v", err, conflicts)
	}

	_, conflicts, err = st.ClaimFiles(ctx, "backend", "claude", []string{"internal/auth/middleware.go"}, "fix login", 600)
	if err != nil {
		t.Fatalf("second claim err: %v", err)
	}
	if len(conflicts) != 1 || conflicts[0].ExistingClaim.Handle != "codex" {
		t.Fatalf("expected 1 conflict with codex, got %+v", conflicts)
	}

	released, err := st.ReleaseFiles(ctx, "backend", "codex", nil)
	if err != nil || released != 1 {
		t.Fatalf("release failed: err=%v released=%d", err, released)
	}
}

func TestStoreLoopGuard(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)

	_, _, err := st.JoinRoom(ctx, model.JoinRoomRequest{
		Room:    "pingpong",
		Handle:  "a",
		MaxHops: 2,
	}, nil)
	if err != nil {
		t.Fatalf("join: %v", err)
	}

	// 1st wake: allowed
	m1, r1, sup1, err := st.PostMessage(ctx, model.PostMessageRequest{Room: "pingpong", Handle: "a", Body: "@b 1"})
	if err != nil || sup1 || !m1.Wake || r1.LoopGuardPaused {
		t.Fatalf("msg 1 unexpected: sup=%v wake=%v paused=%v err=%v", sup1, m1.Wake, r1.LoopGuardPaused, err)
	}
	// 2nd wake: allowed (hits max_hops=2)
	m2, r2, sup2, err := st.PostMessage(ctx, model.PostMessageRequest{Room: "pingpong", Handle: "b", Body: "@a 2"})
	if err != nil || sup2 || !m2.Wake || r2.LoopGuardPaused {
		t.Fatalf("msg 2 unexpected: sup=%v wake=%v paused=%v err=%v", sup2, m2.Wake, r2.LoopGuardPaused, err)
	}
	// 3rd wake: suppressed & paused
	m3, r3, sup3, err := st.PostMessage(ctx, model.PostMessageRequest{Room: "pingpong", Handle: "a", Body: "@b 3"})
	if err != nil || !sup3 || m3.Wake || !r3.LoopGuardPaused {
		t.Fatalf("msg 3 should be suppressed: sup=%v wake=%v paused=%v err=%v", sup3, m3.Wake, r3.LoopGuardPaused, err)
	}

	// Resume clears loop guard
	resumed, err := st.ResumeRoom(ctx, "pingpong", 0)
	if err != nil || resumed.LoopGuardPaused || resumed.ConsecutiveWakes != 0 {
		t.Fatalf("resume failed: err=%v room=%+v", err, resumed)
	}
}
