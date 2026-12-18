package httpapi

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha1"
	"encoding/base32"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/phantom5099/AgentAgora/app/domain/harness"
	"github.com/phantom5099/AgentAgora/app/domain/mobile"
	"github.com/phantom5099/AgentAgora/app/domain/room"
	"github.com/phantom5099/AgentAgora/app/domain/room/sqlite"
	"github.com/phantom5099/AgentAgora/app/platform/paths"
)

// clientAuthenticatorCode simulates a phone 2FA authenticator app generating a 6-digit RFC 6238 code for HTTP integration tests.
func clientAuthenticatorCode(t *testing.T, secretB32 string, at time.Time) string {
	t.Helper()
	norm := strings.ToUpper(strings.TrimRight(strings.ReplaceAll(strings.TrimSpace(secretB32), " ", ""), "="))
	key, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(norm)
	if err != nil {
		t.Fatalf("decode client base32 secret: %v", err)
	}
	var msg [8]byte
	binary.BigEndian.PutUint64(msg[:], uint64(at.Unix()/30))
	mac := hmac.New(sha1.New, key)
	_, _ = mac.Write(msg[:])
	sum := mac.Sum(nil)
	off := sum[len(sum)-1] & 0x0f
	code := (binary.BigEndian.Uint32(sum[off:off+4]) & 0x7fffffff) % 1_000_000
	return fmt.Sprintf("%06d", code)
}

func newMobileTestServer(t *testing.T, rawListen string, clock func() time.Time) (*Server, *room.Service, *mobile.Service, string) {
	t.Helper()
	dir := t.TempDir()
	st, err := sqlite.Open(t.Context(), ":memory:")
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	harnesses := harness.NewService(t.Context(), dir)
	t.Cleanup(harnesses.Close)
	rooms := room.NewService(t.Context(), st, harnesses)
	t.Cleanup(rooms.Shutdown)

	mobiles, err := mobile.NewServiceWithClock(dir, clock)
	if err != nil {
		t.Fatalf("mobile.NewServiceWithClock: %v", err)
	}
	var listenAddr mobile.ListenAddr
	if rawListen != "" {
		listenAddr, err = mobile.ParseListenAddr(rawListen)
		if err != nil {
			t.Fatalf("ParseListenAddr(%q): %v", rawListen, err)
		}
	}
	srv := NewServer(rooms, harnesses, mobiles, Options{
		DataDir:      dir,
		Host:         "127.0.0.1",
		Port:         0,
		MobileListen: listenAddr,
	})
	return srv, rooms, mobiles, dir
}

func startDualPortTestServer(t *testing.T, srv *Server, dir string) (localURL, mobileURL string) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		done <- srv.ListenAndServe(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("dual-port ListenAndServe shutdown error: %v", err)
			}
		case <-time.After(4 * time.Second):
			t.Errorf("dual-port server did not shut down cleanly")
		}
	})

	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if info, rerr := paths.ReadDaemonInfo(dir); rerr == nil && info.Port > 0 {
			cli := NewClient(info.BaseURL())
			if st, serr := cli.Status(t.Context()); serr == nil && st.MobileListen != "" {
				return info.BaseURL(), "http://" + st.MobileListen
			}
		}
		time.Sleep(15 * time.Millisecond)
	}
	t.Fatalf("dual-port server did not become ready")
	return "", ""
}

