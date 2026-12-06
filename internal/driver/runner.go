package driver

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
	"maps"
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

	"github.com/agentagora/agentagora/internal/config"
	"github.com/agentagora/agentagora/internal/model"
)

// TemplateData holds variables available inside driver URL/Args/Body templates.
type TemplateData struct {
	Room       string
	Handle     string
	CWD        string
	CWDJSON    string
	Branch     string
	SessionID  string
	UUID       string
	Prompt     string
	PromptJSON string
	Sender     string
	Seq        int64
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
	Branch  string
	Model   string
	BaseURL string
	Task    string
}

// WakeParams configures an L3 wake invocation for an existing external session.
type WakeParams struct {
	Driver            string
	Room              string
	Handle            string
	ExternalSessionID string
	CWD               string
	Sender            string
	Seq               int64
	Meta              map[string]string
}

// SpawnOutcome reports early spawn status while any long-running turn continues in background.
type SpawnOutcome struct {
	Status            string // "spawned", "spawning", "manual_invite_required"
	ExternalSessionID string
	ResolvedBaseURL   string
	InvitePrompt      string
	Note              string
}

// Registry manages loaded DriverSpecs, ambient host environment variables, and execution.
type Registry struct {
	driversPath string
	mu          sync.RWMutex
	ambientEnv  map[string]string
	httpClient  *http.Client
	sseClient   *http.Client
}

