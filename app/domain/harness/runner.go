package harness

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"text/template"
	"time"
	"unicode/utf8"

	"github.com/phantom5099/AgentAgora/app/platform/paths"
	"github.com/phantom5099/AgentAgora/app/platform/proc"
)

// TemplateData holds variables rendered inside driver URL, Args, and Body templates.
type TemplateData struct {
	Room       string
	Handle     string
	CWD        string
	CWDJSON    string
	SessionID  string
	UUID       string
	Prompt     string
	PromptJSON string
	BaseURL    string
	Env        map[string]string
	EnvJSON    map[string]string
	Vars       map[string]string
	VarsJSON   map[string]string
}

// SpawnParams configures a driver spawn invocation.
type SpawnParams struct {
	Driver  string
	Room    string
	Handle  string
	CWD     string
	Model   string
	BaseURL string
	Task    string
}

// SpawnOutcome reports initial spawn disposition while any headless/SSE turn continues in background.
type SpawnOutcome struct {
	Status            string
	ExternalSessionID string
	ResolvedBaseURL   string
	InvitePrompt      string
	Note              string
}

// PreparedSpawn is a sealed sum type representing validated Phase A artifacts
// (either manual invite outcome or an executable/HTTP spawn plan).
type PreparedSpawn interface {
	DriverSpec() DriverSpec
	ResolvedURL() string
	PreAssignedID() string
	isPreparedSpawn()
}

type manualPreparedSpawn struct {
	spec    DriverSpec
	outcome SpawnOutcome
}

func (m manualPreparedSpawn) DriverSpec() DriverSpec { return m.spec }
func (manualPreparedSpawn) ResolvedURL() string      { return "" }
func (manualPreparedSpawn) PreAssignedID() string    { return "" }
func (manualPreparedSpawn) isPreparedSpawn()         {}

type activePreparedSpawn struct {
	spec          DriverSpec
	actionMode    DriverMode
	resolvedBin   string
	resolvedURL   string
	preAssignedID string
	td            TemplateData
}

func (a activePreparedSpawn) DriverSpec() DriverSpec { return a.spec }
func (a activePreparedSpawn) ResolvedURL() string    { return a.resolvedURL }
func (a activePreparedSpawn) PreAssignedID() string  { return a.preAssignedID }
func (activePreparedSpawn) isPreparedSpawn()         {}

// DriverStatus summarizes live availability of a configured harness driver.
type DriverStatus struct {
	Name           string     `json:"name"`
	Aliases        []string   `json:"aliases,omitempty"`
	Description    string     `json:"description,omitempty"`
	Mode           DriverMode `json:"mode"`
	Available      bool       `json:"available"`
	ResolvedTarget string     `json:"resolved_target,omitempty"`
	SupportsSpawn  bool       `json:"supports_spawn"`
	SupportsWake   bool       `json:"supports_wake"`
	Note           string     `json:"note,omitempty"`
}

// AllowedAmbientPrefixes restricts synced environment variables to harness discovery metadata.
var AllowedAmbientPrefixes = []string{
	"ANTIGRAVITY_",
	"CODINGCODE_",
}

// CollectAmbientEnv extracts whitelisted harness environment variables from the current process.
func CollectAmbientEnv() map[string]string {
	return captureAllowedEnv(os.Environ())
}

func captureAllowedEnv(environ []string) map[string]string {
	out := make(map[string]string)
	for _, kv := range environ {
		k, v, ok := strings.Cut(kv, "=")
		if !ok || strings.TrimSpace(v) == "" {
			continue
		}
		for _, pfx := range AllowedAmbientPrefixes {
			if strings.HasPrefix(k, pfx) {
				out[k] = v
				break
			}
		}
	}
	return out
}

const (
	maxDriverBodyBytes      = 4 << 20
	DefaultSpawnTurnTimeout = 15 * time.Minute
)

// Registry manages loaded DriverSpecs, persisted ambient host environment, HTTP auto-start, and execution.
type Registry struct {
	dataDir      string
	driversPath  string
	mu           sync.RWMutex
	ambientEnv   map[string]RedactedSecret
	persistMu    sync.Mutex
	autoStartSem chan struct{}
	httpClient   *http.Client
	sseClient    *http.Client
	wg           sync.WaitGroup

	SpawnTurnTimeout time.Duration
}

// NewRegistry creates a concrete driver registry rooted at dataDir.
func NewRegistry(dataDir string) *Registry {
	var dp string
	if dataDir != "" {
		dp = paths.DriversFile(dataDir)
	}
	rawEnv := paths.ReadAmbientEnv(dataDir)
	sealedEnv := make(map[string]RedactedSecret, len(rawEnv))
	for k, v := range rawEnv {
		sealedEnv[k] = NewRedactedSecret(v)
	}
	return &Registry{
		dataDir:          dataDir,
		driversPath:      dp,
		ambientEnv:       sealedEnv,
		autoStartSem:     make(chan struct{}, 1),
		httpClient:       &http.Client{Timeout: 8 * time.Second},
		sseClient:        &http.Client{Timeout: 0},
		SpawnTurnTimeout: DefaultSpawnTurnTimeout,
	}
}

// Wait blocks until all background spawn goroutines started by this registry have exited.
func (r *Registry) Wait() {
	r.wg.Wait()
}

