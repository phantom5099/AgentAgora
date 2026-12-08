// 本文件定义 harness 领域对外暴露的核心服务 Service、三阶段 Summon 编排、
// 唤醒回执评估以及供上层组合根装配的窄接口 RoomPort。
package harness

import (
	"context"
	"errors"
	"fmt"
	"log"
	"maps"
	"strings"
	"time"

	"github.com/phantom5099/AgentAgora/app/platform/paths"
)

// 领域哨兵错误在原发点分类标记，便于 HTTP/CLI 接入面准确映射状态码与提示信息。
var (
	// ErrInvalidArgument 表示调用方传入的参数缺失、格式非法或指向未知驱动。
	ErrInvalidArgument = errors.New("invalid argument")
	// ErrDriverConfig 表示本地驱动声明（如 drivers.json、正则或模板）语法或模式配置无效。
	ErrDriverConfig = errors.New("invalid driver configuration")
	// ErrDriverUnavailable 表示外部驱动依赖的二进制、环境变量或本地 HTTP 端点当前不可达。
	ErrDriverUnavailable = errors.New("driver runtime unavailable")
)

// ListDriversResponse 包装本地全部已注册驱动的存活探测结果。
type ListDriversResponse struct {
	// DaemonVersion 为响应本次探测的守护进程版本号。
	DaemonVersion string `json:"daemon_version,omitempty"`
	// Drivers 为按名称排序的驱动状态列表。
	Drivers []DriverStatus `json:"drivers"`
}

// SyncEnvRequest 承载来自 CLI、MCP 或 Sidecar 的白名单宿主环境变量同步载荷。
type SyncEnvRequest struct {
	// Env 为待合并同步的环境变量键值对（非白名单前缀键会被忽略）。
	Env map[string]string `json:"env"`
}

// SummonRequest 描述将外部 Harness 新会话召入指定房间的请求参数。
type SummonRequest struct {
	// Room 为目标协同房间名称。
	Room string `json:"room"`
	// Handle 为分配给被召入成员的房间句柄名。
	Handle string `json:"handle"`
	// CallerHandle 为可选的发起召入方句柄，用于记录交接消息发送者。
	CallerHandle string `json:"caller_handle,omitempty"`
	// Driver 为目标驱动名或别名（如 codex、claude、gemini）。
	Driver string `json:"driver"`
	// Prompt 为下发给新会话的首轮任务指令文本。
	Prompt string `json:"prompt"`
	// CWD 为被召入会话的工作目录，留空时回退至当前进程目录。
	CWD string `json:"cwd,omitempty"`
	// Model 为可选的模型覆盖参数，写入模板变量与驱动元数据。
	Model string `json:"model,omitempty"`
	// BaseURL 为可选的本地 HTTP 驱动基准地址覆盖值。
	BaseURL string `json:"base_url,omitempty"`
	// WakePolicy 为可选唤醒策略（"auto" 或 "manual"），留空时按驱动是否支持唤醒自动推导。
	WakePolicy string `json:"wake_policy,omitempty"`
}

// SummonResponse 返回三阶段召入的执行结果、绑定的外部会话 ID 与入队交接消息序号。
type SummonResponse struct {
	// DaemonVersion 为执行本次召入的守护进程版本号。
	DaemonVersion string `json:"daemon_version,omitempty"`
	// Status 为召入状态（如 "spawned"、"spawning" 或 "manual_invite_required"）。
	Status string `json:"status"`
	// Room 为规范化后的目标房间名。
	Room string `json:"room"`
	// Handle 为规范化后的被召入成员句柄。
	Handle string `json:"handle"`
	// Driver 为解析别名后的规范驱动主名称。
	Driver string `json:"driver"`
	// ExternalSessionID 为已捕获或预分配的外部会话 ID，异步捕获场景可能暂为空。
	ExternalSessionID string `json:"external_session_id,omitempty"`
	// MessageSeq 为阶段 B 写入房间的交接提示消息序号。
	MessageSeq int64 `json:"message_seq"`
	// InvitePrompt 为手动模式驱动生成的复制粘贴邀请提示词。
	InvitePrompt string `json:"invite_prompt,omitempty"`
	// Note 为补充说明信息（如后台异步绑定提示或手动操作指引）。
	Note string `json:"note,omitempty"`
}

