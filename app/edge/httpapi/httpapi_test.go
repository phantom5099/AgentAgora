package httpapi_test

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/phantom5099/AgentAgora/app/domain/harness"
	"github.com/phantom5099/AgentAgora/app/domain/room"
	"github.com/phantom5099/AgentAgora/app/domain/room/sqlite"
	"github.com/phantom5099/AgentAgora/app/edge/httpapi"
	"github.com/phantom5099/AgentAgora/app/platform/paths"
)

type liveTestServer struct {
	URL   string
	Close func()
}

func newTestHTTPServer(t *testing.T) (*liveTestServer, *room.Service) {
	t.Helper()
	dir := t.TempDir()
	st, err := sqlite.Open(t.Context(), ":memory:")
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	roomSvc := room.NewService(t.Context(), st, nil)
	srv := httpapi.NewServer(roomSvc, nil, nil, httpapi.Options{
		DataDir: dir,
		Host:    "127.0.0.1",
		Port:    0,
	})
	srvCtx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		done <- srv.ListenAndServe(srvCtx)
	}()
	var closeOnce sync.Once
	closeFn := func() {
		closeOnce.Do(func() {
			cancel()
			select {
			case err := <-done:
				if err != nil {
					t.Errorf("ListenAndServe shutdown error: %v", err)
				}
			case <-time.After(4 * time.Second):
				t.Errorf("test HTTP server did not shut down within 4s")
			}
		})
	}
	t.Cleanup(closeFn)

	var baseURL string
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if info, rerr := paths.ReadDaemonInfo(dir); rerr == nil && info.Port > 0 {
			cli := httpapi.NewClient(info.BaseURL())
			if herr := cli.Health(t.Context()); herr == nil {
				baseURL = info.BaseURL()
				break
			}
		}
		time.Sleep(15 * time.Millisecond)
	}
	if baseURL == "" {
		t.Fatalf("test HTTP server did not become ready")
	}
	return &liveTestServer{URL: baseURL, Close: closeFn}, roomSvc
}

func TestMemberMessages(t *testing.T) {
	ts, svc := newTestHTTPServer(t)
	wake := false
	post := func(rn, sender string) {
		t.Helper()
		if _, err := svc.Post(t.Context(), room.PostRequest{Room: rn, Handle: sender, Body: "hi @art5", Wake: &wake}); err != nil {
			t.Fatal(err)
		}
	}
	post("other", "art5")
	for seq := 1; seq <= 95; seq++ {
		if seq == 2 || seq == 19 || seq == 43 {
			post("mainland", "art5")
		} else {
			post("mainland", "writer")
		}
	}
	if _, err := svc.Close(t.Context(), room.CloseRequest{Room: "mainland"}); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		query string
		seqs  []int64
		more  bool
	}{
		{"sender=art5", []int64{2, 19, 43}, false},
		{"sender=%40Art5&limit=2", []int64{19, 43}, true},
		{"sender=art5&limit=2&before_seq=19", []int64{2}, false},
		{"sender=art5&before_seq=2", []int64{}, false},
		{"sender=quiet", []int64{}, false},
	} {
		resp, err := http.Get(ts.URL + "/api/v1/rooms/mainland/messages?" + tc.query)
		if err != nil {
			t.Fatal(err)
		}
		var page room.MemberMessagesResponse
		err = json.NewDecoder(resp.Body).Decode(&page)
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK || err != nil || page.Messages == nil || len(page.Messages) != len(tc.seqs) || page.HasMoreHistory != tc.more {
			t.Fatalf("%s: status %d, page %+v, err %v", tc.query, resp.StatusCode, page, err)
		}
		for i, msg := range page.Messages {
			if msg.Room != "mainland" || msg.SenderHandle != "art5" || msg.Seq != tc.seqs[i] {
				t.Fatalf("%s: unexpected message %+v", tc.query, msg)
			}
		}
	}
	for path, want := range map[string]int{
		"mainland/messages":                          http.StatusBadRequest,
		"mainland/messages?sender=all":               http.StatusBadRequest,
		"mainland/messages?sender=art5&limit=0":      http.StatusBadRequest,
		"mainland/messages?sender=art5&before_seq=0": http.StatusBadRequest,
		"missing/messages?sender=art5":               http.StatusNotFound,
	} {
		resp, err := http.Get(ts.URL + "/api/v1/rooms/" + path)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != want {
			t.Errorf("%s: status %d, want %d", path, resp.StatusCode, want)
		}
	}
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

