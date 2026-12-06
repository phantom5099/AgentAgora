package httpapi_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/phantom5099/AgentAgora/app/domain/harness"
	"github.com/phantom5099/AgentAgora/app/domain/room"
	"github.com/phantom5099/AgentAgora/app/domain/room/sqlite"
	"github.com/phantom5099/AgentAgora/app/edge/httpapi"
	"github.com/phantom5099/AgentAgora/app/platform/paths"
)

func newTestHTTPServer(t *testing.T) (*httptest.Server, *room.Service) {
	t.Helper()
	st, err := sqlite.Open(":memory:")
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	roomSvc := room.NewService(st)
	srv := httpapi.NewServer(roomSvc, nil, httpapi.Options{})
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	return ts, roomSvc
}

func TestLoopbackClientAutoHealAndWebDetailEndpoint(t *testing.T) {
	ts1, _ := newTestHTTPServer(t)
	ts2, _ := newTestHTTPServer(t)

	cli := httpapi.NewClient(ts1.URL)
	ctx := context.Background()

	if _, err := cli.Join(ctx, room.JoinRequest{Room: "ui-room", Handle: "dev", SessionID: "s1"}); err != nil {
		t.Fatalf("Join: %v", err)
	}
	wakeFalse := false
	if _, err := cli.Post(ctx, room.PostRequest{Room: "ui-room", Handle: "dev", Body: "hello web", Wake: &wakeFalse}); err != nil {
		t.Fatalf("Post: %v", err)
	}

	// Verify GET /api/v1/rooms/{room} returns explicit external_session_id and last_posted_seq JSON fields.
	resp, err := http.Get(ts1.URL + "/api/v1/rooms/ui-room")
	if err != nil {
		t.Fatalf("GET detail: %v", err)
	}
	bodyBytes, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 OK, got %d: %s", resp.StatusCode, string(bodyBytes))
	}
	bodyStr := string(bodyBytes)
	if !strings.Contains(bodyStr, `"external_session_id":""`) || !strings.Contains(bodyStr, `"last_posted_seq":1`) {
		t.Fatalf("expected explicit external_session_id and last_posted_seq in JSON: %s", bodyStr)
	}

	// Verify Client auto-heals transparently when initial server closes.
	ts1.Close()
	cli.SetAutoHeal(func(_ context.Context) (string, error) {
		return ts2.URL, nil
	})
	if _, err := cli.Join(ctx, room.JoinRequest{Room: "recovered", Handle: "dev"}); err != nil {
		t.Fatalf("expected auto-healed Join to succeed on ts2, got: %v", err)
	}

	// Verify HTTP server caps request bodies with MaxBytesReader (>4MiB rejected with 400).
	oversized := `{"room":"recovered","handle":"dev","body":"` + strings.Repeat("a", (4<<20)+1024) + `"}`
	bigResp, err := http.Post(ts2.URL+"/api/v1/rooms/post", "application/json", strings.NewReader(oversized))
	if err != nil {
		t.Fatalf("POST oversized body: %v", err)
	}
	_ = bigResp.Body.Close()
	if bigResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 Bad Request for oversized payload, got %d", bigResp.StatusCode)
	}
}

type noopHarnessPort struct{}

func (noopHarnessPort) CheckSummonTarget(_ context.Context, r, h string) (string, string, error) {
	return r, h, nil
}
func (noopHarnessPort) StageSummon(_ context.Context, _ harness.StageInput) (harness.StageToken, int64, error) {
	return 1, 1, nil
}
func (noopHarnessPort) RollbackSummon(_ context.Context, _ harness.StageToken) error { return nil }
func (noopHarnessPort) BindMemberDriver(_ context.Context, _, _, _, _, _ string, _ map[string]string) error {
	return nil
}
func (noopHarnessPort) InspectWakeTarget(_ context.Context, _, _ string) (harness.TargetCheckSnapshot, error) {
	return harness.TargetCheckSnapshot{}, nil
}

func TestHTTPErrorStatusTaxonomyAndGracefulShutdownCancelsWait(t *testing.T) {
	t.Setenv("ANTIGRAVITY_LS_ADDRESS", "")
	t.Setenv("ANTIGRAVITY_CSRF_TOKEN", "")
	dir := t.TempDir()

	st, err := sqlite.Open(":memory:")
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	roomSvc := room.NewService(st)
	harnessSvc := harness.NewService(t.Context(), harness.NewRegistry(dir), noopHarnessPort{})
	t.Cleanup(harnessSvc.Close)

	srv := httpapi.NewServer(roomSvc, harnessSvc, httpapi.Options{
		DataDir: dir,
		Host:    "127.0.0.1",
		Port:    0,
	})
	serveDone := make(chan error, 1)
	go func() {
		serveDone <- srv.ListenAndServe(t.Context())
	}()

	var cli *httpapi.Client
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case serr := <-serveDone:
			t.Fatalf("ListenAndServe exited early: %v", serr)
		default:
		}
		if info, rerr := paths.ReadDaemonInfo(dir); rerr == nil && info.Port > 0 {
			if c, derr := httpapi.DiscoverClient(t.Context(), dir, info.BaseURL()); derr == nil {
				cli = c
				break
			}
		}
		time.Sleep(15 * time.Millisecond)
	}
	if cli == nil {
		t.Fatalf("daemon did not become ready")
	}

	// 1. Unknown driver maps to 400 Bad Request, whereas missing runtime env maps to 503 Service Unavailable.
	_, err = cli.Summon(t.Context(), harness.SummonRequest{Room: "r", Handle: "x", Driver: "no-such-drv", Prompt: "hi"})
	var remErr *httpapi.RemoteError
	if !errors.As(err, &remErr) || remErr.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected HTTP 400 RemoteError for unknown driver, got %T %v", err, err)
	}

	_, err = cli.Summon(t.Context(), harness.SummonRequest{Room: "r", Handle: "g", Driver: "gemini", Prompt: "hi"})
	if !errors.As(err, &remErr) || remErr.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("expected HTTP 503 RemoteError for unavailable runtime env, got %T %v", err, err)
	}

	// 2. Shutdown (/api/v1/shutdown) cancels BaseContext so an in-flight 30s Wait returns immediately (<1s).
	if _, err := cli.Join(t.Context(), room.JoinRequest{Room: "r", Handle: "waiter"}); err != nil {
		t.Fatalf("Join: %v", err)
	}
	waitStarted := make(chan struct{})
	go func() {
		close(waitStarted)
		_, _ = cli.Wait(t.Context(), room.WaitRequest{Room: "r", Handle: "waiter", TimeoutSec: 30})
	}()
	<-waitStarted
	time.Sleep(40 * time.Millisecond)

	stopAt := time.Now()
	if err := cli.Stop(t.Context()); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	select {
	case serr := <-serveDone:
		if serr != nil {
			t.Fatalf("ListenAndServe returned error: %v", serr)
		}
		if elapsed := time.Since(stopAt); elapsed > 1500*time.Millisecond {
			t.Fatalf("ListenAndServe took %v to shut down with active Wait (BaseContext not canceled)", elapsed)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("ListenAndServe hung waiting for active Wait request on shutdown")
	}
}
