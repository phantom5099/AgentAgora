// 本文件实现外部会话的召入预检、同步/迟到互斥握手状态机启动与 L3 唤醒调度（均为包内私有实现）。
package harness

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"github.com/phantom5099/AgentAgora/app/domain/driver"
	"github.com/phantom5099/AgentAgora/app/platform/lockscope"
)

// 后台召入回合与同步握手窗口的默认超时常量。
const (
	// defaultSpawnTurnTimeout 为单次后台召入回合的默认硬超时上界。
	defaultSpawnTurnTimeout = 15 * time.Minute
	// defaultSpawnSyncWindow 为无预分配 ID 时等待外部会话 ID 同步返回的默认窗口时长。
	defaultSpawnSyncWindow = 4 * time.Second
	// defaultSpawnPreAssignedWindow 为存在预分配 ID 时确认同步启动无即时失败或更正 ID 的默认窗口时长。
	defaultSpawnPreAssignedWindow = 250 * time.Millisecond
)

// preparedSpawn 表示通过全部外部预检、可立即启动的可执行或 HTTP 召入计划。
type preparedSpawn struct {
	// spec 为单次解析得到的目标驱动声明。
	spec driverSpec
	// actionMode 为本次启动实际生效的执行模式（ModeExec 或 ModeHTTP）。
	actionMode DriverMode
	// resolvedBin 为 ModeExec 下已定位的可执行文件路径。
	resolvedBin string
	// resolvedURL 为 ModeHTTP 下解析得到的基准地址。
	resolvedURL string
	// preAssignedID 为通过 generated_uuid 提前生成的外部会话 ID。
	preAssignedID string
	// td 为已填充环境变量与模板参数的渲染上下文。
	td templateData
}

// spawnSessionState 建模外部召入握手过程中会话 ID 交付所有权的互斥状态机。
type spawnSessionState uint8

// spawnSessionState 的全部合法互斥状态常量。
const (
	// spawnStateSyncWaiting 表示同步握手窗口仍开放，尚未收到外部流确认的新会话 ID。
	spawnStateSyncWaiting spawnSessionState = iota
	// spawnStateBackground 表示同步窗口已返回（预分配 ID 或 spawning），等待后台流迟到产出新 ID 并交由回调绑定。
	spawnStateBackground
	// spawnStateConfirmed 表示已完成唯一一次新会话 ID 交付（同步或迟到其一），后续重复或滞后 ID 均忽略。
	spawnStateConfirmed
	// spawnStateCanceled 表示同步握手窗口失败或取消，已封死全部迟到回调并中止后台回合。
	spawnStateCanceled
)

// effectiveActionMode 解析单个动作生效的执行模式（未覆盖时继承驱动主模式）。
func effectiveActionMode(spec driverSpec, act *actionSpec) DriverMode {
	if act != nil && act.Mode != "" {
		return act.Mode
	}
	return spec.Mode
}

// pickCandidates 优先返回非空的动作级可执行文件候选列表，否则回退至驱动级候选列表。
func pickCandidates(primary, fallback []string) []string {
	if len(primary) > 0 {
		return primary
	}
	return fallback
}

