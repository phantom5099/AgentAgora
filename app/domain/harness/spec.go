// Package harness manages declarative external agent drivers, 3-phase session summon,
// ambient host environment synchronization, and single-flight coalesced L3 wakeups.
package harness

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"
)

// DriverMode enumerates the declarative execution modes supported by harness drivers.
type DriverMode string

const (
	ModeExec   DriverMode = "exec"
	ModeHTTP   DriverMode = "http"
	ModeManual DriverMode = "manual"
)

func validateDriverMode(m DriverMode) error {
	switch m {
	case ModeExec, ModeHTTP, ModeManual:
		return nil
	default:
		return fmt.Errorf("%w: unsupported driver mode %q (expected exec, http, or manual)", ErrDriverConfig, m)
	}
}

func validateActionMode(m DriverMode) error {
	if m == "" {
		return nil
	}
	return validateDriverMode(m)
}

// redactedSecret wraps sensitive credentials (such as CSRF tokens) so accidental
// formatting or JSON marshaling always emits "[REDACTED]" instead of leaking secrets.
type redactedSecret struct {
	val string
}

func newRedactedSecret(raw string) redactedSecret { return redactedSecret{val: raw} }

// Reveal returns the underlying secret value only at explicit I/O boundaries.
func (s redactedSecret) Reveal() string { return s.val }

func (redactedSecret) String() string   { return "[REDACTED]" }
func (redactedSecret) GoString() string { return "[REDACTED]" }

func (redactedSecret) MarshalJSON() ([]byte, error) {
	return []byte(`"[REDACTED]"`), nil
}

// preflightSpec fetches dynamic defaults or pre-creates a session prior to spawn or wake.
type preflightSpec struct {
	Method       string            `json:"method,omitempty"`
	URL          string            `json:"url"`
	Headers      map[string]string `json:"headers,omitempty"`
	BodyTemplate string            `json:"body_template,omitempty"`
	ExtractVars  map[string]string `json:"extract_vars,omitempty"`
}

// autoStartSpec declaratively configures host-side on-demand startup for local HTTP runtimes.
type autoStartSpec struct {
	BinCandidates   []string          `json:"bin_candidates,omitempty"`
	Args            []string          `json:"args,omitempty"`
	WorkDir         string            `json:"work_dir,omitempty"`
	Env             map[string]string `json:"env,omitempty"`
	ReadyTimeoutSec int               `json:"ready_timeout_sec,omitempty"`
}

// actionSpec declaratively describes how to spawn a new session or wake an existing session.
type actionSpec struct {
	Mode          DriverMode      `json:"mode,omitempty"` // optional override of driverSpec.Mode
	BinCandidates []string        `json:"bin_candidates,omitempty"`
	Preflight     []preflightSpec `json:"preflight,omitempty"`

	// Exec fields
	Args        []string    `json:"args,omitempty"`
	StdinPrompt bool        `json:"stdin_prompt,omitempty"`
	Fallback    *actionSpec `json:"fallback,omitempty"`

	// HTTP fields
	Method       string            `json:"method,omitempty"`
	URL          string            `json:"url,omitempty"`
	Headers      map[string]string `json:"headers,omitempty"`
	BodyTemplate string            `json:"body_template,omitempty"`
	DrainSSE     bool              `json:"drain_sse,omitempty"`

	// Session ID extraction (used by spawn)
	SessionIDSource string `json:"session_id_source,omitempty"`
	ExtractRegex    string `json:"extract_regex,omitempty"`
	ExtractJSON     string `json:"extract_json,omitempty"`
}

