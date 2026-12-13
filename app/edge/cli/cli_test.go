package cli_test

import (
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/phantom5099/AgentAgora/app/domain/harness"
	"github.com/phantom5099/AgentAgora/app/domain/mobile"
	"github.com/phantom5099/AgentAgora/app/domain/room"
	"github.com/phantom5099/AgentAgora/app/edge/cli"
	"github.com/phantom5099/AgentAgora/app/edge/httpapi"
)

type stubDaemon struct {
	stopCalled          bool
	listCalled          bool
	syncEnvErr          error
	closeInactiveCalled bool
	closeInactiveResp   room.CloseInactiveResponse
	detailReq           room.DetailRequest
	detailResp          room.DetailResponse
	waitResp            room.WaitResponse
	mobileStatusCalled  bool
	pairReq             mobile.CreatePairRequest
	mobileListCalled    bool
	revokedID           mobile.SessionID
	revokedAllCalled    bool
	totpStatusCalled    bool
	totpSetupReq        mobile.TOTPSetupRequest
	totpConfirmReq      mobile.TOTPConfirmRequest
	totpDisableCalled   bool
}

func (s *stubDaemon) BaseURL() string { return "http://127.0.0.1:4318" }
func (s *stubDaemon) Status(context.Context) (httpapi.StatusResponse, error) {
	return httpapi.StatusResponse{Version: "0.3.0"}, nil
}
func (s *stubDaemon) Stop(context.Context) error { s.stopCalled = true; return nil }
func (s *stubDaemon) ListDrivers(context.Context) (harness.ListDriversResponse, error) {
	return harness.ListDriversResponse{}, nil
}
func (s *stubDaemon) SyncEnv(context.Context, map[string]string) error { return s.syncEnvErr }
func (s *stubDaemon) SyncAmbientEnv(context.Context) error             { return nil }
func (s *stubDaemon) List(context.Context, room.ListRequest) (room.ListResponse, error) {
	s.listCalled = true
	return room.ListResponse{}, nil
}
func (s *stubDaemon) Close(context.Context, room.CloseRequest) (room.CloseResponse, error) {
	return room.CloseResponse{}, nil
}
func (s *stubDaemon) CloseInactive(context.Context) (room.CloseInactiveResponse, error) {
	s.closeInactiveCalled = true
	return s.closeInactiveResp, nil
}
func (s *stubDaemon) Who(context.Context, room.WhoRequest) (room.WhoResponse, error) {
	return room.WhoResponse{}, nil
}
func (s *stubDaemon) Detail(_ context.Context, req room.DetailRequest) (room.DetailResponse, error) {
	s.detailReq = req
	return s.detailResp, nil
}
func (s *stubDaemon) Post(context.Context, room.PostRequest) (room.PostResponse, error) {
	return room.PostResponse{}, nil
}
func (s *stubDaemon) Read(context.Context, room.ReadRequest) (room.ReadResponse, error) {
	return room.ReadResponse{}, nil
}
func (s *stubDaemon) Wait(context.Context, room.WaitRequest) (room.WaitResponse, error) {
	return s.waitResp, nil
}
func (s *stubDaemon) Resume(context.Context, room.ResumeRequest) (room.ResumeResponse, error) {
	return room.ResumeResponse{}, nil
}
func (s *stubDaemon) Summon(context.Context, room.SummonRequest) (room.SummonResponse, error) {
	return room.SummonResponse{}, nil
}
func (s *stubDaemon) Tail(context.Context, string, func(room.Message)) error { return nil }
func (s *stubDaemon) MobileStatus(context.Context) (mobile.Status, error) {
	s.mobileStatusCalled = true
	return mobile.Status{Enabled: true, ListenAddr: "127.0.0.1:4319", TOTPEnabled: true, TOTPAllowSummon: true, TOTPAccount: "owner"}, nil
}
func (s *stubDaemon) MobileCreatePair(_ context.Context, req mobile.CreatePairRequest) (mobile.CreatePairResponse, error) {
	s.pairReq = req
	allow := true
	if req.AllowSummon != nil {
		allow = *req.AllowSummon
	}
	return mobile.CreatePairResponse{Code: "ABCDE-FGHIJ", Label: req.Label, AllowSummon: allow, PairURL: req.BaseURL}, nil
}
func (s *stubDaemon) MobileListSessions(context.Context) (mobile.SessionsResponse, error) {
	s.mobileListCalled = true
	sid, _ := mobile.ParseSessionID("dev1")
	return mobile.SessionsResponse{
		Sessions: []mobile.SessionView{{ID: sid, Label: "我的手机", AllowSummon: true, AuthMethod: mobile.AuthMethodTOTP}},
	}, nil
}
func (s *stubDaemon) MobileRevokeSession(_ context.Context, id mobile.SessionID) error {
	s.revokedID = id
	return nil
}
func (s *stubDaemon) MobileRevokeAllSessions(context.Context) (int, error) {
	s.revokedAllCalled = true
	return 1, nil
}
func (s *stubDaemon) MobileTOTPStatus(context.Context) (mobile.TOTPStatus, error) {
	s.totpStatusCalled = true
	return mobile.TOTPStatus{Enabled: true, AllowSummon: true, Account: "owner"}, nil
}
func (s *stubDaemon) MobileTOTPSetup(_ context.Context, req mobile.TOTPSetupRequest) (mobile.TOTPSetupResponse, error) {
	s.totpSetupReq = req
	return mobile.TOTPSetupResponse{Secret: "JBSWY3DPEHPK3PXP", OTPAuthURI: "otpauth://totp/AgentAgora:" + req.Account, Issuer: "AgentAgora", Account: req.Account}, nil
}
func (s *stubDaemon) MobileTOTPConfirm(_ context.Context, req mobile.TOTPConfirmRequest) (mobile.TOTPStatus, error) {
	s.totpConfirmReq = req
	allow := true
	if req.AllowSummon != nil {
		allow = *req.AllowSummon
	}
	return mobile.TOTPStatus{Enabled: true, AllowSummon: allow, Account: "owner"}, nil
}
func (s *stubDaemon) MobileTOTPDisable(context.Context) (mobile.TOTPStatus, error) {
	s.totpDisableCalled = true
	return mobile.TOTPStatus{Enabled: false}, nil
}

