// 本文件实现驱动注册表与底层执行引擎，负责宿主白名单环境变量管理、
// 本地二进制与 HTTP 端点发现、按需后台自启、三阶段召入执行、L3 唤醒及 SSE 流排空。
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

// templateData 聚合驱动 URL、命令行参数与请求体 Go 模板渲染所需的全部变量。
type templateData struct {
	// Room 为规范化后的目标协同房间名。
	Room string
	// Handle 为目标成员在房间内的规范化句柄。
	Handle string
	// CWD 为目标会话的工作目录原始路径。
	CWD string
	// CWDJSON 为经 JSON 字符串转义后的工作目录字面量。
	CWDJSON string
	// SessionID 为 L3 唤醒时引用的外部宿主会话 ID。
	SessionID string
	// UUID 为召入阶段生成的随机 UUIDv4，供支持预分配会话 ID 的驱动使用。
	UUID string
	// Prompt 为渲染后的完整召入或唤醒提示词原文。
	Prompt string
	// PromptJSON 为经 JSON 字符串转义后的提示词字面量。
	PromptJSON string
	// BaseURL 为探测或按需自启解析得到的本地 HTTP 驱动基准地址。
	BaseURL string
	// Env 为当前进程环境与已同步宿主环境变量合并后的明文映射。
	Env map[string]string
	// EnvJSON 为 Env 中各值经 JSON 字符串转义后的映射，供 JSON 请求体模板安全插值。
	EnvJSON map[string]string
	// Vars 为显式传参（如 Model）及 HTTP 预检动态提取的变量映射。
	Vars map[string]string
	// VarsJSON 为 Vars 中各值经 JSON 字符串转义后的映射。
	VarsJSON map[string]string
}

// spawnParams 封装阶段 A 预检与召入计划构建所需的输入参数。
type spawnParams struct {
	// Driver 为用户输入的驱动名称或别名。
	Driver string
	// Room 为规范化后的目标房间名。
	Room string
	// Handle 为规范化后的目标成员句柄。
	Handle string
	// CWD 为可选的工作目录，留空时回退至当前进程工作目录。
	CWD string
	// Model 为可选的模型覆盖名称。
	Model string
	// BaseURL 为可选的显式 HTTP 驱动基准地址覆盖值。
	BaseURL string
	// Task 为用户下发的首轮任务提示文本。
	Task string
}

// spawnOutcome 描述阶段 C 召入初始握手结果，同时允许后台子进程或 SSE 回合继续运行。
type spawnOutcome struct {
	// Status 为召入结果状态（"spawned"、"spawning" 或 "manual_invite_required"）。
	Status string
	// ExternalSessionID 为同步窗口内已确定的外部会话 ID，异步捕获时可能为空。
	ExternalSessionID string
	// ResolvedBaseURL 为本次召入解析出的本地 HTTP 驱动基准地址。
	ResolvedBaseURL string
	// InvitePrompt 为手动模式下供用户复制粘贴的邀请提示词。
	InvitePrompt string
	// Note 为面向调用方的补充说明文本。
	Note string
}

// preparedSpawn 是表示阶段 A 校验产物的闭合和类型接口，仅允许包内手动邀请与可执行计划两种变体实现。
type preparedSpawn interface {
	// specDef 返回解析别名后的完整驱动声明。
	specDef() driverSpec
	// baseURL 返回已解析或按需自启得到的 HTTP 基准地址（非 HTTP 模式为空）。
	baseURL() string
	// assignedSessionID 返回阶段 A 已确定的预分配外部会话 ID（未预分配时为空）。
	assignedSessionID() string
	// isPreparedSpawn 为未导出闭合标记方法，禁止包外类型实现 preparedSpawn。
	isPreparedSpawn()
}

// manualPreparedSpawn 表示不支持程序化拉起的手动邀请召入计划。
type manualPreparedSpawn struct {
	// spec 为解析后的目标驱动声明。
	spec driverSpec
	// outcome 为阶段 A 即已构造完成的手动邀请结果。
	outcome spawnOutcome
}

// specDef 返回手动召入计划关联的驱动声明。
func (m manualPreparedSpawn) specDef() driverSpec { return m.spec }

// baseURL 手动模式无 HTTP 基准地址，固定返回空字符串。
func (manualPreparedSpawn) baseURL() string { return "" }

// assignedSessionID 手动模式无预分配外部会话 ID，固定返回空字符串。
func (manualPreparedSpawn) assignedSessionID() string { return "" }

