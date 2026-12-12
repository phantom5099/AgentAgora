// Package harness 管理外部 Agent 驱动声明、宿主白名单环境变量同步与底层 Spawn/Wake 执行。
package harness

import (
	"context"
	"errors"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/phantom5099/AgentAgora/app/domain/driver"
	"github.com/phantom5099/AgentAgora/app/platform/paths"
)

// 编译期校验 *Service 原生实现通用最小驱动契约 driver.Runtime。
var _ driver.Runtime = (*Service)(nil)

// 领域哨兵错误在原发点分类标记，便于 HTTP/CLI 接入面准确映射状态码与提示信息。
var (
	// ErrInvalidArgument 表示调用方传入的参数缺失、格式非法或指向未知驱动。
	ErrInvalidArgument = errors.New("invalid argument")
	// ErrDriverConfig 表示本地驱动声明（drivers.json、正则或模板）配置无效。
	ErrDriverConfig = errors.New("invalid driver configuration")
	// ErrDriverUnavailable 表示外部驱动依赖的二进制、环境变量或 HTTP 端点当前不可达。
	ErrDriverUnavailable = errors.New("driver runtime unavailable")
)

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
	// Available 表示当前宿主机环境下该驱动是否可直接召入使用。
	Available bool `json:"available"`
	// ResolvedTarget 为探测命中的可执行文件路径或 HTTP 端点地址。
	ResolvedTarget string `json:"resolved_target,omitempty"`
	// SupportsSpawn 表示该驱动是否支持召入新会话（含手动邀请）。
	SupportsSpawn bool `json:"supports_spawn"`
	// SupportsWake 表示该驱动是否配置了 L3 自动唤醒动作。
	SupportsWake bool `json:"supports_wake"`
	// Note 在驱动不可用时给出缺失环境、端点不可达或二进制未找到等诊断提示。
	Note string `json:"note,omitempty"`
}

// ListDriversResponse 包装本地全部已注册驱动的存活探测结果。
type ListDriversResponse struct {
	// DaemonVersion 为响应本次探测的守护进程版本号。
	DaemonVersion string `json:"daemon_version,omitempty"`
	// Drivers 为按名称排序的驱动状态列表。
	Drivers []DriverStatus `json:"drivers"`
}

// SyncEnvRequest 承载来自 CLI、MCP 或 Sidecar 的白名单宿主环境变量同步载荷。
type SyncEnvRequest struct {
	// Env 为待合并同步的环境变量键值对（非白名单前缀键会被忽略）。
	Env map[string]string `json:"env"`
}

// Service 是 harness 领域的唯一服务入口，统筹驱动探测、白名单环境管理以及底层 Spawn/Wake 执行。
type Service struct {
	// dataDir 为 AgentAgora 数据目录，用于定位 ambient_env.json。
	dataDir string
	// driversPath 为用户自定义驱动声明文件 drivers.json 的完整路径。
	driversPath string

	// mu 保护 ambientEnv 的并发读写；持锁期间禁做磁盘或网络 I/O。
	mu sync.RWMutex
	// ambientEnv 存放已同步的白名单宿主环境变量，受 mu 保护。
	ambientEnv map[string]string
	// persistMu 串行化 ambient_env.json 的原子写盘，保证最终落盘与最新内存快照一致。
	persistMu sync.Mutex

	// httpClient 用于非流式驱动 HTTP 请求（带 8 秒超时）。
	httpClient *http.Client
	// sseClient 用于长连接 SSE 排空请求（超时交由请求级 context 控制）。
	sseClient *http.Client
	// wg 追踪全部后台异步召入协程，供 Close 优雅等待收尾。
	wg sync.WaitGroup
	// bgCtx 为服务级后台生命周期根上下文，供跨请求的异步外部回合派生使用。
	bgCtx context.Context
	// cancelBG 取消 bgCtx，在 Close 时触发全部后台外部回合收敛退出。
	cancelBG context.CancelFunc

	// spawnTurnTimeout 覆盖单次召入后台回合超时时间，构造期默认 defaultSpawnTurnTimeout。
	spawnTurnTimeout time.Duration
	// spawnSyncWindow 覆盖无预分配 ID 时同步握手等待窗口时长，构造期默认 defaultSpawnSyncWindow。
	spawnSyncWindow time.Duration
	// spawnPreAssignedWindow 覆盖存在预分配 ID 时的同步握手等待窗口时长，构造期默认 defaultSpawnPreAssignedWindow。
	spawnPreAssignedWindow time.Duration
}

