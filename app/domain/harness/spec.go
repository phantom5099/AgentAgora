// Package harness 管理声明式外部 Agent 驱动能力、宿主白名单环境变量同步，
// 以及底层子进程与 HTTP/SSE 外部会话拉起和唤醒执行引擎（零房间域依赖）。
package harness

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/url"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
)

// DriverMode 枚举驱动声明支持的三类执行模式。
type DriverMode string

// 驱动及动作配置允许的执行模式常量。
const (
	// ModeExec 通过拉起本地子进程执行召入或唤醒动作。
	ModeExec DriverMode = "exec"
	// ModeHTTP 通过向本地 HTTP/SSE 服务发请求执行召入或唤醒动作。
	ModeHTTP DriverMode = "http"
	// ModeManual 不具备程序化拉起能力，退化为生成可复制的手动邀请提示词。
	ModeManual DriverMode = "manual"
)

// validateDriverMode 校验驱动声明的主模式是否合法。
func validateDriverMode(m DriverMode) error {
	switch m {
	case ModeExec, ModeHTTP, ModeManual:
		return nil
	default:
		return fmt.Errorf("%w: unsupported driver mode %q (expected exec, http, or manual)", ErrDriverConfig, m)
	}
}

// validateActionMode 校验单个动作覆盖模式是否合法（空字符串表示继承驱动主模式）。
func validateActionMode(m DriverMode) error {
	if m == "" {
		return nil
	}
	return validateDriverMode(m)
}

// parseHTTPBaseURL 解析并校验 http/https 基准地址，返回去尾斜杠的标准 URL 及补齐默认端口（80/443）的 TCP 拨号地址。
func parseHTTPBaseURL(raw string) (baseURL, dialAddr string, err error) {
	trimmed := strings.TrimSpace(raw)
	u, err := url.Parse(trimmed)
	if err != nil {
		return "", "", err
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", "", fmt.Errorf("scheme must be http or https")
	}
	host := u.Hostname()
	if host == "" {
		return "", "", fmt.Errorf("missing host")
	}
	port := u.Port()
	if port == "" {
		if scheme == "https" {
			port = "443"
		} else {
			port = "80"
		}
	} else {
		n, perr := strconv.Atoi(port)
		if perr != nil || n < 1 || n > 65535 {
			return "", "", fmt.Errorf("invalid port %q", port)
		}
	}
	return strings.TrimRight(trimmed, "/"), net.JoinHostPort(host, port), nil
}

// actionSpec 以声明式配置描述一次召入（spawn）或唤醒（wake）动作的具体执行方式。
type actionSpec struct {
	// Mode 为可选动作模式覆盖，留空时继承所属 driverSpec.Mode。
	Mode DriverMode `json:"mode,omitempty"`
	// BinCandidates 为该动作专用的可执行文件候选列表，非空时优先于驱动级配置。
	BinCandidates []string `json:"bin_candidates,omitempty"`

	// Args 为 exec 模式下传给子进程的命令行参数模板列表。
	Args []string `json:"args,omitempty"`
	// StdinPrompt 为 true 时将渲染后的提示词通过标准输入喂给子进程。
	StdinPrompt bool `json:"stdin_prompt,omitempty"`
	// Fallback 为主唤醒命令失败（且上下文未取消）时尝试的备用执行配置。
	Fallback *actionSpec `json:"fallback,omitempty"`
	// fallbackWhen 可将内置驱动的回退限定到特定启动错误，避免重复投递已受理的消息。
	fallbackWhen func(sessionID string, err error) bool

	// Method 为 http 模式下的请求方法，留空时默认使用 POST。
	Method string `json:"method,omitempty"`
	// URL 为 http 模式下支持模板渲染的目标请求地址。
	URL string `json:"url,omitempty"`
	// Headers 为 http 模式下支持模板渲染的请求头键值对。
	Headers map[string]string `json:"headers,omitempty"`
	// BodyTemplate 为 http 模式下的请求体模板。
	BodyTemplate string `json:"body_template,omitempty"`
	// DrainSSE 为 true 时在响应为 text/event-stream 时持续排空至流结束，避免服务端提前中止回合。
	DrainSSE bool `json:"drain_sse,omitempty"`

	// SessionIDSource 指定外部会话 ID 的特殊来源（如 "generated_uuid" 表示复用预生成 UUID）。
	SessionIDSource string `json:"session_id_source,omitempty"`
	// ExtractRegex 为从子进程输出或 HTTP/SSE 响应提取外部会话 ID 的正则表达式（取第 1 捕获组）。
	ExtractRegex string `json:"extract_regex,omitempty"`
	// ExtractJSON 为从 JSON 响应或输出行提取外部会话 ID 的点分字段路径。
	ExtractJSON string `json:"extract_json,omitempty"`
}

