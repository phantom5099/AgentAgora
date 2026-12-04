package daemon

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/agentagora/agentagora/internal/broker"
	"github.com/agentagora/agentagora/internal/model"
	"github.com/agentagora/agentagora/internal/store"
)

func TestDaemonEndToEndHTTPAndSSE(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(dir + "/agora.db")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	br := broker.New(st)
	srv := NewServer(br, dir, "127.0.0.1", 0)
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	cli := NewClient(ts.URL)
	ctx := context.Background()

	if err := cli.Health(ctx); err != nil {
		t.Fatalf("health: %v", err)
	}

	// Join two isolated sessions
	j1, err := cli.JoinRoom(ctx, model.JoinRoomRequest{
		Room:      "feature-x",
		Handle:    "agy",
		SessionID: "s-agy",
		Harness:   "antigravity",
		Topic:     "Build API + CLI",
		CWD:       `C:\work\project`,
		Branch:    "main",
	})
	if err != nil || j1.Room.Name != "feature-x" {
		t.Fatalf("join agy: err=%v resp=%+v", err, j1)
	}

	j2, err := cli.JoinRoom(ctx, model.JoinRoomRequest{
		Room:      "feature-x",
		Handle:    "codex",
		SessionID: "s-codex",
		Harness:   "codex",
		CWD:       `C:\work\project`,
		Branch:    "feat/api",
	})
	if err != nil || len(j2.Peers) != 1 || j2.Peers[0].Handle != "agy" {
		t.Fatalf("join codex: err=%v peers=%+v", err, j2.Peers)
	}

	// Verify room_list
	rooms, err := cli.ListRooms(ctx, model.ListRoomsRequest{})
	if err != nil || len(rooms.Rooms) != 1 || rooms.Rooms[0].OnlineCount != 2 {
		t.Fatalf("list rooms: err=%v resp=%+v", err, rooms)
	}

	// Start SSE tail subscriber
	tailCtx, cancelTail := context.WithCancel(ctx)
	defer cancelTail()
	tailCh := make(chan model.Message, 4)
	go func() {
		_ = cli.Tail(tailCtx, "feature-x", func(m model.Message) {
			tailCh <- m
		})
	}()
	time.Sleep(50 * time.Millisecond)

	// Shared blackboard write + read
	_, err = cli.State(ctx, model.StateRequest{
		Room:   "feature-x",
		Handle: "agy",
		Action: "set",
		Key:    "contract",
		Value:  "POST /login returns JWT",
	})
	if err != nil {
		t.Fatalf("set state: %v", err)
	}
	stResp, err := cli.State(ctx, model.StateRequest{Room: "feature-x", Action: "get"})
	if err != nil || len(stResp.Entries) != 1 || stResp.Entries[0].Key != "contract" {
		t.Fatalf("get state: err=%v resp=%+v", err, stResp)
	}

	// Post message and verify SSE receives it
	postResp, err := cli.PostMessage(ctx, model.PostMessageRequest{
		Room:   "feature-x",
		Handle: "agy",
		Body:   "@codex contract written to room_state",
	})
	if err != nil || postResp.Message.Seq != 1 {
		t.Fatalf("post: err=%v resp=%+v", err, postResp)
	}

	select {
	case m := <-tailCh:
		if m.Seq != 1 || m.SenderHandle != "agy" {
			t.Fatalf("unexpected tail msg: %+v", m)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for SSE tail message")
	}

	// Disconnect session marks member offline
	if err := cli.DisconnectSession(ctx, "s-codex"); err != nil {
		t.Fatalf("disconnect: %v", err)
	}
	who, err := cli.Who(ctx, model.WhoRequest{Room: "feature-x"})
	if err != nil || len(who.Members) != 1 || who.Members[0].Handle != "agy" {
		t.Fatalf("expected only agy online after codex disconnect, got err=%v members=%+v", err, who.Members)
	}
}

func TestDaemonStreamableHTTPMCP(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(dir + "/stream.db")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	br := broker.New(st)
	srv := NewServer(br, dir, "127.0.0.1", 0)
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)

	ctx := context.Background()
	mcpURL := ts.URL + "/mcp"

	c1 := mcp.NewClient(&mcp.Implementation{Name: "antigravity", Version: "1.0"}, nil)
	s1, err := c1.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: mcpURL}, nil)
	if err != nil {
		t.Fatalf("connect streamable client 1: %v", err)
	}
	defer s1.Close()

	c2 := mcp.NewClient(&mcp.Implementation{Name: "claude-code", Version: "1.0"}, nil)
	s2, err := c2.Connect(ctx, &mcp.StreamableClientTransport{Endpoint: mcpURL}, nil)
	if err != nil {
		t.Fatalf("connect streamable client 2: %v", err)
	}
	defer s2.Close()

	// Client 1 creates room
	res1, err := s1.CallTool(ctx, &mcp.CallToolParams{
		Name:      "room_join",
		Arguments: map[string]any{"room": "http-room", "handle": "agy"},
	})
	if err != nil || res1.IsError {
		t.Fatalf("s1 room_join failed: err=%v res=%+v", err, res1)
	}

	// Client 2 discovers room via room_list
	resList, err := s2.CallTool(ctx, &mcp.CallToolParams{
		Name:      "room_list",
		Arguments: map[string]any{},
	})
	if err != nil || resList.IsError {
		t.Fatalf("s2 room_list failed: err=%v res=%+v", err, resList)
	}
	raw, _ := json.Marshal(resList.StructuredContent)
	var listOut model.ListRoomsResponse
	if err := json.Unmarshal(raw, &listOut); err != nil || len(listOut.Rooms) != 1 || listOut.Rooms[0].Name != "http-room" {
		t.Fatalf("unexpected streamable room_list: err=%v out=%+v", err, listOut)
	}
}

func TestClientAutoHealsAfterDaemonRestart(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(dir + "/heal.db")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	br := broker.New(st)
	srv1 := NewServer(br, dir, "127.0.0.1", 0)
	ts1 := httptest.NewServer(srv1.Handler())
	oldURL := ts1.URL
	ts1.Close() // Simulate daemon killed/stopped

	// Start replacement daemon on a fresh address
	srv2 := NewServer(br, dir, "127.0.0.1", 0)
	ts2 := httptest.NewServer(srv2.Handler())
	t.Cleanup(ts2.Close)

	cli := NewClient(oldURL)
	healed := false
	cli.SetAutoHeal(func(ctx context.Context) (string, error) {
		healed = true
		return ts2.URL, nil
	})

	if err := cli.Health(context.Background()); err != nil {
		t.Fatalf("expected auto-heal to succeed, got %v", err)
	}
	if !healed || cli.BaseURL() != ts2.URL {
		t.Fatalf("expected client to heal to %s, healed=%v url=%s", ts2.URL, healed, cli.BaseURL())
	}
}

