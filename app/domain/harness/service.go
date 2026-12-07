package harness

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/phantom5099/AgentAgora/app/platform/paths"
)

// Domain sentinel errors classified at the origin so HTTP/CLI edges map failure causes accurately.
var (
	ErrInvalidArgument   = errors.New("invalid argument")
	ErrDriverConfig      = errors.New("invalid driver configuration")
	ErrDriverUnavailable = errors.New("driver runtime unavailable")
)

// ListDriversResponse wraps probed driver availability statuses.
type ListDriversResponse struct {
	DaemonVersion string         `json:"daemon_version,omitempty"`
	Drivers       []DriverStatus `json:"drivers"`
}

// SyncEnvRequest carries whitelisted harness environment variables from CLI/MCP/Sidecar bridges.
type SyncEnvRequest struct {
	Env map[string]string `json:"env"`
}

// SummonRequest asks AgentAgora to spawn or invite a peer harness session into a room.
type SummonRequest struct {
	Room         string `json:"room"`
	Handle       string `json:"handle"`
	CallerHandle string `json:"caller_handle,omitempty"`
	Driver       string `json:"driver"`
	Prompt       string `json:"prompt"`
	CWD          string `json:"cwd,omitempty"`
	Model        string `json:"model,omitempty"`
	BaseURL      string `json:"base_url,omitempty"`
	WakePolicy   string `json:"wake_policy,omitempty"`
}

// SummonResponse reports 3-phase summon status, bound external session ID, and queued message seq.
type SummonResponse struct {
	DaemonVersion     string `json:"daemon_version,omitempty"`
	Status            string `json:"status"`
	Room              string `json:"room"`
	Handle            string `json:"handle"`
	Driver            string `json:"driver"`
	ExternalSessionID string `json:"external_session_id,omitempty"`
	MessageSeq        int64  `json:"message_seq"`
	InvitePrompt      string `json:"invite_prompt,omitempty"`
	Note              string `json:"note,omitempty"`
}

// StageToken is an opaque rollback handle returned by RoomPort.StageSummon.
type StageToken any

// StageInput passes validated summon registration data across the narrow RoomPort seam.
type StageInput struct {
	Room              string
	Handle            string
	CallerHandle      string
	Driver            string
	ExternalSessionID string
	WakePolicy        string
	DriverMeta        map[string]string
	CWD               string
	HandoffBody       string
	ReceiptStatus     string
}

// RoomPort is the narrow consumer-owned interface through which harness coordinates with room state.
type RoomPort interface {
	CheckSummonTarget(ctx context.Context, roomName, handle string) (normRoom, normHandle string, err error)
	StageSummon(ctx context.Context, in StageInput) (token StageToken, msgSeq int64, err error)
	RollbackSummon(ctx context.Context, token StageToken) error
	BindMemberDriver(ctx context.Context, roomName, handle, drv, extSessionID, wakePolicy string, meta map[string]string) error
	InspectWakeTarget(ctx context.Context, roomName, handle string) (TargetCheckSnapshot, error)
}

// WakeEvalInput carries member driver state evaluated during message post receipt calculation.
type WakeEvalInput struct {
	Room              string
	Handle            string
	Driver            string
	ExternalSessionID string
	WakePolicy        string
	HasLiveSession    bool
	Sender            string
	Seq               int64
}

// WakeOutcome returns the exact delivery receipt disposition decided by the harness domain.
type WakeOutcome struct {
	Status string
	Note   string
}

// Service owns driver probing, ambient env sync, 3-phase summon, and L3 wakeup dispatch.
type Service struct {
	registry *Registry
	room     RoomPort
	waker    *Waker
	bgCtx    context.Context
	cancelBG context.CancelFunc
}

// NewService constructs a concrete harness service bound to parentCtx and wired to room via RoomPort.
func NewService(parentCtx context.Context, registry *Registry, roomPort RoomPort) *Service {
	if registry == nil {
		registry = NewRegistry("")
	}
	bgCtx, cancelBG := context.WithCancel(parentCtx)
	var inspect WakeInspector
	if roomPort != nil {
		inspect = roomPort.InspectWakeTarget
	}
	return &Service{
		registry: registry,
		room:     roomPort,
		waker:    NewWaker(bgCtx, registry, inspect),
		bgCtx:    bgCtx,
		cancelBG: cancelBG,
	}
}

func (s *Service) Close() {
	s.cancelBG()
	if s.waker != nil {
		s.waker.Close()
	}
}

func (s *Service) Registry() *Registry { return s.registry }

// SetOnWakeChange wires a callback notified whenever an L3 wake flight starts or finishes.
func (s *Service) SetOnWakeChange(fn func(room string)) {
	if s.waker != nil {
		s.waker.SetOnChange(fn)
	}
}