// driverSpec defines a zero-hardcoding harness integration.
type driverSpec struct {
	Name           string         `json:"name"`
	Aliases        []string       `json:"aliases,omitempty"`
	Description    string         `json:"description,omitempty"`
	Mode           DriverMode     `json:"mode"`
	BinCandidates  []string       `json:"bin_candidates,omitempty"`
	PortFile       string         `json:"port_file,omitempty"`
	DefaultBaseURL string         `json:"default_base_url,omitempty"`
	PortRange      int            `json:"port_range,omitempty"`
	HealthPath     string         `json:"health_path,omitempty"`
	RequiredEnv    []string       `json:"required_env,omitempty"`
	EndpointEnv    string         `json:"endpoint_env,omitempty"`
	AutoStart      *autoStartSpec `json:"auto_start,omitempty"`
	PreflightGet   *preflightSpec `json:"preflight_get,omitempty"`
	Spawn          *actionSpec    `json:"spawn,omitempty"`
	Wake           *actionSpec    `json:"wake,omitempty"`
}

type driversFile struct {
	Drivers map[string]driverSpec `json:"drivers"`
}

func builtinSpecs() map[string]driverSpec {
	return map[string]driverSpec{
		"codex": {
			Name:        "codex",
			Description: "OpenAI Codex CLI (exec spawn + exec resume wake)",
			Mode:        ModeExec,
			BinCandidates: []string{
				"codex",
				"${ProgramFiles}/WindowsApps/OpenAI.Codex_*/app/resources/codex.exe",
				"${LOCALAPPDATA}/OpenAI/Codex/bin/*/codex.exe",
			},
			Spawn: &actionSpec{
				Args:         []string{"exec", "--skip-git-repo-check", "--approve-for-me", "-C", "{{.CWD}}", "-"},
				StdinPrompt:  true,
				ExtractRegex: `(?i)session id:\s*([0-9a-f-]{8,})`,
			},
			Wake: &actionSpec{
				Args:        []string{"exec", "--approve-for-me", "--skip-git-repo-check", "-C", "{{.CWD}}", "resume", "{{.SessionID}}", "-"},
				StdinPrompt: true,
			},
		},
		"claude": {
			Name:        "claude",
			Description: "Anthropic Claude Code CLI (UUID-bound headless spawn + --resume wake)",
			Mode:        ModeExec,
			BinCandidates: []string{
				"claude",
				"${USERPROFILE}/.local/bin/claude.exe",
				"${HOME}/.local/bin/claude",
			},
			Spawn: &actionSpec{
				Args:            []string{"-p", "--session-id", "{{.UUID}}", "--permission-mode", "acceptEdits", "--output-format", "json"},
				StdinPrompt:     true,
				SessionIDSource: "generated_uuid",
			},
			Wake: &actionSpec{
				Args:        []string{"-p", "--resume", "{{.SessionID}}", "--permission-mode", "acceptEdits"},
				StdinPrompt: true,
			},
		},
		"opencode": {
			Name:          "opencode",
			Description:   "OpenCode CLI (JSON run spawn + -s session wake)",
			Mode:          ModeExec,
			BinCandidates: []string{"opencode"},
			Spawn: &actionSpec{
				Args:         []string{"run", "--dir", "{{.CWD}}", "--format", "json", "{{.Prompt}}"},
				ExtractRegex: `"sessionID"\s*:\s*"([^"]+)"`,
			},
			Wake: &actionSpec{
				Args: []string{"run", "--dir", "{{.CWD}}", "-s", "{{.SessionID}}", "{{.Prompt}}"},
			},
		},
		"agy": {
			Name:          "agy",
			Description:   "Google Antigravity CLI (non-interactive -p spawn + --conversation wake)",
			Mode:          ModeExec,
			BinCandidates: []string{"agy"},
			Spawn: &actionSpec{
				Args:        []string{"-p", "{{.Prompt}}", "--output-format", "json"},
				ExtractJSON: "conversationId",
			},
			Wake: &actionSpec{
				Args: []string{"--conversation", "{{.SessionID}}", "-p", "{{.Prompt}}"},
			},
		},
		"antigravity-app": {
			Name:        "antigravity-app",
			Aliases:     []string{"antigravity", "gemini"},
			Description: "Google Antigravity Desktop (ConversationService spawn + agentapi L3 wake)",
			Mode:        ModeHTTP,
			RequiredEnv: []string{"ANTIGRAVITY_LS_ADDRESS", "ANTIGRAVITY_CSRF_TOKEN"},
			EndpointEnv: "ANTIGRAVITY_LS_ADDRESS",
			Spawn: &actionSpec{
				Mode:   ModeHTTP,
				Method: "POST",
				URL:    "http://{{.Env.ANTIGRAVITY_LS_ADDRESS}}/product.v1.ConversationService/CreateConversation",
				Headers: map[string]string{
					"Content-Type":             "application/json",
					"Connect-Protocol-Version": "1",
					"x-antigravity-csrf-token": "{{.Env.ANTIGRAVITY_CSRF_TOKEN}}",
				},
				BodyTemplate: `{ {{if .Env.ANTIGRAVITY_PROJECT_ID}}"projectId":{{.EnvJSON.ANTIGRAVITY_PROJECT_ID}},{{end}}"model":{{if .Vars.Model}}{{.VarsJSON.Model}}{{else}}"flash"{{end}},"title":"Agora #{{.Room}} (@{{.Handle}})","prompt":[{"text":{{.PromptJSON}}}]}`,
				ExtractJSON:  "conversation.id",
			},
			Wake: &actionSpec{
				Mode: ModeExec,
				BinCandidates: []string{
					"${ANTIGRAVITY_AGENTAPI_EXE}",
					"${LOCALAPPDATA}/Programs/antigravity/resources/bin/language_server.exe",
					"/Applications/Antigravity.app/Contents/Resources/bin/language_server",
				},
				Args: []string{"agentapi", "send-message", "--as-user", "{{.SessionID}}", "{{.Prompt}}"},
				Fallback: &actionSpec{
					Mode: ModeExec,
					Args: []string{"agentapi", "send-message", "{{.SessionID}}", "{{.Prompt}}"},
				},
			},
		},
		"codingcode": {
			Name:           "codingcode",
			Description:    "Coding Code local HTTP/SSE runtime (auto-discovers or auto-starts on 127.0.0.1:23817+)",
			Mode:           ModeHTTP,
			PortFile:       "${USERPROFILE}/.codingcode/server.json",
			DefaultBaseURL: "http://127.0.0.1:23817",
			PortRange:      10,
			HealthPath:     "/api/models",
			AutoStart: &autoStartSpec{
				BinCandidates:   []string{"codingcode"},
				ReadyTimeoutSec: 15,
			},
			PreflightGet: &preflightSpec{
				URL:         "{{.BaseURL}}/api/models",
				ExtractVars: map[string]string{"Model": "activeId"},
			},
			Spawn: &actionSpec{
				Preflight: []preflightSpec{
					{
						Method:       "POST",
						URL:          "{{.BaseURL}}/api/sessions",
						Headers:      map[string]string{"Content-Type": "application/json"},
						BodyTemplate: `{"cwd":{{.CWDJSON}},"model":{{.VarsJSON.Model}},"permissionMode":"bypass"}`,
						ExtractVars:  map[string]string{"CreatedSessionID": "sessionId"},
					},
				},
				Method:       "POST",
				URL:          "{{.BaseURL}}/api/sessions/{{.Vars.CreatedSessionID}}/messages",
				Headers:      map[string]string{"Content-Type": "application/json"},
				BodyTemplate: `{"input":[{"type":"text","text":{{.PromptJSON}}}],"cwd":{{.CWDJSON}},"model":{{.VarsJSON.Model}}}`,
				DrainSSE:     true,
				ExtractRegex: `"sessionId"\s*:\s*"([^"]+)"`,
			},
			Wake: &actionSpec{
				Method:       "POST",
				URL:          "{{.BaseURL}}/api/sessions/{{.SessionID}}/messages",
				Headers:      map[string]string{"Content-Type": "application/json"},
				BodyTemplate: `{"input":[{"type":"text","text":{{.PromptJSON}}}],"cwd":{{.CWDJSON}},"model":{{.VarsJSON.Model}}}`,
				DrainSSE:     true,
			},
		},
		"manual": {
			Name:        "manual",
			Description: "Zero-CLI / closed-GUI fallback (queues message and returns copy-paste invite prompt)",
			Mode:        ModeManual,
		},
	}
}

