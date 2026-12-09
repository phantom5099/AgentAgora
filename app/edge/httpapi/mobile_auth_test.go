package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/phantom5099/AgentAgora/app/domain/harness"
	"github.com/phantom5099/AgentAgora/app/domain/room"
	"github.com/phantom5099/AgentAgora/app/domain/room/sqlite"
	"github.com/phantom5099/AgentAgora/app/platform/paths"
)

type testHarnessBridge struct {
	rooms *room.Service
}

func (b *testHarnessBridge) CheckSummonTarget(ctx context.Context, roomName, handle string) (string, string, error) {
	return b.rooms.CheckSummonTarget(ctx, roomName, handle)
}

func (b *testHarnessBridge) StageSummon(ctx context.Context, in harness.StageInput) (harness.RollbackFunc, int64, error) {
	st, msg, err := b.rooms.StageSummon(ctx, room.StageSummonParams{
		Room:              in.Room,
		Handle:            in.Handle,
		CallerHandle:      in.CallerHandle,
		Driver:            in.Driver,
		ExternalSessionID: in.ExternalSessionID,
		WakePolicy:        in.WakePolicy,
		DriverMeta:        in.DriverMeta,
		CWD:               in.CWD,
		HandoffBody:       in.HandoffBody,
		ReceiptStatus:     in.ReceiptStatus,
	})
	if err != nil {
		return nil, 0, err
	}
	return func(rbCtx context.Context) error {
		return b.rooms.RollbackSummon(rbCtx, st)
	}, msg.Seq, nil
}

func (b *testHarnessBridge) BindMemberDriver(ctx context.Context, roomName, handle, drv, extSessionID, wakePolicy string, meta map[string]string) error {
	return b.rooms.BindMemberDriver(ctx, roomName, handle, drv, extSessionID, wakePolicy, meta)
}

func (b *testHarnessBridge) InspectWakeTarget(ctx context.Context, roomName, handle string) (harness.TargetCheckSnapshot, error) {
	snap, err := b.rooms.InspectWakeMember(ctx, roomName, handle)
	if err != nil {
		return harness.TargetCheckSnapshot{}, err
	}
	return harness.TargetCheckSnapshot{
		Waiting:           snap.Waiting,
		LoopGuardPaused:   snap.Room.IsLoopGuardPaused(),
		Closed:            snap.Room.Closed,
		Driver:            snap.Member.Driver,
		ExternalSessionID: snap.Member.ExternalSessionID,
		WakePolicy:        snap.Member.WakePolicy,
		CWD:               snap.Member.CWD,
		DriverMeta:        snap.Member.DriverMeta,
		ReadSeq:           snap.Member.ReadSeq,
	}, nil
}

func newMobileTestServer(t *testing.T, mobileListen string) (*Server, *room.Service, string) {
	t.Helper()
	dir := t.TempDir()
	st, err := sqlite.Open(t.Context(), ":memory:")
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	rooms := room.NewService(st)
	harnesses := harness.NewService(t.Context(), dir, &testHarnessBridge{rooms: rooms})
	t.Cleanup(harnesses.Close)
	srv := NewServer(rooms, harnesses, Options{
		DataDir:      dir,
		Host:         "127.0.0.1",
		Port:         0,
		MobileListen: mobileListen,
	})
	return srv, rooms, dir
}

