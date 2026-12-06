package mcpserver

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/agentagora/agentagora/internal/broker"
	"github.com/agentagora/agentagora/internal/model"
	"github.com/agentagora/agentagora/internal/store"
)

func connectInMemoryPair(t *testing.T, b Backend, clientName string) (*mcp.ClientSession, func()) {
	t.Helper()
	inst := New(b)
	t1, t2 := mcp.NewInMemoryTransports()
	ctx := context.Background()

	ss, err := inst.Server.Connect(ctx, t1, nil)
	if err != nil {
		t.Fatalf("server connect: %v", err)
	}
	cli := mcp.NewClient(&mcp.Implementation{Name: clientName, Version: "1.0.0"}, nil)
	cs, err := cli.Connect(ctx, t2, nil)
	if err != nil {
		_ = ss.Close()
		t.Fatalf("client connect: %v", err)
	}
	cleanup := func() {
		_ = cs.Close()
		_ = ss.Close()
	}
	return cs, cleanup
}

func callToolJSON[T any](t *testing.T, cs *mcp.ClientSession, name string, args map[string]any) T {
	t.Helper()
	res, err := cs.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      name,
		Arguments: args,
	})
	if err != nil {
		t.Fatalf("CallTool %s error: %v", name, err)
	}
	if res.IsError {
		t.Fatalf("CallTool %s returned IsError=true: %+v", name, res.Content)
	}
	raw, err := json.Marshal(res.StructuredContent)
	if err != nil {
		t.Fatalf("marshal structured content for %s: %v", name, err)
	}
	var out T
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("unmarshal %s into %T: %v (raw=%s)", name, out, err, string(raw))
	}
	return out
}