// isPreparedSpawn 实现 preparedSpawn 的包内闭合标记。
func (manualPreparedSpawn) isPreparedSpawn() {}

// activePreparedSpawn 表示通过阶段 A 全部预检、可在阶段 C 立即启动的可执行或 HTTP 召入计划。
type activePreparedSpawn struct {
	// spec 为解析后的目标驱动声明。
	spec driverSpec
	// actionMode 为本次召入实际生效的执行模式（ModeExec 或 ModeHTTP）。
	actionMode DriverMode
	// resolvedBin 为 ModeExec 下已定位的可执行文件绝对或可用路径。
	resolvedBin string
	// resolvedURL 为 ModeHTTP 下已探活或按需自启就绪的基准地址。
	resolvedURL string
	// preAssignedID 为通过 generated_uuid 或预检提前获得的外部会话 ID。
	preAssignedID string
	// td 为已填充环境变量与预检提取变量的模板渲染上下文。
	td templateData
}

// specDef 返回可执行召入计划关联的驱动声明。
func (a activePreparedSpawn) specDef() driverSpec { return a.spec }

// baseURL 返回可执行召入计划解析出的 HTTP 基准地址。
func (a activePreparedSpawn) baseURL() string { return a.resolvedURL }

// assignedSessionID 返回阶段 A 预分配的外部会话 ID。
func (a activePreparedSpawn) assignedSessionID() string { return a.preAssignedID }

// isPreparedSpawn 实现 preparedSpawn 的包内闭合标记。
func (activePreparedSpawn) isPreparedSpawn() {}

// DriverStatus 汇总单个已配置外部 Harness 驱动的实时探测可用性与能力标志。
type DriverStatus struct {
	// Name 为驱动规范主名称。
	Name string `json:"name"`
	// Aliases 为该驱动配置的别名列表。
	Aliases []string `json:"aliases,omitempty"`
	// Description 为驱动功能简述。
	Description string `json:"description,omitempty"`
	// Mode 为驱动主执行模式（exec、http 或 manual）。
	Mode DriverMode `json:"mode"`
	// Available 表示当前宿主机环境下该驱动是否可直接召入或自启使用。
	Available bool `json:"available"`
	// ResolvedTarget 为探测命中的可执行文件路径、HTTP 地址或按需自启描述。
	ResolvedTarget string `json:"resolved_target,omitempty"`
	// SupportsSpawn 表示该驱动是否支持召入新会话（含手动邀请）。
	SupportsSpawn bool `json:"supports_spawn"`
	// SupportsWake 表示该驱动是否配置了 L3 自动唤醒动作。
	SupportsWake bool `json:"supports_wake"`
	// Note 在驱动不可用时给出缺失环境、端点不可达或二进制未找到等诊断提示。
	Note string `json:"note,omitempty"`
}

// allowedAmbientPrefixes 限定允许同步与落盘的宿主环境变量白名单前缀，防止无关敏感环境泄露。
var allowedAmbientPrefixes = []string{
	"ANTIGRAVITY_",
	"CODINGCODE_",
}

// CollectAmbientEnv 从当前进程环境变量中提取符合白名单前缀的宿主发现元数据。
func CollectAmbientEnv() map[string]string {
	return captureAllowedEnv(os.Environ())
}

// captureAllowedEnv 从形如 "KEY=VALUE" 的环境切片中过滤出非空且命中白名单前缀的键值对。
func captureAllowedEnv(environ []string) map[string]string {
	out := make(map[string]string)
	for _, kv := range environ {
		k, v, ok := strings.Cut(kv, "=")
		if !ok || strings.TrimSpace(v) == "" {
			continue
		}
		for _, pfx := range allowedAmbientPrefixes {
			if strings.HasPrefix(k, pfx) {
				out[k] = v
				break
			}
		}
	}
	return out
}

// 驱动 HTTP 响应读取与后台召入回合的保护性上界常量。
const (
	// maxDriverBodyBytes 限制非流式驱动 HTTP 响应最大读取字节数（4 MiB），防止无界内存膨胀。
	maxDriverBodyBytes = 4 << 20
	// defaultSpawnTurnTimeout 为单次后台召入回合的默认硬超时上界。
	defaultSpawnTurnTimeout = 15 * time.Minute
)

