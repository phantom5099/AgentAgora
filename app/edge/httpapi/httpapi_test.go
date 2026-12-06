package httpapi_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/phantom5099/AgentAgora/app/domain/room"
	"github.com/phantom5099/AgentAgora/app/domain/room/sqlite"
	"github.com/phantom5099/AgentAgora/app/edge/httpapi"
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
}
