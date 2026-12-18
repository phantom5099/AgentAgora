package harness

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/phantom5099/AgentAgora/app/domain/driver"
)

func TestCodexWakeOnlyRetriesTargetWriterConflict(t *testing.T) {
	// 用测试进程模拟 CLI 的两个输出通道，确保事件正文不能触发二次投递。
	if code := os.Getenv("AGORA_TEST_RESUME_STDERR"); code != "" {
		_, _ = os.Stdout.WriteString(os.Getenv("AGORA_TEST_RESUME_STDOUT"))
		_, _ = os.Stderr.WriteString(code)
		os.Exit(1)
	}
	const conflict = "Error: thread/resume: thread/resume failed: thread target already has an active writer (code -32600)\r\n"
	const missing = "Error: thread/resume: thread/resume failed: no rollout found for thread id target (code -32600)\n"
	svc := NewService(t.Context(), t.TempDir())
	defer svc.Close()
	wake := *builtinSpecs()["codex"].Wake
	wake.Args = []string{"-test.run=^TestCodexWakeOnlyRetriesTargetWriterConflict$"}
	for _, tc := range []struct {
		session, stdout, stderr string
		queue                   bool
	}{
		{"target", "", "warning\n" + conflict, true},
		{"other", "", conflict, false},
		{"target", "", missing, false},
		{"target", "", conflict + "unrelated failure\n", false},
		{"target", "{\"type\":\"turn.started\"}\n", conflict, false},
	} {
		t.Setenv("AGORA_TEST_RESUME_STDOUT", tc.stdout)
		t.Setenv("AGORA_TEST_RESUME_STDERR", tc.stderr)
		err := svc.runExecAction(t.Context(), os.Args[0], wake, templateData{SessionID: tc.session}, nil)
		if !errors.Is(err, ErrDriverUnavailable) || wake.fallbackWhen(tc.session, err) != tc.queue {
			t.Errorf("resume %+v: unexpected fallback decision, err=%v", tc, err)
		}
	}
}

