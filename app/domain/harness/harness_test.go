package harness_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/phantom5099/AgentAgora/app/domain/harness"
)

type fakeRoomPort struct {
	stagedCount   int
	rollbackCount int
	boundSID      string
	boundDriver   string
	snap          harness.TargetCheckSnapshot
}

func (f *fakeRoomPort) CheckSummonTarget(_ context.Context, r, h string) (string, string, error) {
	return strings.ToLower(r), strings.ToLower(h), nil
}

func (f *fakeRoomPort) StageSummon(_ context.Context, in harness.StageInput) (harness.StageToken, int64, error) {
	f.stagedCount++
	f.boundDriver = in.Driver
	if in.ExternalSessionID != "" {
		f.boundSID = in.ExternalSessionID
	}
	return f.stagedCount, int64(f.stagedCount), nil
}

func (f *fakeRoomPort) RollbackSummon(_ context.Context, _ harness.StageToken) error {
	f.rollbackCount++
	return nil
}

func (f *fakeRoomPort) BindMemberDriver(_ context.Context, _, _, drv, sid, _ string, _ map[string]string) error {
	f.boundDriver = drv
	if sid != "" {
		f.boundSID = sid
	}
	return nil
}

func (f *fakeRoomPort) InspectWakeTarget(_ context.Context, _, _ string) (harness.TargetCheckSnapshot, error) {
	return f.snap, nil
}

func TestAliasResolutionAndZeroDBWritesOnPreflightFailure(t *testing.T) {
	t.Setenv("ANTIGRAVITY_LS_ADDRESS", "")
	t.Setenv("ANTIGRAVITY_CSRF_TOKEN", "")
	dir := t.TempDir()
	reg := harness.NewRegistry(dir)
	port := &fakeRoomPort{}
	svc := harness.NewService(reg, port)
	defer svc.Close()

	// 1. Unknown driver returns inline available drivers and stages nothing.
	_, err := svc.Summon(context.Background(), harness.SummonRequest{
		Room:   "test",
		Handle: "bot",
		Driver: "nonexistent-drv",
		Prompt: "hello",
	})
	if err == nil || !strings.Contains(err.Error(), "available drivers:") {
		t.Fatalf("expected inline available drivers error, got %v", err)
	}
	if port.stagedCount != 0 {
		t.Fatalf("expected 0 staged records on unknown driver, got %d", port.stagedCount)
	}

	// 2. Alias "gemini" resolves to "antigravity-app", fails on missing env in Phase A with 0 DB writes.
	_, err = svc.Summon(context.Background(), harness.SummonRequest{
		Room:   "test",
		Handle: "gemini",
		Driver: "gemini",
		Prompt: "round 1",
	})
	if err == nil || !strings.Contains(err.Error(), "antigravity-app") {
		t.Fatalf("expected alias gemini -> antigravity-app preflight error, got %v", err)
	}
	if port.stagedCount != 0 {
		t.Fatalf("expected 0 staged records on Phase A env failure, got %d", port.stagedCount)
	}
}

func TestHTTPSpawnDrainSSEAndEvaluateWakeReceipts(t *testing.T) {
	var sseCompleted atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/models":
			_ = json.NewEncoder(w).Encode(map[string]any{"activeId": "test-model"})
		case r.Method == http.MethodPost && r.URL.Path == "/api/sessions":
			_ = json.NewEncoder(w).Encode(map[string]any{"sessionId": "sess_cc_99"})
		case r.Method == http.MethodPost && r.URL.Path == "/api/sessions/sess_cc_99/messages":
			w.Header().Set("Content-Type", "text/event-stream")
			fl, _ := w.(http.Flusher)
			_, _ = w.Write([]byte("data: {\"sessionId\":\"sess_cc_99\"}\n\n"))
			if fl != nil {
				fl.Flush()
			}
			time.Sleep(60 * time.Millisecond)
			sseCompleted.Store(true)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	dir := t.TempDir()
	driversJSON := `{"drivers":{"codingcode":{"default_base_url":"` + srv.URL + `","port_range":1}}}`
	if err := os.WriteFile(filepath.Join(dir, "drivers.json"), []byte(driversJSON), 0o644); err != nil {
		t.Fatalf("write drivers.json: %v", err)
	}

	reg := harness.NewRegistry(dir)
	port := &fakeRoomPort{}
	svc := harness.NewService(reg, port)
	defer svc.Close()

	resp, err := svc.Summon(context.Background(), harness.SummonRequest{
		Room:   "r1",
		Handle: "cc",
		Driver: "codingcode",
		Prompt: "check code",
	})
	if err != nil {
		t.Fatalf("Summon codingcode: %v", err)
	}
	if resp.ExternalSessionID != "sess_cc_99" || port.stagedCount != 1 || port.rollbackCount != 0 {
		t.Fatalf("unexpected summon outcome: %+v port=%+v", resp, port)
	}
	if !sseCompleted.Load() {
		time.Sleep(80 * time.Millisecond)
		if !sseCompleted.Load() {
			t.Fatalf("expected background SSE stream drained to completion")
		}
	}

	// EvaluateWake must return uninitialized_session when external_session_id is empty instead of faking queued_active.
	ctx := context.Background()
	uninit, ok := svc.EvaluateWake(ctx, harness.WakeEvalInput{
		Room: "r1", Handle: "cc", Driver: "codingcode", WakePolicy: "auto", Sender: "tester", Seq: 2,
	})
	if !ok || uninit.Status != "uninitialized_session" {
		t.Fatalf("expected uninitialized_session, got ok=%v %+v", ok, uninit)
	}
	// Manual driver with wake_policy="manual" (the default set by Summon) still returns manual_invite_required while offline.
	manualOffline, ok := svc.EvaluateWake(ctx, harness.WakeEvalInput{
		Room: "r1", Handle: "m", Driver: "manual", WakePolicy: "manual", HasLiveSession: false, Sender: "tester", Seq: 2,
	})
	if !ok || manualOffline.Status != "manual_invite_required" {
		t.Fatalf("expected manual_invite_required before join, got ok=%v %+v", ok, manualOffline)
	}
	// Once a manual peer connects via MCP (HasLiveSession=true, wake_policy="manual"), EvaluateWake yields to standard Presence.
	if _, handled := svc.EvaluateWake(ctx, harness.WakeEvalInput{
		Room: "r1", Handle: "m", Driver: "manual", WakePolicy: "manual", HasLiveSession: true, Sender: "tester", Seq: 3,
	}); handled {
		t.Fatalf("expected live manual session with wake_policy=manual to fall through to room presence")
	}
}

