package driver

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"slices"
)

const (
	ModeExec   = "exec"
	ModeHTTP   = "http"
	ModeManual = "manual"
)

// PreflightSpec fetches dynamic defaults or pre-creates a session before HTTP spawn/wake.
type PreflightSpec struct {
	Method       string            `json:"method,omitempty"` // default GET
	URL          string            `json:"url"`
	Headers      map[string]string `json:"headers,omitempty"`
	BodyTemplate string            `json:"body_template,omitempty"`
	ExtractVars  map[string]string `json:"extract_vars"` // VarName -> dot-separated JSON path
}

// ActionSpec declaratively describes how to spawn a new session or wake an existing session.
type ActionSpec struct {
	Preflight []PreflightSpec `json:"preflight,omitempty"`

	// Exec fields
	Args        []string    `json:"args,omitempty"`
	StdinPrompt bool        `json:"stdin_prompt,omitempty"`
	Fallback    *ActionSpec `json:"fallback,omitempty"`

	// HTTP fields
	Method       string            `json:"method,omitempty"`
	URL          string            `json:"url,omitempty"`
	Headers      map[string]string `json:"headers,omitempty"`
	BodyTemplate string            `json:"body_template,omitempty"`
	DrainSSE     bool              `json:"drain_sse,omitempty"`

	// Session ID extraction (used by spawn)
	SessionIDSource string `json:"session_id_source,omitempty"` // "generated_uuid" or ""
	ExtractRegex    string `json:"extract_regex,omitempty"`
	ExtractJSON     string `json:"extract_json,omitempty"`
}

// DriverSpec defines a declarative harness integration requiring zero custom Go code per agent.
type DriverSpec struct {
	Name           string         `json:"name"`
	Description    string         `json:"description,omitempty"`
	Mode           string         `json:"mode"` // "exec", "http", "manual"
	BinCandidates  []string       `json:"bin_candidates,omitempty"`
	PortFile       string         `json:"port_file,omitempty"`
	DefaultBaseURL string         `json:"default_base_url,omitempty"`
	PortRange      int            `json:"port_range,omitempty"`
	HealthPath     string         `json:"health_path,omitempty"`
	RequiredEnv    []string       `json:"required_env,omitempty"`
	PreflightGet   *PreflightSpec `json:"preflight_get,omitempty"`
	Spawn          *ActionSpec    `json:"spawn,omitempty"`
	Wake           *ActionSpec    `json:"wake,omitempty"`
}

type driversFile struct {
	Drivers map[string]DriverSpec `json:"drivers"`
}