// registry 维护已加载驱动声明、脱敏宿主环境变量、按需自启单飞锁及底层进程/HTTP 执行器。
type registry struct {
	// dataDir 为 AgentAgora 数据目录，用于定位 ambient_env.json 与驱动自启日志。
	dataDir string
	// driversPath 为用户自定义驱动声明文件 drivers.json 的完整路径。
	driversPath string
	// mu 保护 ambientEnv 的并发读写；持锁期间禁做磁盘落盘或网络 I/O。
	mu sync.RWMutex
	// ambientEnv 存放已同步的脱敏宿主环境变量，受 mu 保护。
	ambientEnv map[string]redactedSecret
	// persistMu 串行化 ambient_env.json 的原子写盘，保证并发更新时最终落盘与最新内存快照一致。
	persistMu sync.Mutex
	// autoStartSem 容量为 1 的信号量，支持带 ctx 取消的单飞本地 HTTP 驱动按需自启。
	autoStartSem chan struct{}
	// httpClient 用于常规健康检查、预检及非流式驱动 HTTP 请求（带 8 秒超时）。
	httpClient *http.Client
	// sseClient 用于长连接 SSE 排空请求（超时交由请求级 context 控制）。
	sseClient *http.Client
	// wg 追踪全部后台异步召入协程，供 Service.Close 优雅等待收尾。
	wg sync.WaitGroup

	// spawnTurnTimeout 覆盖单次召入后台回合超时时间，非正值时回退 defaultSpawnTurnTimeout。
	spawnTurnTimeout time.Duration
}

// newRegistry 创建以 dataDir 为根的驱动注册表，并预加载已持久化的脱敏宿主环境变量。
func newRegistry(dataDir string) *registry {
	var dp string
	if dataDir != "" {
		dp = paths.DriversFile(dataDir)
	}
	rawEnv := paths.ReadAmbientEnv(dataDir)
	sealedEnv := make(map[string]redactedSecret, len(rawEnv))
	for k, v := range rawEnv {
		sealedEnv[k] = newRedactedSecret(v)
	}
	return &registry{
		dataDir:          dataDir,
		driversPath:      dp,
		ambientEnv:       sealedEnv,
		autoStartSem:     make(chan struct{}, 1),
		httpClient:       &http.Client{Timeout: 8 * time.Second},
		sseClient:        &http.Client{Timeout: 0},
		spawnTurnTimeout: defaultSpawnTurnTimeout,
	}
}

// wait 阻塞等待注册表内所有后台异步召入协程结束。
func (r *registry) wait() {
	r.wg.Wait()
}

