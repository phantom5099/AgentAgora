package mobile

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"
)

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
	clock := time.Now().UTC().Truncate(time.Minute)
	svc, err := NewServiceWithClock(dir, func() time.Time { return clock })
	if err != nil {
		t.Fatalf("NewServiceWithClock: %v", err)
	}

	setup, err := svc.StartTOTPSetup(TOTPSetupRequest{Account: "my-pc"})
	if err != nil {
		t.Fatalf("StartTOTPSetup: %v", err)
	}
	if !strings.HasPrefix(setup.OTPAuthURI, "otpauth://totp/AgentAgora") || !strings.Contains(setup.OTPAuthURI, "secret="+setup.Secret) {
		t.Fatalf("unexpected otpauth URI: %s", setup.OTPAuthURI)
	}

	// Wrong code must fail confirmation and leave 2FA disabled.
	if _, err := svc.ConfirmTOTPSetup(TOTPConfirmRequest{Code: "000000"}); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("expected ErrUnauthorized for wrong confirm code, got %v", err)
	}
	if svc.TOTPStatus().Enabled {
		t.Fatalf("TOTP must remain disabled after failed confirm")
	}

	rawSec, err := decodeTOTPSecret(setup.Secret)
	if err != nil {
		t.Fatalf("decodeTOTPSecret: %v", err)
	}
	confirmCode := totpCodeAt(rawSec, clock.Unix()/30)
	allow := true
	status, err := svc.ConfirmTOTPSetup(TOTPConfirmRequest{Code: confirmCode, AllowSummon: &allow})
	if err != nil {
		t.Fatalf("ConfirmTOTPSetup: %v", err)
	}
	if !status.Enabled || !status.AllowSummon || status.Account != "my-pc" {
		t.Fatalf("unexpected confirm status: %+v", status)
	}

	// Replaying the confirmation code immediately must be rejected.
	if _, _, err := svc.VerifyTOTPAndLogin("127.0.0.1", VerifyTOTPRequest{Code: confirmCode}); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("expected replay rejection for confirm code, got %v", err)
	}

	// ±1 step tolerance: next window's code (+1 step) succeeds while still rejecting immediate replay.
	futureStepCode := totpCodeAt(rawSec, clock.Unix()/30+1)
	if _, _, err := svc.VerifyTOTPAndLogin("127.0.0.1", VerifyTOTPRequest{Code: futureStepCode, Label: "SkewPhone"}); err != nil {
		t.Fatalf("expected +1 step tolerance login to succeed, got %v", err)
	}
	if _, _, err := svc.VerifyTOTPAndLogin("127.0.0.1", VerifyTOTPRequest{Code: futureStepCode}); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("expected replay rejection for +1 step code, got %v", err)
	}

	// Advance two 30s windows -> normal login succeeds, then immediate replay in same window fails.
	clock = clock.Add(60 * time.Second)
	loginCode := totpCodeAt(rawSec, clock.Unix()/30)
	me, tok, err := svc.VerifyTOTPAndLogin("127.0.0.1", VerifyTOTPRequest{Code: loginCode, Label: "Pixel"})
	if err != nil {
		t.Fatalf("VerifyTOTPAndLogin: %v", err)
	}
	if !me.Authenticated || !me.MobileMode || !me.TOTPEnabled || me.Label != "Pixel" || me.AuthMethod != AuthMethodTOTP || !me.AllowSummon {
		t.Fatalf("unexpected AuthMe: %+v", me)
	}
	if _, _, err := svc.VerifyTOTPAndLogin("127.0.0.1", VerifyTOTPRequest{Code: loginCode}); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("expected replay rejection for same login code, got %v", err)
	}

	// Reload from disk simulates daemon restart: both session and TOTP state must persist.
	reloaded, err := NewServiceWithClock(dir, func() time.Time { return clock })
	if err != nil {
		t.Fatalf("reload service: %v", err)
	}
	if !reloaded.TOTPStatus().Enabled {
		t.Fatalf("expected TOTP to persist across restart")
	}
	if gotSess, err := reloaded.AuthenticateToken(tok); err != nil || gotSess.ID != me.SessionID {
		t.Fatalf("expected session to persist across restart, got sess=%+v err=%v", gotSess, err)
	}
	if gotMe := reloaded.InspectMobileToken(tok); !gotMe.Authenticated || !gotMe.TOTPEnabled || gotMe.SessionID != me.SessionID {
		t.Fatalf("unexpected InspectMobileToken after reload: %+v", gotMe)
	}
	if unauthMe := reloaded.InspectMobileToken(""); unauthMe.Authenticated || !unauthMe.TOTPEnabled || !unauthMe.MobileMode {
		t.Fatalf("unexpected unauthenticated InspectMobileToken: %+v", unauthMe)
	}
	if _, _, err := reloaded.VerifyTOTPAndLogin("127.0.0.1", VerifyTOTPRequest{Code: loginCode}); !errors.Is(err, ErrUnauthorized) {
		t.Fatalf("expected replay watermark to persist across restart, got %v", err)
	}

	// Disable wipes persisted secret and blocks TOTP login with ErrForbidden.
	if _, err := reloaded.DisableTOTP(); err != nil {
		t.Fatalf("DisableTOTP: %v", err)
	}
	clock = clock.Add(30 * time.Second)
	nextCode := totpCodeAt(rawSec, clock.Unix()/30)
	if _, _, err := reloaded.VerifyTOTPAndLogin("127.0.0.1", VerifyTOTPRequest{Code: nextCode}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("expected ErrForbidden after disable, got %v", err)
	}
}

