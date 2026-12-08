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
	reg := harness.NewRegistry(dir)
	port := &fakeRoomPort{}
	svc := harness.NewService(t.Context(), reg, port)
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

	reg := harness.NewRegistry(dir)
	port := &fakeRoomPort{}
	svc := harness.NewService(t.Context(), reg, port)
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

	// Simulate `agora env-sync`: CollectAmbientEnv + NewRegistry + UpdateAmbientEnv in the same process.
	reg := harness.NewRegistry(dir)
	if err := reg.UpdateAmbientEnv(harness.CollectAmbientEnv()); err != nil {
		t.Fatalf("UpdateAmbientEnv: %v", err)
	}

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
	w := harness.NewWaker(t.Context(), exec, func(_ context.Context, _, _ string) (harness.TargetCheckSnapshot, error) {
		return harness.TargetCheckSnapshot{
			Driver:            "codex",
			ExternalSessionID: "th_1",
			WakePolicy:        "auto",
			ReadSeq:           seqRead.Load(),
		}, nil
	})
	w.Cooldown = 10 * time.Millisecond
	var changeCalls atomic.Int32
	w.SetOnChange(func(rn string) {
		if rn == "r" {
			changeCalls.Add(1)
		}
	})
	defer w.Close()

	if s1, ok := w.Trigger("r", "bot", "alice", 1); !ok || s1 != "waking_l3" {
		t.Fatalf("expected waking_l3, got ok=%v %s", ok, s1)
	}
	if s2, ok := w.Trigger("r", "bot", "alice", 2); !ok || s2 != "coalesced_l3" {
		t.Fatalf("expected coalesced_l3, got ok=%v %s", ok, s2)
	}
	if s3, ok := w.Trigger("r", "bot", "alice", 3); !ok || s3 != "coalesced_l3" {
		t.Fatalf("expected coalesced_l3, got ok=%v %s", ok, s3)
	}

	active := w.ActiveWakes("r")
	if len(active) != 1 || active[0].Handle != "bot" || active[0].TargetSeq != 3 || !active[0].Coalesced {
		t.Fatalf("unexpected ActiveWakes snapshot while running: %+v", active)
	}
	if other := w.ActiveWakes("other"); len(other) != 0 {
		t.Fatalf("expected 0 ActiveWakes for other room, got %+v", other)
	}

	// Simulate target reading up to seq 3 during the first wake turn so coalesced follow-up is skipped cleanly.
	time.Sleep(25 * time.Millisecond)
	seqRead.Store(3)
	close(block)
	time.Sleep(40 * time.Millisecond)

	if got := exec.calls.Load(); got != 1 {
		t.Fatalf("expected exactly 1 wake call when coalesced messages were read during turn, got %d", got)
	}
	if postActive := w.ActiveWakes("r"); len(postActive) != 0 {
		t.Fatalf("expected ActiveWakes cleared after flight completes, got %+v", postActive)
	}
	if changeCalls.Load() < 2 {
		t.Fatalf("expected onChange notifications on start and completion, got %d", changeCalls.Load())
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

func TestPhaseARegexPipeDrainAndSpawnTurnTimeout(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatalf("os.Executable: %v", err)
	}
	dir := t.TempDir()
	markerFile := filepath.Join(dir, "child_done.marker")
	t.Setenv("AGORA_TEST_HELPER_MARKER", markerFile)

	streamCanceled := make(chan struct{}, 1)
	slowCanceled := make(chan struct{}, 1)
	sseSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fl, _ := w.(http.Flusher)
		if r.URL.Path == "/slow" {
			if fl != nil {
				fl.Flush()
			}
			<-r.Context().Done()
			select {
			case slowCanceled <- struct{}{}:
			default:
			}
			return
		}
		_, _ = w.Write([]byte("data: {\"sessionId\":\"sess_timeout_1\"}\n\n"))
		if fl != nil {
			fl.Flush()
		}
		<-r.Context().Done()
		select {
		case streamCanceled <- struct{}{}:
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
			"hangsse": map[string]any{
				"mode": "http",
				"spawn": map[string]any{
					"method":       "POST",
					"url":          sseSrv.URL + "/stream",
					"drain_sse":    true,
					"extract_json": "sessionId",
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

	reg := harness.NewRegistry(dir)
	port := &fakeRoomPort{}
	svc := harness.NewService(t.Context(), reg, port)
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
	svcCancel := harness.NewService(t.Context(), harness.NewRegistry(dir), cancelPort)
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

	// 4. Hung SSE turn after successful handshake is bounded by SpawnTurnTimeout rather than leaking indefinitely.
	regSSE := harness.NewRegistry(dir)
	regSSE.SpawnTurnTimeout = 150 * time.Millisecond
	svcSSE := harness.NewService(t.Context(), regSSE, &fakeRoomPort{})
	defer svcSSE.Close()

	sseRes, err := svcSSE.Summon(t.Context(), harness.SummonRequest{
		Room: "r", Handle: "ssepeer", Driver: "hangsse", Prompt: "hi",
	})
	if err != nil || sseRes.ExternalSessionID != "sess_timeout_1" {
		t.Fatalf("Summon hangsse failed: err=%v res=%+v", err, sseRes)
	}
	select {
	case <-streamCanceled:
	case <-time.After(2 * time.Second):
		t.Fatalf("expected hung SSE stream canceled by SpawnTurnTimeout")
	}
}

func TestRedactedSecretInvalidDriverModeAndCancelProbeAll(t *testing.T) {
	sec := harness.NewRedactedSecret("super-secret-csrf-token")
	if sec.String() != "[REDACTED]" || sec.GoString() != "[REDACTED]" {
		t.Fatalf("expected [REDACTED] formatting, got %q / %q", sec.String(), sec.GoString())
	}
	rawJSON, err := json.Marshal(sec)
	if err != nil || string(rawJSON) != `"[REDACTED]"` {
		t.Fatalf("expected redacted JSON, got %s err=%v", string(rawJSON), err)
	}
	if sec.Reveal() != "super-secret-csrf-token" {
		t.Fatalf("expected Reveal() to return raw secret")
	}

	dir := t.TempDir()
	badCfg := `{"drivers":{"broken":{"mode":"bogus_mode"}}}`
	if err := os.WriteFile(filepath.Join(dir, "drivers.json"), []byte(badCfg), 0o644); err != nil {
		t.Fatalf("write drivers.json: %v", err)
	}
	reg := harness.NewRegistry(dir)
	if _, err := reg.ProbeAll(t.Context()); !errors.Is(err, harness.ErrDriverConfig) {
		t.Fatalf("expected ErrDriverConfig for invalid driver mode, got %v", err)
	}

	// Canceled context must abort ProbeAll immediately rather than reporting fake driver availability.
	canceledCtx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := harness.NewRegistry(t.TempDir()).ProbeAll(canceledCtx); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled from ProbeAll, got %v", err)
	}

	// Closed waker must return ok=false rather than fake coalesced_l3.
	w := harness.NewWaker(t.Context(), &countingExec{}, nil)
	w.Close()
	if st, ok := w.Trigger("r", "bot", "alice", 1); ok || st != "" {
		t.Fatalf("expected closed waker Trigger to return ok=false, got ok=%v status=%q", ok, st)
	}
}
