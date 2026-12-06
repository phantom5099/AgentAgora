package driver

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

func TestHTTPSpawnAndSSEDrainPreservesStreamUntilCompletion(t *testing.T) {
	var streamCompleted atomic.Bool
	var wakeReceived atomic.Bool

	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/models", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"activeId":"deepseek-chat"}`))
	})
	mux.HandleFunc("POST /api/sessions", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body["permissionMode"] != "bypass" || body["model"] != "deepseek-chat" {
			http.Error(w, "unexpected session create payload", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"sessionId":"cc-sess-9001"}`))
	})
	mux.HandleFunc("POST /api/sessions/cc-sess-9001/messages", func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body["model"] != "deepseek-chat" {
			http.Error(w, "missing preflight model", http.StatusBadRequest)
			return
		}
		// First call is Spawn (SSE), second call is Wake (202 JSON)
		if !streamCompleted.Load() {
			w.Header().Set("Content-Type", "text/event-stream")
			flusher := w.(http.Flusher)
			_, _ = fmt.Fprint(w, "data: {\"sessionId\":\"cc-sess-9001\",\"family\":\"transition\"}\n\n")
			flusher.Flush()

			select {
			case <-r.Context().Done():
				return
			case <-time.After(150 * time.Millisecond):
				_, _ = fmt.Fprint(w, "data: {\"sessionId\":\"cc-sess-9001\",\"done\":true}\n\n")
				flusher.Flush()
				streamCompleted.Store(true)
			}
			return
		}
		wakeReceived.Store(true)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte(`{"queued":true,"sessionId":"cc-sess-9001","turnId":2}`))
	})

	ts := httptest.NewServer(mux)
	defer ts.Close()

	dir := t.TempDir()
	reg := NewRegistry(dir)

	var callbackSID atomic.Value
	out, err := reg.Spawn(context.Background(), context.Background(), SpawnParams{
		Driver:  "codingcode",
		Room:    "test-room",
		Handle:  "cc-worker",
		CWD:     dir,
		BaseURL: ts.URL,
		Task:    "implement handler",
	}, func(sid string) {
		callbackSID.Store(sid)
	})
	if err != nil {
		t.Fatalf("Spawn failed: %v", err)
	}
	if out.Status != "spawned" || out.ExternalSessionID != "cc-sess-9001" {
		t.Fatalf("unexpected spawn outcome: %+v", out)
	}

	// Wait for background SSE drain to complete cleanly without aborting server context
	deadline := time.Now().Add(2 * time.Second)
	for !streamCompleted.Load() && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if !streamCompleted.Load() {
		t.Fatalf("SSE stream was aborted prematurely before server completed turn")
	}
	if callbackSID.Load() != "cc-sess-9001" {
		t.Fatalf("callbackSID not invoked: %v", callbackSID.Load())
	}

	// Test L3 Wake against the captured session ID
	if err := reg.Wake(context.Background(), WakeParams{
		Driver:            "codingcode",
		Room:              "test-room",
		Handle:            "cc-worker",
		ExternalSessionID: "cc-sess-9001",
		CWD:               dir,
		Sender:            "agy",
		Seq:               5,
		Meta:              map[string]string{"base_url": ts.URL},
	}); err != nil {
		t.Fatalf("Wake failed: %v", err)
	}
	if !wakeReceived.Load() {
		t.Fatalf("expected wake endpoint to be hit")
	}
}

func TestManualDriverReturnsInvitePrompt(t *testing.T) {
	reg := NewRegistry(t.TempDir())
	out, err := reg.Spawn(context.Background(), context.Background(), SpawnParams{
		Driver: "manual",
		Room:   "ui-room",
		Handle: "cursor-fe",
		CWD:    "/repo",
		Task:   "build button",
	}, nil)
	if err != nil {
		t.Fatalf("manual spawn err: %v", err)
	}
	if out.Status != "manual_invite_required" || out.InvitePrompt == "" {
		t.Fatalf("unexpected manual outcome: %+v", out)
	}
}

func TestCustomDriversJSONOverride(t *testing.T) {
	dir := t.TempDir()
	customJSON := `{
  "drivers": {
    "my-agent": {
      "mode": "manual",
      "description": "Custom team harness"
    }
  }
}`
	if err := os.WriteFile(filepath.Join(dir, "drivers.json"), []byte(customJSON), 0o644); err != nil {
		t.Fatal(err)
	}
	reg := NewRegistry(dir)
	sp, err := reg.GetSpec("my-agent")
	if err != nil || sp.Mode != ModeManual {
		t.Fatalf("expected custom driver, got sp=%+v err=%v", sp, err)
	}
}
