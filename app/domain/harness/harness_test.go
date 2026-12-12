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
	"sync/atomic"
	"testing"
	"time"

	"github.com/phantom5099/AgentAgora/app/domain/driver"
	"github.com/phantom5099/AgentAgora/app/domain/harness"
)

func TestInspectAndPrepareSpawnErrorClassification(t *testing.T) {
	t.Setenv("ANTIGRAVITY_LS_ADDRESS", "")
	t.Setenv("ANTIGRAVITY_CSRF_TOKEN", "")
	dir := t.TempDir()
	svc := harness.NewService(t.Context(), dir)
	defer svc.Close()

	// 1. Unknown driver is classified as ErrInvalidArgument with inline available drivers.
	if _, err := svc.Inspect("nonexistent-drv"); !errors.Is(err, harness.ErrInvalidArgument) || !strings.Contains(err.Error(), "available drivers:") {
		t.Fatalf("expected ErrInvalidArgument with inline available drivers, got %v", err)
	}

	// 2. Alias "gemini" resolves to "antigravity-app" with programmatic spawn + wake capabilities.
	caps, err := svc.Inspect("gemini")
	if err != nil || caps.Canonical != "antigravity-app" || !caps.SupportsSpawn || !caps.SupportsWake {
		t.Fatalf("unexpected Inspect(gemini): %+v err=%v", caps, err)
	}
	// Manual driver resolves to a SpawnPlan with nil Start in a single PrepareSpawn call.
	manPlan, err := svc.PrepareSpawn(t.Context(), driver.SpawnInput{Driver: "manual", Room: "test", Handle: "m"})
	if err != nil {
		t.Fatalf("PrepareSpawn(manual): %v", err)
	}
	if manPlan.Start != nil || manPlan.Canonical != "manual" || manPlan.SupportsWake {
		t.Fatalf("expected manual SpawnPlan with nil Start, got %+v", manPlan)
	}

	// 3. Missing ambient env fails in PrepareSpawn as ErrDriverUnavailable (NOT ErrInvalidArgument).
	_, err = svc.PrepareSpawn(t.Context(), driver.SpawnInput{
		Driver: "gemini", Room: "test", Handle: "gemini", Prompt: "round 1",
	})
	if !errors.Is(err, harness.ErrDriverUnavailable) || errors.Is(err, harness.ErrInvalidArgument) || !strings.Contains(err.Error(), "antigravity-app") {
		t.Fatalf("expected ErrDriverUnavailable (not ErrInvalidArgument) for missing ambient env, got %v", err)
	}
}