// RollbackFunc 用于阶段 C 同步启动失败时原子回滚阶段 B 预写入的成员与交接消息。
type RollbackFunc func(ctx context.Context) error

// StageInput 通过窄接口 RoomPort 向房间域传递阶段 B 预注册所需的已校验数据。
type StageInput struct {
	// Room 为规范化后的目标房间名。
	Room string
	// Handle 为规范化后的被召入成员句柄。
	Handle string
	// CallerHandle 为可选的发起方句柄。
	CallerHandle string
	// Driver 为规范化后的驱动主名称。
	Driver string
	// ExternalSessionID 为阶段 A 已确定的预分配会话 ID（可为空）。
	ExternalSessionID string
	// WakePolicy 为已校验的唤醒策略（"auto" 或 "manual"）。
	WakePolicy string
	// DriverMeta 为绑定到成员记录的驱动元数据副本。
	DriverMeta map[string]string
	// CWD 为被召入成员的工作目录。
	CWD string
	// HandoffBody 为写入房间消息流的 "@handle <task>" 交接消息正文。
	HandoffBody string
	// ReceiptStatus 为交接消息对应的初始投递回执状态。
	ReceiptStatus string
}

// RoomPort 是 harness 域拥有的消费方窄接口，隔离与 room 域的直接包依赖。
type RoomPort interface {
	// CheckSummonTarget 校验目标房间与句柄是否允许执行召入，返回规范化名称。
	CheckSummonTarget(ctx context.Context, roomName, handle string) (normRoom, normHandle string, err error)
	// StageSummon 执行阶段 B 预注册离线成员并写入交接消息，返回回滚函数与消息序号。
	StageSummon(ctx context.Context, in StageInput) (rollback RollbackFunc, msgSeq int64, err error)
	// BindMemberDriver 将捕获到的外部会话 ID 与最新驱动元数据回写绑定到房间成员。
	BindMemberDriver(ctx context.Context, roomName, handle, drv, extSessionID, wakePolicy string, meta map[string]string) error
	// InspectWakeTarget 查询指定房间成员的实时状态快照，供 L3 唤醒前复核。
	InspectWakeTarget(ctx context.Context, roomName, handle string) (TargetCheckSnapshot, error)
}

// WakeEvalInput 携带发消息计算投递回执时所需的目标成员驱动与会话状态。
type WakeEvalInput struct {
	// Room 为规范化后的房间名。
	Room string
	// Handle 为待评估的目标成员句柄。
	Handle string
	// Driver 为目标成员绑定的驱动名。
	Driver string
	// ExternalSessionID 为目标成员绑定的外部会话 ID。
	ExternalSessionID string
	// WakePolicy 为目标成员配置的唤醒策略。
	WakePolicy string
	// HasLiveSession 标识目标成员当前是否持有未离线的活跃连接会话。
	HasLiveSession bool
	// Sender 为触发本次评估的消息发送者句柄。
	Sender string
	// Seq 为触发本次评估的消息序号。
	Seq int64
}

// WakeOutcome 表示 harness 域对单条目标回执给出的唤醒处置结论。
type WakeOutcome struct {
	// Status 为写入投递回执的状态码（如 "waking_l3"、"coalesced_l3" 或 "wake_unsupported"）。
	Status string
	// Note 为附带在回执中的诊断说明或驱动会话摘要。
	Note string
}