func TestHTTPErrorStatusTaxonomyAndGracefulShutdownCancelsWait(t *testing.T) {
	t.Setenv("ANTIGRAVITY_LS_ADDRESS", "")
	t.Setenv("ANTIGRAVITY_CSRF_TOKEN", "")
	dir := t.TempDir()

	st, err := sqlite.Open(t.Context(), ":memory:")
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	harnessSvc := harness.NewService(t.Context(), dir)
	t.Cleanup(harnessSvc.Close)
	roomSvc := room.NewService(t.Context(), st, harnessSvc)
	t.Cleanup(roomSvc.Shutdown)

	srv := httpapi.NewServer(roomSvc, harnessSvc, nil, httpapi.Options{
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
	_, err = cli.Summon(t.Context(), room.SummonRequest{Room: "r", Handle: "x", Driver: "no-such-drv", Prompt: "hi"})
	var remErr *httpapi.RemoteError
	if !errors.As(err, &remErr) || remErr.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected HTTP 400 RemoteError for unknown driver, got %T %v", err, err)
	}

	_, err = cli.Summon(t.Context(), room.SummonRequest{Room: "r", Handle: "g", Driver: "gemini", Prompt: "hi"})
	if !errors.As(err, &remErr) || remErr.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("expected HTTP 503 RemoteError for unavailable runtime env, got %T %v", err, err)
	}

	// 2. Shutdown (/api/v1/shutdown) cancels BaseContext so an in-flight 30s Wait returns immediately (<1s).
	if _, err := cli.Join(t.Context(), room.JoinRequest{Room: "r", Handle: "waiter"}); err != nil {
		t.Fatalf("Join: %v", err)
	}
	waitDone := make(chan error, 1)
	go func() {
		_, werr := cli.Wait(t.Context(), room.WaitRequest{Room: "r", Handle: "waiter", TimeoutSec: 30})
		waitDone <- werr
	}()
	waitDeadline := time.Now().Add(2 * time.Second)
	waiterReady := false
	for time.Now().Before(waitDeadline) {
		if who, werr := roomSvc.Who(t.Context(), room.WhoRequest{Room: "r"}); werr == nil {
			for _, m := range who.Members {
				if m.Handle == "waiter" && m.Presence == room.PresenceWaiting {
					waiterReady = true
					break
				}
			}
			if waiterReady {
				break
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
	if !waiterReady {
		t.Fatalf("waiter did not register inside room.Service before shutdown")
	}

	stopAt := time.Now()
	// Fire two concurrent shutdown requests to prove handleShutdown is idempotent under -race.
	var stopWG sync.WaitGroup
	stopWG.Add(2)
	for range 2 {
		go func() {
			defer stopWG.Done()
			_ = cli.Stop(t.Context())
		}()
	}
	stopWG.Wait()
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
	select {
	case <-waitDone:
	case <-time.After(2 * time.Second):
		t.Fatalf("client Wait request did not unblock after daemon shutdown")
	}
}

func TestWebUIEndpointsPaginationSSESyncAndCSRF(t *testing.T) {
	ts, _ := newTestHTTPServer(t)
	cli := httpapi.NewClient(ts.URL)
	ctx := t.Context()

	// 1. Unbuilt UIFS fallback serves 200 on "/" and 404 on unknown static paths.
	rootResp, err := http.Get(ts.URL + "/")
	if err != nil {
		t.Fatalf("GET /: %v", err)
	}
	_ = rootResp.Body.Close()
	if rootResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 OK on unbuilt /, got %d", rootResp.StatusCode)
	}
	notFoundResp, err := http.Get(ts.URL + "/nonexistent.js")
	if err != nil {
		t.Fatalf("GET /nonexistent.js: %v", err)
	}
	_ = notFoundResp.Body.Close()
	if notFoundResp.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 on /nonexistent.js, got %d", notFoundResp.StatusCode)
	}

	// 2. Cross-Origin Protection blocks browser cross-site POST (403) while allowing CLI / same-origin POST.
	csrfReq, err := http.NewRequestWithContext(ctx, http.MethodPost, ts.URL+"/api/v1/rooms/post",
		strings.NewReader(`{"room":"csrf-room","handle":"evil","body":"boom"}`))
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	csrfReq.Header.Set("Content-Type", "application/json")
	csrfReq.Header.Set("Sec-Fetch-Site", "cross-site")
	csrfReq.Header.Set("Origin", "https://evil.example")
	csrfResp, err := http.DefaultClient.Do(csrfReq)
	if err != nil {
		t.Fatalf("cross-site POST: %v", err)
	}
	_ = csrfResp.Body.Close()
	if csrfResp.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 Forbidden on cross-site POST, got %d", csrfResp.StatusCode)
	}

	// 3. SSE streams both `event: sync` and default message frames, while Client.Tail filters out sync events.
	sseCtx, cancelSSE := context.WithCancel(ctx)
	defer cancelSSE()

	rawReq, _ := http.NewRequestWithContext(sseCtx, http.MethodGet, ts.URL+"/api/v1/events", nil)
	rawSSE, err := http.DefaultClient.Do(rawReq)
	if err != nil {
		t.Fatalf("open SSE: %v", err)
	}
	defer func() { _ = rawSSE.Body.Close() }()

	sawSyncCh := make(chan string, 4)
	go func() {
		sc := bufio.NewScanner(rawSSE.Body)
		evType := ""
		for sc.Scan() {
			line := sc.Text()
			if line == "" {
				evType = ""
				continue
			}
			if after, ok := strings.CutPrefix(line, "event:"); ok {
				evType = strings.TrimSpace(after)
			} else if after, ok := strings.CutPrefix(line, "data:"); ok && evType == "sync" {
				select {
				case sawSyncCh <- strings.TrimSpace(after):
				default:
				}
			}
		}
	}()

	var (
		tailMu   sync.Mutex
		tailMsgs []room.Message
	)
	go func() {
		_ = cli.Tail(sseCtx, "", func(m room.Message) {
			tailMu.Lock()
			tailMsgs = append(tailMsgs, m)
			tailMu.Unlock()
		})
	}()
	time.Sleep(30 * time.Millisecond)

	// Join with MaxHops=2, update state (triggers event: sync), and post 4 waking messages (trips LoopGuardPaused).
	if _, err := cli.Join(ctx, room.JoinRequest{Room: "pag-room", Handle: "a", MaxHops: 2}); err != nil {
		t.Fatalf("Join: %v", err)
	}
	if _, err := cli.State(ctx, room.StateRequest{Room: "pag-room", Handle: "a", Action: "set", Key: "plan", Summary: "接口计划", Value: "v1\nv2"}); err != nil {
		t.Fatalf("State set: %v", err)
	}
	if _, err := cli.State(ctx, room.StateRequest{Room: "pag-room", Handle: "a", Action: "set", Key: "docs/api spec", Summary: "带斜杠与空格", Value: "hello world"}); err != nil {
		t.Fatalf("State set special key: %v", err)
	}
	for _, body := range []string{"m1", "m2", "m3", "m4"} {
		if _, err := cli.Post(ctx, room.PostRequest{Room: "pag-room", Handle: "a", Body: "@b " + body}); err != nil {
			t.Fatalf("Post %s: %v", body, err)
		}
	}

	select {
	case syncPayload := <-sawSyncCh:
		if !strings.Contains(syncPayload, `"room":"pag-room"`) {
			t.Fatalf("unexpected sync payload: %s", syncPayload)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("expected event: sync on SSE stream")
	}

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		tailMu.Lock()
		n := len(tailMsgs)
		tailMu.Unlock()
		if n >= 4 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	cancelSSE()

	tailMu.Lock()
	gotTail := append([]room.Message(nil), tailMsgs...)
	tailMu.Unlock()
	if len(gotTail) != 4 || gotTail[0].Seq != 1 || gotTail[3].Seq != 4 {
		t.Fatalf("expected Client.Tail to receive exactly 4 messages (ignoring sync frames), got %+v", gotTail)
	}
	if len(gotTail[0].Receipts) != 1 || gotTail[0].Receipts[0].Handle != "b" || gotTail[0].Receipts[0].Status != "not_in_room" {
		t.Fatalf("expected SSE message #1 to include persisted receipt, got %+v", gotTail[0].Receipts)
	}
	if len(gotTail[3].Receipts) != 1 || gotTail[3].Receipts[0].Status != "suppressed_loop_guard" {
		t.Fatalf("expected SSE message #4 to include suppressed_loop_guard receipt, got %+v", gotTail[3].Receipts)
	}

	// Leave after seq 4 so GET detail returns paginated exit events cleanly.
	if _, err := cli.Leave(ctx, room.LeaveRequest{Room: "pag-room", Handle: "a"}); err != nil {
		t.Fatalf("Leave: %v", err)
	}

	// 4. Verify Summary.LoopGuardPaused, GET /api/v1/rooms/{room}?limit=2&before_seq=..., active_wakes, events, and /api/v1/messages.
	roomsResp, err := http.Get(ts.URL + "/api/v1/rooms")
	if err != nil {
		t.Fatalf("GET /api/v1/rooms: %v", err)
	}
	var listOut room.ListResponse
	_ = json.NewDecoder(roomsResp.Body).Decode(&listOut)
	_ = roomsResp.Body.Close()
	if len(listOut.Rooms) != 1 || !listOut.Rooms[0].LoopGuardPaused {
		t.Fatalf("expected loop_guard_paused=true in room summary, got %+v", listOut.Rooms)
	}

	page1Resp, err := http.Get(ts.URL + "/api/v1/rooms/pag-room?limit=2")
	if err != nil {
		t.Fatalf("GET detail page 1: %v", err)
	}
	var view1 room.ConsoleDetailResponse
	_ = json.NewDecoder(page1Resp.Body).Decode(&view1)
	_ = page1Resp.Body.Close()
	if !view1.HasMoreHistory || len(view1.RecentMessages) != 2 || view1.RecentMessages[0].Seq != 3 || view1.RecentMessages[1].Seq != 4 || view1.ActiveWakes == nil {
		t.Fatalf("unexpected page 1 detail view: %+v", view1)
	}
	if len(view1.Events) != 1 || view1.Events[0].Handle != "a" || view1.Events[0].Kind != "left" || view1.Events[0].AfterSeq != 4 {
		t.Fatalf("expected leave event in page 1 detail view, got %+v", view1.Events)
	}
	if len(view1.State) != 2 ||
		view1.State[0].Key != "docs/api spec" || view1.State[1].Key != "plan" ||
		view1.State[1].Summary != "接口计划" || view1.State[1].Lines != 2 || view1.State[1].SizeBytes != len("v1\nv2") {
		t.Fatalf("expected newest-first lightweight StateMeta in GET console detail view, got state=%+v", view1.State)
	}

	// Verify GET /api/v1/rooms/{room}/state?key=... returns full single entry (including slash/space keys), 404 on missing, 400 on empty key.
	entryResp, err := http.Get(ts.URL + "/api/v1/rooms/pag-room/state?key=" + url.QueryEscape("docs/api spec"))
	if err != nil {
		t.Fatalf("GET state entry: %v", err)
	}
	var gotEntry room.StateEntry
	_ = json.NewDecoder(entryResp.Body).Decode(&gotEntry)
	_ = entryResp.Body.Close()
	if entryResp.StatusCode != http.StatusOK || gotEntry.Key != "docs/api spec" || gotEntry.Value != "hello world" || gotEntry.Summary != "带斜杠与空格" {
		t.Fatalf("unexpected GET state entry: status=%d body=%+v", entryResp.StatusCode, gotEntry)
	}
	missResp, err := http.Get(ts.URL + "/api/v1/rooms/pag-room/state?key=nonexistent")
	if err != nil {
		t.Fatalf("GET missing state entry: %v", err)
	}
	_ = missResp.Body.Close()
	if missResp.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 for missing state entry, got %d", missResp.StatusCode)
	}
	emptyKeyResp, err := http.Get(ts.URL + "/api/v1/rooms/pag-room/state")
	if err != nil {
		t.Fatalf("GET empty key state entry: %v", err)
	}
	_ = emptyKeyResp.Body.Close()
	if emptyKeyResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for empty state key, got %d", emptyKeyResp.StatusCode)
	}

	page2Resp, err := http.Get(ts.URL + "/api/v1/rooms/pag-room?limit=2&before_seq=3")
	if err != nil {
		t.Fatalf("GET detail page 2: %v", err)
	}
	var view2 room.DetailResponse
	_ = json.NewDecoder(page2Resp.Body).Decode(&view2)
	_ = page2Resp.Body.Close()
	if view2.HasMoreHistory || len(view2.RecentMessages) != 2 || view2.RecentMessages[0].Seq != 1 || view2.RecentMessages[1].Seq != 2 {
		t.Fatalf("unexpected page 2 detail view: %+v", view2)
	}
	if len(view2.Events) != 0 {
		t.Fatalf("expected page 2 (before_seq=3) to exclude seq=4 leave event, got %+v", view2.Events)
	}

	feedResp, err := http.Get(ts.URL + "/api/v1/messages?limit=3")
	if err != nil {
		t.Fatalf("GET /api/v1/messages: %v", err)
	}
	var feed room.FeedResponse
	_ = json.NewDecoder(feedResp.Body).Decode(&feed)
	_ = feedResp.Body.Close()
	if len(feed.Messages) != 3 || feed.Messages[0].Seq != 2 || feed.Messages[2].Seq != 4 || len(feed.Messages[2].Receipts) != 1 {
		t.Fatalf("unexpected global recent feed: %+v", feed)
	}

	zeroSeq := int64(0)
	if _, err := cli.Detail(ctx, room.DetailRequest{Room: "pag-room", BeforeSeq: &zeroSeq}); err == nil {
		t.Fatalf("expected error for non-positive before_seq in POST /api/v1/rooms/detail")
	}

	// Invalid limit query param must return 400 Bad Request rather than silently defaulting.
	for _, badURL := range []string{
		ts.URL + "/api/v1/rooms/pag-room?limit=abc",
		ts.URL + "/api/v1/rooms/pag-room?limit=-1",
		ts.URL + "/api/v1/messages?limit=0",
	} {
		badResp, err := http.Get(badURL)
		if err != nil {
			t.Fatalf("GET %s: %v", badURL, err)
		}
		_ = badResp.Body.Close()
		if badResp.StatusCode != http.StatusBadRequest {
			t.Fatalf("expected 400 for %s, got %d", badURL, badResp.StatusCode)
		}
	}

	// POST /api/v1/rooms/close-inactive closes idle open rooms (pag-room, idle-http) without disturbing active rooms.
	if _, err := cli.Join(ctx, room.JoinRequest{Room: "active-http", Handle: "keeper", SessionID: "s-keeper"}); err != nil {
		t.Fatalf("Join active-http: %v", err)
	}
	if _, err := cli.Join(ctx, room.JoinRequest{Room: "idle-http", Handle: "ghost", SessionID: "s-ghost"}); err != nil {
		t.Fatalf("Join idle-http: %v", err)
	}
	if _, err := cli.Leave(ctx, room.LeaveRequest{Room: "idle-http", Handle: "ghost"}); err != nil {
		t.Fatalf("Leave idle-http: %v", err)
	}
	closedResp, err := cli.CloseInactive(ctx)
	if err != nil {
		t.Fatalf("CloseInactive: %v", err)
	}
	if len(closedResp.Closed) != 2 || closedResp.Closed[0] != "idle-http" || closedResp.Closed[1] != "pag-room" {
		t.Fatalf("expected [idle-http pag-room] closed via HTTP, got %+v", closedResp.Closed)
	}
	activeDetail, err := cli.Detail(ctx, room.DetailRequest{Room: "active-http"})
	if err != nil || activeDetail.Room.Closed {
		t.Fatalf("expected active-http to remain open after CloseInactive, err=%v closed=%v", err, activeDetail.Room.Closed)
	}
}