func TestStatusAndStopRespectCancellationAndExplicitURL(t *testing.T) {
	dir := t.TempDir()
	dialErr := errors.New("connection refused")
	hooks := cli.Hooks{
		Discover: func(ctx context.Context, _, _ string) (cli.Daemon, error) {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			return nil, dialErr
		},
	}

	// 1. Canceled ctx must propagate context.Canceled instead of reporting NOT RUNNING / already stopped.
	canceledCtx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := cli.RunContext(canceledCtx, []string{"status", "--data-dir", dir}, hooks); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected status to propagate context.Canceled, got %v", err)
	}
	if err := cli.RunContext(canceledCtx, []string{"stop", "--data-dir", dir}, hooks); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected stop to propagate context.Canceled, got %v", err)
	}

	// 2. Explicit --url failure must surface the error instead of printing NOT RUNNING / already stopped.
	if err := cli.RunContext(t.Context(), []string{"status", "--data-dir", dir, "--url", "http://127.0.0.1:9999"}, hooks); !errors.Is(err, dialErr) {
		t.Fatalf("expected status --url to return dialErr, got %v", err)
	}
	if err := cli.RunContext(t.Context(), []string{"stop", "--data-dir", dir, "--url", "http://127.0.0.1:9999"}, hooks); !errors.Is(err, dialErr) {
		t.Fatalf("expected stop --url to return dialErr, got %v", err)
	}

	// 3. Local discovery miss without --url succeeds cleanly as not running / already stopped.
	if err := cli.RunContext(t.Context(), []string{"status", "--data-dir", dir, "--json"}, hooks); err != nil {
		t.Fatalf("expected local status without daemon to succeed, got %v", err)
	}
	if err := cli.RunContext(t.Context(), []string{"stop", "--data-dir", dir, "--json"}, hooks); err != nil {
		t.Fatalf("expected local stop without daemon to succeed, got %v", err)
	}
}