// Service 是 harness 领域的唯一服务入口，统筹驱动探测、环境同步、三阶段 Summon 与 L3 唤醒调度。
type Service struct {
	// registry 管理驱动声明加载、脱敏环境变量、按需自启及进程/HTTP 执行。
	registry *registry
	// room 为注入的房间域窄接口，用于召入预检、暂存回滚与唤醒复核。
	room RoomPort
	// waker 为单飞合并 L3 唤醒调度器。
	waker *waker
	// bgCtx 为服务级后台生命周期根上下文，供跨请求的异步召入与唤醒任务派生使用。
	bgCtx context.Context
	// cancelBG 取消 bgCtx，在 Service.Close 时触发全部后台任务收敛退出。
	cancelBG context.CancelFunc
}

// NewService 创建以 dataDir 为数据目录、绑定 parentCtx 生命周期并经 roomPort 协作的 harness.Service 实例。
func NewService(parentCtx context.Context, dataDir string, roomPort RoomPort) *Service {
	return newServiceWithRegistry(parentCtx, newRegistry(dataDir), roomPort)
}

// newServiceWithRegistry 使用指定 registry 构造 Service，供包内测试注入定制注册表。
func newServiceWithRegistry(parentCtx context.Context, reg *registry, roomPort RoomPort) *Service {
	if reg == nil {
		reg = newRegistry("")
	}
	bgCtx, cancelBG := context.WithCancel(parentCtx)
	var inspect wakeInspector
	if roomPort != nil {
		inspect = roomPort.InspectWakeTarget
	}
	return &Service{
		registry: reg,
		room:     roomPort,
		waker:    newWaker(bgCtx, reg, inspect),
		bgCtx:    bgCtx,
		cancelBG: cancelBG,
	}
}

// ProbeLocalDrivers 在本地守护进程不可达时执行进程内驱动探测（同时尽力同步当前进程白名单环境变量），
// 供 CLI 沙盒降级路径使用。
func ProbeLocalDrivers(ctx context.Context, dataDir string) (ListDriversResponse, error) {
	reg := newRegistry(dataDir)
	_ = reg.updateAmbientEnv(CollectAmbientEnv())
	list, err := reg.probeAll(ctx)
	if err != nil {
		return ListDriversResponse{}, err
	}
	return ListDriversResponse{
		DaemonVersion: paths.Version,
		Drivers:       list,
	}, nil
}

// PersistAmbientEnv 将白名单宿主环境变量合并并原子落盘至 dataDir 下的 ambient_env.json。
func PersistAmbientEnv(dataDir string, vars map[string]string) error {
	return newRegistry(dataDir).updateAmbientEnv(vars)
}

// Close 取消服务级后台上下文，并等待在途 L3 唤醒协程与异步召入协程安全退出。
func (s *Service) Close() {
	s.cancelBG()
	if s.waker != nil {
		s.waker.close()
	}
	if s.registry != nil {
		s.registry.wait()
	}
}

// SetOnWakeChange 注册 L3 唤醒任务开始或结束时的房间级变更通知回调。
func (s *Service) SetOnWakeChange(fn func(room string)) {
	if s.waker != nil {
		s.waker.setOnChange(fn)
	}
}

// ActiveWakes 返回当前在途 L3 唤醒的内存快照，供前端控制台实时展示。
func (s *Service) ActiveWakes(room string) []ActiveWake {
	if s.waker == nil {
		return []ActiveWake{}
	}
	return s.waker.activeWakes(room)
}

// ListDrivers 探测全部内置与用户声明驱动的当前可用状态。
func (s *Service) ListDrivers(ctx context.Context) (ListDriversResponse, error) {
	list, err := s.registry.probeAll(ctx)
	if err != nil {
		return ListDriversResponse{}, err
	}
	return ListDriversResponse{
		DaemonVersion: paths.Version,
		Drivers:       list,
	}, nil
}

// SyncEnv 更新内存中的白名单宿主环境变量，并在发生变更时原子持久化到磁盘。
func (s *Service) SyncEnv(vars map[string]string) error {
	return s.registry.updateAmbientEnv(vars)
}