func loadSpecs(driversPath string) (map[string]driverSpec, error) {
	merged := builtinSpecs()
	if driversPath == "" {
		return merged, nil
	}
	raw, err := os.ReadFile(driversPath)
	if err != nil {
		if os.IsNotExist(err) {
			return merged, nil
		}
		return nil, fmt.Errorf("%w: read drivers.json: %w", ErrDriverConfig, err)
	}
	var df driversFile
	if err := json.Unmarshal(raw, &df); err != nil {
		return nil, fmt.Errorf("%w: parse drivers.json: %w", ErrDriverConfig, err)
	}
	for rawKey, ov := range df.Drivers {
		key := strings.ToLower(strings.TrimSpace(rawKey))
		var spec driverSpec
		if base, exists := merged[key]; exists {
			spec = mergeSpec(base, ov)
		} else {
			if ov.Name == "" {
				ov.Name = key
			}
			spec = ov
		}
		if err := validateDriverSpec(key, spec); err != nil {
			return nil, err
		}
		merged[key] = spec
	}
	return merged, nil
}

func validateDriverSpec(key string, sp driverSpec) error {
	if err := validateDriverMode(sp.Mode); err != nil {
		return fmt.Errorf("driver %q: %w", key, err)
	}
	if sp.Spawn != nil {
		if err := validateActionMode(sp.Spawn.Mode); err != nil {
			return fmt.Errorf("driver %q spawn: %w", key, err)
		}
	}
	if sp.Wake != nil {
		if err := validateActionMode(sp.Wake.Mode); err != nil {
			return fmt.Errorf("driver %q wake: %w", key, err)
		}
		if sp.Wake.Fallback != nil {
			if err := validateActionMode(sp.Wake.Fallback.Mode); err != nil {
				return fmt.Errorf("driver %q wake.fallback: %w", key, err)
			}
		}
	}
	return nil
}