func TestDriversFallbackAndDetailModes(t *testing.T) {
	dir := t.TempDir()
	stub := &stubDaemon{
		detailResp: room.DetailResponse{
			Room: room.Room{Name: "dev", Seq: 1, Topic: "sync"},
			State: []room.StateMeta{
				{Key: "plan", Summary: "current plan", SizeBytes: 42, Lines: 3, Version: 2, UpdatedSeq: 20},
			},
			StatePage:       1,
			StateTotalPages: 2,
			StateTotal:      20,
			StateOlderCount: 4,
		},
	}
	hooks := cli.Hooks{
		Discover: func(context.Context, string, string) (cli.Daemon, error) {
			return nil, errors.New("not running")
		},
		Ensure: func(context.Context, string, string, int) (cli.Daemon, error) {
			return stub, nil
		},
	}

	// Detail supports both human summary (including paginated state header + older footer) and --json.
	origStdout := os.Stdout
	rPipe, wPipe, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}
	os.Stdout = wPipe
	runErr := cli.RunContext(t.Context(), []string{"detail", "--data-dir", dir, "dev"}, hooks)
	_ = wPipe.Close()
	os.Stdout = origStdout
	outBytes, readErr := io.ReadAll(rPipe)
	_ = rPipe.Close()
	if runErr != nil {
		t.Fatalf("detail text mode: %v", runErr)
	}
	if readErr != nil {
		t.Fatalf("read captured stdout: %v", readErr)
	}
	outText := string(outBytes)
	for _, want := range []string{
		"State keys (20, page 1/2)",
		"seq=20",
		"... and 4 older state key(s) (next: --state-page 2, 32/page)",
	} {
		if !strings.Contains(outText, want) {
			t.Fatalf("detail output missing %q:\n%s", want, outText)
		}
	}
	if stub.detailReq.StatePage == nil || *stub.detailReq.StatePage != 1 {
		t.Fatalf("expected default detail --state-page=1, got %+v", stub.detailReq.StatePage)
	}
	if err := cli.RunContext(t.Context(), []string{"detail", "--data-dir", dir, "--state-page", "2", "--json", "dev"}, hooks); err != nil {
		t.Fatalf("detail json mode with --state-page 2: %v", err)
	}
	if stub.detailReq.StatePage == nil || *stub.detailReq.StatePage != 2 {
		t.Fatalf("expected detail --state-page=2 forwarded, got %+v", stub.detailReq.StatePage)
	}

	// Drivers falls back cleanly to local in-process probe when both Discover and Ensure fail without --url.
	offlineHooks := cli.Hooks{
		Discover: func(context.Context, string, string) (cli.Daemon, error) {
			return nil, errors.New("unreachable")
		},
		Ensure: func(context.Context, string, string, int) (cli.Daemon, error) {
			return nil, errors.New("sandbox blocked")
		},
	}
	if err := cli.RunContext(t.Context(), []string{"drivers", "--data-dir", dir, "--json"}, offlineHooks); err != nil {
		t.Fatalf("drivers local fallback failed: %v", err)
	}

	// close --all-inactive delegates directly to room domain CloseInactive without List+filter chaining.
	stub.closeInactiveResp = room.CloseInactiveResponse{Closed: []string{"idle"}}
	if err := cli.RunContext(t.Context(), []string{"close", "--data-dir", dir, "--all-inactive", "--json"}, hooks); err != nil {
		t.Fatalf("close --all-inactive failed: %v", err)
	}
	if !stub.closeInactiveCalled || stub.listCalled {
		t.Fatalf("expected close --all-inactive to invoke CloseInactive directly without List, got closeInactive=%v list=%v", stub.closeInactiveCalled, stub.listCalled)
	}

	// Explicit env-sync must fail hard when daemon SyncEnv returns an error (not downgraded to best-effort warning).
	t.Setenv("ANTIGRAVITY_LS_ADDRESS", "127.0.0.1:45678")
	syncFailErr := errors.New("sync endpoint failed")
	failStub := &stubDaemon{syncEnvErr: syncFailErr}
	failHooks := cli.Hooks{
		Discover: func(context.Context, string, string) (cli.Daemon, error) {
			return failStub, nil
		},
	}
	if err := cli.RunContext(t.Context(), []string{"env-sync", "--data-dir", dir}, failHooks); !errors.Is(err, syncFailErr) {
		t.Fatalf("expected explicit env-sync to propagate SyncEnv error, got %v", err)
	}

	// Sidecar mode syncs once and exits cleanly when its context cancels (e.g. signal or parent exit).
	sidecarCtx, cancelSidecar := context.WithCancel(t.Context())
	sidecarStub := &stubDaemon{}
	synced := make(chan struct{})
	var syncedOnce sync.Once
	sidecarHooks := cli.Hooks{
		Discover: func(context.Context, string, string) (cli.Daemon, error) {
			syncedOnce.Do(func() { close(synced) })
			return sidecarStub, nil
		},
	}
	sidecarDone := make(chan error, 1)
	go func() {
		sidecarDone <- cli.RunContext(sidecarCtx, []string{"env-sync", "--sidecar", "--interval", "5", "--data-dir", dir}, sidecarHooks)
	}()
	select {
	case <-synced:
	case <-time.After(2 * time.Second):
		cancelSidecar()
		t.Fatalf("timed out waiting for env-sync --sidecar initial sync")
	}
	cancelSidecar()
	select {
	case err := <-sidecarDone:
		if err != nil {
			t.Fatalf("expected env-sync --sidecar to exit cleanly on cancel, got %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for env-sync --sidecar to exit on cancel")
	}
}

