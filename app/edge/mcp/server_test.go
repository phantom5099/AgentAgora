package mcp

import (
	"context"
	"testing"
	"time"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/phantom5099/AgentAgora/app/domain/room"
	"github.com/phantom5099/AgentAgora/app/domain/room/sqlite"
)

func TestRunTransportDisconnectsFallbackSessionOnCancel(t *testing.T) {
	st, err := sqlite.Open(t.Context(), ":memory:")
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	roomSvc := room.NewService(t.Context(), st, nil)
	inst := New(roomSvc)

	// Simulate a member joined under the stdio fallback session before transport exits.
	if _, err := roomSvc.Join(t.Context(), room.JoinRequest{
		Room:      "stdio-room",
		Handle:    "peer",
		SessionID: inst.fallbackSessionID,
	}); err != nil {
		t.Fatalf("Join: %v", err)
	}

	t1, t2 := sdkmcp.NewInMemoryTransports()
	runCtx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		done <- inst.runTransport(runCtx, t1)
	}()

	cli := sdkmcp.NewClient(&sdkmcp.Implementation{Name: "stdio-test", Version: "1.0"}, nil)
	cliSess, err := cli.Connect(t.Context(), t2, nil)
	if err != nil {
		cancel()
		t.Fatalf("client connect: %v", err)
	}

	cancel()
	_ = cliSess.Close()

	select {
	case rerr := <-done:
		if rerr != nil {
			t.Fatalf("runTransport returned error on cancel: %v", rerr)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("runTransport did not exit after cancel")
	}

	who, err := roomSvc.Who(t.Context(), room.WhoRequest{Room: "stdio-room", IncludeOffline: true})
	if err != nil {
		t.Fatalf("Who: %v", err)
	}
	if len(who.Members) != 1 || who.Members[0].Presence != room.PresenceOffline || who.Members[0].LeaveReason != "disconnected" {
		t.Fatalf("expected fallback session disconnected on transport exit, got %+v", who.Members)
	}
}
