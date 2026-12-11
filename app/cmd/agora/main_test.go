package main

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

	"github.com/phantom5099/AgentAgora/app/domain/harness"
	"github.com/phantom5099/AgentAgora/app/domain/mobile"
	"github.com/phantom5099/AgentAgora/app/domain/room"
	"github.com/phantom5099/AgentAgora/app/domain/room/sqlite"
	"github.com/phantom5099/AgentAgora/app/edge/httpapi"
	"github.com/phantom5099/AgentAgora/app/platform/paths"
)

type countingBindStore struct {
	room.Store
	bindCalls atomic.Int32
}

func (c *countingBindStore) SetMemberDriverBinding(ctx context.Context, rn room.RoomName, h room.Handle, drv, extSessionID string, wakePolicy *room.WakePolicy, meta map[string]string) error {
	c.bindCalls.Add(1)
	return c.Store.SetMemberDriverBinding(ctx, rn, h, drv, extSessionID, wakePolicy, meta)
}

func TestDispatchServeLifecycleAndValidation(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("AGENTAGORA_MOBILE_LISTEN", "127.0.0.1:0")

	// 1. Validation errors reject invalid process flags before binding any port.
	if err := dispatch(t.Context(), []string{"serve", "--mobile-listen", "not-a-host-port", "--data-dir", dir}); !errors.Is(err, mobile.ErrInvalidInput) {
		t.Fatalf("expected mobile.ErrInvalidInput for invalid --mobile-listen, got %v", err)
	}
	if err := dispatch(t.Context(), []string{"serve", "--port", "70000", "--data-dir", dir}); err == nil {
		t.Fatalf("expected error for out-of-range serve --port")
	}
	if err := dispatch(t.Context(), []string{"mcp", "--port", "-1", "--data-dir", dir}); err == nil {
		t.Fatalf("expected error for negative mcp --port")
	}

	// 2. connectMCPClient delegates ambient env sync to httpapi.EnsureDaemon:
	//    normal sync succeeds, non-cancel sync failure continues, and real ctx cancellation propagates.
	var envSyncStatus atomic.Int32
	envSyncStatus.Store(http.StatusOK)
	var envSynced atomic.Bool
	syncCancelGate := make(chan struct{})
	stopHealthHandlers := make(chan struct{})
	healthSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/health":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ok":true}`))
		case "/api/v1/env/sync":
			switch envSyncStatus.Load() {
			case http.StatusInternalServerError:
				http.Error(w, "sync temporarily unavailable", http.StatusInternalServerError)
			case 499:
				close(syncCancelGate)
				select {
				case <-r.Context().Done():
				case <-stopHealthHandlers:
				}
			default:
				envSynced.Store(true)
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte(`{"ok":true}`))
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer healthSrv.Close()
	defer healthSrv.CloseClientConnections()
	defer close(stopHealthHandlers)

	t.Setenv("ANTIGRAVITY_LS_ADDRESS", "127.0.0.1:12345")
	mcpCli, err := connectMCPClient(t.Context(), []string{"--data-dir", dir, "--url", healthSrv.URL, "--port", "4500"})
	if err != nil || mcpCli.BaseURL() != healthSrv.URL || !envSynced.Load() {
		t.Fatalf("connectMCPClient failed: err=%v base=%v synced=%v", err, mcpCli, envSynced.Load())
	}

	// Non-cancel sync error must not block connectMCPClient from returning a usable client.
	envSyncStatus.Store(http.StatusInternalServerError)
	mcpCliWarn, err := connectMCPClient(t.Context(), []string{"--data-dir", dir, "--url", healthSrv.URL})
	if err != nil || mcpCliWarn.BaseURL() != healthSrv.URL {
		t.Fatalf("expected non-cancel sync failure to continue with usable client, got err=%v cli=%v", err, mcpCliWarn)
	}

	// Real ctx cancellation during env sync must propagate context.Canceled.
	envSyncStatus.Store(499)
	cancelCtx, cancelSync := context.WithCancel(t.Context())
	go func() {
		<-syncCancelGate
		cancelSync()
	}()
	if _, err := connectMCPClient(cancelCtx, []string{"--data-dir", dir, "--url", healthSrv.URL}); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected canceled ctx during env sync to return context.Canceled, got %v", err)
	}

	// 3. Real serve dispatch runs on isolated TempDir + ephemeral ports (never touching live daemon),
	//    picks up AGENTAGORA_MOBILE_LISTEN default, serves summon/detail/mobile auth, and shuts down cleanly.
	srvCtx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		done <- dispatch(srvCtx, []string{"serve", "--host", "127.0.0.1", "--port", "0", "--data-dir", dir})
	}()

	var cli *httpapi.Client
	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case serr := <-done:
			t.Fatalf("serve exited early: %v", serr)
		default:
		}
		if info, rerr := paths.ReadDaemonInfo(dir); rerr == nil && info.Port > 0 {
			if c, derr := httpapi.DiscoverClient(t.Context(), dir, info.BaseURL()); derr == nil {
				cli = c
				break
			}
		}
		time.Sleep(20 * time.Millisecond)
	}
	if cli == nil {
		cancel()
		t.Fatalf("serve did not become ready")
	}

	st, err := cli.Status(t.Context())
	if err != nil {
		cancel()
		t.Fatalf("Status: %v", err)
	}
	if st.MobileListen == "" || strings.HasSuffix(st.MobileListen, ":0") {
		cancel()
		t.Fatalf("expected resolved mobile listener from AGENTAGORA_MOBILE_LISTEN, got %q", st.MobileListen)
	}

	// Verify real room -> harness Summon wiring and Detail ActiveWakes over loopback HTTP.
	sumResp, err := cli.Summon(t.Context(), room.SummonRequest{
		Room: "e2e", Handle: "manual-peer", Driver: "manual", Prompt: "hello",
	})
	if err != nil || sumResp.Status != "manual_invite_required" {
		cancel()
		t.Fatalf("Summon manual via serve failed: err=%v resp=%+v", err, sumResp)
	}
	det, err := cli.Detail(t.Context(), room.DetailRequest{Room: "e2e"})
	if err != nil || det.ActiveWakes == nil {
		cancel()
		t.Fatalf("Detail via serve failed: err=%v resp=%+v", err, det)
	}

	// Verify dedicated mobile listener enforces auth.
	resp, err := http.Get("http://" + st.MobileListen + "/api/v1/auth/me")
	if err != nil {
		cancel()
		t.Fatalf("GET mobile /api/v1/auth/me: %v", err)
	}
	var me mobile.AuthMe
	if err := json.NewDecoder(resp.Body).Decode(&me); err != nil {
		_ = resp.Body.Close()
		cancel()
		t.Fatalf("decode mobile /api/v1/auth/me: %v", err)
	}
	_ = resp.Body.Close()
	if !me.MobileMode || me.Authenticated {
		cancel()
		t.Fatalf("unexpected mobile auth/me: %+v", me)
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("serve returned error on cancel: %v", err)
		}
	case <-time.After(4 * time.Second):
		t.Fatalf("serve did not shut down cleanly")
	}
}

func TestRealRoomAndHarnessSyncSummonBindsExactlyOnce(t *testing.T) {
	drvSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/spawn":
			_ = json.NewEncoder(w).Encode(map[string]any{"sessionId": "normal-session-42"})
		case "/fail":
			http.Error(w, "boom", http.StatusInternalServerError)
		default:
			http.NotFound(w, r)
		}
	}))
	defer drvSrv.Close()

	dir := t.TempDir()
	cfg := map[string]any{
		"drivers": map[string]any{
			"localhttp": map[string]any{
				"mode": "http",
				"spawn": map[string]any{
					"method":       "POST",
					"url":          drvSrv.URL + "/spawn",
					"extract_json": "sessionId",
				},
			},
			"failhttp": map[string]any{
				"mode": "http",
				"spawn": map[string]any{
					"method":       "POST",
					"url":          drvSrv.URL + "/fail",
					"extract_json": "sessionId",
				},
			},
		},
	}
	rawCfg, _ := json.Marshal(cfg)
	if err := os.WriteFile(filepath.Join(dir, "drivers.json"), rawCfg, 0o644); err != nil {
		t.Fatalf("write drivers.json: %v", err)
	}

	baseStore, err := sqlite.Open(t.Context(), ":memory:")
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	defer func() { _ = baseStore.Close() }()
	countingStore := &countingBindStore{Store: baseStore}

	harnessSvc := harness.NewService(t.Context(), dir)
	defer harnessSvc.Close()
	roomSvc := room.NewService(t.Context(), countingStore, harnessSvc)
	defer roomSvc.Shutdown()

	rn, _ := room.ParseRoomName("real-e2e")
	sub, cancelSub := roomSvc.SubscribeTail(rn)
	defer cancelSub()

	// 1. Normal synchronous HTTP summon returns spawned and invokes SetMemberDriverBinding exactly ONCE.
	resp, err := roomSvc.Summon(t.Context(), room.SummonRequest{
		Room: "real-e2e", Handle: "worker", Driver: "localhttp", Prompt: "run task",
	})
	if err != nil || resp.Status != "spawned" || resp.ExternalSessionID != "normal-session-42" {
		t.Fatalf("Summon localhttp failed: err=%v resp=%+v", err, resp)
	}
	// Give background goroutine time to settle and confirm zero duplicate bind or duplicate member sync.
	time.Sleep(50 * time.Millisecond)
	if got := countingStore.bindCalls.Load(); got != 1 {
		t.Fatalf("expected SetMemberDriverBinding called exactly 1 time, got %d", got)
	}
	memberSyncs := 0
	for {
		select {
		case ev := <-sub.Ch:
			if ev.Sync != nil && ev.Sync.Reason == "member" {
				memberSyncs++
			}
		default:
			goto doneDrain
		}
	}
doneDrain:
	// Exactly 2 member syncs total: 1 from stageSummon + 1 from single bindMemberDriver (NOT 3).
	if memberSyncs != 2 {
		t.Fatalf("expected exactly 2 member sync events (stage + 1 bind), got %d", memberSyncs)
	}

	// 2. Failing Phase C rolls back member & handoff cleanly with 0 additional SetMemberDriverBinding calls.
	if _, err := roomSvc.Summon(t.Context(), room.SummonRequest{
		Room: "real-e2e", Handle: "ghost", Driver: "failhttp", Prompt: "should fail",
	}); err == nil {
		t.Fatalf("expected error from failhttp summon")
	}
	time.Sleep(50 * time.Millisecond)
	if got := countingStore.bindCalls.Load(); got != 1 {
		t.Fatalf("expected no SetMemberDriverBinding after failed Phase C rollback, got total %d", got)
	}
	det, err := roomSvc.Detail(t.Context(), room.DetailRequest{Room: "real-e2e"})
	if err != nil {
		t.Fatalf("Detail: %v", err)
	}
	for _, m := range det.Members {
		if m.Handle == "ghost" {
			t.Fatalf("expected failed summon member ghost rolled back cleanly")
		}
	}
}

func TestRealRoomAndHarnessPreAssignedUUIDConfirmedEarlyAndLate(t *testing.T) {
	releaseLate := make(chan struct{})
	drvSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/pre-early":
			_ = json.NewEncoder(w).Encode(map[string]any{"sid": "confirmed-early-77"})
		case "/pre-late":
			w.Header().Set("Content-Type", "text/event-stream")
			fl, _ := w.(http.Flusher)
			if fl != nil {
				fl.Flush()
			}
			select {
			case <-releaseLate:
				_, _ = w.Write([]byte("data: {\"sid\":\"confirmed-late-88\"}\n\n"))
				if fl != nil {
					fl.Flush()
				}
			case <-r.Context().Done():
			}
		case "/pre-same":
			var body map[string]string
			_ = json.NewDecoder(r.Body).Decode(&body)
			_ = json.NewEncoder(w).Encode(map[string]any{"sid": body["uuid"]})
		default:
			http.NotFound(w, r)
		}
	}))
	defer drvSrv.Close()

	dir := t.TempDir()
	cfg := map[string]any{
		"drivers": map[string]any{
			"pre-early": map[string]any{
				"mode": "http",
				"spawn": map[string]any{
					"method":            "POST",
					"url":               drvSrv.URL + "/pre-early",
					"session_id_source": "generated_uuid",
					"extract_json":      "sid",
				},
			},
			"pre-late": map[string]any{
				"mode": "http",
				"spawn": map[string]any{
					"method":            "POST",
					"url":               drvSrv.URL + "/pre-late",
					"session_id_source": "generated_uuid",
					"drain_sse":         true,
					"extract_json":      "sid",
				},
			},
			"pre-same": map[string]any{
				"mode": "http",
				"spawn": map[string]any{
					"method":            "POST",
					"url":               drvSrv.URL + "/pre-same",
					"body_template":     `{"uuid":"{{.UUID}}"}`,
					"session_id_source": "generated_uuid",
					"extract_json":      "sid",
				},
			},
		},
	}
	rawCfg, _ := json.Marshal(cfg)
	if err := os.WriteFile(filepath.Join(dir, "drivers.json"), rawCfg, 0o644); err != nil {
		t.Fatalf("write drivers.json: %v", err)
	}

	baseStore, err := sqlite.Open(t.Context(), ":memory:")
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	defer func() { _ = baseStore.Close() }()
	countingStore := &countingBindStore{Store: baseStore}

	harnessSvc := harness.NewService(t.Context(), dir)
	defer harnessSvc.Close()
	roomSvc := room.NewService(t.Context(), countingStore, harnessSvc)
	defer roomSvc.Shutdown()

	whoSessionID := func(handle string) string {
		t.Helper()
		who, werr := roomSvc.Who(t.Context(), room.WhoRequest{Room: "pre-room", IncludeOffline: true})
		if werr != nil {
			t.Fatalf("Who: %v", werr)
		}
		for _, m := range who.Members {
			if m.Handle == handle {
				return m.ExternalSessionID
			}
		}
		t.Fatalf("member %q not found in Who", handle)
		return ""
	}

	// 1. Pre-assigned UUID overridden within sync window -> persisted exactly 1 time and visible in room_who.
	earlyResp, err := roomSvc.Summon(t.Context(), room.SummonRequest{
		Room: "pre-room", Handle: "early", Driver: "pre-early", Prompt: "early override",
	})
	if err != nil || earlyResp.Status != "spawned" || earlyResp.ExternalSessionID != "confirmed-early-77" {
		t.Fatalf("Summon pre-early failed: err=%v resp=%+v", err, earlyResp)
	}
	time.Sleep(40 * time.Millisecond)
	if got := countingStore.bindCalls.Load(); got != 1 {
		t.Fatalf("expected 1 bind call for early pre-assigned override, got %d", got)
	}
	if gotSID := whoSessionID("early"); gotSID != "confirmed-early-77" {
		t.Fatalf("expected room_who early external_session_id=confirmed-early-77, got %q", gotSID)
	}

	// 2. Pre-assigned UUID overridden AFTER 250ms sync window -> late callback persists exactly 1 time and updates room_who.
	lateResp, err := roomSvc.Summon(t.Context(), room.SummonRequest{
		Room: "pre-room", Handle: "late", Driver: "pre-late", Prompt: "late override",
	})
	if err != nil || lateResp.Status != "spawned" || lateResp.ExternalSessionID == "" || lateResp.ExternalSessionID == "confirmed-late-88" {
		t.Fatalf("Summon pre-late initial response unexpected: err=%v resp=%+v", err, lateResp)
	}
	if got := countingStore.bindCalls.Load(); got != 1 {
		t.Fatalf("expected 0 sync rebinds when pre-late initially returns pre-assigned UUID, got total %d", got)
	}
	close(releaseLate)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && whoSessionID("late") != "confirmed-late-88" {
		time.Sleep(15 * time.Millisecond)
	}
	if gotSID := whoSessionID("late"); gotSID != "confirmed-late-88" {
		t.Fatalf("expected room_who late external_session_id=confirmed-late-88 after late confirmation, got %q", gotSID)
	}
	if got := countingStore.bindCalls.Load(); got != 2 {
		t.Fatalf("expected exactly 1 late bind call for pre-late (total 2), got %d", got)
	}

	// 3. Pre-assigned UUID echoed unchanged -> 0 redundant SetMemberDriverBinding calls and room_who keeps UUID.
	sameResp, err := roomSvc.Summon(t.Context(), room.SummonRequest{
		Room: "pre-room", Handle: "same", Driver: "pre-same", Prompt: "same uuid",
	})
	if err != nil || sameResp.Status != "spawned" || sameResp.ExternalSessionID == "" {
		t.Fatalf("Summon pre-same failed: err=%v resp=%+v", err, sameResp)
	}
	time.Sleep(40 * time.Millisecond)
	if got := countingStore.bindCalls.Load(); got != 2 {
		t.Fatalf("expected 0 redundant rebinds when confirmed ID matches pre-assigned UUID (total 2), got %d", got)
	}
	if gotSID := whoSessionID("same"); gotSID != sameResp.ExternalSessionID {
		t.Fatalf("expected room_who same external_session_id=%q, got %q", sameResp.ExternalSessionID, gotSID)
	}
}
