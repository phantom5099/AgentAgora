package mcp

import (
	"context"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/phantom5099/AgentAgora/app/domain/harness"
)

type roomSummonInput struct {
	Room         string `json:"room,omitempty" jsonschema:"Room name (defaults to your last joined room)"`
	Handle       string `json:"handle" jsonschema:"Target @handle to assign to the newly summoned peer (e.g. 'gemini', 'codingcode', 'codex-rev')"`
	CallerHandle string `json:"caller_handle,omitempty" jsonschema:"Your handle as the summoner (defaults to your joined handle)"`
	Driver       string `json:"driver" jsonschema:"Harness driver or alias: 'codex', 'claude', 'codingcode', 'gemini' / 'antigravity' / 'antigravity-app', 'opencode', 'agy', or 'manual'"`
	Prompt       string `json:"prompt" jsonschema:"Initial task instructions for the summoned session"`
	CWD          string `json:"cwd,omitempty" jsonschema:"Working directory for the summoned session"`
	Branch       string `json:"branch,omitempty" jsonschema:"Optional git branch label"`
	Model        string `json:"model,omitempty" jsonschema:"Optional model override (e.g. 'flash', 'pro')"`
	BaseURL      string `json:"base_url,omitempty" jsonschema:"Optional HTTP base URL override (omit to let AgentAgora auto-discover or auto-start on host)"`
	WakePolicy   string `json:"wake_policy,omitempty" jsonschema:"'auto' (default when driver supports wake) or 'manual'"`
}

func (i *Instance) registerSummonTools() {
	sdkmcp.AddTool(i.Server, &sdkmcp.Tool{
		Name:        "room_summon",
		Description: "Summon a new session from another harness (e.g. 'codex', 'claude', 'codingcode', 'gemini'/'antigravity-app', 'opencode', or 'manual') into a room with preflight validation (zero ghost state on failure) and automatic external_session_id binding for L3 wakeups.",
		Annotations: localWriteAnn("Summon a new peer session into room", false),
	}, func(ctx context.Context, req *sdkmcp.CallToolRequest, in roomSummonInput) (*sdkmcp.CallToolResult, harness.SummonResponse, error) {
		sessID := i.sessionIDFor(req)
		rn, callerHandle, err := i.resolveRoomAndHandle(sessID, in.Room, in.CallerHandle, false)
		if err != nil {
			return nil, harness.SummonResponse{}, err
		}
		resp, err := i.summons.Summon(ctx, harness.SummonRequest{
			Room:         rn,
			Handle:       in.Handle,
			CallerHandle: callerHandle,
			Driver:       in.Driver,
			Prompt:       in.Prompt,
			CWD:          in.CWD,
			Branch:       in.Branch,
			Model:        in.Model,
			BaseURL:      in.BaseURL,
			WakePolicy:   in.WakePolicy,
		})
		return nil, resp, err
	})
}