func TestMobileDualPortSecurityMatrixAndSSERevocation(t *testing.T) {
	clock := time.Unix(1_700_000_000, 0).UTC()
	srv, rooms, mobiles, dir := newMobileTestServer(t, "127.0.0.1:0", func() time.Time { return clock })

	if _, err := rooms.Join(t.Context(), room.JoinRequest{Room: "demo", Handle: "codex"}); err != nil {
		t.Fatalf("seed room: %v", err)
	}
	if _, err := rooms.State(t.Context(), room.StateRequest{Room: "demo", Handle: "codex", Action: "set", Key: "plan", Summary: "移动端可见摘要", Value: "mobile body"}); err != nil {
		t.Fatalf("seed state: %v", err)
	}

	localURL, mobileURL := startDualPortTestServer(t, srv, dir)
	localTS := struct{ URL string }{URL: localURL}
	mobileTS := struct{ URL string }{URL: mobileURL}

	// 1. Unauthenticated mobile API calls must return 401.
	for _, tc := range []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/api/v1/rooms"},
		{http.MethodGet, "/api/v1/rooms/demo/state?key=plan"},
		{http.MethodGet, "/api/v1/rooms/demo/messages?sender=human"},
		{http.MethodGet, "/api/v1/events"},
		{http.MethodPost, "/api/v1/rooms/post"},
		{http.MethodPost, "/api/v1/rooms/summon"},
	} {
		req, err := http.NewRequestWithContext(t.Context(), tc.method, mobileTS.URL+tc.path, nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("unauth %s %s = %d, want 401", tc.method, tc.path, resp.StatusCode)
		}
	}

	// 2. Create a pair code with allow_summon=false on 4318 and redeem on 4319 with X-Forwarded-Proto: https.
	allowFalse := false
	pairBody, _ := json.Marshal(mobile.CreatePairRequest{
		Label:       "ReadOnlyPhone",
		AllowSummon: &allowFalse,
		BaseURL:     "https://pc.tail.ts.net",
	})
	pairResp, err := http.Post(localTS.URL+"/api/v1/mobile/pair", "application/json", bytes.NewReader(pairBody))
	if err != nil {
		t.Fatal(err)
	}
	var created mobile.CreatePairResponse
	if err := json.NewDecoder(pairResp.Body).Decode(&created); err != nil {
		t.Fatal(err)
	}
	_ = pairResp.Body.Close()
	if pairResp.StatusCode != http.StatusOK || created.Code == "" || !strings.Contains(created.PairURL, "pair=") {
		t.Fatalf("unexpected pair create response: status=%d body=%+v", pairResp.StatusCode, created)
	}

	redeemBody, _ := json.Marshal(mobile.RedeemPairRequest{Code: created.Code})
	redeemReq, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, mobileTS.URL+"/api/v1/auth/pair", bytes.NewReader(redeemBody))
	redeemReq.Header.Set("Content-Type", "application/json")
	redeemReq.Header.Set("X-Forwarded-Proto", "https")
	redeemResp, err := http.DefaultClient.Do(redeemReq)
	if err != nil {
		t.Fatal(err)
	}
	var me mobile.AuthMe
	if err := json.NewDecoder(redeemResp.Body).Decode(&me); err != nil {
		t.Fatal(err)
	}
	_ = redeemResp.Body.Close()
	if redeemResp.StatusCode != http.StatusOK || !me.Authenticated || me.AllowSummon {
		t.Fatalf("unexpected redeem response: status=%d body=%+v", redeemResp.StatusCode, me)
	}
	var sessionCookie *http.Cookie
	for _, ck := range redeemResp.Cookies() {
		if ck.Name == mobileSessionCookieName {
			sessionCookie = ck
		}
	}
	if sessionCookie == nil || !sessionCookie.HttpOnly || !sessionCookie.Secure || sessionCookie.SameSite != http.SameSiteStrictMode {
		t.Fatalf("unexpected cookie attributes: %+v", sessionCookie)
	}

	// Reusing the one-time pair code must fail with 401.
	reuseResp, err := http.Post(mobileTS.URL+"/api/v1/auth/pair", "application/json", bytes.NewReader(redeemBody))
	if err != nil {
		t.Fatal(err)
	}
	_ = reuseResp.Body.Close()
	if reuseResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("reused pair code = %d, want 401", reuseResp.StatusCode)
	}

	// 3. Control-plane sensitive routes must physically 404 on 4319 even WITH a valid mobile cookie.
	for _, tc := range []struct {
		method string
		path   string
	}{
		{http.MethodPost, "/api/v1/shutdown"},
		{http.MethodPost, "/api/v1/env/sync"},
		{http.MethodPost, "/api/v1/sessions/disconnect"},
		{http.MethodGet, "/api/v1/mobile/status"},
		{http.MethodPost, "/api/v1/mobile/pair"},
		{http.MethodPost, "/api/v1/mobile/totp/setup"},
		{http.MethodGet, "/mcp"},
	} {
		req, _ := http.NewRequestWithContext(t.Context(), tc.method, mobileTS.URL+tc.path, nil)
		req.AddCookie(sessionCookie)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("control-plane route %s %s on mobile port = %d, want 404", tc.method, tc.path, resp.StatusCode)
		}
	}
	// Unregistered POST /api/v1/rooms/state shares path pattern with GET /api/v1/rooms/{room}, so ServeMux must reject it with 405.
	writeStateReq, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, mobileTS.URL+"/api/v1/rooms/state",
		strings.NewReader(`{"room":"demo","action":"set","key":"plan","value":"hack"}`))
	writeStateReq.Header.Set("Content-Type", "application/json")
	writeStateReq.AddCookie(sessionCookie)
	writeStateResp, err := http.DefaultClient.Do(writeStateReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = writeStateResp.Body.Close()
	if writeStateResp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("unregistered POST /api/v1/rooms/state on mobile port = %d, want 405", writeStateResp.StatusCode)
	}

	// 4. Authenticated read-only state entry fetch succeeds on 4319; cross-origin POST on 4319 must be blocked with 403 even WITH valid cookie.
	stateReq, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, mobileTS.URL+"/api/v1/rooms/demo/state?key=plan", nil)
	stateReq.AddCookie(sessionCookie)
	stateResp, err := http.DefaultClient.Do(stateReq)
	if err != nil {
		t.Fatal(err)
	}
	var mobEntry room.StateEntry
	_ = json.NewDecoder(stateResp.Body).Decode(&mobEntry)
	_ = stateResp.Body.Close()
	if stateResp.StatusCode != http.StatusOK || mobEntry.Value != "mobile body" || mobEntry.Summary != "移动端可见摘要" {
		t.Fatalf("authenticated mobile GET state entry = %d %+v, want 200 with body", stateResp.StatusCode, mobEntry)
	}
	detReq, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, mobileTS.URL+"/api/v1/rooms/demo", nil)
	detReq.AddCookie(sessionCookie)
	detResp, err := http.DefaultClient.Do(detReq)
	if err != nil {
		t.Fatal(err)
	}
	var mobDet room.ConsoleDetailResponse
	_ = json.NewDecoder(detResp.Body).Decode(&mobDet)
	_ = detResp.Body.Close()
	if detResp.StatusCode != http.StatusOK || len(mobDet.State) != 1 || mobDet.State[0].Key != "plan" {
		t.Fatalf("authenticated mobile GET console detail = %d %+v, want 200 with 1 state entry", detResp.StatusCode, mobDet)
	}

	historyReq, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, mobileTS.URL+"/api/v1/rooms/demo/messages?sender=human", nil)
	historyReq.AddCookie(sessionCookie)
	historyResp, err := http.DefaultClient.Do(historyReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = historyResp.Body.Close()
	if historyResp.StatusCode != http.StatusOK {
		t.Fatalf("authenticated mobile GET member messages = %d, want 200", historyResp.StatusCode)
	}

	postReq, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, mobileTS.URL+"/api/v1/rooms/post",
		strings.NewReader(`{"room":"demo","handle":"human","body":"hi","wake":false}`))
	postReq.Header.Set("Content-Type", "application/json")
	postReq.Header.Set("Sec-Fetch-Site", "cross-site")
	postReq.AddCookie(sessionCookie)
	crossResp, err := http.DefaultClient.Do(postReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = crossResp.Body.Close()
	if crossResp.StatusCode != http.StatusForbidden {
		t.Fatalf("cross-site POST on mobile port = %d, want 403", crossResp.StatusCode)
	}

	// 5. allow_summon=false device gets 403 on summon, while still allowed to post.
	summonReq, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, mobileTS.URL+"/api/v1/rooms/summon",
		strings.NewReader(`{"room":"demo","handle":"helper","driver":"manual","prompt":"test"}`))
	summonReq.Header.Set("Content-Type", "application/json")
	summonReq.AddCookie(sessionCookie)
	summonResp, err := http.DefaultClient.Do(summonReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = summonResp.Body.Close()
	if summonResp.StatusCode != http.StatusForbidden {
		t.Fatalf("allow_summon=false summon = %d, want 403", summonResp.StatusCode)
	}

	// 6. allow_summon=true device succeeds on manual summon and can open SSE, which cuts off immediately upon revocation.
	allowTrue := true
	pair2, err := mobiles.CreatePairCode(mobile.CreatePairRequest{Label: "AdminPhone", AllowSummon: &allowTrue})
	if err != nil {
		t.Fatal(err)
	}
	redeem2Body, _ := json.Marshal(mobile.RedeemPairRequest{Code: pair2.Code})
	redeem2Resp, err := http.Post(mobileTS.URL+"/api/v1/auth/pair", "application/json", bytes.NewReader(redeem2Body))
	if err != nil {
		t.Fatal(err)
	}
	var me2 mobile.AuthMe
	if err := json.NewDecoder(redeem2Resp.Body).Decode(&me2); err != nil {
		t.Fatal(err)
	}
	_ = redeem2Resp.Body.Close()
	var adminCookie *http.Cookie
	for _, ck := range redeem2Resp.Cookies() {
		if ck.Name == mobileSessionCookieName {
			adminCookie = ck
		}
	}
	if adminCookie == nil || !me2.AllowSummon {
		t.Fatalf("expected admin mobile cookie with allow_summon=true")
	}

	summonOKReq, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, mobileTS.URL+"/api/v1/rooms/summon",
		strings.NewReader(`{"room":"demo","handle":"helper","driver":"manual","prompt":"review code"}`))
	summonOKReq.Header.Set("Content-Type", "application/json")
	summonOKReq.AddCookie(adminCookie)
	summonOKResp, err := http.DefaultClient.Do(summonOKReq)
	if err != nil {
		t.Fatal(err)
	}
	var summonOut room.SummonResponse
	if err := json.NewDecoder(summonOKResp.Body).Decode(&summonOut); err != nil {
		t.Fatal(err)
	}
	_ = summonOKResp.Body.Close()
	if summonOKResp.StatusCode != http.StatusOK || summonOut.Status != "manual_invite_required" {
		t.Fatalf("authorized summon = status %d body=%+v", summonOKResp.StatusCode, summonOut)
	}

	// Open mobile SSE stream and verify desktop revocation closes it promptly.
	sseCtx, cancelSSE := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancelSSE()
	sseReq, _ := http.NewRequestWithContext(sseCtx, http.MethodGet, mobileTS.URL+"/api/v1/events", nil)
	sseReq.AddCookie(adminCookie)
	sseResp, err := http.DefaultClient.Do(sseReq)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sseResp.Body.Close() }()
	if sseResp.StatusCode != http.StatusOK {
		t.Fatalf("mobile SSE status = %d, want 200", sseResp.StatusCode)
	}
	sseClosed := make(chan struct{})
	go func() {
		defer close(sseClosed)
		buf := make([]byte, 256)
		for {
			if _, rerr := sseResp.Body.Read(buf); rerr != nil {
				return
			}
		}
	}()

	delReq, _ := http.NewRequestWithContext(t.Context(), http.MethodDelete, localTS.URL+"/api/v1/mobile/sessions/"+me2.SessionID.String(), nil)
	delResp, err := http.DefaultClient.Do(delReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = delResp.Body.Close()
	if delResp.StatusCode != http.StatusOK {
		t.Fatalf("revoke status = %d, want 200", delResp.StatusCode)
	}
	select {
	case <-sseClosed:
	case <-time.After(2 * time.Second):
		t.Fatalf("expected mobile SSE stream to close immediately after session revocation")
	}

	// Subsequent request with revoked cookie must return 401.
	afterReq, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, mobileTS.URL+"/api/v1/rooms", nil)
	afterReq.AddCookie(adminCookie)
	afterResp, err := http.DefaultClient.Do(afterReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = afterResp.Body.Close()
	if afterResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("revoked cookie status = %d, want 401", afterResp.StatusCode)
	}

	// 7. Rate limiter must return 429 after 5 failed attempts even when submitting a valid pair code.
	validPair, err := mobiles.CreatePairCode(mobile.CreatePairRequest{Label: "AfterLimit"})
	if err != nil {
		t.Fatal(err)
	}
	badBody := []byte(`{"code":"AAAAA-AAAAA"}`)
	for range 5 {
		resp, err := http.Post(mobileTS.URL+"/api/v1/auth/pair", "application/json", bytes.NewReader(badBody))
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("failed attempt status = %d, want 401", resp.StatusCode)
		}
	}
	goodBody, _ := json.Marshal(mobile.RedeemPairRequest{Code: validPair.Code})
	limitedResp, err := http.Post(mobileTS.URL+"/api/v1/auth/pair", "application/json", bytes.NewReader(goodBody))
	if err != nil {
		t.Fatal(err)
	}
	_ = limitedResp.Body.Close()
	if limitedResp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("rate limited attempt = %d, want 429", limitedResp.StatusCode)
	}
	// After 1-minute cooldown window, valid code succeeds.
	clock = clock.Add(61 * time.Second)
	okAfterWait, err := http.Post(mobileTS.URL+"/api/v1/auth/pair", "application/json", bytes.NewReader(goodBody))
	if err != nil {
		t.Fatal(err)
	}
	_ = okAfterWait.Body.Close()
	if okAfterWait.StatusCode != http.StatusOK {
		t.Fatalf("post-cooldown redeem = %d, want 200", okAfterWait.StatusCode)
	}
}