func TestHTTPSpawnDrainSSEAndWake(t *testing.T) {
	var sseCompleted atomic.Bool
	var wakeReceived atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/spawn":
			w.Header().Set("Content-Type", "text/event-stream")
			fl, _ := w.(http.Flusher)
			_, _ = w.Write([]byte("data: {\"sessionId\":\"sess_http_99\"}\n\n"))
			if fl != nil {
				fl.Flush()
			}
			time.Sleep(60 * time.Millisecond)
			sseCompleted.Store(true)
		case r.Method == http.MethodPost && r.URL.Path == "/api/sessions/sess_http_99/messages":
			w.Header().Set("Content-Type", "text/event-stream")
			fl, _ := w.(http.Flusher)
			_, _ = w.Write([]byte("data: {\"ok\":true}\n\n"))
			if fl != nil {
				fl.Flush()
			}
			wakeReceived.Store(true)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	dir := t.TempDir()
	cfg := map[string]any{
		"drivers": map[string]any{
			"localhttp": map[string]any{
				"mode":             "http",
				"default_base_url": srv.URL,
				"spawn": map[string]any{
					"method":        "POST",
					"url":           "{{.BaseURL}}/api/spawn",
					"drain_sse":     true,
					"extract_regex": `"sessionId"\s*:\s*"([^"]+)"`,
				},
				"wake": map[string]any{
					"method":    "POST",
					"url":       "{{.BaseURL}}/api/sessions/{{.SessionID}}/messages",
					"drain_sse": true,
				},
			},
		},
	}
	rawCfg, _ := json.Marshal(cfg)
	if err := os.WriteFile(filepath.Join(dir, "drivers.json"), rawCfg, 0o644); err != nil {
		t.Fatalf("write drivers.json: %v", err)
	}

	svc := harness.NewService(t.Context(), dir)
	defer svc.Close()

	plan, err := svc.PrepareSpawn(t.Context(), driver.SpawnInput{
		Driver: "localhttp", Room: "r1", Handle: "peer", Prompt: "check code",
	})
	if err != nil {
		t.Fatalf("PrepareSpawn localhttp: %v", err)
	}
	if plan.Start == nil || plan.ResolvedBaseURL != srv.URL {
		t.Fatalf("unexpected SpawnPlan: %+v", plan)
	}

	var lateCalls atomic.Int32
	sid, err := plan.Start(t.Context(), func(_ context.Context, _ string) {
		lateCalls.Add(1)
	})
	if err != nil || sid != "sess_http_99" {
		t.Fatalf("Start localhttp failed: err=%v sid=%q", err, sid)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && !sseCompleted.Load() {
		time.Sleep(15 * time.Millisecond)
	}
	if !sseCompleted.Load() {
		t.Fatalf("expected background SSE stream drained to completion")
	}
	if lateCalls.Load() != 0 {
		t.Fatalf("expected 0 late callbacks for sync session ID, got %d", lateCalls.Load())
	}

	if err := svc.Wake(t.Context(), driver.WakeInput{
		Driver: "localhttp", SessionID: sid, Room: "r1", Handle: "peer", Prompt: "wake prompt", BaseURL: plan.ResolvedBaseURL,
	}); err != nil {
		t.Fatalf("Wake localhttp: %v", err)
	}
	if !wakeReceived.Load() {
		t.Fatalf("expected Wake to post to /api/sessions/%s/messages", sid)
	}
}

func TestAmbientEnvPersistsEvenWhenProcessAlreadyHasSameVars(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("ANTIGRAVITY_LS_ADDRESS", "localhost:65432")
	t.Setenv("ANTIGRAVITY_CSRF_TOKEN", "tok-test-123")

	if err := harness.PersistAmbientEnv(dir, harness.CollectAmbientEnv()); err != nil {
		t.Fatalf("PersistAmbientEnv: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "ambient_env.json")); err != nil {
		t.Fatalf("expected ambient_env.json written to disk: %v", err)
	}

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

func TestPreflightRegexPipeDrainAndCancelAbortsBackgroundTurn(t *testing.T) {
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

	svc := harness.NewService(t.Context(), dir)
	defer svc.Close()

	// 1. Invalid extract_regex fails in PrepareSpawn as ErrDriverConfig.
	if _, err := svc.PrepareSpawn(t.Context(), driver.SpawnInput{
		Driver: "badre", Room: "r", Handle: "bad", Prompt: "hi",
	}); !errors.Is(err, harness.ErrDriverConfig) || errors.Is(err, harness.ErrInvalidArgument) {
		t.Fatalf("expected ErrDriverConfig for invalid extract_regex, got %v", err)
	}

	// 2. Overlong (>2.5MB) single stdout line drains cleanly and sync capture does NOT invoke late callback.
	overPlan, err := svc.PrepareSpawn(t.Context(), driver.SpawnInput{
		Driver: "overlong", Room: "r", Handle: "pipepeer", Prompt: "hi",
	})
	if err != nil {
		t.Fatalf("PrepareSpawn overlong: %v", err)
	}
	var overLateCalls atomic.Int32
	sid, err := overPlan.Start(t.Context(), func(_ context.Context, _ string) {
		overLateCalls.Add(1)
	})
	if err != nil || sid != "sess_overlong_1" {
		t.Fatalf("Start overlong failed: err=%v sid=%q", err, sid)
	}
	if overLateCalls.Load() != 0 {
		t.Fatalf("expected 0 late callbacks when session ID returned synchronously, got %d", overLateCalls.Load())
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

	// 3. Canceling reqCtx inside synchronous window aborts background SSE turn immediately and never fires late callback.
	svcCancel := harness.NewService(t.Context(), dir)
	defer svcCancel.Close()
	slowPlan, err := svcCancel.PrepareSpawn(t.Context(), driver.SpawnInput{
		Driver: "slowsse", Room: "r", Handle: "slowpeer", Prompt: "hi",
	})
	if err != nil {
		t.Fatalf("PrepareSpawn slowsse: %v", err)
	}
	var cancelLateCalls atomic.Int32
	shortCtx, cancelShort := context.WithTimeout(t.Context(), 60*time.Millisecond)
	defer cancelShort()
	if _, err := slowPlan.Start(shortCtx, func(_ context.Context, _ string) {
		cancelLateCalls.Add(1)
	}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected context.DeadlineExceeded on Phase C timeout, got %v", err)
	}
	select {
	case <-slowCanceled:
	case <-time.After(1 * time.Second):
		t.Fatalf("expected background SSE turn aborted immediately when Phase C reqCtx canceled")
	}
	if cancelLateCalls.Load() != 0 {
		t.Fatalf("expected 0 late callbacks after canceled Phase C, got %d", cancelLateCalls.Load())
	}
}
