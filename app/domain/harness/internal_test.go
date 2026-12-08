package harness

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
)

type countingExec struct {
	calls atomic.Int32
	block chan struct{}
}

func (c *countingExec) wake(_ context.Context, _ wakeParams) error {
	c.calls.Add(1)
	if c.block != nil {
		<-c.block
	}
	return nil
}

type noopPort struct{}

func (noopPort) CheckSummonTarget(_ context.Context, r, h string) (string, string, error) {
	return strings.ToLower(r), strings.ToLower(h), nil
}

func (noopPort) StageSummon(_ context.Context, _ StageInput) (RollbackFunc, int64, error) {
	return func(context.Context) error { return nil }, 1, nil
}

func (noopPort) BindMemberDriver(_ context.Context, _, _, _, _, _ string, _ map[string]string) error {
	return nil
}

func (noopPort) InspectWakeTarget(_ context.Context, _, _ string) (TargetCheckSnapshot, error) {
	return TargetCheckSnapshot{}, nil
}

func TestWakerSingleFlightCoalescing(t *testing.T) {
	block := make(chan struct{})
	exec := &countingExec{block: block}
	seqRead := atomic.Int64{}
	w := newWaker(t.Context(), exec, func(_ context.Context, _, _ string) (TargetCheckSnapshot, error) {
		return TargetCheckSnapshot{
			Driver:            "codex",
			ExternalSessionID: "th_1",
			WakePolicy:        "auto",
			ReadSeq:           seqRead.Load(),
		}, nil
	})
	w.cooldown = 10 * time.Millisecond
	var changeCalls atomic.Int32
	w.setOnChange(func(rn string) {
		if rn == "r" {
			changeCalls.Add(1)
		}
	})
	defer w.close()

	if s1, ok := w.trigger("r", "bot", "alice", 1); !ok || s1 != "waking_l3" {
		t.Fatalf("expected waking_l3, got ok=%v %s", ok, s1)
	}
	if s2, ok := w.trigger("r", "bot", "alice", 2); !ok || s2 != "coalesced_l3" {
		t.Fatalf("expected coalesced_l3, got ok=%v %s", ok, s2)
	}
	if s3, ok := w.trigger("r", "bot", "alice", 3); !ok || s3 != "coalesced_l3" {
		t.Fatalf("expected coalesced_l3, got ok=%v %s", ok, s3)
	}

	active := w.activeWakes("r")
	if len(active) != 1 || active[0].Handle != "bot" || active[0].TargetSeq != 3 || !active[0].Coalesced {
		t.Fatalf("unexpected activeWakes snapshot while running: %+v", active)
	}
	if other := w.activeWakes("other"); len(other) != 0 {
		t.Fatalf("expected 0 activeWakes for other room, got %+v", other)
	}

	// Simulate target reading up to seq 3 during the first wake turn so coalesced follow-up is skipped cleanly.
	time.Sleep(25 * time.Millisecond)
	seqRead.Store(3)
	close(block)
	time.Sleep(40 * time.Millisecond)

	if got := exec.calls.Load(); got != 1 {
		t.Fatalf("expected exactly 1 wake call when coalesced messages were read during turn, got %d", got)
	}
	if postActive := w.activeWakes("r"); len(postActive) != 0 {
		t.Fatalf("expected activeWakes cleared after flight completes, got %+v", postActive)
	}
	if changeCalls.Load() < 2 {
		t.Fatalf("expected onChange notifications on start and completion, got %d", changeCalls.Load())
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

	regSSE := newRegistry(dir)
	regSSE.spawnTurnTimeout = 150 * time.Millisecond
	svcSSE := newServiceWithRegistry(t.Context(), regSSE, noopPort{})
	defer svcSSE.Close()

	sseRes, err := svcSSE.Summon(t.Context(), SummonRequest{
		Room: "r", Handle: "ssepeer", Driver: "hangsse", Prompt: "hi",
	})
	if err != nil || sseRes.ExternalSessionID != "sess_timeout_1" {
		t.Fatalf("Summon hangsse failed: err=%v res=%+v", err, sseRes)
	}
	select {
	case <-streamCanceled:
	case <-time.After(2 * time.Second):
		t.Fatalf("expected hung SSE stream canceled by spawnTurnTimeout")
	}
}

func TestRedactedSecretInvalidDriverModeAndCancelProbeAll(t *testing.T) {
	sec := newRedactedSecret("super-secret-csrf-token")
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
	reg := newRegistry(dir)
	if _, err := reg.probeAll(t.Context()); !errors.Is(err, ErrDriverConfig) {
		t.Fatalf("expected ErrDriverConfig for invalid driver mode, got %v", err)
	}

	// Canceled context must abort probeAll immediately rather than reporting fake driver availability.
	canceledCtx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := newRegistry(t.TempDir()).probeAll(canceledCtx); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled from probeAll, got %v", err)
	}

	// Closed waker must return ok=false rather than fake coalesced_l3.
	w := newWaker(t.Context(), &countingExec{}, nil)
	w.close()
	if st, ok := w.trigger("r", "bot", "alice", 1); ok || st != "" {
		t.Fatalf("expected closed waker trigger to return ok=false, got ok=%v status=%q", ok, st)
	}
}