// prepareSpawnSpec 基于单次已解析的 spec，在零外部回合启动副作用的前提下完成环境与端点探活、
// 正则语法校验及可执行文件定位。
func (s *Service) prepareSpawnSpec(ctx context.Context, spec driverSpec, p driver.SpawnInput) (preparedSpawn, error) {
	env := s.mergedEnv()
	if err := checkDriverEnv(ctx, spec, env); err != nil {
		return preparedSpawn{}, err
	}
	for _, act := range []*actionSpec{spec.Spawn, spec.Wake} {
		if act != nil {
			if act.ExtractRegex != "" {
				if _, err := compileExtractRegex(act.ExtractRegex); err != nil {
					return preparedSpawn{}, err
				}
			}
			if act.Fallback != nil && act.Fallback.ExtractRegex != "" {
				if _, err := compileExtractRegex(act.Fallback.ExtractRegex); err != nil {
					return preparedSpawn{}, err
				}
			}
		}
	}

	actMode := effectiveActionMode(spec, spec.Spawn)
	var resolvedBin string
	var baseURL string
	var err error
	switch actMode {
	case ModeExec:
		resolvedBin, err = resolveBinary(pickCandidates(spec.Spawn.BinCandidates, spec.BinCandidates), env)
		if err != nil {
			return preparedSpawn{}, err
		}
	case ModeHTTP:
		var dialAddr string
		baseURL, dialAddr, err = resolveHTTPBaseURL(spec.Name, p.BaseURL, spec.DefaultBaseURL)
		if err != nil {
			return preparedSpawn{}, err
		}
		if dialAddr != "" && !checkEndpointTCP(ctx, dialAddr) {
			if cerr := ctx.Err(); cerr != nil {
				return preparedSpawn{}, cerr
			}
			return preparedSpawn{}, fmt.Errorf("%w: driver %q HTTP endpoint %s is unreachable", ErrDriverUnavailable, spec.Name, baseURL)
		}
	case ModeManual:
		return preparedSpawn{}, fmt.Errorf("%w: unsupported spawn action mode %q for driver %q", ErrDriverConfig, actMode, spec.Name)
	default:
		return preparedSpawn{}, fmt.Errorf("%w: unsupported spawn action mode %q for driver %q", ErrDriverConfig, actMode, spec.Name)
	}

	uuid := newUUIDv4()
	var preID string
	if spec.Spawn.SessionIDSource == "generated_uuid" {
		preID = uuid
	}

	return preparedSpawn{
		spec:          spec,
		actionMode:    actMode,
		resolvedBin:   resolvedBin,
		resolvedURL:   baseURL,
		preAssignedID: preID,
		td: templateData{
			Room:    p.Room,
			Handle:  p.Handle,
			CWD:     strings.TrimSpace(p.CWD),
			UUID:    uuid,
			Prompt:  p.Prompt,
			BaseURL: baseURL,
			Model:   strings.TrimSpace(p.Model),
			Env:     env,
		},
	}, nil
}

// startPreparedSpawn 在派生自 backgroundCtx 的后台协程中启动召入回合，
// 通过 spawnSessionState 保证预分配、同步确认与迟到确认三者至多交付一次新会话 ID；
// 同步窗口失败或取消时置为 spawnStateCanceled 封死迟到回调并中止后台回合。
func (s *Service) startPreparedSpawn(reqCtx, backgroundCtx context.Context, prep preparedSpawn, onLateSessionID func(context.Context, string)) (string, error) {
	sidCh := make(chan string, 1)
	errCh := make(chan error, 1)
	var (
		sidMu sync.Mutex
		state = spawnStateSyncWaiting
	)
	reportSID := func(cbCtx context.Context, id string) {
		id = strings.TrimSpace(id)
		if id == "" || id == prep.preAssignedID {
			return
		}
		var prev spawnSessionState
		lockscope.Do(&sidMu, func() {
			prev = state
			if prev == spawnStateSyncWaiting || prev == spawnStateBackground {
				state = spawnStateConfirmed
			}
		})
		switch prev {
		case spawnStateSyncWaiting:
			sidCh <- id
		case spawnStateBackground:
			if onLateSessionID != nil {
				onLateSessionID(cbCtx, id)
			}
		case spawnStateConfirmed, spawnStateCanceled:
		}
	}

	spawnCtx, cancelSpawn := context.WithCancel(backgroundCtx)
	abortSync := func() {
		lockscope.Do(&sidMu, func() { state = spawnStateCanceled })
		cancelSpawn()
	}

	var run func(context.Context, func(string)) error
	switch prep.actionMode {
	case ModeExec:
		run = func(runCtx context.Context, onID func(string)) error {
			return s.runExecAction(runCtx, prep.resolvedBin, *prep.spec.Spawn, prep.td, onID)
		}
	case ModeHTTP:
		run = func(runCtx context.Context, onID func(string)) error {
			return s.runHTTPAction(runCtx, *prep.spec.Spawn, prep.td, onID)
		}
	case ModeManual:
		abortSync()
		return "", fmt.Errorf("%w: unsupported driver action mode %q", ErrDriverConfig, prep.actionMode)
	default:
		abortSync()
		return "", fmt.Errorf("%w: unsupported driver action mode %q", ErrDriverConfig, prep.actionMode)
	}

	s.wg.Add(1)
	go func() {
		defer s.wg.Done()
		turnCtx, cancelTurn := context.WithTimeout(spawnCtx, s.spawnTurnTimeout)
		defer func() {
			cancelTurn()
			cancelSpawn()
		}()
		if err := run(turnCtx, func(id string) { reportSID(turnCtx, id) }); err != nil {
			if spawnCtx.Err() == nil {
				log.Printf("[harness] spawn %s failed for @%s in #%s (driver=%s): %v",
					prep.actionMode, prep.td.Handle, prep.td.Room, prep.spec.Name, err)
			}
			select {
			case errCh <- err:
			default:
			}
		}
	}()

	syncWait := s.spawnSyncWindow
	if prep.preAssignedID != "" {
		syncWait = s.spawnPreAssignedWindow
	}
	waitTimer := time.NewTimer(syncWait)
	defer waitTimer.Stop()
	select {
	case sid := <-sidCh:
		return sid, nil
	case err := <-errCh:
		abortSync()
		return "", err
	case <-waitTimer.C:
		var confirmed bool
		lockscope.Do(&sidMu, func() {
			if state == spawnStateConfirmed {
				confirmed = true
				return
			}
			state = spawnStateBackground
		})
		if confirmed {
			return <-sidCh, nil
		}
		return prep.preAssignedID, nil
	case <-reqCtx.Done():
		abortSync()
		return "", reqCtx.Err()
	}
}