// driverSpec 定义零硬编码的外部 Harness 驱动完整声明，涵盖探测、召入与唤醒规则。
type driverSpec struct {
	// Name 为驱动规范主名称（全小写），用作注册表键与持久化标识。
	Name string `json:"name"`
	// Aliases 为指向本驱动的别名列表（大小写不敏感匹配）。
	Aliases []string `json:"aliases,omitempty"`
	// Description 为展示给用户与 CLI 的驱动简短说明。
	Description string `json:"description,omitempty"`
	// Mode 为驱动默认执行模式（exec、http 或 manual）。
	Mode DriverMode `json:"mode"`
	// BinCandidates 为驱动级可执行文件候选路径或命令名列表。
	BinCandidates []string `json:"bin_candidates,omitempty"`
	// DefaultBaseURL 为本地 HTTP 驱动的默认基准地址。
	DefaultBaseURL string `json:"default_base_url,omitempty"`
	// RequiredEnv 为运行本驱动前必须存在于合并环境变量中的键名列表。
	RequiredEnv []string `json:"required_env,omitempty"`
	// EndpointEnv 为存放动态服务监听地址（host:port）的环境变量名，用于 TCP 探活。
	EndpointEnv string `json:"endpoint_env,omitempty"`
	// Spawn 为召入新会话时的动作声明，nil 表示不支持程序化召入。
	Spawn *actionSpec `json:"spawn,omitempty"`
	// Wake 为执行 L3 唤醒既有会话时的动作声明，nil 表示不支持 L3 唤醒。
	Wake *actionSpec `json:"wake,omitempty"`
}

// driversFile 对应数据目录下 drivers.json 的顶层反序列化结构。
type driversFile struct {
	// Drivers 为用户自定义或覆盖内置驱动的键值映射，键为驱动名。
	Drivers map[string]driverSpec `json:"drivers"`
}

// codexWriterConflict 只识别目标会话的写锁冲突。会话不存在等错误也使用 -32600。
func codexWriterConflict(sessionID string, err error) bool {
	exit, ok := errors.AsType[*exec.ExitError](err)
	if !ok || exit.ExitCode() != 1 {
		return false
	}
	want := fmt.Sprintf("Error: thread/resume: thread/resume failed: thread %s already has an active writer (code -32600)", sessionID)
	return string(exit.Stderr) == want
}

// builtinSpecs 返回内置支持的全部外部 Harness 驱动默认声明映射。
func builtinSpecs() map[string]driverSpec {
	return map[string]driverSpec{
		"codex": {
			Name:        "codex",
			Description: "OpenAI Codex CLI (exec resume, queue on writer conflict)",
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
			// --json 让会话事件独占 stdout，首个事件后不再尝试排队。
			Wake: &actionSpec{
				Args:         []string{"exec", "--skip-git-repo-check", "--json", "resume", "--", "{{.SessionID}}", "-"},
				StdinPrompt:  true,
				fallbackWhen: codexWriterConflict,
				Fallback: &actionSpec{
					Args: []string{"queue", "--thread", "{{.SessionID}}", "--message", "{{.Prompt}}"},
				},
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
				BodyTemplate: `{ {{if .Env.ANTIGRAVITY_PROJECT_ID}}"projectId":{{json .Env.ANTIGRAVITY_PROJECT_ID}},{{end}}"model":{{if .Model}}{{json .Model}}{{else}}"flash"{{end}},"title":"Agora #{{.Room}} (@{{.Handle}})","prompt":[{"text":{{json .Prompt}}}]}`,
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
		"manual": {
			Name:        "manual",
			Description: "Zero-CLI / closed-GUI fallback (queues message and returns copy-paste invite prompt)",
			Mode:        ModeManual,
		},
	}
}

// loadSpecs 加载内置驱动声明，并在 driversPath 存在时读取用户 drivers.json 执行合并与模式校验。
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

// validateDriverSpec 校验单条驱动声明的主模式、默认 HTTP 基准地址以及动作模式。
func validateDriverSpec(key string, sp driverSpec) error {
	if err := validateDriverMode(sp.Mode); err != nil {
		return fmt.Errorf("driver %q: %w", key, err)
	}
	if strings.TrimSpace(sp.DefaultBaseURL) != "" {
		if _, _, err := parseHTTPBaseURL(sp.DefaultBaseURL); err != nil {
			return fmt.Errorf("%w: driver %q invalid default_base_url %q: %w", ErrDriverConfig, key, sp.DefaultBaseURL, err)
		}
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

// mergeSpec 用用户覆盖项 ov 中的非零字段更新基础驱动声明 base，保留未指定的默认配置。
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
	if ov.DefaultBaseURL != "" {
		base.DefaultBaseURL = ov.DefaultBaseURL
	}
	if len(ov.RequiredEnv) > 0 {
		base.RequiredEnv = ov.RequiredEnv
	}
	if ov.EndpointEnv != "" {
		base.EndpointEnv = ov.EndpointEnv
	}
	if ov.Spawn != nil {
		base.Spawn = ov.Spawn
	}
	if ov.Wake != nil {
		base.Wake = ov.Wake
	}
	return base
}

// sortedNames 按字典序返回驱动声明映射中的所有主名称键。
func sortedNames(m map[string]driverSpec) []string {
	keys := slices.Collect(maps.Keys(m))
	slices.Sort(keys)
	return keys
}
