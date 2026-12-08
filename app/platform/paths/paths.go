// Package paths manages ~/.agentagora filesystem locations and atomic JSON persistence.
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
)

var renameMu sync.Mutex

const (
	DefaultHost = "127.0.0.1"
	DefaultPort = 4318
	Version     = "0.3.0"
)

// DaemonInfo records connection metadata for a running local daemon instance.
type DaemonInfo struct {
	PID       int       `json:"pid"`
	Host      string    `json:"host"`
	Port      int       `json:"port"`
	StartedAt time.Time `json:"started_at"`
	Version   string    `json:"version"`
}

// BaseURL returns the loopback HTTP base URL for the daemon.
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

// DataDir resolves the local AgentAgora state directory ($AGENTAGORA_HOME or ~/.agentagora).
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

// ResolveDataDir returns override when non-empty, otherwise falls back to DataDir.
func ResolveDataDir(override string) (string, error) {
	if trimmed := strings.TrimSpace(override); trimmed != "" {
		return trimmed, nil
	}
	return DataDir()
}

// EnsureDir creates dir and its parents if needed.
func EnsureDir(dir string) error {
	return os.MkdirAll(dir, 0o755)
}

func DBFile(dir string) string         { return filepath.Join(dir, "agora.db") }
func DaemonFile(dir string) string     { return filepath.Join(dir, "daemon.json") }
func DaemonLogFile(dir string) string  { return filepath.Join(dir, "daemon.log") }
func DriversFile(dir string) string    { return filepath.Join(dir, "drivers.json") }
func AmbientEnvFile(dir string) string { return filepath.Join(dir, "ambient_env.json") }

// WriteJSONAtomic writes v to targetPath via a unique temp file with explicit flush/close checks.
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
	renameMu.Lock()
	err = renameRobust(tmpName, targetPath)
	renameMu.Unlock()
	if err != nil {
		return fmt.Errorf("atomic replace %s: %w", targetPath, err)
	}
	cleanup = false
	return nil
}

// renameRobust retries os.Rename on Windows when external processes or scanners transiently lock destination delete access.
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

// ReadDaemonInfo loads daemon.json from dir.
func ReadDaemonInfo(dir string) (DaemonInfo, error) {
	raw, err := os.ReadFile(DaemonFile(dir))
	if err != nil {
		return DaemonInfo{}, err
	}
	var info DaemonInfo
	if err := json.Unmarshal(raw, &info); err != nil {
		return DaemonInfo{}, fmt.Errorf("parse daemon.json: %w", err)
	}
	return info, nil
}

// WriteDaemonInfo persists daemon.json atomically.
func WriteDaemonInfo(dir string, info DaemonInfo) error {
	return WriteJSONAtomic(DaemonFile(dir), info, 0o644)
}

// RemoveDaemonInfo removes daemon.json only when owned by pid.
func RemoveDaemonInfo(dir string, pid int) {
	info, err := ReadDaemonInfo(dir)
	if err == nil && info.PID == pid {
		_ = os.Remove(DaemonFile(dir))
	}
}

// ReadAmbientEnv loads persisted harness discovery environment variables if present.
func ReadAmbientEnv(dir string) map[string]string {
	if dir == "" {
		return map[string]string{}
	}
	raw, err := os.ReadFile(AmbientEnvFile(dir))
	if err != nil {
		return map[string]string{}
	}
	var m map[string]string
	if json.Unmarshal(raw, &m) != nil || m == nil {
		return map[string]string{}
	}
	return m
}

// WriteAmbientEnv persists harness discovery environment variables with owner-only permissions.
func WriteAmbientEnv(dir string, env map[string]string) error {
	if dir == "" {
		return nil
	}
	return WriteJSONAtomic(AmbientEnvFile(dir), env, 0o600)
}
