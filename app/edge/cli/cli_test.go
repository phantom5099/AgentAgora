package cli_test

import (
	"context"
	"errors"
	"testing"

	"github.com/phantom5099/AgentAgora/app/domain/harness"
	"github.com/phantom5099/AgentAgora/app/domain/room"
	"github.com/phantom5099/AgentAgora/app/edge/cli"
)

type stubDaemon struct {
	stopCalled          bool
	listCalled          bool
	closeInactiveCalled bool
	closeInactiveResp   room.CloseInactiveResponse
	detailResp          room.DetailResponse
	waitResp            room.WaitResponse
}

func (s *stubDaemon) BaseURL() string { return "http://127.0.0.1:4318" }
func (s *stubDaemon) Status(context.Context) (cli.DaemonStatus, error) {
	return cli.DaemonStatus{Version: "0.3.0"}, nil
}
func (s *stubDaemon) Stop(context.Context) error { s.stopCalled = true; return nil }
func (s *stubDaemon) ListDrivers(context.Context) (harness.ListDriversResponse, error) {
	return harness.ListDriversResponse{}, nil
}
func (s *stubDaemon) SyncEnv(context.Context, map[string]string) error { return nil }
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
func (s *stubDaemon) Detail(context.Context, room.DetailRequest) (room.DetailResponse, error) {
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
func (s *stubDaemon) Summon(context.Context, harness.SummonRequest) (harness.SummonResponse, error) {
	return harness.SummonResponse{}, nil
}
func (s *stubDaemon) Tail(context.Context, string, func(room.Message)) error { return nil }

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

	// Detail supports both human summary and --json without error.
	if err := cli.RunContext(t.Context(), []string{"detail", "--data-dir", dir, "dev"}, hooks); err != nil {
		t.Fatalf("detail text mode: %v", err)
	}
	if err := cli.RunContext(t.Context(), []string{"detail", "--data-dir", dir, "--json", "dev"}, hooks); err != nil {
		t.Fatalf("detail json mode: %v", err)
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
}
