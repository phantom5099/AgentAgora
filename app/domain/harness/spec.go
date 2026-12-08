// Package harness 管理声明式外部 Agent 驱动、三阶段会话召入（Summon）、
// 宿主环境变量同步与单飞合并的 L3 自动唤醒。
//
// 独占设计秘密：声明式 drivers.json 与内置驱动合并及别名解析、白名单宿主环境变量前缀与脱敏落盘、
// 三阶段 Summon 预检/按需自启/回滚编排、单飞合并 L3 Waker 的冷却与去重策略。
package harness

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"slices"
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

// redactedSecret 封装敏感凭据（如 CSRF Token），确保意外格式化或 JSON 序列化时
// 恒定输出 "[REDACTED]"，避免凭据明文泄漏到日志或诊断响应中。
type redactedSecret struct {
	// val 存放原始敏感字符串，仅在显式 I/O 边界通过 Reveal 读取。
	val string
}

// newRedactedSecret 将明文凭据封装为强制脱敏的值对象。
func newRedactedSecret(raw string) redactedSecret { return redactedSecret{val: raw} }

// Reveal 仅在显式外部 I/O 边界调用，返回底层明文凭据值。
func (s redactedSecret) Reveal() string { return s.val }

// String 实现 fmt.Stringer，防止日志格式化意外泄漏明文凭据。
func (redactedSecret) String() string { return "[REDACTED]" }

// GoString 实现 fmt.GoStringer，防止 %#v 调试输出意外泄漏明文凭据。
func (redactedSecret) GoString() string { return "[REDACTED]" }

// MarshalJSON 实现 json.Marshaler，防止序列化结构体时外泄明文凭据。
func (redactedSecret) MarshalJSON() ([]byte, error) {
	return []byte(`"[REDACTED]"`), nil
}

// preflightSpec 声明在正式召入或唤醒前执行的 HTTP 预检请求，
// 用于拉取运行时动态默认值（如当前模型）或预先创建外部会话。
type preflightSpec struct {
	// Method 为 HTTP 请求方法，留空时默认使用 GET。
	Method string `json:"method,omitempty"`
	// URL 为支持 Go 模板渲染的预检目标地址。
	URL string `json:"url"`
	// Headers 为需随预检请求附带的 HTTP 请求头模板映射。
	Headers map[string]string `json:"headers,omitempty"`
	// BodyTemplate 为可选的请求体模板，非空时渲染后发送。
	BodyTemplate string `json:"body_template,omitempty"`
	// ExtractVars 定义从响应 JSON 提取到模板 Vars 的变量名与点分路径映射。
	ExtractVars map[string]string `json:"extract_vars,omitempty"`
}

// autoStartSpec 声明本地 HTTP 驱动服务未运行时在宿主机按需后台拉起的启动参数。
type autoStartSpec struct {
	// BinCandidates 为按优先级排列的可执行文件名或通配路径候选列表。
	BinCandidates []string `json:"bin_candidates,omitempty"`
	// Args 为传给后台服务进程的命令行参数列表（支持环境变量展开）。
	Args []string `json:"args,omitempty"`
	// WorkDir 为可选的后台进程工作目录（支持环境变量展开）。
	WorkDir string `json:"work_dir,omitempty"`
	// Env 为按需自启时追加或覆盖到子进程的额外环境变量映射。
	Env map[string]string `json:"env,omitempty"`
	// ReadyTimeoutSec 为等待服务健康检查就绪的超时秒数，非正值时默认 15 秒。
	ReadyTimeoutSec int `json:"ready_timeout_sec,omitempty"`
}

// actionSpec 以声明式配置描述一次召入（spawn）或唤醒（wake）动作的具体执行方式。
type actionSpec struct {
	// Mode 为可选动作模式覆盖，留空时继承所属 driverSpec.Mode。
	Mode DriverMode `json:"mode,omitempty"`
	// BinCandidates 为该动作专用的可执行文件候选列表，非空时优先于驱动级配置。
	BinCandidates []string `json:"bin_candidates,omitempty"`
	// Preflight 为正式执行本动作前按顺序运行的 HTTP 预检步骤列表。
	Preflight []preflightSpec `json:"preflight,omitempty"`

	// Args 为 exec 模式下传给子进程的命令行参数模板列表。
	Args []string `json:"args,omitempty"`
	// StdinPrompt 为 true 时将渲染后的提示词通过标准输入喂给子进程。
	StdinPrompt bool `json:"stdin_prompt,omitempty"`
	// Fallback 为主唤醒命令失败（且上下文未取消）时尝试的备用执行配置。
	Fallback *actionSpec `json:"fallback,omitempty"`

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

// driverSpec 定义零硬编码的外部 Harness 驱动完整声明，涵盖探测、自启、召入与唤醒规则。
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
	// PortFile 为记录运行中本地 HTTP 服务主机与端口的 JSON 文件路径模板。
	PortFile string `json:"port_file,omitempty"`
	// DefaultBaseURL 为本地 HTTP 服务的默认基准地址，用作端口探测起点。
	DefaultBaseURL string `json:"default_base_url,omitempty"`
	// PortRange 为从默认端口起顺序并发探测的连续端口数量。
	PortRange int `json:"port_range,omitempty"`
	// HealthPath 为探测本地 HTTP 服务存活性的健康检查相对路径。
	HealthPath string `json:"health_path,omitempty"`
	// RequiredEnv 为运行本驱动前必须存在于合并环境变量中的键名列表。
	RequiredEnv []string `json:"required_env,omitempty"`
	// EndpointEnv 为存放动态服务监听地址（host:port）的环境变量名，用于 TCP 探活。
	EndpointEnv string `json:"endpoint_env,omitempty"`
	// AutoStart 为本地 HTTP 服务未启动时的按需后台自启配置，nil 表示不自动拉起。
	AutoStart *autoStartSpec `json:"auto_start,omitempty"`
	// PreflightGet 为召入与唤醒共享的前置 GET 预检配置（例如拉取默认模型）。
	PreflightGet *preflightSpec `json:"preflight_get,omitempty"`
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

// builtinSpecs 返回内置支持的全部外部 Harness 驱动默认声明映射。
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

// validateDriverSpec 校验单条驱动声明的主模式以及 spawn、wake、wake.fallback 的动作模式。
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

// sortedNames 按字典序返回驱动声明映射中的所有主名称键。
func sortedNames(m map[string]driverSpec) []string {
	keys := slices.Collect(maps.Keys(m))
	slices.Sort(keys)
	return keys
}
