package mcp_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/phantom5099/AgentAgora/app/domain/harness"
	"github.com/phantom5099/AgentAgora/app/domain/room"
	"github.com/phantom5099/AgentAgora/app/domain/room/sqlite"
	agoramcp "github.com/phantom5099/AgentAgora/app/edge/mcp"
)

func TestMCPAnnotationsSharedConnectionGuardAndClose(t *testing.T) {
	st, err := sqlite.Open(t.Context(), ":memory:")
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	harnessSvc := harness.NewService(t.Context(), t.TempDir())
	defer harnessSvc.Close()
	roomSvc := room.NewService(t.Context(), st, harnessSvc)
	defer roomSvc.Shutdown()

	inst := agoramcp.New(roomSvc)

	ctx := context.Background()
	t1, t2 := sdkmcp.NewInMemoryTransports()
	srvSess, err := inst.Server.Connect(ctx, t1, nil)
	if err != nil {
		t.Fatalf("server connect: %v", err)
	}
	defer func() { _ = srvSess.Close() }()

	cli := sdkmcp.NewClient(&sdkmcp.Implementation{Name: "test-client", Version: "1.0"}, nil)
	cliSess, err := cli.Connect(ctx, t2, nil)
	if err != nil {
		t.Fatalf("client connect: %v", err)
	}
	defer func() { _ = cliSess.Close() }()

	toolsRes, err := cliSess.ListTools(ctx, nil)
	if err != nil {
		t.Fatalf("ListTools: %v", err)
	}
	if len(toolsRes.Tools) != 10 {
		t.Fatalf("expected 10 MCP tools, got %d", len(toolsRes.Tools))
	}
	for _, tl := range toolsRes.Tools {
		if tl.Annotations == nil || tl.Annotations.DestructiveHint == nil || *tl.Annotations.DestructiveHint {
			t.Fatalf("tool %s missing DestructiveHint=false", tl.Name)
		}
		if tl.Annotations.OpenWorldHint == nil || *tl.Annotations.OpenWorldHint {
			t.Fatalf("tool %s missing OpenWorldHint=false", tl.Name)
		}
	}

	// Join two handles on the same shared MCP connection -> implicit handle must be rejected.
	for _, h := range []string{"alice", "bob"} {
		res, err := cliSess.CallTool(ctx, &sdkmcp.CallToolParams{
			Name:      "room_join",
			Arguments: map[string]any{"room": "shared", "handle": h},
		})
		if err != nil || res.IsError {
			t.Fatalf("join %s failed: %v %+v", h, err, res)
		}
	}

	ambig, err := cliSess.CallTool(ctx, &sdkmcp.CallToolParams{
		Name:      "room_post",
		Arguments: map[string]any{"room": "shared", "body": "hello"},
	})
	if err == nil && (ambig == nil || !ambig.IsError) {
		t.Fatalf("expected multi-handle ambiguity error when handle omitted")
	}

	explicitPost, err := cliSess.CallTool(ctx, &sdkmcp.CallToolParams{
		Name:      "room_post",
		Arguments: map[string]any{"room": "shared", "handle": "alice", "body": "@bob hi", "wake": false},
	})
	if err != nil || explicitPost.IsError {
		t.Fatalf("explicit handle post failed: %v %+v", err, explicitPost)
	}

	// Manual summon succeeds and binds invite_prompt cleanly.
	sumRes, err := cliSess.CallTool(ctx, &sdkmcp.CallToolParams{
		Name: "room_summon",
		Arguments: map[string]any{
			"room": "shared", "caller_handle": "alice", "handle": "ext",
			"driver": "manual", "prompt": "review",
		},
	})
	if err != nil || sumRes.IsError {
		t.Fatalf("manual summon failed: %v %+v", err, sumRes)
	}

	// Follow-up post to @ext before join must report manual_invite_required (not queued_active or offline).
	postManual, err := cliSess.CallTool(ctx, &sdkmcp.CallToolParams{
		Name:      "room_post",
		Arguments: map[string]any{"room": "shared", "handle": "alice", "body": "@ext round 2 check"},
	})
	if err != nil || postManual.IsError {
		t.Fatalf("post to manual peer failed: %v %+v", err, postManual)
	}
	postManualRaw, _ := json.Marshal(postManual.StructuredContent)
	if !strings.Contains(string(postManualRaw), `"manual_invite_required"`) {
		t.Fatalf("expected manual_invite_required receipt, got %s", string(postManualRaw))
	}

	// Close room and verify default room_list excludes it.
	closeRes, err := cliSess.CallTool(ctx, &sdkmcp.CallToolParams{
		Name:      "room_close",
		Arguments: map[string]any{"room": "shared"},
	})
	if err != nil || closeRes.IsError {
		t.Fatalf("room_close failed: %v %+v", err, closeRes)
	}

	listRes, err := cliSess.CallTool(ctx, &sdkmcp.CallToolParams{
		Name:      "room_list",
		Arguments: map[string]any{},
	})
	if err != nil || listRes.IsError {
		t.Fatalf("room_list failed: %v %+v", err, listRes)
	}
	rawJSON, _ := json.Marshal(listRes.StructuredContent)
	if strings.Contains(string(rawJSON), `"shared"`) {
		t.Fatalf("expected closed room excluded from default room_list, got %s", string(rawJSON))
	}

	// Blackboard progressive disclosure via MCP: set returns meta (no value echo), room_join & room_state(list) omit value, room_state(get) paginates.
	secretPayload := "line-1-secret\nline-2-secret\nline-3-secret"
	setRes, err := cliSess.CallTool(ctx, &sdkmcp.CallToolParams{
		Name: "room_state",
		Arguments: map[string]any{
			"room": "bb-mcp", "handle": "alice", "action": "set",
			"key": "arch", "summary": "核心架构草案", "value": secretPayload,
		},
	})
	if err != nil || setRes.IsError {
		t.Fatalf("room_state set failed: %v %+v", err, setRes)
	}
	setRaw, _ := json.Marshal(setRes.StructuredContent)
	if strings.Contains(string(setRaw), "line-1-secret") || !strings.Contains(string(setRaw), `"核心架构草案"`) || !strings.Contains(string(setRaw), `"lines":3`) {
		t.Fatalf("expected room_state set to return lightweight meta without value echo, got %s", string(setRaw))
	}

	joinBB, err := cliSess.CallTool(ctx, &sdkmcp.CallToolParams{
		Name:      "room_join",
		Arguments: map[string]any{"room": "bb-mcp", "handle": "bob"},
	})
	if err != nil || joinBB.IsError {
		t.Fatalf("room_join bb-mcp failed: %v %+v", err, joinBB)
	}
	joinBBRaw, _ := json.Marshal(joinBB.StructuredContent)
	if strings.Contains(string(joinBBRaw), "line-1-secret") || !strings.Contains(string(joinBBRaw), `"核心架构草案"`) {
		t.Fatalf("expected room_join state to be lightweight index without value, got %s", string(joinBBRaw))
	}

	listBB, err := cliSess.CallTool(ctx, &sdkmcp.CallToolParams{
		Name:      "room_state",
		Arguments: map[string]any{"room": "bb-mcp"},
	})
	if err != nil || listBB.IsError {
		t.Fatalf("room_state default list failed: %v %+v", err, listBB)
	}
	listBBRaw, _ := json.Marshal(listBB.StructuredContent)
	if strings.Contains(string(listBBRaw), "line-1-secret") || !strings.Contains(string(listBBRaw), `"arch"`) {
		t.Fatalf("expected room_state list without value, got %s", string(listBBRaw))
	}

	// action='get' without key and action='list' with key must both be rejected cleanly.
	for _, badArgs := range []map[string]any{
		{"room": "bb-mcp", "action": "get"},
		{"room": "bb-mcp", "action": "list", "key": "arch"},
	} {
		badRes, badErr := cliSess.CallTool(ctx, &sdkmcp.CallToolParams{Name: "room_state", Arguments: badArgs})
		if badErr == nil && (badRes == nil || !badRes.IsError) {
			t.Fatalf("expected error for invalid room_state args %+v", badArgs)
		}
	}

	getPage1, err := cliSess.CallTool(ctx, &sdkmcp.CallToolParams{
		Name: "room_state",
		Arguments: map[string]any{
			"room": "bb-mcp", "action": "get", "key": "arch", "start_line": 1, "max_lines": 2,
		},
	})
	if err != nil || getPage1.IsError {
		t.Fatalf("room_state get page 1 failed: %v %+v", err, getPage1)
	}
	getPage1Raw, _ := json.Marshal(getPage1.StructuredContent)
	if !strings.Contains(string(getPage1Raw), "line-1-secret") || strings.Contains(string(getPage1Raw), "line-3-secret") || !strings.Contains(string(getPage1Raw), `"has_more":true`) {
		t.Fatalf("unexpected room_state paginated get page 1: %s", string(getPage1Raw))
	}
}