func TestTOTPRFC6238VectorsAndReplayProtection(t *testing.T) {
	// Official IETF RFC 6238 Appendix B SHA-1 test secret ("12345678901234567890").
	rfcSecret := []byte("12345678901234567890")
	vectors := []struct {
		unix int64
		want string
	}{
		{59, "287082"},
		{1111111109, "081804"},
		{1111111111, "050471"},
		{1234567890, "005924"},
		{2000000000, "279037"},
	}
	for _, tc := range vectors {
		got := totpCodeAt(rfcSecret, tc.unix/30)
		if got != tc.want {
			t.Fatalf("totpCodeAt(T=%d) = %s, want %s", tc.unix, got, tc.want)
		}
	}

	dir := t.TempDir()
	store, err := newMobileAuthStore(dir)
	if err != nil {
		t.Fatalf("newMobileAuthStore: %v", err)
	}
	clock := time.Now().UTC().Truncate(time.Minute)
	store.now = func() time.Time { return clock }

	setup, err := store.StartTOTPSetup(MobileTOTPSetupRequest{Account: "my-pc"})
	if err != nil {
		t.Fatalf("StartTOTPSetup: %v", err)
	}
	if !strings.HasPrefix(setup.OTPAuthURI, "otpauth://totp/AgentAgora") || !strings.Contains(setup.OTPAuthURI, "secret="+setup.Secret) {
		t.Fatalf("unexpected otpauth URI: %s", setup.OTPAuthURI)
	}

	// Wrong code must fail confirmation and leave 2FA disabled.
	if _, err := store.ConfirmTOTPSetup(MobileTOTPConfirmRequest{Code: "000000"}); !errors.Is(err, errMobileUnauthorized) {
		t.Fatalf("expected errMobileUnauthorized for wrong confirm code, got %v", err)
	}
	if store.TOTPStatus().Enabled {
		t.Fatalf("TOTP must remain disabled after failed confirm")
	}

	rawSec, err := decodeTOTPSecret(setup.Secret)
	if err != nil {
		t.Fatalf("decodeTOTPSecret: %v", err)
	}
	confirmCode := totpCodeAt(rawSec, clock.Unix()/30)
	allow := true
	status, err := store.ConfirmTOTPSetup(MobileTOTPConfirmRequest{Code: confirmCode, AllowSummon: &allow})
	if err != nil {
		t.Fatalf("ConfirmTOTPSetup: %v", err)
	}
	if !status.Enabled || !status.AllowSummon || status.Account != "my-pc" {
		t.Fatalf("unexpected confirm status: %+v", status)
	}

	// Replaying the confirmation code immediately must be rejected.
	if _, _, err := store.VerifyTOTPAndLogin("127.0.0.1", MobileVerifyTOTPRequest{Code: confirmCode}); !errors.Is(err, errMobileUnauthorized) {
		t.Fatalf("expected replay rejection for confirm code, got %v", err)
	}

	// ±1 step tolerance: next window's code (+1 step) succeeds while still rejecting immediate replay.
	futureStepCode := totpCodeAt(rawSec, clock.Unix()/30+1)
	if _, _, err := store.VerifyTOTPAndLogin("127.0.0.1", MobileVerifyTOTPRequest{Code: futureStepCode, Label: "SkewPhone"}); err != nil {
		t.Fatalf("expected +1 step tolerance login to succeed, got %v", err)
	}
	if _, _, err := store.VerifyTOTPAndLogin("127.0.0.1", MobileVerifyTOTPRequest{Code: futureStepCode}); !errors.Is(err, errMobileUnauthorized) {
		t.Fatalf("expected replay rejection for +1 step code, got %v", err)
	}

	// Advance two 30s windows -> normal login succeeds, then immediate replay in same window fails.
	clock = clock.Add(60 * time.Second)
	loginCode := totpCodeAt(rawSec, clock.Unix()/30)
	sess, tok, err := store.VerifyTOTPAndLogin("127.0.0.1", MobileVerifyTOTPRequest{Code: loginCode, Label: "Pixel"})
	if err != nil {
		t.Fatalf("VerifyTOTPAndLogin: %v", err)
	}
	if sess.Label != "Pixel" || sess.AuthMethod != string(mobileAuthMethodTOTP) || !sess.AllowSummon {
		t.Fatalf("unexpected session: %+v", sess)
	}
	if _, _, err := store.VerifyTOTPAndLogin("127.0.0.1", MobileVerifyTOTPRequest{Code: loginCode}); !errors.Is(err, errMobileUnauthorized) {
		t.Fatalf("expected replay rejection for same login code, got %v", err)
	}

	// Reload from disk simulates daemon restart: both session and TOTP state must persist.
	reloaded, err := newMobileAuthStore(dir)
	if err != nil {
		t.Fatalf("reload store: %v", err)
	}
	reloaded.now = func() time.Time { return clock }
	if !reloaded.TOTPStatus().Enabled {
		t.Fatalf("expected TOTP to persist across restart")
	}
	if gotSess, err := reloaded.AuthenticateToken(tok.raw()); err != nil || gotSess.ID != sess.ID {
		t.Fatalf("expected session to persist across restart, got sess=%+v err=%v", gotSess, err)
	}
	if _, _, err := reloaded.VerifyTOTPAndLogin("127.0.0.1", MobileVerifyTOTPRequest{Code: loginCode}); !errors.Is(err, errMobileUnauthorized) {
		t.Fatalf("expected replay watermark to persist across restart, got %v", err)
	}

	// Disable wipes persisted secret and blocks TOTP login with errMobileForbidden.
	if _, err := reloaded.DisableTOTP(); err != nil {
		t.Fatalf("DisableTOTP: %v", err)
	}
	clock = clock.Add(30 * time.Second)
	nextCode := totpCodeAt(rawSec, clock.Unix()/30)
	if _, _, err := reloaded.VerifyTOTPAndLogin("127.0.0.1", MobileVerifyTOTPRequest{Code: nextCode}); !errors.Is(err, errMobileForbidden) {
		t.Fatalf("expected errMobileForbidden after disable, got %v", err)
	}
}