func TestMCPTwoIsolatedHarnessSessionsCollaborate(t *testing.T) {
	st, err := store.Open(t.TempDir() + "/mcp.db")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	br := broker.New(st)

	agy, closeAgy := connectInMemoryPair(t, br, "antigravity")
	defer closeAgy()
	codex, closeCodex := connectInMemoryPair(t, br, "codex-cli")
	defer closeCodex()

	// Verify all 9 tools are registered
	listRes, err := agy.ListTools(context.Background(), &mcp.ListToolsParams{})
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	if len(listRes.Tools) != 10 {
		t.Fatalf("expected 10 MCP tools, got %d", len(listRes.Tools))
	}

	// Session 1 (Antigravity) creates/joins room; harness auto-detected!
	joinAgy := callToolJSON[model.JoinRoomResponse](t, agy, "room_join", map[string]any{
		"room":  "cross-harness",
		"handle": "agy",
		"topic": "Coordinate backend & tests",
		"cwd":   `C:\dev\app`,
	})
	if joinAgy.Member.Harness != "antigravity" {
		t.Fatalf("expected auto-detected harness 'antigravity', got %q", joinAgy.Member.Harness)
	}

	// Session 2 (Codex) discovers room via room_list!
	rooms := callToolJSON[model.ListRoomsResponse](t, codex, "room_list", map[string]any{})
	if len(rooms.Rooms) != 1 || rooms.Rooms[0].Name != "cross-harness" {
		t.Fatalf("codex room_list failed: %+v", rooms)
	}

	// Session 2 joins the discovered room
	joinCodex := callToolJSON[model.JoinRoomResponse](t, codex, "room_join", map[string]any{
		"room":   "cross-harness",
		"handle": "codex",
		"cwd":    `C:\dev\app`,
	})
	if joinCodex.Member.Harness != "codex-cli" || len(joinCodex.Peers) != 1 {
		t.Fatalf("codex join unexpected: %+v", joinCodex)
	}

	// Session 1 writes shared state WITHOUT repeating room/handle (remembered by session!)
	stSet := callToolJSON[model.StateResponse](t, agy, "room_state", map[string]any{
		"action": "set",
		"key":    "goal",
		"value":  "Migrate auth middleware",
	})
	if stSet.Entry == nil || stSet.Entry.Version != 1 || stSet.Entry.UpdatedBy != "agy" {
		t.Fatalf("room_state set unexpected: %+v", stSet)
	}

	// Session 1 posts to @codex WITHOUT repeating room/handle
	posted := callToolJSON[model.PostMessageResponse](t, agy, "room_post", map[string]any{
		"body": "@codex please check goal in room_state and claim internal/auth/**",
	})
	if posted.Message.Seq != 1 || len(posted.Receipts) != 1 || posted.Receipts[0].Handle != "codex" {
		t.Fatalf("room_post unexpected: %+v", posted)
	}

	// Session 2 calls room_wait WITHOUT repeating room/handle and immediately gets the queued message
	waited := callToolJSON[model.WaitResponse](t, codex, "room_wait", map[string]any{
		"timeout_sec": 3,
	})
	if waited.Status != "messages" || len(waited.Messages) != 1 || waited.Messages[0].SenderHandle != "agy" {
		t.Fatalf("room_wait unexpected: %+v", waited)
	}

	// Session 2 claims files and Session 1 sees conflict
	claim1 := callToolJSON[model.FileClaimResponse](t, codex, "file_claim", map[string]any{
		"action":   "claim",
		"patterns": []string{"internal/auth/**"},
		"reason":   "editing middleware",
	})
	if len(claim1.Conflicts) != 0 || len(claim1.Claims) != 1 {
		t.Fatalf("claim1 unexpected: %+v", claim1)
	}
	claim2 := callToolJSON[model.FileClaimResponse](t, agy, "file_claim", map[string]any{
		"action":   "claim",
		"patterns": []string{"internal/auth/jwt.go"},
	})
	if len(claim2.Conflicts) != 1 || claim2.Conflicts[0].ExistingClaim.Handle != "codex" {
		t.Fatalf("expected conflict with codex, got %+v", claim2)
	}

	// Session 1 summons a manual closed-GUI peer and gets a ready-to-paste invite prompt
	summoned := callToolJSON[model.SummonResponse](t, agy, "room_summon", map[string]any{
		"handle": "cursor-ui",
		"driver": "manual",
		"prompt": "Review UI components",
	})
	if summoned.Status != "manual_invite_required" || summoned.InvitePrompt == "" {
		t.Fatalf("unexpected manual room_summon: %+v", summoned)
	}
}

func TestMCPSharedConnectionRequiresExplicitHandle(t *testing.T) {
	st, err := store.Open(t.TempDir() + "/shared.db")
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	br := broker.New(st)

	// Single shared MCP connection (like Antigravity IDE multiplexing two tabs over one stdio server)
	shared, closeShared := connectInMemoryPair(t, br, "antigravity")
	defer closeShared()

	_ = callToolJSON[model.JoinRoomResponse](t, shared, "room_join", map[string]any{
		"room":   "shared-ide",
		"handle": "agy-a",
	})
	_ = callToolJSON[model.JoinRoomResponse](t, shared, "room_join", map[string]any{
		"room":   "shared-ide",
		"handle": "agy-b",
	})

	// Omitting handle when 2 handles share one connection MUST fail rather than impersonate
	res, err := shared.CallTool(context.Background(), &mcp.CallToolParams{
		Name:      "room_post",
		Arguments: map[string]any{"room": "shared-ide", "body": "ambiguous sender"},
	})
	if err != nil {
		t.Fatalf("unexpected transport error: %v", err)
	}
	if !res.IsError {
		t.Fatalf("expected IsError=true when handle omitted on shared multi-handle connection")
	}

	// Passing explicit handle works cleanly
	posted := callToolJSON[model.PostMessageResponse](t, shared, "room_post", map[string]any{
		"room":   "shared-ide",
		"handle": "agy-a",
		"body":   "@agy-b explicit sender works",
	})
	if posted.Message.SenderHandle != "agy-a" {
		t.Fatalf("expected sender agy-a, got %q", posted.Message.SenderHandle)
	}
}