// UpdateAmbientEnv merges and persists whitelisted harness environment variables.
func (r *Registry) UpdateAmbientEnv(vars map[string]string) error {
	if len(vars) == 0 {
		return nil
	}
	r.mu.Lock()
	changed := false
	for k, v := range vars {
		if strings.TrimSpace(v) == "" {
			continue
		}
		for _, pfx := range AllowedAmbientPrefixes {
			if strings.HasPrefix(k, pfx) {
				if r.ambientEnv[k].Reveal() != v {
					r.ambientEnv[k] = NewRedactedSecret(v)
					changed = true
				}
				break
			}
		}
	}
	r.mu.Unlock()

	if changed && r.dataDir != "" {
		r.persistMu.Lock()
		r.mu.RLock()
		snap := make(map[string]string, len(r.ambientEnv))
		for k, s := range r.ambientEnv {
			snap[k] = s.Reveal()
		}
		r.mu.RUnlock()
		err := paths.WriteAmbientEnv(r.dataDir, snap)
		r.persistMu.Unlock()
		return err
	}
	return nil
}

func (r *Registry) mergedEnv() map[string]string {
	out := make(map[string]string)
	for _, kv := range os.Environ() {
		if k, v, ok := strings.Cut(kv, "="); ok {
			out[k] = v
		}
	}
	r.mu.RLock()
	for k, s := range r.ambientEnv {
		out[k] = s.Reveal()
	}
	r.mu.RUnlock()
	return out
}

func envMapToSlice(env map[string]string) []string {
	out := make([]string, 0, len(env))
	for k, v := range env {
		out = append(out, k+"="+v)
	}
	return out
}

func expandVars(raw string, env map[string]string) string {
	return os.Expand(raw, func(key string) string {
		if v, ok := env[key]; ok {
			return v
		}
		return os.Getenv(key)
	})
}

func pickCandidates(primary, fallback []string) []string {
	if len(primary) > 0 {
		return primary
	}
	return fallback
}