func TestTOTPPersistFailureRollsBackMemory(t *testing.T) {
	dir := t.TempDir()
	clock := time.Now().UTC().Truncate(time.Minute)
	svc, err := NewServiceWithClock(dir, func() time.Time { return clock })
	if err != nil {
		t.Fatalf("NewServiceWithClock: %v", err)
	}

	setup, err := svc.StartTOTPSetup(TOTPSetupRequest{Account: "rollback-pc"})
	if err != nil {
		t.Fatalf("StartTOTPSetup: %v", err)
	}
	rawSec, err := decodeTOTPSecret(setup.Secret)
	if err != nil {
		t.Fatalf("decodeTOTPSecret: %v", err)
	}
	code := totpCodeAt(rawSec, clock.Unix()/30)

	// Point filePath to an existing directory so atomic replace deterministically fails.
	goodPath := svc.filePath
	svc.filePath = t.TempDir()
	if _, err := svc.ConfirmTOTPSetup(TOTPConfirmRequest{Code: code}); err == nil {
		t.Fatalf("expected ConfirmTOTPSetup to fail when persistence path is a directory")
	}
	if svc.TOTPStatus().Enabled {
		t.Fatalf("ConfirmTOTPSetup must roll back memory state when disk persistence fails")
	}

	// Restoring valid path allows retrying the preserved pendingTOTP cleanly.
	svc.filePath = goodPath
	if _, err := svc.ConfirmTOTPSetup(TOTPConfirmRequest{Code: code}); err != nil {
		t.Fatalf("expected retry after persistence recovery to succeed, got %v", err)
	}
	if !svc.TOTPStatus().Enabled {
		t.Fatalf("expected TOTP enabled after retry")
	}

	// DisableTOTP disk failure must roll back memory so TOTP remains active.
	svc.filePath = t.TempDir()
	if _, err := svc.DisableTOTP(); err == nil {
		t.Fatalf("expected DisableTOTP to fail when persistence path is a directory")
	}
	if !svc.TOTPStatus().Enabled {
		t.Fatalf("DisableTOTP must roll back memory state when disk persistence fails")
	}

	// Failed last_seen persistence must NOT advance lastPersistedAt watermark.
	svc.filePath = goodPath
	pair, err := svc.CreatePairCode(CreatePairRequest{Label: "WatermarkPhone"})
	if err != nil {
		t.Fatalf("CreatePairCode: %v", err)
	}
	me, tok, err := svc.RedeemPairCode("127.0.0.1", RedeemPairRequest{Code: pair.Code})
	if err != nil {
		t.Fatalf("RedeemPairCode: %v", err)
	}
	initialPersisted := svc.sessions[me.SessionID.String()].lastPersistedAt
	clock = clock.Add(lastSeenPersistInterval + time.Minute)
	svc.filePath = t.TempDir()
	if _, err := svc.AuthenticateToken(tok); err != nil {
		t.Fatalf("AuthenticateToken: %v", err)
	}
	if !svc.sessions[me.SessionID.String()].lastPersistedAt.Equal(initialPersisted) {
		t.Fatalf("lastPersistedAt must not advance when disk persist fails")
	}
	svc.filePath = goodPath
	if _, err := svc.AuthenticateToken(tok); err != nil {
		t.Fatalf("AuthenticateToken retry: %v", err)
	}
	if !svc.sessions[me.SessionID.String()].lastPersistedAt.Equal(clock) {
		t.Fatalf("lastPersistedAt must advance once disk persist succeeds")
	}
}

