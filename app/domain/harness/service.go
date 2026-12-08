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

// RollbackFunc reverts a staged summon atomically if synchronous Phase C startup fails.
type RollbackFunc func(ctx context.Context) error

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
	StageSummon(ctx context.Context, in StageInput) (rollback RollbackFunc, msgSeq int64, err error)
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
	registry *registry
	room     RoomPort
	waker    *waker
	bgCtx    context.Context
	cancelBG context.CancelFunc
}

// NewService constructs a concrete harness service rooted at dataDir, bound to parentCtx, and wired via RoomPort.
func NewService(parentCtx context.Context, dataDir string, roomPort RoomPort) *Service {
	return newServiceWithRegistry(parentCtx, newRegistry(dataDir), roomPort)
}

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

// ProbeLocalDrivers performs an in-process driver probe (syncing current process ambient env best-effort)
// for CLI fallback when no local daemon is reachable.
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

// PersistAmbientEnv merges and persists whitelisted ambient harness environment variables into dataDir.
func PersistAmbientEnv(dataDir string, vars map[string]string) error {
	return newRegistry(dataDir).updateAmbientEnv(vars)
}

// Close cancels background contexts and waits for in-flight waker and spawn goroutines to finish cleanly.
func (s *Service) Close() {
	s.cancelBG()
	if s.waker != nil {
		s.waker.close()
	}
	if s.registry != nil {
		s.registry.wait()
	}
}

// SetOnWakeChange wires a callback notified whenever an L3 wake flight starts or finishes.
func (s *Service) SetOnWakeChange(fn func(room string)) {
	if s.waker != nil {
		s.waker.setOnChange(fn)
	}
}

// ActiveWakes returns a live in-memory snapshot of active L3 wakes for UI inspection.
func (s *Service) ActiveWakes(room string) []ActiveWake {
	if s.waker == nil {
		return []ActiveWake{}
	}
	return s.waker.activeWakes(room)
}

// ListDrivers probes all registered drivers.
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

// SyncEnv updates and persists whitelisted harness environment variables.
func (s *Service) SyncEnv(vars map[string]string) error {
	return s.registry.updateAmbientEnv(vars)
}

// EvaluateWake encapsulates all driver-specific wake rules without leaking driverSpec internals to room.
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
	if strings.TrimSpace(req.WakePolicy) != "" {
		if _, err := parseSummonWakePolicy(req.WakePolicy, false); err != nil {
			return SummonResponse{}, err
		}
	}

	rn, handle, err := s.room.CheckSummonTarget(ctx, req.Room, req.Handle)
	if err != nil {
		return SummonResponse{}, err
	}

	// Phase A: Pure validation & preflight (0 DB mutations if anything here fails).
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

	// Phase B: Stage pending offline member + handoff message.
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

	// Phase C: Start turn; roll back Phase B if startup fails synchronously before handshake.
	// Clone meta before entering the background callback so concurrent map reads/writes are impossible.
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