// wake 同步执行一次外部会话 L3 唤醒投递，支持 exec 备用命令回退。
func (s *Service) wake(ctx context.Context, p driver.WakeInput) error {
	spec, err := s.getSpec(p.Driver)
	if err != nil {
		return err
	}
	if spec.Wake == nil {
		return fmt.Errorf("%w: driver %q does not support L3 wake", ErrDriverUnavailable, spec.Name)
	}
	if strings.TrimSpace(p.SessionID) == "" {
		return fmt.Errorf("%w: cannot L3 wake @%s: missing external_session_id", ErrInvalidArgument, p.Handle)
	}

	env := s.mergedEnv()
	if err := checkDriverEnv(ctx, spec, env); err != nil {
		return err
	}

	actMode := effectiveActionMode(spec, spec.Wake)
	var baseURL string
	if actMode == ModeHTTP {
		baseURL, _, err = resolveHTTPBaseURL(spec.Name, p.BaseURL, spec.DefaultBaseURL)
		if err != nil {
			return err
		}
	}

	td := templateData{
		Room:      p.Room,
		Handle:    p.Handle,
		CWD:       p.CWD,
		SessionID: p.SessionID,
		Prompt:    p.Prompt,
		BaseURL:   baseURL,
		Model:     strings.TrimSpace(p.Model),
		Env:       env,
	}

	switch actMode {
	case ModeExec:
		bin, berr := resolveBinary(pickCandidates(spec.Wake.BinCandidates, spec.BinCandidates), env)
		if berr != nil {
			return berr
		}
		err := s.runExecAction(ctx, bin, *spec.Wake, td, nil)
		fallback := spec.Wake.Fallback
		if err == nil || fallback == nil || ctx.Err() != nil {
			return err
		}
		if when := spec.Wake.fallbackWhen; when != nil && !when(td.SessionID, err) {
			return err
		}
		if len(fallback.BinCandidates) > 0 {
			if resolved, rerr := resolveBinary(fallback.BinCandidates, env); rerr == nil {
				bin = resolved
			}
		}
		return s.runExecAction(ctx, bin, *fallback, td, nil)

	case ModeHTTP:
		return s.runHTTPAction(ctx, *spec.Wake, td, nil)

	case ModeManual:
		return fmt.Errorf("%w: driver %q action mode %q cannot wake", ErrDriverConfig, spec.Name, actMode)

	default:
		return fmt.Errorf("%w: driver %q action mode %q cannot wake", ErrDriverConfig, spec.Name, actMode)
	}
}

// newUUIDv4 使用加密随机源生成标准 RFC 4122 版本 4 UUID 字符串。
func newUUIDv4() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%s-%s-%s-%s-%s",
		hex.EncodeToString(b[0:4]),
		hex.EncodeToString(b[4:6]),
		hex.EncodeToString(b[6:8]),
		hex.EncodeToString(b[8:10]),
		hex.EncodeToString(b[10:16]),
	)
}