func TestTOTPPersistFailureRollsBackMemory(t *testing.T) {
	dir := t.TempDir()
	store, err := newMobileAuthStore(dir)
	if err != nil {
		t.Fatalf("newMobileAuthStore: %v", err)
	}
	clock := time.Now().UTC().Truncate(time.Minute)
	store.now = func() time.Time { return clock }

	setup, err := store.StartTOTPSetup(MobileTOTPSetupRequest{Account: "rollback-pc"})
	if err != nil {
		t.Fatalf("StartTOTPSetup: %v", err)
	}
	rawSec, err := decodeTOTPSecret(setup.Secret)
	if err != nil {
		t.Fatalf("decodeTOTPSecret: %v", err)
	}
	code := totpCodeAt(rawSec, clock.Unix()/30)

	// Point filePath to an existing directory so atomic replace deterministically fails.
	goodPath := store.filePath
	store.filePath = t.TempDir()
	if _, err := store.ConfirmTOTPSetup(MobileTOTPConfirmRequest{Code: code}); err == nil {
		t.Fatalf("expected ConfirmTOTPSetup to fail when persistence path is a directory")
	}
	if store.TOTPStatus().Enabled {
		t.Fatalf("ConfirmTOTPSetup must roll back memory state when disk persistence fails")
	}

	// Restoring valid path allows retrying the preserved pendingTOTP cleanly.
	store.filePath = goodPath
	if _, err := store.ConfirmTOTPSetup(MobileTOTPConfirmRequest{Code: code}); err != nil {
		t.Fatalf("expected retry after persistence recovery to succeed, got %v", err)
	}
	if !store.TOTPStatus().Enabled {
		t.Fatalf("expected TOTP enabled after retry")
	}

	// DisableTOTP disk failure must roll back memory so TOTP remains active.
	store.filePath = t.TempDir()
	if _, err := store.DisableTOTP(); err == nil {
		t.Fatalf("expected DisableTOTP to fail when persistence path is a directory")
	}
	if !store.TOTPStatus().Enabled {
		t.Fatalf("DisableTOTP must roll back memory state when disk persistence fails")
	}
}

func TestRedactedSecretNeverLeaksPlaintext(t *testing.T) {
	sec := newRedactedSecret("SUPER-SECRET-TOKEN-999")
	if got := fmt.Sprint(sec); got != "[REDACTED]" {
		t.Fatalf("String() = %q, want [REDACTED]", got)
	}
	if got := fmt.Sprintf("%#v", sec); got != "[REDACTED]" {
		t.Fatalf("GoString() = %q, want [REDACTED]", got)
	}
	raw, err := json.Marshal(sec)
	if err != nil || string(raw) != `"[REDACTED]"` {
		t.Fatalf("MarshalJSON() = %s err=%v, want \"[REDACTED]\"", raw, err)
	}
}