func TestHTTPConsoleDetailAllStateAndStrictStatePagination(t *testing.T) {
	ts, _ := newTestHTTPServer(t)
	cli := httpapi.NewClient(ts.URL)
	ctx := t.Context()

	for i := 1; i <= 50; i++ {
		if _, err := cli.State(ctx, room.StateRequest{
			Room: "idx-paged", Handle: "a", Action: "set", Key: fmt.Sprintf("k%02d", i), Value: "v",
		}); err != nil {
			t.Fatalf("seed idx-paged k%02d: %v", i, err)
		}
	}

	// 1. Web Console GET /api/v1/rooms/{room} returns ALL 50 lightweight entries newest-first (no pagination cutoff).
	consoleResp, err := http.Get(ts.URL + "/api/v1/rooms/idx-paged")
	if err != nil {
		t.Fatalf("GET console detail: %v", err)
	}
	var consoleView room.ConsoleDetailResponse
	_ = json.NewDecoder(consoleResp.Body).Decode(&consoleView)
	_ = consoleResp.Body.Close()
	if consoleResp.StatusCode != http.StatusOK || len(consoleView.State) != 50 || consoleView.State[0].Key != "k50" || consoleView.State[49].Key != "k01" {
		t.Fatalf("unexpected Web console detail state: status=%d len=%d", consoleResp.StatusCode, len(consoleView.State))
	}

	// 2. Removed GET /api/v1/rooms/{room}/state/index must NOT exist (404).
	removedIdxResp, err := http.Get(ts.URL + "/api/v1/rooms/idx-paged/state/index")
	if err != nil {
		t.Fatalf("GET removed state/index: %v", err)
	}
	_ = removedIdxResp.Body.Close()
	if removedIdxResp.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 for removed GET /state/index, got %d", removedIdxResp.StatusCode)
	}

	// 3. CLI / Agent RPC POST /api/v1/rooms/detail & POST /api/v1/rooms/state enforce fixed 16 / 32 page numbers.
	p2, p3 := 2, 3
	det1, err := cli.Detail(ctx, room.DetailRequest{Room: "idx-paged"})
	if err != nil || len(det1.State) != 16 || det1.StatePage != 1 || det1.StateTotalPages != 3 || det1.StateTotal != 50 || det1.StateOlderCount != 34 || det1.State[0].Key != "k50" || det1.State[15].Key != "k35" {
		t.Fatalf("unexpected RPC detail page 1: err=%v resp=%+v", err, det1)
	}
	det2, err := cli.Detail(ctx, room.DetailRequest{Room: "idx-paged", StatePage: &p2})
	if err != nil || len(det2.State) != 32 || det2.StatePage != 2 || det2.StateTotalPages != 3 || det2.StateTotal != 50 || det2.StateOlderCount != 2 || det2.State[0].Key != "k34" || det2.State[31].Key != "k03" {
		t.Fatalf("unexpected RPC detail page 2: err=%v resp=%+v", err, det2)
	}
	st3, err := cli.State(ctx, room.StateRequest{Room: "idx-paged", Action: "list", Page: &p3})
	if err != nil || len(st3.Entries) != 2 || st3.Page != 3 || st3.TotalPages != 3 || st3.TotalCount != 50 || st3.OlderCount != 0 || st3.Entries[0].Key != "k02" || st3.Entries[1].Key != "k01" {
		t.Fatalf("unexpected RPC state page 3: err=%v resp=%+v", err, st3)
	}

	// 4. POST /api/v1/rooms/state strictly rejects removed fields (limit / before_seq) and non-positive page.
	for _, removedPayload := range []string{
		`{"room":"idx-paged","action":"list","limit":50}`,
		`{"room":"idx-paged","action":"list","before_seq":10}`,
		`{"room":"idx-paged","action":"list","page":0}`,
	} {
		pr, perr := http.Post(ts.URL+"/api/v1/rooms/state", "application/json", strings.NewReader(removedPayload))
		if perr != nil {
			t.Fatalf("POST %s: %v", removedPayload, perr)
		}
		_ = pr.Body.Close()
		if pr.StatusCode != http.StatusBadRequest {
			t.Fatalf("expected 400 for invalid payload %s, got %d", removedPayload, pr.StatusCode)
		}
	}
}