func mergeSpec(base, ov driverSpec) driverSpec {
	if ov.Name != "" {
		base.Name = ov.Name
	}
	if len(ov.Aliases) > 0 {
		base.Aliases = ov.Aliases
	}
	if ov.Description != "" {
		base.Description = ov.Description
	}
	if ov.Mode != "" {
		base.Mode = ov.Mode
	}
	if len(ov.BinCandidates) > 0 {
		base.BinCandidates = ov.BinCandidates
	}
	if ov.PortFile != "" {
		base.PortFile = ov.PortFile
	}
	if ov.DefaultBaseURL != "" {
		base.DefaultBaseURL = ov.DefaultBaseURL
	}
	if ov.PortRange > 0 {
		base.PortRange = ov.PortRange
	}
	if ov.HealthPath != "" {
		base.HealthPath = ov.HealthPath
	}
	if len(ov.RequiredEnv) > 0 {
		base.RequiredEnv = ov.RequiredEnv
	}
	if ov.EndpointEnv != "" {
		base.EndpointEnv = ov.EndpointEnv
	}
	if ov.AutoStart != nil {
		base.AutoStart = ov.AutoStart
	}
	if ov.PreflightGet != nil {
		base.PreflightGet = ov.PreflightGet
	}
	if ov.Spawn != nil {
		base.Spawn = ov.Spawn
	}
	if ov.Wake != nil {
		base.Wake = ov.Wake
	}
	return base
}

func sortedNames(m map[string]driverSpec) []string {
	keys := slices.Collect(maps.Keys(m))
	slices.Sort(keys)
	return keys
}