// BuiltinSpecs returns the built-in declarative driver definitions.
func BuiltinSpecs() map[string]DriverSpec {
	return map[string]DriverSpec{
		"codex": {
			Name:        "codex",
			Description: "OpenAI Codex CLI (exec spawn + queue/exec resume wake)",
			Mode:        ModeExec,
			BinCandidates: []string{
				"codex",
				"${ProgramFiles}/WindowsApps/OpenAI.Codex_*/app/resources/codex.exe",
				"${LOCALAPPDATA}/OpenAI/Codex/bin/*/codex.exe",
			},
			Spawn: &ActionSpec{
				Args:         []string{"exec", "--skip-git-repo-check", "--approve-for-me", "-C", "{{.CWD}}", "-"},
				StdinPrompt:  true,
				ExtractRegex: `(?i)session id:\s*([0-9a-f-]{8,})`,
			},
			Wake: &ActionSpec{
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
			Spawn: &ActionSpec{
				Args:            []string{"-p", "--session-id", "{{.UUID}}", "--permission-mode", "acceptEdits", "--output-format", "json"},
				StdinPrompt:     true,
				SessionIDSource: "generated_uuid",
			},
			Wake: &ActionSpec{
				Args:        []string{"-p", "--resume", "{{.SessionID}}", "--permission-mode", "acceptEdits"},
				StdinPrompt: true,
			},
		},
		"opencode": {
			Name:          "opencode",
			Description:   "OpenCode CLI (JSON run spawn + -s session wake)",
			Mode:          ModeExec,
			BinCandidates: []string{"opencode"},
			Spawn: &ActionSpec{
				Args:         []string{"run", "--dir", "{{.CWD}}", "--format", "json", "{{.Prompt}}"},
				ExtractRegex: `"sessionID"\s*:\s*"([^"]+)"`,
			},
			Wake: &ActionSpec{
				Args: []string{"run", "--dir", "{{.CWD}}", "-s", "{{.SessionID}}", "{{.Prompt}}"},
			},
		},
		"agy": {
			Name:          "agy",
			Description:   "Google Antigravity CLI (non-interactive -p spawn + --conversation wake)",
			Mode:          ModeExec,
			BinCandidates: []string{"agy"},
			Spawn: &ActionSpec{
				Args:        []string{"-p", "{{.Prompt}}", "--output-format", "json"},
				ExtractJSON: "conversationId",
			},
			Wake: &ActionSpec{
				Args: []string{"--conversation", "{{.SessionID}}", "-p", "{{.Prompt}}"},
			},
		},
		"antigravity-app": {
			Name:        "antigravity-app",
			Description: "Google Antigravity Desktop UI (ConversationService CreateConversation)",
			Mode:        ModeHTTP,
			RequiredEnv: []string{"ANTIGRAVITY_LS_ADDRESS", "ANTIGRAVITY_CSRF_TOKEN"},
			Spawn: &ActionSpec{
				Method: "POST",
				URL:    "http://{{.Env.ANTIGRAVITY_LS_ADDRESS}}/product.v1.ConversationService/CreateConversation",
				Headers: map[string]string{
					"Content-Type":             "application/json",
					"Connect-Protocol-Version": "1",
					"x-antigravity-csrf-token": "{{.Env.ANTIGRAVITY_CSRF_TOKEN}}",
				},
				BodyTemplate: `{"projectId":{{.EnvJSON.ANTIGRAVITY_PROJECT_ID}},"title":"Agora #{{.Room}} (@{{.Handle}})","prompt":[{"text":{{.PromptJSON}}}]}`,
				ExtractJSON:  "conversation.id",
			},
		},
		"codingcode": {
			Name:           "codingcode",
			Description:    "Coding Code local HTTP/SSE runtime (auto-discovers ~/.codingcode/server.json or 127.0.0.1:23817+)",
			Mode:           ModeHTTP,
			PortFile:       "${USERPROFILE}/.codingcode/server.json",
			DefaultBaseURL: "http://127.0.0.1:23817",
			PortRange:      10,
			HealthPath:     "/api/models",
			PreflightGet: &PreflightSpec{
				URL:         "{{.BaseURL}}/api/models",
				ExtractVars: map[string]string{"Model": "activeId"},
			},
			Spawn: &ActionSpec{
				Preflight: []PreflightSpec{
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
			Wake: &ActionSpec{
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

// LoadSpecs merges built-in driver specs with optional user overrides from driversPath.
func LoadSpecs(driversPath string) (map[string]DriverSpec, error) {
	merged := BuiltinSpecs()
	if driversPath == "" {
		return merged, nil
	}
	raw, err := os.ReadFile(driversPath)
	if err != nil {
		if os.IsNotExist(err) {
			return merged, nil
		}
		return nil, fmt.Errorf("read drivers.json: %w", err)
	}
	var df driversFile
	if err := json.Unmarshal(raw, &df); err != nil {
		return nil, fmt.Errorf("parse drivers.json: %w", err)
	}
	for name, spec := range df.Drivers {
		if spec.Name == "" {
			spec.Name = name
		}
		merged[name] = spec
	}
	return merged, nil
}

func SortedNames(m map[string]DriverSpec) []string {
	keys := slices.Collect(maps.Keys(m))
	slices.Sort(keys)
	return keys
}
