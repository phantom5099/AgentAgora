// 本文件实现驱动注册表的白名单宿主环境变量合并、本地可执行文件定位、
// TCP 端点活性检测、规范/别名解析与全量驱动可用性探测（均为包内私有实现）。
package harness

import (
	"context"
	"fmt"
	"maps"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/phantom5099/AgentAgora/app/platform/lockscope"
	"github.com/phantom5099/AgentAgora/app/platform/paths"
)

// allowedAmbientPrefixes 限定允许同步与落盘的宿主环境变量前缀，防止无关敏感环境泄露。
var allowedAmbientPrefixes = []string{"ANTIGRAVITY_"}

// isAllowedAmbientKey 判断环境变量名是否命中白名单宿主前缀。
func isAllowedAmbientKey(key string) bool {
	for _, pfx := range allowedAmbientPrefixes {
		if strings.HasPrefix(key, pfx) {
			return true
		}
	}
	return false
}

// mergeAmbientEnvMemory 仅在内存中合并白名单宿主环境变量（不触发落盘），返回是否发生变更。
func (s *Service) mergeAmbientEnvMemory(vars map[string]string) bool {
	if len(vars) == 0 {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	changed := false
	for k, v := range vars {
		if strings.TrimSpace(v) != "" && isAllowedAmbientKey(k) && s.ambientEnv[k] != v {
			s.ambientEnv[k] = v
			changed = true
		}
	}
	return changed
}

// updateAmbientEnv 过滤并合并白名单宿主环境变量到内存，有变更时经 persistMu 串行原子落盘。
func (s *Service) updateAmbientEnv(vars map[string]string) error {
	changed := s.mergeAmbientEnvMemory(vars)
	if changed && s.dataDir != "" {
		var err error
		lockscope.Do(&s.persistMu, func() {
			var snap map[string]string
			lockscope.Do(s.mu.RLocker(), func() { snap = maps.Clone(s.ambientEnv) })
			err = paths.WriteAmbientEnv(s.dataDir, snap)
		})
		return err
	}
	return nil
}

// mergedEnv 将当前进程环境变量与内存同步的宿主环境变量合并（已同步项优先级更高）。
func (s *Service) mergedEnv() map[string]string {
	out := make(map[string]string)
	for _, kv := range os.Environ() {
		if k, v, ok := strings.Cut(kv, "="); ok {
			out[k] = v
		}
	}
	lockscope.Do(s.mu.RLocker(), func() { maps.Copy(out, s.ambientEnv) })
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

// resolveBinary 按顺序解析可执行文件候选列表，依次支持通配符匹配、显式路径检查与 PATH 查找。
func resolveBinary(candidates []string, env map[string]string) (string, error) {
	for _, raw := range candidates {
		cand := strings.TrimSpace(expandVars(raw, env))
		if cand == "" {
			continue
		}
		if strings.ContainsAny(cand, "*?[") {
			if matches, err := filepath.Glob(filepath.FromSlash(cand)); err == nil {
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

// checkDriverEnv 校验驱动声明的必填宿主环境变量及动态端点 TCP 连通性。
func checkDriverEnv(ctx context.Context, spec driverSpec, env map[string]string) error {
	for _, reqKey := range spec.RequiredEnv {
		if strings.TrimSpace(env[reqKey]) == "" {
			return fmt.Errorf("%w: driver %q missing ambient env %s (run `agora env-sync` inside %s or enable its sidecar)", ErrDriverUnavailable, spec.Name, reqKey, spec.Name)
		}
	}
	if spec.EndpointEnv != "" && !checkEndpointTCP(ctx, env[spec.EndpointEnv]) {
		if err := ctx.Err(); err != nil {
			return err
		}
		return fmt.Errorf("%w: driver %q ambient endpoint %s=%s is unreachable (host may have restarted; run `agora env-sync` inside %s)", ErrDriverUnavailable, spec.Name, spec.EndpointEnv, env[spec.EndpointEnv], spec.Name)
	}
	return nil
}

// getSpec 按规范主名称或别名查找驱动声明；未匹配时返回含可用驱动及别名摘要的参数错误。
func (s *Service) getSpec(name string) (driverSpec, error) {
	specs, err := loadSpecs(s.driversPath)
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

// resolveHTTPBaseURL 按“显式覆盖优先，其次驱动默认地址”解析本地 HTTP 驱动地址与拨号地址；
// 显式入参非法标记 ErrInvalidArgument，本地配置非法标记 ErrDriverConfig。
func resolveHTTPBaseURL(driverName, explicit, defaultBase string) (baseURL, dialAddr string, err error) {
	if strings.TrimSpace(explicit) != "" {
		base, dial, perr := parseHTTPBaseURL(explicit)
		if perr != nil {
			return "", "", fmt.Errorf("%w: invalid HTTP base_url %q: %w", ErrInvalidArgument, explicit, perr)
		}
		return base, dial, nil
	}
	if strings.TrimSpace(defaultBase) != "" {
		base, dial, perr := parseHTTPBaseURL(defaultBase)
		if perr != nil {
			return "", "", fmt.Errorf("%w: driver %q invalid default_base_url %q: %w", ErrDriverConfig, driverName, defaultBase, perr)
		}
		return base, dial, nil
	}
	return "", "", nil
}

// probeAll 逐一探测内置与用户声明的所有驱动，生成按名称排序的可用状态列表。
func (s *Service) probeAll(ctx context.Context) ([]DriverStatus, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	specs, err := loadSpecs(s.driversPath)
	if err != nil {
		return nil, err
	}
	env := s.mergedEnv()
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
			if eerr := checkDriverEnv(ctx, sp, env); eerr != nil {
				if cerr := ctx.Err(); cerr != nil {
					return nil, cerr
				}
				st.Available = false
				st.Note = eerr.Error()
				break
			}
			if base, dialAddr, uerr := resolveHTTPBaseURL(sp.Name, "", sp.DefaultBaseURL); uerr != nil {
				return nil, uerr
			} else if base != "" {
				if checkEndpointTCP(ctx, dialAddr) {
					st.Available = true
					st.ResolvedTarget = base
				} else if cerr := ctx.Err(); cerr != nil {
					return nil, cerr
				} else {
					st.Available = false
					st.Note = fmt.Sprintf("local HTTP endpoint %s not reachable", base)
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
