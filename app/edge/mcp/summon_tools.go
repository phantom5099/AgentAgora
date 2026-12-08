// Package mcp 的跨宿主会话召入工具（room_summon）入参定义与可选注册实现。
package mcp

import (
	"context"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/phantom5099/AgentAgora/app/domain/harness"
)

// roomSummonInput 定义 room_summon 工具的跨宿主召入入参。
type roomSummonInput struct {
	Room         string `json:"room,omitempty" jsonschema:"Room name (defaults to your last joined room)"`                                                                                  // 目标房间名，缺省使用当前会话默认房间
	Handle       string `json:"handle" jsonschema:"Target @handle to assign to the newly summoned peer (e.g. 'gemini', 'codingcode', 'codex-rev')"`                                         // 分配给新召入会话的房间内句柄
	CallerHandle string `json:"caller_handle,omitempty" jsonschema:"Your handle as the summoner (defaults to your joined handle)"`                                                          // 发起召入的调用方句柄，缺省使用当前会话唯一句柄
	Driver       string `json:"driver" jsonschema:"Harness driver or alias: 'codex', 'claude', 'codingcode', 'gemini' / 'antigravity' / 'antigravity-app', 'opencode', 'agy', or 'manual'"` // 目标宿主驱动名或其声明式别名
	Prompt       string `json:"prompt" jsonschema:"Initial task instructions for the summoned session"`                                                                                     // 下发给新召入会话的初始任务提示
	CWD          string `json:"cwd,omitempty" jsonschema:"Working directory for the summoned session"`                                                                                      // 新召入会话运行时的工作目录
	Model        string `json:"model,omitempty" jsonschema:"Optional model override (e.g. 'flash', 'pro')"`                                                                                 // 可选模型覆盖参数
	BaseURL      string `json:"base_url,omitempty" jsonschema:"Optional HTTP base URL override (omit to let AgentAgora auto-discover or auto-start on host)"`                               // 可选 HTTP 驱动端点覆盖，缺省由驱动自动发现或自启
	WakePolicy   string `json:"wake_policy,omitempty" jsonschema:"'auto' (default when driver supports wake) or 'manual'"`                                                                  // 召入后成员的 L3 唤醒策略（auto 或 manual）
}

// registerSummonTools 向底层 MCP 服务端注册可选的 room_summon 跨宿主召入工具。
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
			Model:        in.Model,
			BaseURL:      in.BaseURL,
			WakePolicy:   in.WakePolicy,
		})
		return nil, resp, err
	})
}