func TestMobileDualPortSecurityMatrixAndSSERevocation(t *testing.T) {
	srv, rooms, _ := newMobileTestServer(t, "127.0.0.1:4319")
	clock := time.Unix(1_700_000_000, 0).UTC()
	srv.mobileAuth.now = func() time.Time { return clock }

	if _, err := rooms.Join(t.Context(), room.JoinRequest{Room: "demo", Handle: "codex"}); err != nil {
		t.Fatalf("seed room: %v", err)
	}

	localTS := httptest.NewServer(srv.Handler())
	defer localTS.Close()
	mobileTS := httptest.NewServer(srv.MobileHandler())
	defer mobileTS.Close()

	// 1. Unauthenticated mobile API calls must return 401.
	for _, tc := range []struct {
		method string
		path   string
	}{
		{http.MethodGet, "/api/v1/rooms"},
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
	pairBody, _ := json.Marshal(MobileCreatePairRequest{
		Label:       "ReadOnlyPhone",
		AllowSummon: &allowFalse,
		BaseURL:     "https://pc.tail.ts.net",
	})
	pairResp, err := http.Post(localTS.URL+"/api/v1/mobile/pair", "application/json", bytes.NewReader(pairBody))
	if err != nil {
		t.Fatal(err)
	}
	var created MobileCreatePairResponse
	if err := json.NewDecoder(pairResp.Body).Decode(&created); err != nil {
		t.Fatal(err)
	}
	_ = pairResp.Body.Close()
	if pairResp.StatusCode != http.StatusOK || created.Code == "" || !strings.Contains(created.PairURL, "pair=") {
		t.Fatalf("unexpected pair create response: status=%d body=%+v", pairResp.StatusCode, created)
	}

	redeemBody, _ := json.Marshal(MobileRedeemPairRequest{Code: created.Code})
	redeemReq, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, mobileTS.URL+"/api/v1/auth/pair", bytes.NewReader(redeemBody))
	redeemReq.Header.Set("Content-Type", "application/json")
	redeemReq.Header.Set("X-Forwarded-Proto", "https")
	redeemResp, err := http.DefaultClient.Do(redeemReq)
	if err != nil {
		t.Fatal(err)
	}
	var me MobileAuthMeResponse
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

	// 4. Cross-origin POST on 4319 must be blocked with 403 even WITH valid cookie.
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
	pair2, err := srv.mobileAuth.CreatePairCode(MobileCreatePairRequest{Label: "AdminPhone", AllowSummon: &allowTrue})
	if err != nil {
		t.Fatal(err)
	}
	redeem2Body, _ := json.Marshal(MobileRedeemPairRequest{Code: pair2.Code})
	redeem2Resp, err := http.Post(mobileTS.URL+"/api/v1/auth/pair", "application/json", bytes.NewReader(redeem2Body))
	if err != nil {
		t.Fatal(err)
	}
	var me2 MobileAuthMeResponse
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
	var summonOut harness.SummonResponse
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

	delReq, _ := http.NewRequestWithContext(t.Context(), http.MethodDelete, localTS.URL+"/api/v1/mobile/sessions/"+me2.SessionID, nil)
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
	validPair, err := srv.mobileAuth.CreatePairCode(MobileCreatePairRequest{Label: "AfterLimit"})
	if err != nil {
		t.Fatal(err)
	}
	badBody := []byte(`{"code":"AAAAA-AAAAA"}`)
	for range mobileMaxAuthFailures {
		resp, err := http.Post(mobileTS.URL+"/api/v1/auth/pair", "application/json", bytes.NewReader(badBody))
		if err != nil {
			t.Fatal(err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("failed attempt status = %d, want 401", resp.StatusCode)
		}
	}
	goodBody, _ := json.Marshal(MobileRedeemPairRequest{Code: validPair.Code})
	limitedResp, err := http.Post(mobileTS.URL+"/api/v1/auth/pair", "application/json", bytes.NewReader(goodBody))
	if err != nil {
		t.Fatal(err)
	}
	_ = limitedResp.Body.Close()
	if limitedResp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("rate limited attempt = %d, want 429", limitedResp.StatusCode)
	}
	// After 1-minute cooldown window, valid code succeeds.
	clock = clock.Add(mobileRateWindow + time.Second)
	okAfterWait, err := http.Post(mobileTS.URL+"/api/v1/auth/pair", "application/json", bytes.NewReader(goodBody))
	if err != nil {
		t.Fatal(err)
	}
	_ = okAfterWait.Body.Close()
	if okAfterWait.StatusCode != http.StatusOK {
		t.Fatalf("post-cooldown redeem = %d, want 200", okAfterWait.StatusCode)
	}
}

