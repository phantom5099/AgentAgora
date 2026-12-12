// Package paths 管理本地数据目录（~/.agentagora）的文件路径解析、守护元数据与原子 JSON 持久化。
// 独占设计秘密：数据目录解析优先级、同目录随机临时文件原子替换（含 Windows 重试）以及文件权限约定。
package paths

import (
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/phantom5099/AgentAgora/app/platform/lockscope"
)

// renameMu 串行化进程内原子替换操作，减少 Windows 下 MoveFileExW 的瞬时句柄竞争。
var renameMu sync.Mutex

// 守护进程默认监听地址、端口与当前程序版本常量。
const (
	// DefaultHost 是守护进程默认绑定的本地回环地址。
	DefaultHost = "127.0.0.1"
	// DefaultPort 是守护进程默认监听的 TCP 端口。
	DefaultPort = 4318
	// Version 是 AgentAgora 当前发布的语义化版本号。
	Version = "0.3.0"
)

// DaemonInfo 记录本地运行中的守护进程连接与身份元数据（持久化于 daemon.json）。
type DaemonInfo struct {
	// PID 为守护进程操作系统 PID。
	PID int `json:"pid"`
	// Host 为实际绑定的监听主机地址。
	Host string `json:"host"`
	// Port 为实际绑定的监听 TCP 端口。
	Port int `json:"port"`
	// StartedAt 为守护进程启动时间戳。
	StartedAt time.Time `json:"started_at"`
	// Version 为守护进程运行版本号。
	Version string `json:"version"`
}

// BaseURL 返回守护进程的本地回环 HTTP 基础地址，缺省字段回落至默认主机与端口。
func (d DaemonInfo) BaseURL() string {
	host := d.Host
	if host == "" {
		host = DefaultHost
	}
	port := d.Port
	if port == 0 {
		port = DefaultPort
	}
	return fmt.Sprintf("http://%s:%d", host, port)
}

// DataDir 按环境变量 AGENTAGORA_HOME 优先、用户主目录 ~/.agentagora 兜底的规则解析本地数据目录。
func DataDir() (string, error) {
	if env := strings.TrimSpace(os.Getenv("AGENTAGORA_HOME")); env != "" {
		return env, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve home directory: %w", err)
	}
	return filepath.Join(home, ".agentagora"), nil
}

// ResolveDataDir 在 override 非空时返回覆盖目录，否则回退调用 DataDir。
func ResolveDataDir(override string) (string, error) {
	if trimmed := strings.TrimSpace(override); trimmed != "" {
		return trimmed, nil
	}
	return DataDir()
}

// EnsureDir 递归创建指定目录及其缺失的父级目录。
func EnsureDir(dir string) error {
	return os.MkdirAll(dir, 0o755)
}

// DBFile 返回数据目录下的 SQLite 数据库文件路径（agora.db）。
func DBFile(dir string) string { return filepath.Join(dir, "agora.db") }

// daemonFile 返回数据目录下的守护进程元数据文件路径（daemon.json）。
func daemonFile(dir string) string { return filepath.Join(dir, "daemon.json") }

// DaemonLogFile 返回数据目录下的后台守护日志文件路径（daemon.log）。
func DaemonLogFile(dir string) string { return filepath.Join(dir, "daemon.log") }

// DriversFile 返回数据目录下的用户自定义驱动声明文件路径（drivers.json）。
func DriversFile(dir string) string { return filepath.Join(dir, "drivers.json") }

// ambientEnvFile 返回数据目录下的宿主环境变量缓存文件路径（ambient_env.json）。
func ambientEnvFile(dir string) string { return filepath.Join(dir, "ambient_env.json") }

// MobileAuthFile 返回数据目录下的移动端会话与 2FA 配置持久化文件路径（mobile_auth.json）。
func MobileAuthFile(dir string) string { return filepath.Join(dir, "mobile_auth.json") }

// WriteJSONAtomic 将对象序列化为格式化 JSON，经同目录随机临时文件写入校验后原子替换目标文件。
func WriteJSONAtomic(targetPath string, v any, perm os.FileMode) error {
	dir := filepath.Dir(targetPath)
	if err := EnsureDir(dir); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	tmpFile, err := os.CreateTemp(dir, filepath.Base(targetPath)+".tmp.*")
	if err != nil {
		return err
	}
	tmpName := tmpFile.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()

	if _, err := tmpFile.Write(raw); err != nil {
		_ = tmpFile.Close()
		return err
	}
	if err := tmpFile.Chmod(perm); err != nil {
		_ = tmpFile.Close()
		return err
	}
	if err := tmpFile.Close(); err != nil {
		return err
	}
	var renameErr error
	lockscope.Do(&renameMu, func() { renameErr = renameRobust(tmpName, targetPath) })
	if renameErr != nil {
		return fmt.Errorf("atomic replace %s: %w", targetPath, renameErr)
	}
	cleanup = false
	return nil
}

// renameRobust 在 Windows 面临外部进程或杀毒扫描短暂占用目标句柄时，带随机抖动退避重试 os.Rename。
func renameRobust(src, dst string) error {
	err := os.Rename(src, dst)
	if err == nil || runtime.GOOS != "windows" {
		return err
	}
	for attempt := range 10 {
		jitter := time.Duration(rand.IntN(8)+1) * time.Millisecond
		time.Sleep(time.Duration(attempt+1)*5*time.Millisecond + jitter)
		if err = os.Rename(src, dst); err == nil {
			return nil
		}
	}
	return err
}

// ReadDaemonInfo 从指定数据目录读取并解析 daemon.json。
func ReadDaemonInfo(dir string) (DaemonInfo, error) {
	raw, err := os.ReadFile(daemonFile(dir))
	if err != nil {
		return DaemonInfo{}, err
	}
	var info DaemonInfo
	if err := json.Unmarshal(raw, &info); err != nil {
		return DaemonInfo{}, fmt.Errorf("parse daemon.json: %w", err)
	}
	return info, nil
}

// WriteDaemonInfo 将守护进程连接信息原子持久化至 daemon.json。
func WriteDaemonInfo(dir string, info DaemonInfo) error {
	return WriteJSONAtomic(daemonFile(dir), info, 0o644)
}

// RemoveDaemonInfo 仅当 daemon.json 记录的 PID 与当前守护进程一致时将其删除，避免误删新实例元数据。
func RemoveDaemonInfo(dir string, pid int) {
	info, err := ReadDaemonInfo(dir)
	if err == nil && info.PID == pid {
		_ = os.Remove(daemonFile(dir))
	}
}

// ReadAmbientEnv 读取持久化的宿主发现环境变量快照；文件缺失或解析失败时安全返回空映射。
func ReadAmbientEnv(dir string) map[string]string {
	if dir == "" {
		return map[string]string{}
	}
	raw, err := os.ReadFile(ambientEnvFile(dir))
	if err != nil {
		return map[string]string{}
	}
	var m map[string]string
	if json.Unmarshal(raw, &m) != nil || m == nil {
		return map[string]string{}
	}
	return m
}

// WriteAmbientEnv 以仅当前用户可读写权限（0600）原子落盘宿主发现环境变量快照。
func WriteAmbientEnv(dir string, env map[string]string) error {
	if dir == "" {
		return nil
	}
	return WriteJSONAtomic(ambientEnvFile(dir), env, 0o600)
}