func TestSessionIDValidationAndJSONContract(t *testing.T) {
	// SessionID rejects path traversal / dot / empty inputs and round-trips JSON cleanly.
	for _, bad := range []string{"", " ", ".", "..", "a/b", "a\\b"} {
		if _, err := ParseSessionID(bad); !errors.Is(err, ErrInvalidInput) {
			t.Fatalf("ParseSessionID(%q) err = %v, want ErrInvalidInput", bad, err)
		}
	}
	validID, err := ParseSessionID("dev_1-ok")
	if err != nil || validID.String() != "dev_1-ok" {
		t.Fatalf("ParseSessionID valid failed: id=%v err=%v", validID, err)
	}

	// AuthMe omits zero SessionID cleanly via omitzero and serializes non-zero ID as string.
	unauthRaw, err := json.Marshal(AuthMe{MobileMode: true, Authenticated: false})
	if err != nil {
		t.Fatalf("marshal unauth AuthMe: %v", err)
	}
	if strings.Contains(string(unauthRaw), "session_id") {
		t.Fatalf("expected zero SessionID omitted from AuthMe JSON, got %s", string(unauthRaw))
	}
	authRaw, err := json.Marshal(AuthMe{MobileMode: true, Authenticated: true, SessionID: validID, AuthMethod: AuthMethodTOTP})
	if err != nil {
		t.Fatalf("marshal auth AuthMe: %v", err)
	}
	if !strings.Contains(string(authRaw), `"session_id":"dev_1-ok"`) {
		t.Fatalf("expected serialized SessionID in AuthMe JSON, got %s", string(authRaw))
	}
	var decoded AuthMe
	if err := json.Unmarshal(authRaw, &decoded); err != nil || decoded.SessionID != validID {
		t.Fatalf("unmarshal AuthMe failed: decoded=%+v err=%v", decoded, err)
	}

	// ListenAddr parses valid host:port and rejects malformed addresses or out-of-range ports.
	if addr, err := ParseListenAddr("127.0.0.1:4319"); err != nil || addr.String() != "127.0.0.1:4319" {
		t.Fatalf("ParseListenAddr valid failed: addr=%v err=%v", addr, err)
	}
	for _, badAddr := range []string{"", "4319", "127.0.0.1:99999", "127.0.0.1:-1"} {
		if _, err := ParseListenAddr(badAddr); !errors.Is(err, ErrInvalidInput) {
			t.Fatalf("ParseListenAddr(%q) err = %v, want ErrInvalidInput", badAddr, err)
		}
	}
}