func TestAmbientEnvPersistsEvenWhenProcessAlreadyHasSameVars(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("ANTIGRAVITY_LS_ADDRESS", "localhost:65432")
	t.Setenv("ANTIGRAVITY_CSRF_TOKEN", "tok-test-123")

	// Simulate `agora env-sync`: CollectAmbientEnv + NewRegistry + UpdateAmbientEnv in the same process.
	reg := harness.NewRegistry(dir)
	reg.UpdateAmbientEnv(harness.CollectAmbientEnv())

	if _, err := os.Stat(filepath.Join(dir, "ambient_env.json")); err != nil {
		t.Fatalf("expected ambient_env.json written to disk: %v", err)
	}

	// Simulate another harness (e.g. Codex) without ANTIGRAVITY_* in os.Environ() reading the persisted file.
	t.Setenv("ANTIGRAVITY_LS_ADDRESS", "")
	t.Setenv("ANTIGRAVITY_CSRF_TOKEN", "")
	reg2 := harness.NewRegistry(dir)
	statuses, err := reg2.ProbeAll(context.Background())
	if err != nil {
		t.Fatalf("ProbeAll: %v", err)
	}
	found := false
	for _, st := range statuses {
		if st.Name == "antigravity-app" {
			found = true
			// Endpoint localhost:65432 is closed, so Note should mention stale/unreachable endpoint rather than "missing ambient env".
			if strings.Contains(st.Note, "missing ambient env") {
				t.Fatalf("expected persisted ambient_env.json loaded by reg2, got note=%q", st.Note)
			}
		}
	}
	if !found {
		t.Fatalf("antigravity-app status not found")
	}
}

type countingExec struct {
	calls atomic.Int32
	block chan struct{}
}

func (c *countingExec) Wake(_ context.Context, _ harness.WakeParams) error {
	c.calls.Add(1)
	if c.block != nil {
		<-c.block
	}
	return nil
}

func TestWakerSingleFlightCoalescing(t *testing.T) {
	block := make(chan struct{})
	exec := &countingExec{block: block}
	seqRead := atomic.Int64{}
	w := harness.NewWaker(exec, func(_ context.Context, _, _ string) (harness.TargetCheckSnapshot, error) {
		return harness.TargetCheckSnapshot{
			Driver:            "codex",
			ExternalSessionID: "th_1",
			WakePolicy:        "auto",
			ReadSeq:           seqRead.Load(),
		}, nil
	})
	w.Cooldown = 10 * time.Millisecond
	defer w.Close()

	ctx := context.Background()
	if s1 := w.Trigger(ctx, "r", "bot", "alice", 1); s1 != "waking_l3" {
		t.Fatalf("expected waking_l3, got %s", s1)
	}
	if s2 := w.Trigger(ctx, "r", "bot", "alice", 2); s2 != "coalesced_l3" {
		t.Fatalf("expected coalesced_l3, got %s", s2)
	}
	if s3 := w.Trigger(ctx, "r", "bot", "alice", 3); s3 != "coalesced_l3" {
		t.Fatalf("expected coalesced_l3, got %s", s3)
	}

	// Simulate target reading up to seq 3 during the first wake turn so coalesced follow-up is skipped cleanly.
	time.Sleep(25 * time.Millisecond)
	seqRead.Store(3)
	close(block)
	time.Sleep(40 * time.Millisecond)

	if got := exec.calls.Load(); got != 1 {
		t.Fatalf("expected exactly 1 wake call when coalesced messages were read during turn, got %d", got)
	}
}