// ActiveWakes returns a live in-memory snapshot of active L3 wakes for UI inspection.
func (s *Service) ActiveWakes(room string) []ActiveWake {
	if s.waker == nil {
		return []ActiveWake{}
	}
	return s.waker.ActiveWakes(room)
}

// ListDrivers probes all registered drivers.
func (s *Service) ListDrivers(ctx context.Context) (ListDriversResponse, error) {
	list, err := s.registry.ProbeAll(ctx)
	if err != nil {
		return ListDriversResponse{}, err
	}
	return ListDriversResponse{
		DaemonVersion: paths.Version,
		Drivers:       list,
	}, nil
}

// SyncEnv updates and persists whitelisted harness environment variables.
func (s *Service) SyncEnv(vars map[string]string) error {
	return s.registry.UpdateAmbientEnv(vars)
}

// EvaluateWake encapsulates all driver-specific wake rules without leaking DriverSpec internals to room.
func (s *Service) EvaluateWake(in WakeEvalInput) (WakeOutcome, bool) {
	spec, err := s.registry.GetSpec(in.Driver)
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
	status := s.waker.Trigger(in.Room, in.Handle, in.Sender, in.Seq)
	return WakeOutcome{
		Status: status,
		Note:   fmt.Sprintf("driver=%s session=%s", spec.Name, in.ExternalSessionID),
	}, true
}

// Summon executes 3-phase session summoning:
// Phase A validates driver/binaries/endpoints/preflights with zero DB writes;
// Phase B stages pending offline membership and handoff message;
// Phase C launches the target turn and rolls back Phase B on synchronous startup failure.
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

	rn, handle, err := s.room.CheckSummonTarget(ctx, req.Room, req.Handle)
	if err != nil {
		return SummonResponse{}, err
	}

	// Phase A: Pure validation & preflight (0 DB mutations if anything here fails).
	prep, err := s.registry.PrepareSpawn(ctx, SpawnParams{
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

	canonicalDriver := prep.Spec.Name
	wakePol := strings.ToLower(strings.TrimSpace(req.WakePolicy))
	if wakePol != "auto" && wakePol != "manual" {
		if prep.Spec.Wake != nil {
			wakePol = "auto"
		} else {
			wakePol = "manual"
		}
	}

	meta := make(map[string]string)
	if prep.ResolvedURL != "" {
		meta["base_url"] = prep.ResolvedURL
	} else if strings.TrimSpace(req.BaseURL) != "" {
		meta["base_url"] = strings.TrimSpace(req.BaseURL)
	}
	if strings.TrimSpace(req.Model) != "" {
		meta["model"] = strings.TrimSpace(req.Model)
	}

	// Phase B: Stage pending offline member + handoff message.
	handoffBody := fmt.Sprintf("@%s %s", handle, taskPrompt)
	receiptStatus := "summoned"
	if prep.Spec.Mode == ModeManual {
		receiptStatus = "manual_invite_required"
	}
	stageToken, msgSeq, err := s.room.StageSummon(ctx, StageInput{
		Room:              rn,
		Handle:            handle,
		CallerHandle:      req.CallerHandle,
		Driver:            canonicalDriver,
		ExternalSessionID: prep.PreAssignedID,
		WakePolicy:        wakePol,
		DriverMeta:        meta,
		CWD:               req.CWD,
		HandoffBody:       handoffBody,
		ReceiptStatus:     receiptStatus,
	})
	if err != nil {
		return SummonResponse{}, err
	}

	// Phase C: Start turn; roll back Phase B if startup fails synchronously before handshake.
	outcome, err := s.registry.StartPreparedSpawn(ctx, s.bgCtx, prep, func(cbCtx context.Context, sid string) {
		bindCtx, cancelBind := context.WithTimeout(cbCtx, 3*time.Second)
		defer cancelBind()
		if berr := s.room.BindMemberDriver(bindCtx, rn, handle, canonicalDriver, sid, wakePol, meta); berr != nil && cbCtx.Err() == nil {
			log.Printf("[harness] async bind external_session_id for @%s in #%s failed: %v", handle, rn, berr)
		}
	})
	if err != nil {
		rbCtx, cancelRB := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
		defer cancelRB()
		if rbErr := s.room.RollbackSummon(rbCtx, stageToken); rbErr != nil {
			return SummonResponse{}, errors.Join(err, fmt.Errorf("rollback staged summon: %w", rbErr))
		}
		return SummonResponse{}, err
	}

	if outcome.ResolvedBaseURL != "" || outcome.ExternalSessionID != "" {
		if outcome.ResolvedBaseURL != "" {
			meta["base_url"] = outcome.ResolvedBaseURL
		}
		if err := s.room.BindMemberDriver(ctx, rn, handle, canonicalDriver, outcome.ExternalSessionID, wakePol, meta); err != nil {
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
