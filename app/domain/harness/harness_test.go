package harness_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/phantom5099/AgentAgora/app/domain/harness"
)

type fakeRoomPort struct {
	mu            sync.Mutex
	stagedCount   int
	rollbackCount int
	boundSID      string
	boundDriver   string
	snap          harness.TargetCheckSnapshot
}

func (f *fakeRoomPort) CheckSummonTarget(_ context.Context, r, h string) (string, string, error) {
	return strings.ToLower(r), strings.ToLower(h), nil
}

func (f *fakeRoomPort) StageSummon(_ context.Context, in harness.StageInput) (harness.RollbackFunc, int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stagedCount++
	f.boundDriver = in.Driver
	if in.ExternalSessionID != "" {
		f.boundSID = in.ExternalSessionID
	}
	seq := int64(f.stagedCount)
	return func(context.Context) error {
		f.mu.Lock()
		f.rollbackCount++
		f.mu.Unlock()
		return nil
	}, seq, nil
}

func (f *fakeRoomPort) BindMemberDriver(_ context.Context, _, _, drv, sid, _ string, _ map[string]string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.boundDriver = drv
	if sid != "" {
		f.boundSID = sid
	}
	return nil
}

func (f *fakeRoomPort) InspectWakeTarget(_ context.Context, _, _ string) (harness.TargetCheckSnapshot, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.snap, nil
}

func (f *fakeRoomPort) counts() (staged, rollbacks int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.stagedCount, f.rollbackCount
}