// updateAmbientEnv 过滤并合并白名单宿主环境变量到内存，有变更时经 persistMu 串行原子落盘。
func (r *registry) updateAmbientEnv(vars map[string]string) error {
	if len(vars) == 0 {
		return nil
	}
	r.mu.Lock()
	changed := false
	for k, v := range vars {
		if strings.TrimSpace(v) == "" {
			continue
		}
		for _, pfx := range allowedAmbientPrefixes {
			if strings.HasPrefix(k, pfx) {
				if r.ambientEnv[k].Reveal() != v {
					r.ambientEnv[k] = newRedactedSecret(v)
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

// mergedEnv 将当前进程环境变量与内存同步的宿主环境变量合并（已同步项优先级更高）。
func (r *registry) mergedEnv() map[string]string {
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

// envMapToSlice 将环境变量映射编码为 os/exec.Cmd.Env 所需的 "KEY=VALUE" 切片格式。
func envMapToSlice(env map[string]string) []string {
	out := make([]string, 0, len(env))
	for k, v := range env {
		out = append(out, k+"="+v)
	}
	return out
}

// expandVars 展开字符串中的 $VAR/${VAR} 占位符，优先读取 env，未命中时回退系统环境变量。
func expandVars(raw string, env map[string]string) string {
	return os.Expand(raw, func(key string) string {
		if v, ok := env[key]; ok {
			return v
		}
		return os.Getenv(key)
	})
}

// pickCandidates 优先返回非空的动作级可执行文件候选列表，否则回退至驱动级候选列表。
func pickCandidates(primary, fallback []string) []string {
	if len(primary) > 0 {
		return primary
	}
	return fallback
}

// resolveBinary 按顺序解析可执行文件候选列表，依次支持通配符匹配、显式路径检查与 PATH 查找。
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

// checkEndpointTCP 对给定的 host:port 端点执行带超时与 ctx 取消的快速 TCP 连通性探测。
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

// getSpec 按规范主名称或别名查找驱动声明；未匹配时返回含可用驱动及别名摘要的参数错误。
func (r *registry) getSpec(name string) (driverSpec, error) {
	specs, err := loadSpecs(r.driversPath)
	if err != nil {
		return driverSpec{}, err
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
	return driverSpec{}, fmt.Errorf("%w: unknown driver %q; available drivers: %s", ErrInvalidArgument, name, strings.Join(parts, ", "))
}

// portFileInfo 对应本地 HTTP 驱动写入磁盘的端口发现文件 JSON 结构。
type portFileInfo struct {
	// Host 为服务监听主机名或回环地址，留空时默认 127.0.0.1。
	Host string `json:"host"`
	// Port 为服务监听的 TCP 端口号。
	Port int `json:"port"`
}

// resolveBaseURL 按“显式覆盖 -> 端口文件 -> 默认地址及连续端口范围并发探活”的优先级定位 HTTP 驱动地址。
func (r *registry) resolveBaseURL(ctx context.Context, spec driverSpec, explicit string, env map[string]string) (string, error) {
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
				// 并发探测本地连续端口范围，避免 Windows 拒绝连接（约 500ms TCP SYN）串行累加耗时。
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

// resolveOrAutoStartBaseURL 先尝试发现运行中的本地 HTTP 驱动服务；若未运行且声明了 AutoStart，
// 则通过单飞信号量在宿主机脱离父进程树按需拉起并轮询等待健康检查就绪。
func (r *registry) resolveOrAutoStartBaseURL(ctx context.Context, spec driverSpec, explicit string, env map[string]string) (string, error) {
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

	// 带 ctx 取消获取按需自启单飞槽位，防止并发等待方被长时拉起过程无响应挂死。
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

// probeAll 逐一探测内置与用户声明的所有驱动，生成按名称排序的可用状态列表。
func (r *registry) probeAll(ctx context.Context) ([]DriverStatus, error) {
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

// buildSpawnPrompt 构造召入新会话时的首轮引导提示词，指引目标 Agent 入房、读黑板并回报结果。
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

// buildWakePrompt 构造 L3 唤醒既有会话时的简短通知提示词，引导目标读取未读消息并响应。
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

// buildManualInvite 构造手动模式驱动的复制粘贴邀请提示词，供人工粘贴至目标宿主会话。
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

// prepareSpawn 执行三阶段召入的阶段 A：在零数据库写入前提下完成驱动解析、环境与端点探活、
// 正则语法校验、可执行文件定位或 HTTP 按需自启以及全部前置预检请求。
func (r *registry) prepareSpawn(ctx context.Context, p spawnParams) (preparedSpawn, error) {
	spec, err := r.getSpec(p.Driver)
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
			outcome: spawnOutcome{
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

// startPreparedSpawn 按 preparedSpawn 的闭合变体分发阶段 C 启动，返回初始召入结果或同步启动错误。
func (r *registry) startPreparedSpawn(reqCtx context.Context, backgroundCtx context.Context, prep preparedSpawn, onSessionID func(context.Context, string)) (spawnOutcome, error) {
	switch p := prep.(type) {
	case manualPreparedSpawn:
		return p.outcome, nil
	case activePreparedSpawn:
		return r.startActiveSpawn(reqCtx, backgroundCtx, p, onSessionID)
	default:
		return spawnOutcome{}, fmt.Errorf("%w: unsupported prepared spawn %T", ErrDriverConfig, prep)
	}
}

// startActiveSpawn 在派生自 backgroundCtx 的后台协程中启动子进程或 HTTP/SSE 召入回合，
// 并在短暂同步握手窗口内等待会话 ID 或即时失败；若同步阶段失败或请求取消则立即中止后台回合。
func (r *registry) startActiveSpawn(reqCtx context.Context, backgroundCtx context.Context, prep activePreparedSpawn, onSessionID func(context.Context, string)) (spawnOutcome, error) {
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

	turnTimeout := r.spawnTurnTimeout
	if turnTimeout <= 0 {
		turnTimeout = defaultSpawnTurnTimeout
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
		return spawnOutcome{}, fmt.Errorf("%w: unsupported driver action mode %q", ErrDriverConfig, prep.actionMode)

	default:
		cancelSpawn()
		return spawnOutcome{}, fmt.Errorf("%w: unsupported driver action mode %q", ErrDriverConfig, prep.actionMode)
	}

	if prep.preAssignedID != "" {
		preTimer := time.NewTimer(250 * time.Millisecond)
		defer preTimer.Stop()
		select {
		case err := <-errCh:
			cancelSpawn()
			return spawnOutcome{}, err
		case <-reqCtx.Done():
			cancelSpawn()
			return spawnOutcome{}, reqCtx.Err()
		case <-preTimer.C:
			return spawnOutcome{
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
		return spawnOutcome{
			Status:            "spawned",
			ExternalSessionID: sid,
			ResolvedBaseURL:   prep.resolvedURL,
		}, nil
	case err := <-errCh:
		cancelSpawn()
		return spawnOutcome{}, err
	case <-waitTimer.C:
		return spawnOutcome{
			Status:          "spawning",
			ResolvedBaseURL: prep.resolvedURL,
			Note:            "process started in background; external_session_id will bind automatically when emitted",
		}, nil
	case <-reqCtx.Done():
		cancelSpawn()
		return spawnOutcome{}, reqCtx.Err()
	}
}

// wake 同步执行一次由单飞 waker 调度的 L3 外部会话唤醒，支持端口轮换重探测与 exec 备用命令回退。
func (r *registry) wake(ctx context.Context, p wakeParams) error {
	spec, err := r.getSpec(p.Driver)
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
		// 若先前绑定的端口已轮换则回退至自动发现/自启，但绝不掩盖 ctx 取消或超时。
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

// runPreflight 渲染并执行单个 HTTP 预检请求，将 ExtractVars 命中的 JSON 字段写入模板 Vars。
func (r *registry) runPreflight(ctx context.Context, pf preflightSpec, td *templateData) error {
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

// runExecAction 渲染参数并在无窗口后台模式下运行子进程，透传合并环境变量、
// 通过零缓冲 io.Pipe 安全采集输出并提取外部会话 ID，同时设置 WaitDelay 防止孙进程继承句柄挂死。
func (r *registry) runExecAction(ctx context.Context, bin string, act actionSpec, td templateData, onSID func(string)) error {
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
	// 透传合并后的宿主与同步环境变量，确保子工具（如 agentapi）拿到凭据与端点地址。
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
		// 若 Scanner 因超长行（>2MB）提前退出则继续排空管道，避免零缓冲写端阻塞导致 cmd.Wait 死锁。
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

// runHTTPAction 渲染并发送驱动 HTTP 动作请求，按响应类型执行有界响应体读取或完整 SSE 流排空，并提取外部会话 ID。
func (r *registry) runHTTPAction(ctx context.Context, act actionSpec, td templateData, onSID func(string)) error {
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

	// 持续排空 SSE 流直至 EOF，避免将回合生命周期绑定到 HTTP 连接存续的运行时提前中止执行。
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

// makeTemplateData 组装驱动模板渲染所需的原始字段与对应 JSON 转义字段副本。
func makeTemplateData(room, handle, cwd, sessionID, uuid, prompt, baseURL string, env, vars map[string]string) templateData {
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
	return templateData{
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

// mustJSONString 将字符串编码为合法 JSON 字符串字面量，失败时退化为空串字面量 `""`。
func mustJSONString(s string) string {
	b, err := json.Marshal(s)
	if err != nil {
		return `""`
	}
	return string(b)
}

// renderString 使用 missingkey=zero 策略解析并渲染 Go text/template 驱动模板，语法或执行错误标记为 ErrDriverConfig。
func renderString(tmplStr string, td templateData) (string, error) {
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

// actionRegex 安全读取 actionSpec 的 ExtractRegex 字段，act 为 nil 时返回空字符串。
func actionRegex(act *actionSpec) string {
	if act == nil {
		return ""
	}
	return act.ExtractRegex
}

// fallbackRegex 安全读取备用动作 Fallback 的 ExtractRegex 字段，未配置时返回空字符串。
func fallbackRegex(act *actionSpec) string {
	if act == nil || act.Fallback == nil {
		return ""
	}
	return act.Fallback.ExtractRegex
}

// isContextOrConfigErr 判断错误是否属于上下文取消/超时或驱动配置错误，避免被上层误改写为运行时不可达。
func isContextOrConfigErr(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrDriverConfig)
}

// truncateUTF8Tail 按最大字节数截取字符串尾部，并向后对齐至合法 UTF-8 字符边界避免截断乱码。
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

// extractJSONPath 按点分字段路径从 JSON 字节切片提取标量值（支持 string 与整数形式 float64）。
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

// sleepContext 执行可被 ctx 中断的定时等待，并在退出时确保底层 Timer 被及时停止回收。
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

// readBoundedBody 在 limit 字节硬上界内读取响应体，超出上界时立即报错以防内存耗尽。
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