func TestDualPortListenAndServeGracefulShutdown(t *testing.T) {
	srv, _, dir := newMobileTestServer(t, "127.0.0.1:0")
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		done <- srv.ListenAndServe(ctx)
	}()

	var cli *Client
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		info, err := paths.ReadDaemonInfo(dir)
		if err == nil {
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
	var me MobileAuthMeResponse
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
	rooms := room.NewService(st)
	harnesses := harness.NewService(t.Context(), dir, &testHarnessBridge{rooms: rooms})
	t.Cleanup(harnesses.Close)
	if _, err := rooms.Join(t.Context(), room.JoinRequest{Room: "demo", Handle: "codex"}); err != nil {
		t.Fatalf("seed room: %v", err)
	}

	uiFS := fstest.MapFS{
		"index.html": {Data: []byte("<!doctype html><title>AgentAgora</title>")},
	}
	srv := NewServer(rooms, harnesses, Options{
		DataDir:      dir,
		Host:         "127.0.0.1",
		Port:         0,
		MobileListen: "127.0.0.1:4319",
		UIFS:         uiFS,
	})
	clock := time.Now().UTC().Truncate(time.Minute)
	srv.mobileAuth.now = func() time.Time { return clock }

	localTS := httptest.NewServer(srv.Handler())
	defer localTS.Close()
	mobileTS := httptest.NewServer(srv.MobileHandler())
	defer mobileTS.Close()

	cli := NewClient(localTS.URL)

	// 1. Client.MobileRevokeSession must reject path-traversal / dot IDs without silently succeeding via 301->GET.
	for _, badID := range []string{"", " ", ".", "..", "a/b", "a\\b"} {
		if err := cli.MobileRevokeSession(t.Context(), badID); !errors.Is(err, errMobileInvalidInput) {
			t.Fatalf("MobileRevokeSession(%q) err = %v, want errMobileInvalidInput", badID, err)
		}
	}

	// 2. Full HTTP 2FA setup -> confirm -> /api/v1/auth/totp login -> active-flow SSE revocation + logout + revoke-all.
	setup, err := cli.MobileTOTPSetup(t.Context(), MobileTOTPSetupRequest{Account: "http-pc"})
	if err != nil {
		t.Fatalf("MobileTOTPSetup: %v", err)
	}
	rawSec, err := decodeTOTPSecret(setup.Secret)
	if err != nil {
		t.Fatalf("decodeTOTPSecret: %v", err)
	}
	confirmCode := totpCodeAt(rawSec, clock.Unix()/30)
	if _, err := cli.MobileTOTPConfirm(t.Context(), MobileTOTPConfirmRequest{Code: confirmCode}); err != nil {
		t.Fatalf("MobileTOTPConfirm: %v", err)
	}

	clock = clock.Add(30 * time.Second)
	totpBody, _ := json.Marshal(MobileVerifyTOTPRequest{Code: totpCodeAt(rawSec, clock.Unix()/30), Label: "TOTPPhone"})
	totpResp, err := http.Post(mobileTS.URL+"/api/v1/auth/totp", "application/json", bytes.NewReader(totpBody))
	if err != nil {
		t.Fatal(err)
	}
	var authMe MobileAuthMeResponse
	if err := json.NewDecoder(totpResp.Body).Decode(&authMe); err != nil {
		t.Fatal(err)
	}
	_ = totpResp.Body.Close()
	if totpResp.StatusCode != http.StatusOK || !authMe.Authenticated || authMe.AuthMethod != "totp" {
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
	if rootResp.StatusCode != http.StatusOK {
		t.Fatalf("GET / on mobile port with UIFS = %d, want 200", rootResp.StatusCode)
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
	totpBody2, _ := json.Marshal(MobileVerifyTOTPRequest{Code: totpCodeAt(rawSec, clock.Unix()/30), Label: "LogoutPhone"})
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