func TestDualPortListenAndServeGracefulShutdownAndFailClosed(t *testing.T) {
	// Starting a mobile listener without mobile.Service must fail closed immediately.
	stOnly, err := sqlite.Open(t.Context(), ":memory:")
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	t.Cleanup(func() { _ = stOnly.Close() })
	zeroAddr, err := mobile.ParseListenAddr("127.0.0.1:0")
	if err != nil {
		t.Fatalf("ParseListenAddr: %v", err)
	}
	badSrv := NewServer(room.NewService(t.Context(), stOnly, nil), nil, nil, Options{
		Host:         "127.0.0.1",
		Port:         0,
		MobileListen: zeroAddr,
	})
	if err := badSrv.ListenAndServe(t.Context()); err == nil {
		t.Fatalf("expected fail-closed error when mobile listener has nil mobile.Service")
	}

	srv, _, _, dir := newMobileTestServer(t, "127.0.0.1:0", nil)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		done <- srv.ListenAndServe(ctx)
	}()

	var cli *Client
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		info, rerr := paths.ReadDaemonInfo(dir)
		if rerr == nil {
			c := NewClient(info.BaseURL())
			if herr := c.Health(t.Context()); herr == nil {
				cli = c
				break
			}
		}
		time.Sleep(30 * time.Millisecond)
	}
	if cli == nil {
		cancel()
		t.Fatalf("control-plane server did not start in time")
	}

	st, err := cli.Status(t.Context())
	if err != nil {
		cancel()
		t.Fatalf("Status: %v", err)
	}
	if st.MobileListen == "" || strings.HasSuffix(st.MobileListen, ":0") {
		cancel()
		t.Fatalf("expected resolved mobile listen address, got %q", st.MobileListen)
	}

	// Verify mobile listener is genuinely accepting TCP connections and enforcing auth.
	resp, err := http.Get("http://" + st.MobileListen + "/api/v1/auth/me")
	if err != nil {
		cancel()
		t.Fatalf("GET mobile /auth/me: %v", err)
	}
	var me mobile.AuthMe
	if err := json.NewDecoder(resp.Body).Decode(&me); err != nil {
		cancel()
		t.Fatalf("decode /auth/me: %v", err)
	}
	_ = resp.Body.Close()
	if !me.MobileMode || me.Authenticated {
		cancel()
		t.Fatalf("unexpected mobile /auth/me: %+v", me)
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("ListenAndServe returned error on shutdown: %v", err)
		}
	case <-time.After(4 * time.Second):
		t.Fatalf("dual-port server did not shut down cleanly")
	}
}

