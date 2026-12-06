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

type testBridge struct {
	rooms     *room.Service
	harnesses *harness.Service
}

func (b *testBridge) CheckSummonTarget(ctx context.Context, r, h string) (string, string, error) {
	return b.rooms.CheckSummonTarget(ctx, r, h)
}
func (b *testBridge) StageSummon(ctx context.Context, in harness.StageInput) (harness.StageToken, int64, error) {
	st, msg, err := b.rooms.StageSummon(ctx, room.StageSummonParams{
		Room: in.Room, Handle: in.Handle, CallerHandle: in.CallerHandle,
		Driver: in.Driver, ExternalSessionID: in.ExternalSessionID,
		WakePolicy: in.WakePolicy, DriverMeta: in.DriverMeta,
		CWD: in.CWD, Branch: in.Branch, HandoffBody: in.HandoffBody,
	})
	return st, msg.Seq, err
}
func (b *testBridge) RollbackSummon(ctx context.Context, tok harness.StageToken) error {
	if st, ok := tok.(room.SummonStaging); ok {
		return b.rooms.RollbackSummon(ctx, st)
	}
	return nil
}
func (b *testBridge) BindMemberDriver(ctx context.Context, r, h, d, sid, wp string, meta map[string]string) error {
	return b.rooms.BindMemberDriver(ctx, r, h, d, sid, wp, meta)
}
func (b *testBridge) InspectWakeTarget(_ context.Context, _, _ string) (harness.TargetCheckSnapshot, error) {
	return harness.TargetCheckSnapshot{}, nil
}
func (b *testBridge) DispatchWake(ctx context.Context, req room.WakeDispatchRequest) (room.DeliveryReceipt, bool) {
	out, ok := b.harnesses.EvaluateWake(ctx, harness.WakeEvalInput{
		Room: req.Room, Handle: req.Member.Handle, Driver: req.Member.Driver,
		ExternalSessionID: req.Member.ExternalSessionID, WakePolicy: req.Member.WakePolicy,
		HasLiveSession: req.HasLiveSession, Sender: req.Sender, Seq: req.Seq,
	})
	if !ok {
		return room.DeliveryReceipt{}, false
	}
	return room.DeliveryReceipt{Handle: req.Member.Handle, Status: out.Status, Note: out.Note}, true
}

func TestMCPAnnotationsSharedConnectionGuardAndClose(t *testing.T) {
	st, err := sqlite.Open(":memory:")
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	defer func() { _ = st.Close() }()

	roomSvc := room.NewService(st)
	bridge := &testBridge{rooms: roomSvc}
	harnessSvc := harness.NewService(harness.NewRegistry(t.TempDir()), bridge)
	defer harnessSvc.Close()
	bridge.harnesses = harnessSvc
	roomSvc.SetWakeDispatcher(bridge)

	inst := agoramcp.New(roomSvc, harnessSvc)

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
	if len(toolsRes.Tools) != 11 {
		t.Fatalf("expected 11 MCP tools, got %d", len(toolsRes.Tools))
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
		Arguments: map[string]any{"room": "shared", "handle": "alice"},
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
}