// EvaluateWake 封装驱动级 L3 唤醒判定与触发逻辑，避免将 driverSpec 内部细节暴露给 room 域。
func (s *Service) EvaluateWake(in WakeEvalInput) (WakeOutcome, bool) {
	spec, err := s.registry.getSpec(in.Driver)
	if err != nil {
		if in.WakePolicy == "auto" {
			return WakeOutcome{Status: "wake_unsupported", Note: err.Error()}, true
		}
		return WakeOutcome{}, false
	}
	if spec.Mode == ModeManual {
		if in.WakePolicy == "auto" || !in.HasLiveSession {
			return WakeOutcome{
				Status: "manual_invite_required",
				Note:   "message queued; target uses manual driver",
			}, true
		}
		return WakeOutcome{}, false
	}
	if spec.Wake == nil {
		if in.WakePolicy == "auto" || !in.HasLiveSession {
			return WakeOutcome{
				Status: "wake_unsupported",
				Note:   fmt.Sprintf("driver %q does not support L3 wake; target must stay on room_wait/listen", spec.Name),
			}, true
		}
		return WakeOutcome{}, false
	}
	if in.WakePolicy != "auto" {
		return WakeOutcome{}, false
	}
	if strings.TrimSpace(in.ExternalSessionID) == "" {
		return WakeOutcome{
			Status: "uninitialized_session",
			Note:   fmt.Sprintf("message queued; target @%s has no bound external_session_id yet", in.Handle),
		}, true
	}
	status, ok := s.waker.trigger(in.Room, in.Handle, in.Sender, in.Seq)
	if !ok {
		return WakeOutcome{}, false
	}
	return WakeOutcome{
		Status: status,
		Note:   fmt.Sprintf("driver=%s session=%s", spec.Name, in.ExternalSessionID),
	}, true
}

// parseSummonWakePolicy 解析并校验召入请求中的 wake_policy，留空时依据驱动唤醒能力给默认值。
func parseSummonWakePolicy(raw string, supportsWake bool) (string, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "":
		if supportsWake {
			return "auto", nil
		}
		return "manual", nil
	case "auto":
		return "auto", nil
	case "manual":
		return "manual", nil
	default:
		return "", fmt.Errorf("%w: wake_policy must be 'auto' or 'manual', got %q", ErrInvalidArgument, raw)
	}
}