func TestHungSSETurnBoundedBySpawnTurnTimeout(t *testing.T) {
	streamCanceled := make(chan struct{}, 1)
	sseSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fl, _ := w.(http.Flusher)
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

	dir := t.TempDir()
	cfg := map[string]any{
		"drivers": map[string]any{
			"hangsse": map[string]any{
				"mode": "http",
				"spawn": map[string]any{
					"method":       "POST",
					"url":          sseSrv.URL + "/stream",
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

	svcSSE := NewService(t.Context(), dir)
	svcSSE.spawnTurnTimeout = 150 * time.Millisecond
	defer svcSSE.Close()

	plan, err := svcSSE.PrepareSpawn(t.Context(), driver.SpawnInput{
		Driver: "hangsse", Room: "r", Handle: "ssepeer", Prompt: "hi",
	})
	if err != nil {
		t.Fatalf("PrepareSpawn hangsse: %v", err)
	}
	sid, err := plan.Start(t.Context(), nil)
	if err != nil || sid != "sess_timeout_1" {
		t.Fatalf("Start hangsse failed: err=%v sid=%q", err, sid)
	}
	select {
	case <-streamCanceled:
	case <-time.After(2 * time.Second):
		t.Fatalf("expected hung SSE stream canceled by spawnTurnTimeout")
	}
}

func TestStartPreparedSpawnSyncVsLateCallbackMutualExclusion(t *testing.T) {
	releaseLate := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/sync":
			_ = json.NewEncoder(w).Encode(map[string]any{"sessionId": "sync-sid-1"})
		case "/late":
			w.Header().Set("Content-Type", "text/event-stream")
			fl, _ := w.(http.Flusher)
			if fl != nil {
				fl.Flush()
			}
			select {
			case <-releaseLate:
				_, _ = w.Write([]byte("data: {\"sessionId\":\"late-sid-2\"}\n\n"))
				if fl != nil {
					fl.Flush()
				}
			case <-r.Context().Done():
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	dir := t.TempDir()
	cfg := map[string]any{
		"drivers": map[string]any{
			"syncdrv": map[string]any{
				"mode": "http",
				"spawn": map[string]any{
					"method":       "POST",
					"url":          srv.URL + "/sync",
					"extract_json": "sessionId",
				},
			},
			"latedrv": map[string]any{
				"mode": "http",
				"spawn": map[string]any{
					"method":       "POST",
					"url":          srv.URL + "/late",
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

	svc := NewService(t.Context(), dir)
	svc.spawnSyncWindow = 80 * time.Millisecond
	defer svc.Close()

	// 1. Sync capture returns session ID directly and invokes onLateSessionID 0 times.
	syncPlan, err := svc.PrepareSpawn(t.Context(), driver.SpawnInput{Driver: "syncdrv", Room: "r", Handle: "a", Prompt: "hi"})
	if err != nil {
		t.Fatalf("PrepareSpawn syncdrv: %v", err)
	}
	var syncLateCalls atomic.Int32
	syncSID, err := syncPlan.Start(t.Context(), func(_ context.Context, _ string) {
		syncLateCalls.Add(1)
	})
	if err != nil || syncSID != "sync-sid-1" {
		t.Fatalf("expected sync-sid-1, got err=%v sid=%q", err, syncSID)
	}
	time.Sleep(40 * time.Millisecond)
	if syncLateCalls.Load() != 0 {
		t.Fatalf("expected 0 late callbacks on sync capture, got %d", syncLateCalls.Load())
	}

	// 2. Post-window late emission returns empty sid synchronously, then fires onLateSessionID exactly once.
	latePlan, err := svc.PrepareSpawn(t.Context(), driver.SpawnInput{Driver: "latedrv", Room: "r", Handle: "b", Prompt: "hi"})
	if err != nil {
		t.Fatalf("PrepareSpawn latedrv: %v", err)
	}
	lateCh := make(chan string, 2)
	var lateCount atomic.Int32
	initialSID, err := latePlan.Start(t.Context(), func(_ context.Context, sid string) {
		lateCount.Add(1)
		lateCh <- sid
	})
	if err != nil || initialSID != "" {
		t.Fatalf("expected empty initial sid after sync window timeout, got err=%v sid=%q", err, initialSID)
	}
	close(releaseLate)
	select {
	case got := <-lateCh:
		if got != "late-sid-2" {
			t.Fatalf("expected late-sid-2, got %q", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for late session ID callback")
	}
	svc.Close()
	if lateCount.Load() != 1 {
		t.Fatalf("expected onLateSessionID invoked exactly once, got %d", lateCount.Load())
	}
}

func TestInvalidDriverModeAndCancelProbeAll(t *testing.T) {
	dir := t.TempDir()
	badCfg := `{"drivers":{"broken":{"mode":"bogus_mode"}}}`
	if err := os.WriteFile(filepath.Join(dir, "drivers.json"), []byte(badCfg), 0o644); err != nil {
		t.Fatalf("write drivers.json: %v", err)
	}
	svc := NewService(t.Context(), dir)
	defer svc.Close()
	if _, err := svc.probeAll(t.Context()); !errors.Is(err, ErrDriverConfig) {
		t.Fatalf("expected ErrDriverConfig for invalid driver mode, got %v", err)
	}

	// Canceled context must abort probeAll immediately rather than reporting fake driver availability.
	canceledCtx, cancel := context.WithCancel(t.Context())
	cancel()
	svcCancel := NewService(t.Context(), t.TempDir())
	defer svcCancel.Close()
	if _, err := svcCancel.probeAll(canceledCtx); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled from probeAll, got %v", err)
	}

	// Built-in antigravity-app BodyTemplate renders valid JSON via {{json ...}} with quotes & newlines.
	agSpec := builtinSpecs()["antigravity-app"]
	rendered, err := renderString(agSpec.Spawn.BodyTemplate, templateData{
		Room:   "demo",
		Handle: "gemini",
		Prompt: "line1\n\"quoted\"",
		Model:  "pro",
		Env:    map[string]string{"ANTIGRAVITY_PROJECT_ID": "proj\"1"},
	})
	if err != nil {
		t.Fatalf("render antigravity-app BodyTemplate: %v", err)
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(rendered), &payload); err != nil {
		t.Fatalf("rendered antigravity-app body is invalid JSON: %v (%s)", err, rendered)
	}
	if payload["projectId"] != `proj"1` || payload["model"] != "pro" {
		t.Fatalf("unexpected rendered antigravity-app payload: %+v", payload)
	}
}

func TestHTTPBaseURLParsingAndErrorClassification(t *testing.T) {
	// 1. Default port derivation for http/https (including IPv6) and trailing slash stripping.
	cases := []struct {
		raw      string
		wantBase string
		wantDial string
	}{
		{"http://127.0.0.1/", "http://127.0.0.1", "127.0.0.1:80"},
		{"https://agent.local", "https://agent.local", "agent.local:443"},
		{"http://[::1]/api/", "http://[::1]/api", "[::1]:80"},
		{"http://127.0.0.1:8080/", "http://127.0.0.1:8080", "127.0.0.1:8080"},
	}
	for _, tc := range cases {
		base, dial, err := parseHTTPBaseURL(tc.raw)
		if err != nil || base != tc.wantBase || dial != tc.wantDial {
			t.Fatalf("parseHTTPBaseURL(%q) = (%q, %q, %v), want (%q, %q, nil)", tc.raw, base, dial, err, tc.wantBase, tc.wantDial)
		}
	}

	// 2. Invalid default_base_url in drivers.json is classified as ErrDriverConfig (not ErrInvalidArgument).
	for _, bad := range []string{"ftp://127.0.0.1:21", "127.0.0.1:8080", "://bad", "http://127.0.0.1:99999"} {
		dir := t.TempDir()
		cfg := map[string]any{
			"drivers": map[string]any{
				"badhttp": map[string]any{
					"mode":             "http",
					"default_base_url": bad,
					"spawn":            map[string]any{"url": "{{.BaseURL}}/spawn"},
				},
			},
		}
		rawCfg, _ := json.Marshal(cfg)
		if err := os.WriteFile(filepath.Join(dir, "drivers.json"), rawCfg, 0o644); err != nil {
			t.Fatalf("write drivers.json: %v", err)
		}
		svc := NewService(t.Context(), dir)
		if _, err := svc.probeAll(t.Context()); !errors.Is(err, ErrDriverConfig) || errors.Is(err, ErrInvalidArgument) {
			svc.Close()
			t.Fatalf("expected ErrDriverConfig from probeAll for default_base_url=%q, got %v", bad, err)
		}
		_, err := svc.PrepareSpawn(t.Context(), driver.SpawnInput{Driver: "badhttp", Room: "r", Handle: "h", Prompt: "hi"})
		svc.Close()
		if !errors.Is(err, ErrDriverConfig) || errors.Is(err, ErrInvalidArgument) {
			t.Fatalf("expected ErrDriverConfig from PrepareSpawn for default_base_url=%q, got %v", bad, err)
		}
	}

	// 3. Invalid explicit base_url on valid HTTP driver is classified as ErrInvalidArgument (not ErrDriverConfig).
	dir := t.TempDir()
	cfg := map[string]any{
		"drivers": map[string]any{
			"goodhttp": map[string]any{
				"mode":  "http",
				"spawn": map[string]any{"url": "{{.BaseURL}}/spawn"},
				"wake":  map[string]any{"url": "{{.BaseURL}}/wake"},
			},
		},
	}
	rawCfg, _ := json.Marshal(cfg)
	if err := os.WriteFile(filepath.Join(dir, "drivers.json"), rawCfg, 0o644); err != nil {
		t.Fatalf("write drivers.json: %v", err)
	}
	svc := NewService(t.Context(), dir)
	defer svc.Close()
	for _, bad := range []string{"ftp://127.0.0.1:21", "127.0.0.1:8080", "http:///missing-host"} {
		_, err := svc.PrepareSpawn(t.Context(), driver.SpawnInput{Driver: "goodhttp", Room: "r", Handle: "h", Prompt: "hi", BaseURL: bad})
		if !errors.Is(err, ErrInvalidArgument) || errors.Is(err, ErrDriverConfig) {
			t.Fatalf("expected ErrInvalidArgument from PrepareSpawn for explicit base_url=%q, got %v", bad, err)
		}
		err = svc.Wake(t.Context(), driver.WakeInput{Driver: "goodhttp", SessionID: "s1", Room: "r", Handle: "h", Prompt: "hi", BaseURL: bad})
		if !errors.Is(err, ErrInvalidArgument) || errors.Is(err, ErrDriverConfig) {
			t.Fatalf("expected ErrInvalidArgument from Wake for explicit base_url=%q, got %v", bad, err)
		}
	}
}