func TestMobileHTTPAuthTOTPLogoutRevokeAllAndUIFSIsolation(t *testing.T) {
	dir := t.TempDir()
	st, err := sqlite.Open(t.Context(), ":memory:")
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	harnesses := harness.NewService(t.Context(), dir)
	t.Cleanup(harnesses.Close)
	rooms := room.NewService(t.Context(), st, harnesses)
	t.Cleanup(rooms.Shutdown)
	if _, err := rooms.Join(t.Context(), room.JoinRequest{Room: "demo", Handle: "codex"}); err != nil {
		t.Fatalf("seed room: %v", err)
	}
	if _, err := rooms.State(t.Context(), room.StateRequest{Room: "demo", Handle: "codex", Action: "set", Key: "plan", Summary: "移动端可见摘要", Value: "mobile body"}); err != nil {
		t.Fatalf("seed state: %v", err)
	}

	clock := time.Now().UTC().Truncate(time.Minute)
	mobiles, err := mobile.NewServiceWithClock(dir, func() time.Time { return clock })
	if err != nil {
		t.Fatalf("mobile.NewServiceWithClock: %v", err)
	}
	listenAddr, err := mobile.ParseListenAddr("127.0.0.1:0")
	if err != nil {
		t.Fatalf("ParseListenAddr: %v", err)
	}
	uiFS := fstest.MapFS{
		"index.html": {Data: []byte("<!doctype html><title>AgentAgora</title>")},
	}
	srv := NewServer(rooms, harnesses, mobiles, Options{
		DataDir:      dir,
		Host:         "127.0.0.1",
		Port:         0,
		MobileListen: listenAddr,
		UIFS:         uiFS,
	})

	localURL, mobileURL := startDualPortTestServer(t, srv, dir)
	localTS := struct{ URL string }{URL: localURL}
	mobileTS := struct{ URL string }{URL: mobileURL}

	cli := NewClient(localTS.URL)

	// 1. Client.MobileRevokeSession must reject zero SessionID to prevent hitting DELETE /api/v1/mobile/sessions/.
	if err := cli.MobileRevokeSession(t.Context(), mobile.SessionID{}); !errors.Is(err, mobile.ErrInvalidInput) {
		t.Fatalf("MobileRevokeSession(zero) err = %v, want mobile.ErrInvalidInput", err)
	}

	// 2. Full HTTP 2FA setup -> confirm -> /api/v1/auth/totp login -> active-flow SSE revocation + logout + revoke-all.
	setup, err := cli.MobileTOTPSetup(t.Context(), mobile.TOTPSetupRequest{Account: "http-pc"})
	if err != nil {
		t.Fatalf("MobileTOTPSetup: %v", err)
	}
	confirmCode := clientAuthenticatorCode(t, setup.Secret, clock)
	if _, err := cli.MobileTOTPConfirm(t.Context(), mobile.TOTPConfirmRequest{Code: confirmCode}); err != nil {
		t.Fatalf("MobileTOTPConfirm: %v", err)
	}

	clock = clock.Add(30 * time.Second)
	totpBody, _ := json.Marshal(mobile.VerifyTOTPRequest{Code: clientAuthenticatorCode(t, setup.Secret, clock), Label: "TOTPPhone"})
	totpResp, err := http.Post(mobileTS.URL+"/api/v1/auth/totp", "application/json", bytes.NewReader(totpBody))
	if err != nil {
		t.Fatal(err)
	}
	var authMe mobile.AuthMe
	if err := json.NewDecoder(totpResp.Body).Decode(&authMe); err != nil {
		t.Fatal(err)
	}
	_ = totpResp.Body.Close()
	if totpResp.StatusCode != http.StatusOK || !authMe.Authenticated || authMe.AuthMethod != mobile.AuthMethodTOTP {
		t.Fatalf("unexpected /api/v1/auth/totp response: status=%d body=%+v", totpResp.StatusCode, authMe)
	}
	var ck *http.Cookie
	for _, c := range totpResp.Cookies() {
		if c.Name == mobileSessionCookieName {
			ck = c
		}
	}
	if ck == nil {
		t.Fatalf("expected session cookie from /api/v1/auth/totp")
	}

	// 3. Even with UIFS mounted on "/", control-plane API paths on 4319 must still return 404 (not index.html).
	rootResp, err := http.Get(mobileTS.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	_ = rootResp.Body.Close()
	if rootResp.StatusCode != http.StatusOK || rootResp.Header.Get("Cache-Control") != "no-cache" {
		t.Fatalf("GET / on mobile port with UIFS = %d (Cache-Control=%q), want 200 with no-cache", rootResp.StatusCode, rootResp.Header.Get("Cache-Control"))
	}
	for _, tc := range []struct {
		method string
		path   string
	}{
		{http.MethodPost, "/api/v1/shutdown"},
		{http.MethodGet, "/api/v1/mobile/status"},
		{http.MethodPost, "/api/v1/mobile/pair"},
		{http.MethodGet, "/mcp"},
	} {
		req, _ := http.NewRequestWithContext(t.Context(), tc.method, mobileTS.URL+tc.path, nil)
		req.AddCookie(ck)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("with UIFS, %s %s on mobile port = %d, want 404", tc.method, tc.path, resp.StatusCode)
		}
	}

	// 4. Mid-stream active-traffic SSE revocation must close immediately (not wait 20s for keepalive).
	sseCtx, cancelSSE := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancelSSE()
	sseReq, _ := http.NewRequestWithContext(sseCtx, http.MethodGet, mobileTS.URL+"/api/v1/events", nil)
	sseReq.AddCookie(ck)
	sseResp, err := http.DefaultClient.Do(sseReq)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sseResp.Body.Close() }()
	if sseResp.StatusCode != http.StatusOK {
		t.Fatalf("SSE status = %d, want 200", sseResp.StatusCode)
	}
	sseClosed := make(chan struct{})
	go func() {
		defer close(sseClosed)
		buf := make([]byte, 512)
		for {
			if _, rerr := sseResp.Body.Read(buf); rerr != nil {
				return
			}
		}
	}()

	// Post live messages concurrently with revocation to verify WatchSession never drops wakeups.
	for i := range 3 {
		if _, err := rooms.Post(t.Context(), room.PostRequest{
			Room:   "demo",
			Handle: "codex",
			Body:   fmt.Sprintf("live-%d", i),
		}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := cli.MobileRevokeAllSessions(t.Context()); err != nil {
		t.Fatalf("MobileRevokeAllSessions: %v", err)
	}
	select {
	case <-sseClosed:
	case <-time.After(2 * time.Second):
		t.Fatalf("expected active-traffic mobile SSE to close immediately on revoke-all")
	}

	// 5. POST /api/v1/auth/logout clears cookie and revokes session.
	clock = clock.Add(30 * time.Second)
	totpBody2, _ := json.Marshal(mobile.VerifyTOTPRequest{Code: clientAuthenticatorCode(t, setup.Secret, clock), Label: "LogoutPhone"})
	login2Resp, err := http.Post(mobileTS.URL+"/api/v1/auth/totp", "application/json", bytes.NewReader(totpBody2))
	if err != nil {
		t.Fatal(err)
	}
	var ck2 *http.Cookie
	for _, c := range login2Resp.Cookies() {
		if c.Name == mobileSessionCookieName {
			ck2 = c
		}
	}
	_ = login2Resp.Body.Close()
	if ck2 == nil {
		t.Fatalf("expected cookie for logout test")
	}
	logoutReq, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, mobileTS.URL+"/api/v1/auth/logout", nil)
	logoutReq.AddCookie(ck2)
	logoutResp, err := http.DefaultClient.Do(logoutReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = logoutResp.Body.Close()
	if logoutResp.StatusCode != http.StatusOK {
		t.Fatalf("POST /api/v1/auth/logout = %d, want 200", logoutResp.StatusCode)
	}
	afterLogoutReq, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, mobileTS.URL+"/api/v1/rooms", nil)
	afterLogoutReq.AddCookie(ck2)
	afterLogoutResp, err := http.DefaultClient.Do(afterLogoutReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = afterLogoutResp.Body.Close()
	if afterLogoutResp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("request after logout = %d, want 401", afterLogoutResp.StatusCode)
	}
}