// Summon 执行三阶段会话召入流程：
// 阶段 A 完成驱动、二进制、端点与 HTTP 预检（失败零数据库写入）；
// 阶段 B 预注册无在线租约成员并写入交接消息；
// 阶段 C 启动目标回合，若同步启动窗口内失败或取消则回滚阶段 B。
func (s *Service) Summon(ctx context.Context, req SummonRequest) (SummonResponse, error) {
	if s.room == nil {
		return SummonResponse{}, errors.New("harness service has no room port configured")
	}
	drvInput := strings.TrimSpace(req.Driver)
	if drvInput == "" {
		return SummonResponse{}, fmt.Errorf("%w: driver is required", ErrInvalidArgument)
	}
	taskPrompt := strings.TrimSpace(req.Prompt)
	if taskPrompt == "" {
		return SummonResponse{}, fmt.Errorf("%w: prompt cannot be empty", ErrInvalidArgument)
	}
	if strings.TrimSpace(req.WakePolicy) != "" {
		if _, err := parseSummonWakePolicy(req.WakePolicy, false); err != nil {
			return SummonResponse{}, err
		}
	}

	rn, handle, err := s.room.CheckSummonTarget(ctx, req.Room, req.Handle)
	if err != nil {
		return SummonResponse{}, err
	}

	// 阶段 A：纯前置校验与 HTTP 预检（此阶段任意失败均不产生数据库写入）。
	prep, err := s.registry.prepareSpawn(ctx, spawnParams{
		Driver:  drvInput,
		Room:    rn,
		Handle:  handle,
		CWD:     req.CWD,
		Model:   req.Model,
		BaseURL: req.BaseURL,
		Task:    taskPrompt,
	})
	if err != nil {
		return SummonResponse{}, err
	}

	spec := prep.specDef()
	canonicalDriver := spec.Name
	wakePol, err := parseSummonWakePolicy(req.WakePolicy, spec.Wake != nil)
	if err != nil {
		return SummonResponse{}, err
	}

	meta := make(map[string]string)
	if prep.baseURL() != "" {
		meta["base_url"] = prep.baseURL()
	} else if strings.TrimSpace(req.BaseURL) != "" {
		meta["base_url"] = strings.TrimSpace(req.BaseURL)
	}
	if strings.TrimSpace(req.Model) != "" {
		meta["model"] = strings.TrimSpace(req.Model)
	}

	// 阶段 B：预注册离线待加入成员并写入交接消息。
	handoffBody := fmt.Sprintf("@%s %s", handle, taskPrompt)
	receiptStatus := "summoned"
	if spec.Mode == ModeManual {
		receiptStatus = "manual_invite_required"
	}
	preAssignedID := prep.assignedSessionID()
	rollback, msgSeq, err := s.room.StageSummon(ctx, StageInput{
		Room:              rn,
		Handle:            handle,
		CallerHandle:      req.CallerHandle,
		Driver:            canonicalDriver,
		ExternalSessionID: preAssignedID,
		WakePolicy:        wakePol,
		DriverMeta:        maps.Clone(meta),
		CWD:               req.CWD,
		HandoffBody:       handoffBody,
		ReceiptStatus:     receiptStatus,
	})
	if err != nil {
		return SummonResponse{}, err
	}

	// 阶段 C：启动外部回合；若在同步握手窗口内失败或取消则回滚阶段 B。
	// 进入后台回调前先克隆 meta，消除跨协程并发读写 map 的数据竞争风险。
	cbMeta := maps.Clone(meta)
	outcome, err := s.registry.startPreparedSpawn(ctx, s.bgCtx, prep, func(cbCtx context.Context, sid string) {
		bindCtx, cancelBind := context.WithTimeout(cbCtx, 3*time.Second)
		defer cancelBind()
		if berr := s.room.BindMemberDriver(bindCtx, rn, handle, canonicalDriver, sid, wakePol, maps.Clone(cbMeta)); berr != nil && cbCtx.Err() == nil {
			log.Printf("[harness] async bind external_session_id for @%s in #%s failed: %v", handle, rn, berr)
		}
	})
	if err != nil {
		if rollback != nil {
			rbCtx, cancelRB := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
			defer cancelRB()
			if rbErr := rollback(rbCtx); rbErr != nil {
				return SummonResponse{}, errors.Join(err, fmt.Errorf("rollback staged summon: %w", rbErr))
			}
		}
		return SummonResponse{}, err
	}

	needsBind := (outcome.ExternalSessionID != "" && outcome.ExternalSessionID != preAssignedID) ||
		(outcome.ResolvedBaseURL != "" && outcome.ResolvedBaseURL != meta["base_url"])
	if needsBind {
		bindMeta := maps.Clone(meta)
		if outcome.ResolvedBaseURL != "" {
			bindMeta["base_url"] = outcome.ResolvedBaseURL
		}
		if err := s.room.BindMemberDriver(ctx, rn, handle, canonicalDriver, outcome.ExternalSessionID, wakePol, bindMeta); err != nil {
			return SummonResponse{}, fmt.Errorf("bind member driver: %w", err)
		}
	}

	return SummonResponse{
		DaemonVersion:     paths.Version,
		Status:            outcome.Status,
		Room:              rn,
		Handle:            handle,
		Driver:            canonicalDriver,
		ExternalSessionID: outcome.ExternalSessionID,
		MessageSeq:        msgSeq,
		InvitePrompt:      outcome.InvitePrompt,
		Note:              outcome.Note,
	}, nil
}