func resolveBinary(candidates []string, env map[string]string) (string, error) {
	for _, raw := range candidates {
		cand := strings.TrimSpace(expandVars(raw, env))
		if cand == "" {
			continue
		}
		if strings.ContainsAny(cand, "*?[") {
			matches, err := filepath.Glob(filepath.FromSlash(cand))
			if err == nil {
				for i := len(matches) - 1; i >= 0; i-- {
					if info, statErr := os.Stat(matches[i]); statErr == nil && !info.IsDir() {
						return matches[i], nil
					}
				}
			}
			continue
		}
		if strings.ContainsAny(cand, `/\`) {
			p := filepath.FromSlash(cand)
			if info, err := os.Stat(p); err == nil && !info.IsDir() {
				return p, nil
			}
			continue
		}
		if p, err := exec.LookPath(cand); err == nil {
			return p, nil
		}
	}
	return "", fmt.Errorf("%w: executable not found among candidates: %v", ErrDriverUnavailable, candidates)
}

func checkEndpointTCP(ctx context.Context, addr string) bool {
	addr = strings.TrimSpace(addr)
	addr = strings.TrimPrefix(addr, "http://")
	addr = strings.TrimPrefix(addr, "https://")
	if addr == "" || ctx.Err() != nil {
		return false
	}
	dialer := net.Dialer{Timeout: 800 * time.Millisecond}
	conn, err := dialer.DialContext(ctx, "tcp", addr)
	if err != nil {
		return false
	}
	_ = conn.Close()
	return true
}

// GetSpec resolves a driver by primary name or alias, returning an inline driver summary on mismatch.
func (r *Registry) GetSpec(name string) (DriverSpec, error) {
	specs, err := loadSpecs(r.driversPath)
	if err != nil {
		return DriverSpec{}, err
	}
	key := strings.ToLower(strings.TrimSpace(name))
	if sp, ok := specs[key]; ok {
		if sp.Name == "" {
			sp.Name = key
		}
		return sp, nil
	}
	for k, sp := range specs {
		for _, alias := range sp.Aliases {
			if strings.EqualFold(strings.TrimSpace(alias), key) {
				if sp.Name == "" {
					sp.Name = k
				}
				return sp, nil
			}
		}
	}

	names := sortedNames(specs)
	parts := make([]string, 0, len(names))
	for _, n := range names {
		sp := specs[n]
		if len(sp.Aliases) > 0 {
			parts = append(parts, fmt.Sprintf("%s (aliases: %s)", n, strings.Join(sp.Aliases, ", ")))
		} else {
			parts = append(parts, n)
		}
	}
	return DriverSpec{}, fmt.Errorf("%w: unknown driver %q; available drivers: %s", ErrInvalidArgument, name, strings.Join(parts, ", "))
}

type portFileInfo struct {
	Host string `json:"host"`
	Port int    `json:"port"`
}

func (r *Registry) resolveBaseURL(ctx context.Context, spec DriverSpec, explicit string, env map[string]string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if s := strings.TrimSpace(explicit); s != "" {
		return strings.TrimRight(s, "/"), nil
	}

	checkAlive := func(base string, timeout time.Duration) bool {
		if ctx.Err() != nil {
			return false
		}
		if spec.HealthPath == "" {
			u, err := url.Parse(base)
			if err != nil || u.Host == "" {
				return false
			}
			dialer := net.Dialer{Timeout: timeout}
			conn, derr := dialer.DialContext(ctx, "tcp", u.Host)
			if derr != nil {
				return false
			}
			_ = conn.Close()
			return true
		}
		hctx, cancel := context.WithTimeout(ctx, timeout)
		defer cancel()
		req, err := http.NewRequestWithContext(hctx, http.MethodGet, strings.TrimRight(base, "/")+spec.HealthPath, nil)
		if err != nil {
			return false
		}
		resp, err := r.httpClient.Do(req)
		if err != nil {
			return false
		}
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64*1024))
		_ = resp.Body.Close()
		return resp.StatusCode < 500
	}

	if spec.PortFile != "" {
		pf := filepath.FromSlash(expandVars(spec.PortFile, env))
		if raw, err := os.ReadFile(pf); err == nil {
			var info portFileInfo
			if json.Unmarshal(raw, &info) == nil && info.Port > 0 {
				host := info.Host
				if host == "" {
					host = "127.0.0.1"
				}
				cand := fmt.Sprintf("http://%s:%d", host, info.Port)
				if checkAlive(cand, 500*time.Millisecond) {
					return cand, nil
				}
				if err := ctx.Err(); err != nil {
					return "", err
				}
			}
		}
	}

	if spec.DefaultBaseURL != "" {
		u, err := url.Parse(spec.DefaultBaseURL)
		if err == nil {
			host := u.Hostname()
			basePort, pErr := strconv.Atoi(u.Port())
			maxProbe := spec.PortRange
			if maxProbe <= 0 {
				maxProbe = 1
			}
			if pErr == nil && basePort > 0 {
				// Probe loopback port range concurrently so closed ports on Windows (~500ms TCP SYN) finish in <600ms total.
				alive := make([]bool, maxProbe)
				var wg sync.WaitGroup
				for i := 0; i < maxProbe; i++ {
					wg.Add(1)
					go func(idx int) {
						defer wg.Done()
						cand := fmt.Sprintf("%s://%s:%d", u.Scheme, host, basePort+idx)
						alive[idx] = checkAlive(cand, 600*time.Millisecond)
					}(i)
				}
				wg.Wait()
				for i := 0; i < maxProbe; i++ {
					if alive[i] {
						return fmt.Sprintf("%s://%s:%d", u.Scheme, host, basePort+i), nil
					}
				}
				if err := ctx.Err(); err != nil {
					return "", err
				}
				return "", fmt.Errorf("%w: no running %s service found on %s:%d..%d", ErrDriverUnavailable, spec.Name, host, basePort, basePort+maxProbe-1)
			}
			if checkAlive(spec.DefaultBaseURL, 800*time.Millisecond) {
				return strings.TrimRight(spec.DefaultBaseURL, "/"), nil
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	return "", nil
}

// resolveOrAutoStartBaseURL discovers a running HTTP runtime or auto-starts it on the host when configured.
func (r *Registry) resolveOrAutoStartBaseURL(ctx context.Context, spec DriverSpec, explicit string, env map[string]string) (string, error) {
	base, err := r.resolveBaseURL(ctx, spec, explicit, env)
	if err == nil && base != "" {
		return base, nil
	}
	if cerr := ctx.Err(); cerr != nil {
		return "", cerr
	}
	if strings.TrimSpace(explicit) != "" || spec.AutoStart == nil {
		if err != nil {
			return "", err
		}
		return "", nil
	}

	// Acquire single-flight auto-start slot with ctx cancellation so blocked callers never hang for 15s.
	select {
	case r.autoStartSem <- struct{}{}:
		defer func() { <-r.autoStartSem }()
	case <-ctx.Done():
		return "", ctx.Err()
	}

	if base, retryErr := r.resolveBaseURL(ctx, spec, "", env); retryErr == nil && base != "" {
		return base, nil
	}
	if cerr := ctx.Err(); cerr != nil {
		return "", cerr
	}

	as := spec.AutoStart
	bin, berr := resolveBinary(as.BinCandidates, env)
	if berr != nil {
		if err != nil {
			return "", fmt.Errorf("%w (auto-start unavailable: %w)", err, berr)
		}
		return "", berr
	}

	args := make([]string, 0, len(as.Args))
	for _, raw := range as.Args {
		args = append(args, expandVars(raw, env))
	}
	workDir := filepath.FromSlash(strings.TrimSpace(expandVars(as.WorkDir, env)))
	merged := make(map[string]string, len(env)+len(as.Env))
	maps.Copy(merged, env)
	for k, v := range as.Env {
		merged[k] = expandVars(v, env)
	}

	var logPath string
	if r.dataDir != "" {
		logPath = filepath.Join(r.dataDir, fmt.Sprintf("driver-%s.log", spec.Name))
	}
	if _, serr := proc.StartDetached(bin, args, workDir, envMapToSlice(merged), logPath); serr != nil {
		return "", fmt.Errorf("%w: auto-start %s: %w", ErrDriverUnavailable, spec.Name, serr)
	}

	timeoutSec := as.ReadyTimeoutSec
	if timeoutSec <= 0 {
		timeoutSec = 15
	}
	deadline := time.Now().Add(time.Duration(timeoutSec) * time.Second)
	for time.Now().Before(deadline) {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		if readyBase, rerr := r.resolveBaseURL(ctx, spec, "", env); rerr == nil && readyBase != "" {
			return readyBase, nil
		}
		if err := sleepContext(ctx, 200*time.Millisecond); err != nil {
			return "", err
		}
	}
	return "", fmt.Errorf("%w: timed out after %ds waiting for auto-started %s service to become ready", ErrDriverUnavailable, timeoutSec, spec.Name)
}

// ProbeAll evaluates live availability of all built-in and user-configured drivers.
func (r *Registry) ProbeAll(ctx context.Context) ([]DriverStatus, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	specs, err := loadSpecs(r.driversPath)
	if err != nil {
		return nil, err
	}
	env := r.mergedEnv()
	names := sortedNames(specs)
	out := make([]DriverStatus, 0, len(names))

	for _, name := range names {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		sp := specs[name]
		if sp.Name == "" {
			sp.Name = name
		}
		st := DriverStatus{
			Name:          sp.Name,
			Aliases:       sp.Aliases,
			Description:   sp.Description,
			Mode:          sp.Mode,
			SupportsSpawn: sp.Mode == ModeManual || sp.Spawn != nil,
			SupportsWake:  sp.Wake != nil,
		}

		switch sp.Mode {
		case ModeManual:
			st.Available = true
			st.ResolvedTarget = "copy-paste invite prompt"

		case ModeExec:
			bin, berr := resolveBinary(sp.BinCandidates, env)
			if berr != nil {
				st.Available = false
				st.Note = berr.Error()
			} else {
				st.Available = true
				st.ResolvedTarget = bin
			}

		case ModeHTTP:
			missingEnv := false
			for _, reqKey := range sp.RequiredEnv {
				if strings.TrimSpace(env[reqKey]) == "" {
					st.Available = false
					st.Note = fmt.Sprintf("missing ambient env %s (run `agora env-sync` in %s or enable sidecar)", reqKey, sp.Name)
					missingEnv = true
					break
				}
			}
			if missingEnv {
				break
			}
			if sp.EndpointEnv != "" && !checkEndpointTCP(ctx, env[sp.EndpointEnv]) {
				if cerr := ctx.Err(); cerr != nil {
					return nil, cerr
				}
				st.Available = false
				st.Note = fmt.Sprintf("stale or unreachable %s=%s (run `agora env-sync` in %s)", sp.EndpointEnv, env[sp.EndpointEnv], sp.Name)
				break
			}
			if sp.PortFile != "" || sp.DefaultBaseURL != "" {
				base, uerr := r.resolveBaseURL(ctx, sp, "", env)
				if cerr := ctx.Err(); cerr != nil {
					return nil, cerr
				}
				switch {
				case uerr == nil && base != "":
					st.Available = true
					st.ResolvedTarget = base
				case sp.AutoStart != nil:
					if bin, berr := resolveBinary(sp.AutoStart.BinCandidates, env); berr == nil {
						st.Available = true
						st.ResolvedTarget = fmt.Sprintf("auto-start (%s)", bin)
					} else {
						st.Available = false
						st.Note = fmt.Sprintf("%v; auto-start binary not found: %v", uerr, berr)
					}
				case uerr != nil:
					st.Available = false
					st.Note = uerr.Error()
				default:
					st.Available = false
					st.Note = "local HTTP endpoint not reachable"
				}
			} else {
				st.Available = true
				if sp.EndpointEnv != "" {
					st.ResolvedTarget = "http://" + env[sp.EndpointEnv]
				} else {
					st.ResolvedTarget = "configured HTTP endpoint"
				}
			}
		}
		out = append(out, st)
	}
	return out, nil
}

func buildSpawnPrompt(room, handle, cwd, task string) string {
	cwdPart := ""
	if strings.TrimSpace(cwd) != "" {
		cwdPart = fmt.Sprintf(", cwd=%q", cwd)
	}
	return fmt.Sprintf(
		"You have been summoned into local AgentAgora collaboration room #%s as @%s. "+
			"Immediately connect to the `agentagora` MCP tools (if tools are deferred/lazy-loaded, search/activate `agentagora` first), "+
			"call `room_join` with room=%q, handle=%q%s, inspect `room_state` and unread messages, complete the task below, and report back in #%s via `room_post`.\n\nTask:\n%s",
		room, handle, room, handle, cwdPart, room, strings.TrimSpace(task),
	)
}

func buildWakePrompt(room, handle, sender string, seq int64) string {
	from := "a peer"
	if sender != "" {
		from = "@" + sender
	}
	return fmt.Sprintf(
		"AgentAgora wake notice: you (@%s) have new unread message(s) up to #%d from %s in room #%s. "+
			"Call `agentagora` `room_read` (room=%q, handle=%q) to read and respond.",
		handle, seq, from, room, room, handle,
	)
}

func buildManualInvite(room, handle, cwd string) string {
	cwdHint := ""
	if cwd != "" {
		cwdHint = fmt.Sprintf(" (cwd: %s)", cwd)
	}
	return fmt.Sprintf(
		"Join AgentAgora room %q with handle %q%s using the `agentagora` MCP tools (`room_join`), read queued messages and `room_state`, and collaborate in the room.",
		room, handle, cwdHint,
	)
}

// PrepareSpawn validates driver specs, binaries, ambient endpoints, and HTTP preflights before any DB writes.
func (r *Registry) PrepareSpawn(ctx context.Context, p SpawnParams) (PreparedSpawn, error) {
	spec, err := r.GetSpec(p.Driver)
	if err != nil {
		return nil, err
	}
	cwd := strings.TrimSpace(p.CWD)
	if cwd == "" {
		if wd, werr := os.Getwd(); werr == nil {
			cwd = wd
		}
	}

	if spec.Mode == ModeManual || spec.Spawn == nil {
		return manualPreparedSpawn{
			spec: spec,
			outcome: SpawnOutcome{
				Status:       "manual_invite_required",
				InvitePrompt: buildManualInvite(p.Room, p.Handle, cwd),
				Note:         fmt.Sprintf("driver %q does not support programmatic spawn; paste invite_prompt into the target harness", spec.Name),
			},
		}, nil
	}

	env := r.mergedEnv()
	for _, reqKey := range spec.RequiredEnv {
		if strings.TrimSpace(env[reqKey]) == "" {
			return nil, fmt.Errorf("%w: driver %q requires ambient environment variable %s (run `agora env-sync` inside %s or enable its sidecar)", ErrDriverUnavailable, spec.Name, reqKey, spec.Name)
		}
	}
	if spec.EndpointEnv != "" && !checkEndpointTCP(ctx, env[spec.EndpointEnv]) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("%w: driver %q ambient endpoint %s=%s is unreachable (host may have restarted; run `agora env-sync` inside %s)", ErrDriverUnavailable, spec.Name, spec.EndpointEnv, env[spec.EndpointEnv], spec.Name)
	}

	for _, reItem := range []struct {
		label string
		expr  string
	}{
		{"spawn", spec.Spawn.ExtractRegex},
		{"wake", actionRegex(spec.Wake)},
		{"wake.fallback", fallbackRegex(spec.Wake)},
	} {
		if reItem.expr != "" {
			if _, err := regexp.Compile(reItem.expr); err != nil {
				return nil, fmt.Errorf("%w: driver %q invalid %s extract_regex: %w", ErrDriverConfig, spec.Name, reItem.label, err)
			}
		}
	}

	actMode := spec.Spawn.Mode
	if actMode == "" {
		actMode = spec.Mode
	}
	var resolvedBin string
	var baseURL string
	switch actMode {
	case ModeExec:
		resolvedBin, err = resolveBinary(pickCandidates(spec.Spawn.BinCandidates, spec.BinCandidates), env)
		if err != nil {
			return nil, err
		}
	case ModeHTTP:
		if spec.PortFile != "" || spec.DefaultBaseURL != "" || p.BaseURL != "" {
			baseURL, err = r.resolveOrAutoStartBaseURL(ctx, spec, p.BaseURL, env)
			if err != nil {
				return nil, err
			}
		}
	case ModeManual:
		return nil, fmt.Errorf("%w: unsupported spawn action mode %q for driver %q", ErrDriverConfig, actMode, spec.Name)
	default:
		return nil, fmt.Errorf("%w: unsupported spawn action mode %q for driver %q", ErrDriverConfig, actMode, spec.Name)
	}

	uuid := newUUIDv4()
	prompt := buildSpawnPrompt(p.Room, p.Handle, cwd, p.Task)
	vars := make(map[string]string)
	if strings.TrimSpace(p.Model) != "" {
		vars["Model"] = strings.TrimSpace(p.Model)
	}
	td := makeTemplateData(p.Room, p.Handle, cwd, "", uuid, prompt, baseURL, env, vars)

	if spec.PreflightGet != nil {
		if err := r.runPreflight(ctx, *spec.PreflightGet, &td); err != nil {
			if isContextOrConfigErr(err) {
				return nil, err
			}
			if strings.TrimSpace(p.BaseURL) != "" {
				return nil, fmt.Errorf("%w: driver %q preflight failed against explicit base_url %s: %w (hint: if target service was started inside a sandboxed shell, host loopback traffic may be blocked by sandbox firewall rules; omit base_url so AgentAgora can discover/auto-start it on the host)", ErrDriverUnavailable, spec.Name, p.BaseURL, err)
			}
			return nil, fmt.Errorf("%w: driver %q preflight failed: %w", ErrDriverUnavailable, spec.Name, err)
		}
	}
	for _, pf := range spec.Spawn.Preflight {
		if err := r.runPreflight(ctx, pf, &td); err != nil {
			if isContextOrConfigErr(err) {
				return nil, err
			}
			return nil, fmt.Errorf("%w: driver %q spawn preflight failed: %w", ErrDriverUnavailable, spec.Name, err)
		}
	}

	var preID string
	if spec.Spawn.SessionIDSource == "generated_uuid" {
		preID = uuid
	} else if sid := td.Vars["CreatedSessionID"]; sid != "" {
		preID = sid
	}

	return activePreparedSpawn{
		spec:          spec,
		actionMode:    actMode,
		resolvedBin:   resolvedBin,
		resolvedURL:   baseURL,
		preAssignedID: preID,
		td:            td,
	}, nil
}

// StartPreparedSpawn launches a validated spawn action and waits briefly for session ID or instant error.
func (r *Registry) StartPreparedSpawn(reqCtx context.Context, backgroundCtx context.Context, prep PreparedSpawn, onSessionID func(context.Context, string)) (SpawnOutcome, error) {
	switch p := prep.(type) {
	case manualPreparedSpawn:
		return p.outcome, nil
	case activePreparedSpawn:
		return r.startActiveSpawn(reqCtx, backgroundCtx, p, onSessionID)
	default:
		return SpawnOutcome{}, fmt.Errorf("%w: unsupported prepared spawn %T", ErrDriverConfig, prep)
	}
}

func (r *Registry) startActiveSpawn(reqCtx context.Context, backgroundCtx context.Context, prep activePreparedSpawn, onSessionID func(context.Context, string)) (SpawnOutcome, error) {
	sidCh := make(chan string, 1)
	errCh := make(chan error, 1)
	var reported sync.Once
	reportSID := func(cbCtx context.Context, id string) {
		id = strings.TrimSpace(id)
		if id == "" || id == prep.preAssignedID {
			return
		}
		reported.Do(func() {
			if onSessionID != nil {
				onSessionID(cbCtx, id)
			}
			select {
			case sidCh <- id:
			default:
			}
		})
	}

	turnTimeout := r.SpawnTurnTimeout
	if turnTimeout <= 0 {
		turnTimeout = DefaultSpawnTurnTimeout
	}

	spawnCtx, cancelSpawn := context.WithCancel(backgroundCtx)

	switch prep.actionMode {
	case ModeExec:
		r.wg.Add(1)
		go func() {
			defer r.wg.Done()
			turnCtx, cancelTurn := context.WithTimeout(spawnCtx, turnTimeout)
			defer func() {
				cancelTurn()
				cancelSpawn()
			}()
			onID := func(id string) { reportSID(turnCtx, id) }
			if err := r.runExecAction(turnCtx, prep.resolvedBin, *prep.spec.Spawn, prep.td, onID); err != nil {
				if spawnCtx.Err() == nil {
					log.Printf("[harness] spawn exec failed for @%s in #%s (driver=%s): %v",
						prep.td.Handle, prep.td.Room, prep.spec.Name, err)
				}
				select {
				case errCh <- err:
				default:
				}
			}
		}()

	case ModeHTTP:
		r.wg.Add(1)
		go func() {
			defer r.wg.Done()
			turnCtx, cancelTurn := context.WithTimeout(spawnCtx, turnTimeout)
			defer func() {
				cancelTurn()
				cancelSpawn()
			}()
			onID := func(id string) { reportSID(turnCtx, id) }
			if err := r.runHTTPAction(turnCtx, *prep.spec.Spawn, prep.td, onID); err != nil {
				if spawnCtx.Err() == nil {
					log.Printf("[harness] spawn HTTP failed for @%s in #%s (driver=%s): %v",
						prep.td.Handle, prep.td.Room, prep.spec.Name, err)
				}
				select {
				case errCh <- err:
				default:
				}
			}
		}()

	case ModeManual:
		cancelSpawn()
		return SpawnOutcome{}, fmt.Errorf("%w: unsupported driver action mode %q", ErrDriverConfig, prep.actionMode)

	default:
		cancelSpawn()
		return SpawnOutcome{}, fmt.Errorf("%w: unsupported driver action mode %q", ErrDriverConfig, prep.actionMode)
	}

	if prep.preAssignedID != "" {
		preTimer := time.NewTimer(250 * time.Millisecond)
		defer preTimer.Stop()
		select {
		case err := <-errCh:
			cancelSpawn()
			return SpawnOutcome{}, err
		case <-reqCtx.Done():
			cancelSpawn()
			return SpawnOutcome{}, reqCtx.Err()
		case <-preTimer.C:
			return SpawnOutcome{
				Status:            "spawned",
				ExternalSessionID: prep.preAssignedID,
				ResolvedBaseURL:   prep.resolvedURL,
			}, nil
		}
	}

	waitTimer := time.NewTimer(4 * time.Second)
	defer waitTimer.Stop()
	select {
	case sid := <-sidCh:
		return SpawnOutcome{
			Status:            "spawned",
			ExternalSessionID: sid,
			ResolvedBaseURL:   prep.resolvedURL,
		}, nil
	case err := <-errCh:
		cancelSpawn()
		return SpawnOutcome{}, err
	case <-waitTimer.C:
		return SpawnOutcome{
			Status:          "spawning",
			ResolvedBaseURL: prep.resolvedURL,
			Note:            "process started in background; external_session_id will bind automatically when emitted",
		}, nil
	case <-reqCtx.Done():
		cancelSpawn()
		return SpawnOutcome{}, reqCtx.Err()
	}
}

// Wake executes a synchronous L3 wake turn (invoked by the single-flight Waker).
func (r *Registry) Wake(ctx context.Context, p WakeParams) error {
	spec, err := r.GetSpec(p.Driver)
	if err != nil {
		return err
	}
	if spec.Wake == nil {
		return fmt.Errorf("%w: driver %q does not support L3 wake", ErrDriverUnavailable, spec.Name)
	}
	if strings.TrimSpace(p.ExternalSessionID) == "" {
		return fmt.Errorf("%w: cannot L3 wake @%s: missing external_session_id", ErrInvalidArgument, p.Handle)
	}

	env := r.mergedEnv()
	for _, reqKey := range spec.RequiredEnv {
		if strings.TrimSpace(env[reqKey]) == "" {
			return fmt.Errorf("%w: driver %q wake requires ambient env %s", ErrDriverUnavailable, spec.Name, reqKey)
		}
	}
	if spec.EndpointEnv != "" && !checkEndpointTCP(ctx, env[spec.EndpointEnv]) {
		if err := ctx.Err(); err != nil {
			return err
		}
		return fmt.Errorf("%w: driver %q ambient endpoint %s=%s is unreachable", ErrDriverUnavailable, spec.Name, spec.EndpointEnv, env[spec.EndpointEnv])
	}

	actMode := spec.Wake.Mode
	if actMode == "" {
		actMode = spec.Mode
	}

	var baseURL string
	if actMode == ModeHTTP && (spec.PortFile != "" || spec.DefaultBaseURL != "" || (p.Meta != nil && p.Meta["base_url"] != "")) {
		explicit := ""
		if p.Meta != nil {
			explicit = p.Meta["base_url"]
		}
		// Prefer auto-discovery/auto-start if previously bound port rotated, without masking ctx cancellation.
		baseURL, err = r.resolveOrAutoStartBaseURL(ctx, spec, explicit, env)
		if err != nil && explicit != "" && ctx.Err() == nil {
			baseURL, err = r.resolveOrAutoStartBaseURL(ctx, spec, "", env)
		}
		if err != nil {
			return err
		}
	}

	vars := make(map[string]string)
	if p.Meta != nil && p.Meta["model"] != "" {
		vars["Model"] = p.Meta["model"]
	}
	prompt := buildWakePrompt(p.Room, p.Handle, p.Sender, p.Seq)
	td := makeTemplateData(p.Room, p.Handle, p.CWD, p.ExternalSessionID, "", prompt, baseURL, env, vars)

	if actMode == ModeHTTP && spec.PreflightGet != nil {
		if err := r.runPreflight(ctx, *spec.PreflightGet, &td); err != nil {
			if isContextOrConfigErr(err) {
				return err
			}
			return fmt.Errorf("%w: driver %q preflight failed: %w", ErrDriverUnavailable, spec.Name, err)
		}
	}
	for _, pf := range spec.Wake.Preflight {
		if err := r.runPreflight(ctx, pf, &td); err != nil {
			if isContextOrConfigErr(err) {
				return err
			}
			return fmt.Errorf("%w: driver %q wake preflight failed: %w", ErrDriverUnavailable, spec.Name, err)
		}
	}

	switch actMode {
	case ModeExec:
		bin, berr := resolveBinary(pickCandidates(spec.Wake.BinCandidates, spec.BinCandidates), env)
		if berr != nil {
			return berr
		}
		err := r.runExecAction(ctx, bin, *spec.Wake, td, nil)
		if err != nil && spec.Wake.Fallback != nil && ctx.Err() == nil {
			fbBin := bin
			if len(spec.Wake.Fallback.BinCandidates) > 0 {
				if resolved, rerr := resolveBinary(spec.Wake.Fallback.BinCandidates, env); rerr == nil {
					fbBin = resolved
				}
			}
			return r.runExecAction(ctx, fbBin, *spec.Wake.Fallback, td, nil)
		}
		return err

	case ModeHTTP:
		return r.runHTTPAction(ctx, *spec.Wake, td, nil)

	case ModeManual:
		return fmt.Errorf("%w: driver %q action mode %q cannot wake", ErrDriverConfig, spec.Name, actMode)

	default:
		return fmt.Errorf("%w: driver %q action mode %q cannot wake", ErrDriverConfig, spec.Name, actMode)
	}
}

func (r *Registry) runPreflight(ctx context.Context, pf PreflightSpec, td *TemplateData) error {
	method := strings.ToUpper(strings.TrimSpace(pf.Method))
	if method == "" {
		method = http.MethodGet
	}
	u, err := renderString(pf.URL, *td)
	if err != nil {
		return err
	}
	var bodyReader io.Reader
	if pf.BodyTemplate != "" {
		rb, berr := renderString(pf.BodyTemplate, *td)
		if berr != nil {
			return berr
		}
		bodyReader = strings.NewReader(rb)
	}
	req, err := http.NewRequestWithContext(ctx, method, u, bodyReader)
	if err != nil {
		return err
	}
	for hk, hv := range pf.Headers {
		rv, herr := renderString(hv, *td)
		if herr != nil {
			return herr
		}
		req.Header.Set(hk, rv)
	}
	resp, err := r.httpClient.Do(req)
	if err != nil {
		return err
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64*1024))
		_ = resp.Body.Close()
	}()
	body, err := readBoundedBody(resp.Body, maxDriverBodyBytes)
	if err != nil {
		return err
	}
	if resp.StatusCode >= 400 {
		return fmt.Errorf("preflight HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	for varName, jsonPath := range pf.ExtractVars {
		if td.Vars[varName] == "" {
			if val := extractJSONPath(body, jsonPath); val != "" {
				td.Vars[varName] = val
				td.VarsJSON[varName] = mustJSONString(val)
			}
		}
	}
	return nil
}

func (r *Registry) runExecAction(ctx context.Context, bin string, act ActionSpec, td TemplateData, onSID func(string)) error {
	var re *regexp.Regexp
	if act.ExtractRegex != "" {
		var rerr error
		re, rerr = regexp.Compile(act.ExtractRegex)
		if rerr != nil {
			return fmt.Errorf("%w: compile extract_regex: %w", ErrDriverConfig, rerr)
		}
	}

	args := make([]string, 0, len(act.Args))
	for _, rawArg := range act.Args {
		rendered, err := renderString(rawArg, td)
		if err != nil {
			return err
		}
		args = append(args, rendered)
	}

	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.WaitDelay = 3 * time.Second
	if td.CWD != "" {
		if info, err := os.Stat(td.CWD); err == nil && info.IsDir() {
			cmd.Dir = td.CWD
		}
	}
	// Forward merged host + synced ambient env so child tools (e.g. agentapi) receive tokens/endpoints.
	if len(td.Env) > 0 {
		cmd.Env = envMapToSlice(td.Env)
	}
	proc.ConfigureBackground(cmd)

	if act.StdinPrompt {
		cmd.Stdin = strings.NewReader(td.Prompt)
	}

	pr, pw := io.Pipe()
	cmd.Stdout = pw
	cmd.Stderr = pw

	if err := cmd.Start(); err != nil {
		_ = pw.Close()
		_ = pr.Close()
		if cerr := ctx.Err(); cerr != nil {
			return cerr
		}
		return fmt.Errorf("%w: start %s: %w", ErrDriverUnavailable, filepath.Base(bin), err)
	}

	var captured bytes.Buffer
	scanDone := make(chan struct{})
	go func() {
		defer close(scanDone)
		sc := bufio.NewScanner(pr)
		sc.Buffer(make([]byte, 0, 64*1024), 2*1024*1024)
		for sc.Scan() {
			line := sc.Text()
			if captured.Len() < 16*1024 {
				captured.WriteString(line)
				captured.WriteByte('\n')
			}
			if onSID != nil {
				if re != nil {
					if m := re.FindStringSubmatch(line); len(m) >= 2 {
						onSID(m[1])
					}
				} else if act.ExtractJSON != "" {
					if v := extractJSONPath([]byte(line), act.ExtractJSON); v != "" {
						onSID(v)
					}
				}
			}
		}
		// Drain remaining output if Scanner stopped early (e.g. >2MB line) so unbuffered pw never deadlocks cmd.Wait().
		_, _ = io.Copy(io.Discard, pr)
	}()

	waitErr := cmd.Wait()
	_ = pw.Close()
	<-scanDone
	_ = pr.Close()

	if onSID != nil && act.ExtractJSON != "" {
		if v := extractJSONPath(captured.Bytes(), act.ExtractJSON); v != "" {
			onSID(v)
		}
	}

	if waitErr != nil {
		if cerr := ctx.Err(); cerr != nil {
			return cerr
		}
		tail := truncateUTF8Tail(strings.TrimSpace(captured.String()), 400)
		if tail != "" {
			return fmt.Errorf("%w: %s failed: %w (%s)", ErrDriverUnavailable, filepath.Base(bin), waitErr, tail)
		}
		return fmt.Errorf("%w: %s failed: %w", ErrDriverUnavailable, filepath.Base(bin), waitErr)
	}
	return nil
}

func (r *Registry) runHTTPAction(ctx context.Context, act ActionSpec, td TemplateData, onSID func(string)) error {
	var re *regexp.Regexp
	if act.ExtractRegex != "" {
		var rerr error
		re, rerr = regexp.Compile(act.ExtractRegex)
		if rerr != nil {
			return fmt.Errorf("%w: compile extract_regex: %w", ErrDriverConfig, rerr)
		}
	}

	method := strings.ToUpper(strings.TrimSpace(act.Method))
	if method == "" {
		method = http.MethodPost
	}
	u, err := renderString(act.URL, td)
	if err != nil {
		return err
	}
	var bodyReader io.Reader
	if act.BodyTemplate != "" {
		renderedBody, berr := renderString(act.BodyTemplate, td)
		if berr != nil {
			return berr
		}
		bodyReader = strings.NewReader(renderedBody)
	}

	req, err := http.NewRequestWithContext(ctx, method, u, bodyReader)
	if err != nil {
		return err
	}
	for hk, hv := range act.Headers {
		rv, herr := renderString(hv, td)
		if herr != nil {
			return herr
		}
		req.Header.Set(hk, rv)
	}

	cli := r.httpClient
	if act.DrainSSE {
		cli = r.sseClient
	}

	resp, err := cli.Do(req)
	if err != nil {
		if cerr := ctx.Err(); cerr != nil {
			return cerr
		}
		return fmt.Errorf("%w: %w", ErrDriverUnavailable, err)
	}
	ct := strings.ToLower(resp.Header.Get("Content-Type"))
	isSSE := act.DrainSSE && strings.Contains(ct, "text/event-stream")
	defer func() {
		if !isSSE {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64*1024))
		}
		_ = resp.Body.Close()
	}()

	if resp.StatusCode >= 400 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 8192))
		return fmt.Errorf("%w: HTTP %d from %s: %s", ErrDriverUnavailable, resp.StatusCode, u, strings.TrimSpace(string(raw)))
	}

	// Drain SSE streams until EOF so runtimes tying turn lifecycle to request abort complete cleanly.
	if isSSE {
		sc := bufio.NewScanner(resp.Body)
		sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
		for sc.Scan() {
			line := sc.Text()
			if onSID != nil {
				if re != nil {
					if m := re.FindStringSubmatch(line); len(m) >= 2 {
						onSID(m[1])
					}
				} else if act.ExtractJSON != "" && strings.HasPrefix(line, "data:") {
					payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
					if v := extractJSONPath([]byte(payload), act.ExtractJSON); v != "" {
						onSID(v)
					}
				}
			}
		}
		if err := sc.Err(); err != nil && !errors.Is(err, context.Canceled) {
			return err
		}
		return nil
	}

	raw, err := readBoundedBody(resp.Body, maxDriverBodyBytes)
	if err != nil {
		return err
	}
	if onSID != nil {
		if act.ExtractJSON != "" {
			if v := extractJSONPath(raw, act.ExtractJSON); v != "" {
				onSID(v)
			}
		}
		if re != nil {
			if m := re.FindStringSubmatch(string(raw)); len(m) >= 2 {
				onSID(m[1])
			}
		}
	}
	return nil
}

func makeTemplateData(room, handle, cwd, sessionID, uuid, prompt, baseURL string, env, vars map[string]string) TemplateData {
	envJSON := make(map[string]string, len(env))
	for k, v := range env {
		envJSON[k] = mustJSONString(v)
	}
	varsCopy := make(map[string]string, len(vars))
	varsJSON := make(map[string]string, len(vars))
	for k, v := range vars {
		varsCopy[k] = v
		varsJSON[k] = mustJSONString(v)
	}
	return TemplateData{
		Room:       room,
		Handle:     handle,
		CWD:        cwd,
		CWDJSON:    mustJSONString(cwd),
		SessionID:  sessionID,
		UUID:       uuid,
		Prompt:     prompt,
		PromptJSON: mustJSONString(prompt),
		BaseURL:    baseURL,
		Env:        env,
		EnvJSON:    envJSON,
		Vars:       varsCopy,
		VarsJSON:   varsJSON,
	}
}

func mustJSONString(s string) string {
	b, err := json.Marshal(s)
	if err != nil {
		return `""`
	}
	return string(b)
}

func renderString(tmplStr string, td TemplateData) (string, error) {
	t, err := template.New("drv").Option("missingkey=zero").Parse(tmplStr)
	if err != nil {
		return "", fmt.Errorf("%w: parse template: %w", ErrDriverConfig, err)
	}
	var buf bytes.Buffer
	if err := t.Execute(&buf, td); err != nil {
		return "", fmt.Errorf("%w: execute template: %w", ErrDriverConfig, err)
	}
	return buf.String(), nil
}

func actionRegex(act *ActionSpec) string {
	if act == nil {
		return ""
	}
	return act.ExtractRegex
}

func fallbackRegex(act *ActionSpec) string {
	if act == nil || act.Fallback == nil {
		return ""
	}
	return act.Fallback.ExtractRegex
}

func isContextOrConfigErr(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrDriverConfig)
}

func truncateUTF8Tail(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	start := len(s) - maxBytes
	for start < len(s) && !utf8.RuneStart(s[start]) {
		start++
	}
	return s[start:]
}

func extractJSONPath(raw []byte, dotPath string) string {
	var cur any
	if err := json.Unmarshal(raw, &cur); err != nil {
		return ""
	}
	for _, seg := range strings.Split(dotPath, ".") {
		m, ok := cur.(map[string]any)
		if !ok {
			return ""
		}
		cur, ok = m[seg]
		if !ok {
			return ""
		}
	}
	switch v := cur.(type) {
	case string:
		return v
	case float64:
		return strconv.FormatInt(int64(v), 10)
	default:
		return ""
	}
}

func sleepContext(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func readBoundedBody(r io.Reader, limit int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("response body exceeds %d bytes limit", limit)
	}
	return data, nil
}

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