// NewService 创建以 dataDir 为数据目录、绑定 parentCtx 生命周期的外部驱动服务实例。
func NewService(parentCtx context.Context, dataDir string) *Service {
	var dp string
	if dataDir != "" {
		dp = paths.DriversFile(dataDir)
	}
	bgCtx, cancelBG := context.WithCancel(parentCtx)
	return &Service{
		dataDir:                dataDir,
		driversPath:            dp,
		ambientEnv:             paths.ReadAmbientEnv(dataDir),
		httpClient:             &http.Client{Timeout: 8 * time.Second},
		sseClient:              &http.Client{Timeout: 0},
		bgCtx:                  bgCtx,
		cancelBG:               cancelBG,
		spawnTurnTimeout:       defaultSpawnTurnTimeout,
		spawnSyncWindow:        defaultSpawnSyncWindow,
		spawnPreAssignedWindow: defaultSpawnPreAssignedWindow,
	}
}

// CollectAmbientEnv 从当前进程环境变量中提取命中白名单前缀的宿主发现元数据。
func CollectAmbientEnv() map[string]string {
	out := make(map[string]string)
	for _, kv := range os.Environ() {
		k, v, ok := strings.Cut(kv, "=")
		if ok && strings.TrimSpace(v) != "" && isAllowedAmbientKey(k) {
			out[k] = v
		}
	}
	return out
}

// ProbeLocalDrivers 在本地守护进程不可达时执行只读进程内驱动探测，供 CLI 沙盒降级路径使用。
func ProbeLocalDrivers(ctx context.Context, dataDir string) (ListDriversResponse, error) {
	svc := NewService(ctx, dataDir)
	defer svc.Close()
	svc.mergeAmbientEnvMemory(CollectAmbientEnv())
	return svc.ListDrivers(ctx)
}

// PersistAmbientEnv 将白名单宿主环境变量合并并原子落盘至 dataDir 下的 ambient_env.json。
func PersistAmbientEnv(dataDir string, vars map[string]string) error {
	if dataDir == "" || len(vars) == 0 {
		return nil
	}
	merged := paths.ReadAmbientEnv(dataDir)
	changed := false
	for k, v := range vars {
		if strings.TrimSpace(v) != "" && isAllowedAmbientKey(k) && merged[k] != v {
			merged[k] = v
			changed = true
		}
	}
	if !changed {
		return nil
	}
	return paths.WriteAmbientEnv(dataDir, merged)
}

// Close 取消服务级后台上下文，并等待全部在途后台召入协程安全退出。
func (s *Service) Close() {
	s.cancelBG()
	s.wg.Wait()
}

// ListDrivers 探测全部内置与用户声明驱动的当前可用状态。
func (s *Service) ListDrivers(ctx context.Context) (ListDriversResponse, error) {
	list, err := s.probeAll(ctx)
	if err != nil {
		return ListDriversResponse{}, err
	}
	return ListDriversResponse{
		DaemonVersion: paths.Version,
		Drivers:       list,
	}, nil
}

// SyncEnv 更新内存中的白名单宿主环境变量，有变更时原子持久化到磁盘。
func (s *Service) SyncEnv(vars map[string]string) error {
	return s.updateAmbientEnv(vars)
}

// Inspect 解析驱动名或别名并返回其固有能力。
func (s *Service) Inspect(name string) (driver.Capabilities, error) {
	spec, err := s.getSpec(name)
	if err != nil {
		return driver.Capabilities{}, err
	}
	return driver.Capabilities{
		Canonical:     spec.Name,
		SupportsSpawn: spec.Mode != ModeManual && spec.Spawn != nil,
		SupportsWake:  spec.Mode != ModeManual && spec.Wake != nil,
	}, nil
}

// PrepareSpawn 基于单次 drivers.json 解析完成驱动能力识别与外部预检：
// 手动驱动返回 Start == nil 的 SpawnPlan；程序化驱动通过全部预检后返回携带启动闭包的 SpawnPlan。
func (s *Service) PrepareSpawn(ctx context.Context, in driver.SpawnInput) (driver.SpawnPlan, error) {
	spec, err := s.getSpec(in.Driver)
	if err != nil {
		return driver.SpawnPlan{}, err
	}
	supportsWake := spec.Mode != ModeManual && spec.Wake != nil
	if spec.Mode == ModeManual || spec.Spawn == nil {
		return driver.SpawnPlan{
			Canonical:    spec.Name,
			SupportsWake: supportsWake,
		}, nil
	}
	prep, err := s.prepareSpawnSpec(ctx, spec, in)
	if err != nil {
		return driver.SpawnPlan{}, err
	}
	return driver.SpawnPlan{
		Canonical:       spec.Name,
		SupportsWake:    supportsWake,
		PreAssignedID:   prep.preAssignedID,
		ResolvedBaseURL: prep.resolvedURL,
		Start: func(startCtx context.Context, onLateSessionID func(context.Context, string)) (string, error) {
			return s.startPreparedSpawn(startCtx, s.bgCtx, prep, onLateSessionID)
		},
	}, nil
}

// Wake 同步执行一次既有外部会话的 L3 唤醒投递，支持 exec 备用命令回退。
func (s *Service) Wake(ctx context.Context, in driver.WakeInput) error {
	return s.wake(ctx, in)
}