func TestMobileCLISubcommands(t *testing.T) {
	dir := t.TempDir()
	stub := &stubDaemon{}
	hooks := cli.Hooks{
		Discover: func(context.Context, string, string) (cli.Daemon, error) {
			return stub, nil
		},
	}

	cases := [][]string{
		{"mobile", "status", "--data-dir", dir, "--json"},
		{"mobile", "pair", "--data-dir", dir, "--label", "Phone", "--allow-summon=false", "--base-url", "https://pc.ts.net", "--json"},
		{"mobile", "list", "--data-dir", dir, "--json"},
		{"mobile", "revoke", "--data-dir", dir, "--json", "dev1"},
		{"mobile", "revoke", "--data-dir", dir, "--all", "--json"},
		{"mobile", "totp", "status", "--data-dir", dir, "--json"},
		{"mobile", "totp", "setup", "--data-dir", dir, "--account", "pc", "--json"},
		{"mobile", "totp", "confirm", "--data-dir", dir, "--code", "123456", "--allow-summon=false", "--json"},
		{"mobile", "totp", "disable", "--data-dir", dir, "--json"},
	}
	for _, args := range cases {
		if err := cli.RunContext(t.Context(), args, hooks); err != nil {
			t.Fatalf("cli %v failed: %v", args, err)
		}
	}
	if !stub.mobileStatusCalled || !stub.mobileListCalled || !stub.revokedAllCalled || !stub.totpStatusCalled || !stub.totpDisableCalled {
		t.Fatalf("expected all mobile CLI hooks to be invoked: %+v", stub)
	}
	if stub.pairReq.Label != "Phone" || stub.pairReq.AllowSummon == nil || *stub.pairReq.AllowSummon || stub.pairReq.BaseURL != "https://pc.ts.net" {
		t.Fatalf("unexpected pair req: %+v", stub.pairReq)
	}
	if stub.revokedID.String() != "dev1" || stub.totpSetupReq.Account != "pc" || stub.totpConfirmReq.Code != "123456" || stub.totpConfirmReq.AllowSummon == nil || *stub.totpConfirmReq.AllowSummon {
		t.Fatalf("unexpected revoke/totp args: id=%q setup=%+v confirm=%+v",
			stub.revokedID, stub.totpSetupReq, stub.totpConfirmReq)
	}

	if err := cli.RunContext(t.Context(), []string{"mobile", "totp", "confirm", "--data-dir", dir}, hooks); err == nil {
		t.Fatalf("expected error when totp confirm misses --code")
	}
	if err := cli.RunContext(t.Context(), []string{"mobile", "revoke", "--data-dir", dir}, hooks); err == nil {
		t.Fatalf("expected error when mobile revoke misses session-id and --all")
	}
	for _, badID := range []string{".", "..", "a/b"} {
		if err := cli.RunContext(t.Context(), []string{"mobile", "revoke", "--data-dir", dir, badID}, hooks); !errors.Is(err, mobile.ErrInvalidInput) {
			t.Fatalf("expected CLI to reject invalid session id %q with mobile.ErrInvalidInput, got %v", badID, err)
		}
	}
}