func NewRegistry(dataDir string) *Registry {
	var dp string
	if dataDir != "" {
		dp = config.DriversFilePath(dataDir)
	}
	r := &Registry{
		driversPath: dp,
		ambientEnv:  captureAllowedEnv(os.Environ()),
		httpClient:  &http.Client{Timeout: 8 * time.Second},
		sseClient:   &http.Client{Timeout: 0},
	}
	return r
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

// UpdateAmbientEnv merges whitelisted harness environment variables synced from MCP bridges.
func (r *Registry) UpdateAmbientEnv(vars map[string]string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for k, v := range vars {
		if strings.TrimSpace(v) == "" {
			continue
		}
		for _, pfx := range AllowedAmbientPrefixes {
			if strings.HasPrefix(k, pfx) {
				r.ambientEnv[k] = v
				break
			}
		}
	}
}

func (r *Registry) mergedEnv() map[string]string {
	out := make(map[string]string)
	for _, kv := range os.Environ() {
		if k, v, ok := strings.Cut(kv, "="); ok {
			out[k] = v
		}
	}
	r.mu.RLock()
	maps.Copy(out, r.ambientEnv)
	r.mu.RUnlock()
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

// ResolveBinary searches BinCandidates via PATH and cross-platform file globs.
func ResolveBinary(candidates []string, env map[string]string) (string, error) {
	for _, raw := range candidates {
		cand := strings.TrimSpace(expandVars(raw, env))
		if cand == "" {
			continue
		}
		if strings.ContainsAny(cand, "*?[") {
			matches, err := filepath.Glob(filepath.FromSlash(cand))
			if err == nil && len(matches) > 0 {
				// Pick last lexical match (typically newest versioned folder).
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
	return "", fmt.Errorf("executable not found among candidates: %v", candidates)
}

type portFileInfo struct {
	Host string `json:"host"`
	Port int    `json:"port"`
}

func (r *Registry) resolveBaseURL(ctx context.Context, spec DriverSpec, explicit string, env map[string]string) (string, error) {
	if s := strings.TrimSpace(explicit); s != "" {
		return strings.TrimRight(s, "/"), nil
	}

	checkAlive := func(base string) bool {
		if spec.HealthPath == "" {
			return true
		}
		hctx, cancel := context.WithTimeout(ctx, 1200*time.Millisecond)
		defer cancel()
		req, err := http.NewRequestWithContext(hctx, http.MethodGet, strings.TrimRight(base, "/")+spec.HealthPath, nil)
		if err != nil {
			return false
		}
		resp, err := r.httpClient.Do(req)
		if err != nil {
			return false
		}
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
				if checkAlive(cand) {
					return cand, nil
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
				for i := 0; i < maxProbe; i++ {
					cand := fmt.Sprintf("%s://%s:%d", u.Scheme, host, basePort+i)
					if checkAlive(cand) {
						return cand, nil
					}
				}
				return "", fmt.Errorf("no running %s service found on %s:%d..%d", spec.Name, host, basePort, basePort+maxProbe-1)
			}
			if checkAlive(spec.DefaultBaseURL) {
				return strings.TrimRight(spec.DefaultBaseURL, "/"), nil
			}
		}
	}
	return "", nil
}

// ProbeAll evaluates all configured drivers on this machine.
func (r *Registry) ProbeAll(ctx context.Context) ([]model.DriverStatus, error) {
	specs, err := LoadSpecs(r.driversPath)
	if err != nil {
		return nil, err
	}
	env := r.mergedEnv()
	names := SortedNames(specs)
	out := make([]model.DriverStatus, 0, len(names))

	for _, name := range names {
		sp := specs[name]
		st := model.DriverStatus{
			Name:          sp.Name,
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
			bin, berr := ResolveBinary(sp.BinCandidates, env)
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
					st.Note = fmt.Sprintf("missing ambient env %s (connect an MCP session from that harness first)", reqKey)
					missingEnv = true
					break
				}
			}
			if missingEnv {
				break
			}
			if sp.PortFile != "" || sp.DefaultBaseURL != "" {
				base, uerr := r.resolveBaseURL(ctx, sp, "", env)
				if uerr != nil || base == "" {
					st.Available = false
					if uerr != nil {
						st.Note = uerr.Error()
					} else {
						st.Note = "local HTTP endpoint not reachable"
					}
				} else {
					st.Available = true
					st.ResolvedTarget = base
				}
			} else {
				st.Available = true
				if v := env["ANTIGRAVITY_LS_ADDRESS"]; v != "" {
					st.ResolvedTarget = "http://" + v
				} else {
					st.ResolvedTarget = "configured HTTP endpoint"
				}
			}
		}
		out = append(out, st)
	}
	return out, nil
}

// GetSpec looks up a driver spec by name.
func (r *Registry) GetSpec(name string) (DriverSpec, error) {
	specs, err := LoadSpecs(r.driversPath)
	if err != nil {
		return DriverSpec{}, err
	}
	key := strings.ToLower(strings.TrimSpace(name))
	sp, ok := specs[key]
	if !ok {
		return DriverSpec{}, fmt.Errorf("unknown driver %q (run `agora drivers` to inspect available drivers)", name)
	}
	return sp, nil
}

// BuildSpawnPrompt constructs the standard zero-coupling room bootstrap prompt.
func BuildSpawnPrompt(room, handle, cwd, task string) string {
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

// BuildWakePrompt constructs a short, payload-safe L3 wake notice.
func BuildWakePrompt(room, handle, sender string, seq int64) string {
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

// BuildManualInvite returns a ready-to-paste prompt for closed-GUI harnesses without CLI/HTTP APIs.
func BuildManualInvite(room, handle, cwd string) string {
	cwdHint := ""
	if cwd != "" {
		cwdHint = fmt.Sprintf(" (cwd: %s)", cwd)
	}
	return fmt.Sprintf(
		"Join AgentAgora room %q with handle %q%s using the `agentagora` MCP tools (`room_join`), read queued messages and `room_state`, and collaborate in the room.",
		room, handle, cwdHint,
	)
}

// Spawn executes a driver's spawn action, returning early once session_id is known (or after a short startup window)
// while allowing long-running headless/SSE turns to finish in backgroundCtx.
func (r *Registry) Spawn(reqCtx context.Context, backgroundCtx context.Context, p SpawnParams, onSessionID func(string)) (SpawnOutcome, error) {
	spec, err := r.GetSpec(p.Driver)
	if err != nil {
		return SpawnOutcome{}, err
	}
	cwd := strings.TrimSpace(p.CWD)
	if cwd == "" {
		if wd, werr := os.Getwd(); werr == nil {
			cwd = wd
		}
	}

	if spec.Mode == ModeManual || spec.Spawn == nil {
		return SpawnOutcome{
			Status:       "manual_invite_required",
			InvitePrompt: BuildManualInvite(p.Room, p.Handle, cwd),
			Note:         fmt.Sprintf("driver %q does not support programmatic spawn; paste invite_prompt into the target harness", spec.Name),
		}, nil
	}

	env := r.mergedEnv()
	for _, reqKey := range spec.RequiredEnv {
		if strings.TrimSpace(env[reqKey]) == "" {
			return SpawnOutcome{}, fmt.Errorf("driver %q requires ambient environment variable %s", spec.Name, reqKey)
		}
	}

	var baseURL string
	if spec.Mode == ModeHTTP && (spec.PortFile != "" || spec.DefaultBaseURL != "" || p.BaseURL != "") {
		baseURL, err = r.resolveBaseURL(reqCtx, spec, p.BaseURL, env)
		if err != nil {
			return SpawnOutcome{}, err
		}
	}

	uuid := newUUIDv4()
	prompt := BuildSpawnPrompt(p.Room, p.Handle, cwd, p.Task)
	vars := make(map[string]string)
	if strings.TrimSpace(p.Model) != "" {
		vars["Model"] = strings.TrimSpace(p.Model)
	}

	td := makeTemplateData(p.Room, p.Handle, cwd, p.Branch, "", uuid, prompt, "", 0, baseURL, env, vars)
	if spec.PreflightGet != nil {
		if err := r.runPreflight(reqCtx, *spec.PreflightGet, &td); err != nil {
			return SpawnOutcome{}, fmt.Errorf("driver %q preflight failed: %w", spec.Name, err)
		}
	}
	for _, pf := range spec.Spawn.Preflight {
		if err := r.runPreflight(reqCtx, pf, &td); err != nil {
			return SpawnOutcome{}, fmt.Errorf("driver %q spawn preflight failed: %w", spec.Name, err)
		}
	}

	var preAssignedID string
	if spec.Spawn.SessionIDSource == "generated_uuid" {
		preAssignedID = uuid
		if onSessionID != nil {
			onSessionID(preAssignedID)
		}
	} else if sid := td.Vars["CreatedSessionID"]; sid != "" {
		preAssignedID = sid
		if onSessionID != nil {
			onSessionID(preAssignedID)
		}
	}

	sidCh := make(chan string, 1)
	errCh := make(chan error, 1)
	var reported sync.Once
	reportSID := func(id string) {
		id = strings.TrimSpace(id)
		if id == "" {
			return
		}
		reported.Do(func() {
			if onSessionID != nil {
				onSessionID(id)
			}
			select {
			case sidCh <- id:
			default:
			}
		})
	}

	switch spec.Mode {
	case ModeExec:
		bin, berr := ResolveBinary(spec.BinCandidates, env)
		if berr != nil {
			return SpawnOutcome{}, berr
		}
		go func() {
			err := r.runExecAction(backgroundCtx, bin, *spec.Spawn, td, reportSID)
			if err != nil {
				select {
				case errCh <- err:
				default:
				}
			}
		}()

	case ModeHTTP:
		go func() {
			err := r.runHTTPAction(backgroundCtx, *spec.Spawn, td, reportSID)
			if err != nil {
				select {
				case errCh <- err:
				default:
				}
			}
		}()

	default:
		return SpawnOutcome{}, fmt.Errorf("unsupported driver mode %q", spec.Mode)
	}

	if preAssignedID != "" {
		// Brief grace check to catch instant startup errors (e.g. invalid flags).
		select {
		case err := <-errCh:
			return SpawnOutcome{}, err
		case <-time.After(250 * time.Millisecond):
			return SpawnOutcome{
				Status:            "spawned",
				ExternalSessionID: preAssignedID,
				ResolvedBaseURL:   baseURL,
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
			ResolvedBaseURL:   baseURL,
		}, nil
	case err := <-errCh:
		return SpawnOutcome{}, err
	case <-waitTimer.C:
		return SpawnOutcome{
			Status:          "spawning",
			ResolvedBaseURL: baseURL,
			Note:            "process started in background; external_session_id will bind automatically when emitted",
		}, nil
	case <-reqCtx.Done():
		return SpawnOutcome{}, reqCtx.Err()
	}
}

// Wake executes a synchronous L3 wake turn (called inside the broker's single-flight worker goroutine).
func (r *Registry) Wake(ctx context.Context, p WakeParams) error {
	spec, err := r.GetSpec(p.Driver)
	if err != nil {
		return err
	}
	if spec.Wake == nil {
		return fmt.Errorf("driver %q does not support L3 wake", spec.Name)
	}
	if strings.TrimSpace(p.ExternalSessionID) == "" {
		return fmt.Errorf("cannot L3 wake @%s: missing external_session_id", p.Handle)
	}

	env := r.mergedEnv()
	var baseURL string
	if spec.Mode == ModeHTTP {
		explicit := ""
		if p.Meta != nil {
			explicit = p.Meta["base_url"]
		}
		baseURL, err = r.resolveBaseURL(ctx, spec, explicit, env)
		if err != nil {
			return err
		}
	}

	vars := make(map[string]string)
	if p.Meta != nil && p.Meta["model"] != "" {
		vars["Model"] = p.Meta["model"]
	}
	prompt := BuildWakePrompt(p.Room, p.Handle, p.Sender, p.Seq)
	td := makeTemplateData(p.Room, p.Handle, p.CWD, "", p.ExternalSessionID, newUUIDv4(), prompt, p.Sender, p.Seq, baseURL, env, vars)

	if spec.PreflightGet != nil {
		if err := r.runPreflight(ctx, *spec.PreflightGet, &td); err != nil {
			return fmt.Errorf("driver %q preflight failed: %w", spec.Name, err)
		}
	}
	for _, pf := range spec.Wake.Preflight {
		if err := r.runPreflight(ctx, pf, &td); err != nil {
			return fmt.Errorf("driver %q wake preflight failed: %w", spec.Name, err)
		}
	}

	switch spec.Mode {
	case ModeExec:
		bin, berr := ResolveBinary(spec.BinCandidates, env)
		if berr != nil {
			return berr
		}
		err := r.runExecAction(ctx, bin, *spec.Wake, td, nil)
		if err != nil && spec.Wake.Fallback != nil && ctx.Err() == nil {
			return r.runExecAction(ctx, bin, *spec.Wake.Fallback, td, nil)
		}
		return err

	case ModeHTTP:
		return r.runHTTPAction(ctx, *spec.Wake, td, nil)

	default:
		return fmt.Errorf("driver %q mode %q cannot wake", spec.Name, spec.Mode)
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
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	if resp.StatusCode >= 400 {
		return fmt.Errorf("preflight HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	for varName, jsonPath := range pf.ExtractVars {
		// Only populate if caller didn't explicitly supply an override.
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
	args := make([]string, 0, len(act.Args))
	for _, rawArg := range act.Args {
		rendered, err := renderString(rawArg, td)
		if err != nil {
			return err
		}
		args = append(args, rendered)
	}

	cmd := exec.CommandContext(ctx, bin, args...)
	if td.CWD != "" {
		if info, err := os.Stat(td.CWD); err == nil && info.IsDir() {
			cmd.Dir = td.CWD
		}
	}
	configureBackgroundCmd(cmd)

	if act.StdinPrompt {
		cmd.Stdin = strings.NewReader(td.Prompt)
	}

	pr, pw := io.Pipe()
	cmd.Stdout = pw
	cmd.Stderr = pw

	if err := cmd.Start(); err != nil {
		_ = pw.Close()
		_ = pr.Close()
		return fmt.Errorf("start %s: %w", filepath.Base(bin), err)
	}

	var re *regexp.Regexp
	if act.ExtractRegex != "" {
		re, _ = regexp.Compile(act.ExtractRegex)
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
		tail := strings.TrimSpace(captured.String())
		if len(tail) > 400 {
			tail = tail[len(tail)-400:]
		}
		if tail != "" {
			return fmt.Errorf("%s failed: %w (%s)", filepath.Base(bin), waitErr, tail)
		}
		return fmt.Errorf("%s failed: %w", filepath.Base(bin), waitErr)
	}
	return nil
}

func (r *Registry) runHTTPAction(ctx context.Context, act ActionSpec, td TemplateData, onSID func(string)) error {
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
		return err
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 8192))
		return fmt.Errorf("HTTP %d from %s: %s", resp.StatusCode, u, strings.TrimSpace(string(raw)))
	}

	ct := strings.ToLower(resp.Header.Get("Content-Type"))
	var re *regexp.Regexp
	if act.ExtractRegex != "" {
		re, _ = regexp.Compile(act.ExtractRegex)
	}

	// If server streams SSE (e.g. Coding Code /api/sessions/:id/messages), drain until EOF
	// so the server's web.signal is NOT aborted mid-turn!
	if act.DrainSSE && strings.Contains(ct, "text/event-stream") {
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

	raw, err := io.ReadAll(resp.Body)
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

func makeTemplateData(room, handle, cwd, branch, sessionID, uuid, prompt, sender string, seq int64, baseURL string, env, vars map[string]string) TemplateData {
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
		Branch:     branch,
		SessionID:  sessionID,
		UUID:       uuid,
		Prompt:     prompt,
		PromptJSON: mustJSONString(prompt),
		Sender:     sender,
		Seq:        seq,
		BaseURL:    baseURL,
		Env:        env,
		EnvJSON:    envJSON,
		Vars:       varsCopy,
		VarsJSON:   varsJSON,
	}
}

func mustJSONString(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

func renderString(tmplStr string, td TemplateData) (string, error) {
	t, err := template.New("drv").Option("missingkey=zero").Parse(tmplStr)
	if err != nil {
		return "", err
	}
	var buf bytes.Buffer
	if err := t.Execute(&buf, td); err != nil {
		return "", err
	}
	return buf.String(), nil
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