func TestAliasResolutionAndZeroDBWritesOnPreflightFailure(t *testing.T) {
	t.Setenv("ANTIGRAVITY_LS_ADDRESS", "")
	t.Setenv("ANTIGRAVITY_CSRF_TOKEN", "")
	dir := t.TempDir()
	port := &fakeRoomPort{}
	svc := harness.NewService(t.Context(), dir, port)
	defer svc.Close()

	// 1. Unknown driver is classified as ErrInvalidArgument, returns inline available drivers, and stages nothing.
	_, err := svc.Summon(context.Background(), harness.SummonRequest{
		Room:   "test",
		Handle: "bot",
		Driver: "nonexistent-drv",
		Prompt: "hello",
	})
	if !errors.Is(err, harness.ErrInvalidArgument) || !strings.Contains(err.Error(), "available drivers:") {
		t.Fatalf("expected ErrInvalidArgument with inline available drivers, got %v", err)
	}
	if port.stagedCount != 0 {
		t.Fatalf("expected 0 staged records on unknown driver, got %d", port.stagedCount)
	}

	// 2. Alias "gemini" resolves to "antigravity-app", fails on missing env as ErrDriverUnavailable (NOT ErrInvalidArgument) with 0 DB writes.
	_, err = svc.Summon(context.Background(), harness.SummonRequest{
		Room:   "test",
		Handle: "gemini",
		Driver: "gemini",
		Prompt: "round 1",
	})
	if !errors.Is(err, harness.ErrDriverUnavailable) || errors.Is(err, harness.ErrInvalidArgument) || !strings.Contains(err.Error(), "antigravity-app") {
		t.Fatalf("expected ErrDriverUnavailable (not ErrInvalidArgument) for missing ambient env, got %v", err)
	}
	if port.stagedCount != 0 {
		t.Fatalf("expected 0 staged records on Phase A env failure, got %d", port.stagedCount)
	}

	// 3. Invalid wake_policy fails fast with ErrInvalidArgument BEFORE PrepareSpawn (even when driver env is missing) with 0 DB writes.
	_, err = svc.Summon(context.Background(), harness.SummonRequest{
		Room:       "test",
		Handle:     "gemini",
		Driver:     "gemini",
		Prompt:     "round 1",
		WakePolicy: "autoo",
	})
	if !errors.Is(err, harness.ErrInvalidArgument) || errors.Is(err, harness.ErrDriverUnavailable) {
		t.Fatalf("expected ErrInvalidArgument before PrepareSpawn on invalid wake_policy, got %v", err)
	}
	if port.stagedCount != 0 {
		t.Fatalf("expected 0 staged records on invalid wake_policy, got %d", port.stagedCount)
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
	t.Setenv("USERPROFILE", dir)
	t.Setenv("HOME", dir)
	driversJSON := `{"drivers":{"codingcode":{"default_base_url":"` + srv.URL + `","port_range":1}}}`
	if err := os.WriteFile(filepath.Join(dir, "drivers.json"), []byte(driversJSON), 0o644); err != nil {
		t.Fatalf("write drivers.json: %v", err)
	}

	port := &fakeRoomPort{}
	svc := harness.NewService(t.Context(), dir, port)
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
	staged, rollbacks := port.counts()
	if resp.ExternalSessionID != "sess_cc_99" || staged != 1 || rollbacks != 0 {
		t.Fatalf("unexpected summon outcome: %+v staged=%d rollbacks=%d", resp, staged, rollbacks)
	}
	if !sseCompleted.Load() {
		time.Sleep(80 * time.Millisecond)
		if !sseCompleted.Load() {
			t.Fatalf("expected background SSE stream drained to completion")
		}
	}

	// EvaluateWake must return uninitialized_session when external_session_id is empty instead of faking queued_active.
	uninit, ok := svc.EvaluateWake(harness.WakeEvalInput{
		Room: "r1", Handle: "cc", Driver: "codingcode", WakePolicy: "auto", Sender: "tester", Seq: 2,
	})
	if !ok || uninit.Status != "uninitialized_session" {
		t.Fatalf("expected uninitialized_session, got ok=%v %+v", ok, uninit)
	}
	// Manual driver with wake_policy="manual" (the default set by Summon) still returns manual_invite_required while offline.
	manualOffline, ok := svc.EvaluateWake(harness.WakeEvalInput{
		Room: "r1", Handle: "m", Driver: "manual", WakePolicy: "manual", HasLiveSession: false, Sender: "tester", Seq: 2,
	})
	if !ok || manualOffline.Status != "manual_invite_required" {
		t.Fatalf("expected manual_invite_required before join, got ok=%v %+v", ok, manualOffline)
	}
	// Once a manual peer connects via MCP (HasLiveSession=true, wake_policy="manual"), EvaluateWake yields to standard Presence.
	if _, handled := svc.EvaluateWake(harness.WakeEvalInput{
		Room: "r1", Handle: "m", Driver: "manual", WakePolicy: "manual", HasLiveSession: true, Sender: "tester", Seq: 3,
	}); handled {
		t.Fatalf("expected live manual session with wake_policy=manual to fall through to room presence")
	}
}

func TestAmbientEnvPersistsEvenWhenProcessAlreadyHasSameVars(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("ANTIGRAVITY_LS_ADDRESS", "localhost:65432")
	t.Setenv("ANTIGRAVITY_CSRF_TOKEN", "tok-test-123")

	// Simulate `agora env-sync`: CollectAmbientEnv + PersistAmbientEnv in the same process.
	if err := harness.PersistAmbientEnv(dir, harness.CollectAmbientEnv()); err != nil {
		t.Fatalf("PersistAmbientEnv: %v", err)
	}

	if _, err := os.Stat(filepath.Join(dir, "ambient_env.json")); err != nil {
		t.Fatalf("expected ambient_env.json written to disk: %v", err)
	}

	// Simulate another harness (e.g. Codex) without ANTIGRAVITY_* in os.Environ() reading the persisted file.
	t.Setenv("ANTIGRAVITY_LS_ADDRESS", "")
	t.Setenv("ANTIGRAVITY_CSRF_TOKEN", "")
	resp, err := harness.ProbeLocalDrivers(context.Background(), dir)
	if err != nil {
		t.Fatalf("ProbeLocalDrivers: %v", err)
	}
	found := false
	for _, st := range resp.Drivers {
		if st.Name == "antigravity-app" {
			found = true
			// Endpoint localhost:65432 is closed, so Note should mention stale/unreachable endpoint rather than "missing ambient env".
			if strings.Contains(st.Note, "missing ambient env") {
				t.Fatalf("expected persisted ambient_env.json loaded by ProbeLocalDrivers, got note=%q", st.Note)
			}
		}
	}
	if !found {
		t.Fatalf("antigravity-app status not found")
	}
}

func TestHelperOverlongStdout(t *testing.T) {
	marker := os.Getenv("AGORA_TEST_HELPER_MARKER")
	if marker == "" {
		return
	}
	_, _ = os.Stdout.WriteString("{\"session_id\":\"sess_overlong_1\"}\n")
	_, _ = os.Stdout.WriteString(strings.Repeat("x", 2_600_000) + "\n")
	_ = os.WriteFile(marker, []byte("ok"), 0o644)
	os.Exit(0)
}

func TestPhaseARegexPipeDrainAndPhaseCCancelRollback(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	dir := t.TempDir()
	markerFile := filepath.Join(dir, "child_done.marker")
	t.Setenv("AGORA_TEST_HELPER_MARKER", markerFile)

	slowCanceled := make(chan struct{}, 1)
	sseSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fl, _ := w.(http.Flusher)
		if fl != nil {
			fl.Flush()
		}
		<-r.Context().Done()
		select {
		case slowCanceled <- struct{}{}:
		default:
		}
	}))
	defer sseSrv.Close()

	cfg := map[string]any{
		"drivers": map[string]any{
			"badre": map[string]any{
				"mode":           "exec",
				"bin_candidates": []string{filepath.ToSlash(exe)},
				"spawn": map[string]any{
					"args":          []string{"-test.run=^TestHelperOverlongStdout$"},
					"extract_regex": "[unclosed",
				},
			},
			"overlong": map[string]any{
				"mode":           "exec",
				"bin_candidates": []string{filepath.ToSlash(exe)},
				"spawn": map[string]any{
					"args":         []string{"-test.run=^TestHelperOverlongStdout$"},
					"extract_json": "session_id",
				},
			},
			"slowsse": map[string]any{
				"mode": "http",
				"spawn": map[string]any{
					"method":       "POST",
					"url":          sseSrv.URL + "/slow",
					"drain_sse":    true,
					"extract_json": "sessionId",
				},
			},
		},
	}
	rawCfg, _ := json.Marshal(cfg)
	if err := os.WriteFile(filepath.Join(dir, "drivers.json"), rawCfg, 0o644); err != nil {
		t.Fatalf("write drivers.json: %v", err)
	}

	port := &fakeRoomPort{}
	svc := harness.NewService(t.Context(), dir, port)
	defer svc.Close()

	// 1. Invalid extract_regex fails in Phase A as ErrDriverConfig (not ErrInvalidArgument) with zero staged DB writes.
	if _, err := svc.Summon(t.Context(), harness.SummonRequest{
		Room: "r", Handle: "bad", Driver: "badre", Prompt: "hi",
	}); !errors.Is(err, harness.ErrDriverConfig) || errors.Is(err, harness.ErrInvalidArgument) {
		t.Fatalf("expected ErrDriverConfig for invalid extract_regex, got %v", err)
	}
	if port.stagedCount != 0 {
		t.Fatalf("expected 0 staged records on invalid extract_regex, got %d", port.stagedCount)
	}

	// 2. Overlong (>2.5MB) single stdout line drains cleanly without deadlocking io.Pipe or child exit.
	res, err := svc.Summon(t.Context(), harness.SummonRequest{
		Room: "r", Handle: "pipepeer", Driver: "overlong", Prompt: "hi",
	})
	if err != nil || res.ExternalSessionID != "sess_overlong_1" {
		t.Fatalf("Summon overlong failed: err=%v res=%+v", err, res)
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if _, statErr := os.Stat(markerFile); statErr == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if _, statErr := os.Stat(markerFile); statErr != nil {
		t.Fatalf("child process blocked writing >2MB line to io.Pipe: marker missing (%v)", statErr)
	}

	// 3. Canceling reqCtx inside Phase C synchronous window rolls back DB AND aborts background SSE turn immediately.
	cancelPort := &fakeRoomPort{}
	svcCancel := harness.NewService(t.Context(), dir, cancelPort)
	defer svcCancel.Close()

	shortCtx, cancelShort := context.WithTimeout(t.Context(), 60*time.Millisecond)
	defer cancelShort()
	if _, err := svcCancel.Summon(shortCtx, harness.SummonRequest{
		Room: "r", Handle: "slowpeer", Driver: "slowsse", Prompt: "hi",
	}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected context.DeadlineExceeded on Phase C timeout, got %v", err)
	}
	if staged, rollbacks := cancelPort.counts(); staged != 1 || rollbacks != 1 {
		t.Fatalf("expected stagedCount=1 and rollbackCount=1, got staged=%d rollbacks=%d", staged, rollbacks)
	}
	select {
	case <-slowCanceled:
	case <-time.After(1 * time.Second):
		t.Fatalf("expected background SSE turn aborted immediately when Phase C reqCtx canceled")
	}
}
