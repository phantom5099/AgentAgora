package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

const (
	DefaultHost    = "127.0.0.1"
	DefaultPort    = 4318
	DefaultMaxHops = 20
	DefaultLease   = 15 * time.Minute
	Version        = "0.2.0"
)

var slugRe = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)

// DaemonInfo records the running local daemon's connection metadata.
type DaemonInfo struct {
	PID       int       `json:"pid"`
	Host      string    `json:"host"`
	Port      int       `json:"port"`
	StartedAt time.Time `json:"started_at"`
	Version   string    `json:"version"`
}

// BaseURL returns the daemon's loopback HTTP base URL.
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

// DataDir returns the local AgentAgora data directory (~/.agentagora or $AGENTAGORA_HOME).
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

// EnsureDataDir ensures the local data directory exists.
func EnsureDataDir(dir string) error {
	return os.MkdirAll(dir, 0o755)
}

func DBPath(dir string) string          { return filepath.Join(dir, "agora.db") }
func DaemonFilePath(dir string) string  { return filepath.Join(dir, "daemon.json") }
func DaemonLogPath(dir string) string   { return filepath.Join(dir, "daemon.log") }
func DriversFilePath(dir string) string { return filepath.Join(dir, "drivers.json") }

// ReadDaemonInfo loads daemon.json if present.
func ReadDaemonInfo(dir string) (DaemonInfo, error) {
	raw, err := os.ReadFile(DaemonFilePath(dir))
	if err != nil {
		return DaemonInfo{}, err
	}
	var info DaemonInfo
	if err := json.Unmarshal(raw, &info); err != nil {
		return DaemonInfo{}, fmt.Errorf("parse daemon.json: %w", err)
	}
	return info, nil
}

// WriteDaemonInfo atomically writes daemon.json.
func WriteDaemonInfo(dir string, info DaemonInfo) error {
	if err := EnsureDataDir(dir); err != nil {
		return err
	}
	raw, err := json.MarshalIndent(info, "", "  ")
	if err != nil {
		return err
	}
	tmp := DaemonFilePath(dir) + fmt.Sprintf(".tmp.%d", os.Getpid())
	if err := os.WriteFile(tmp, raw, 0o644); err != nil {
		return err
	}
	if err := os.Rename(tmp, DaemonFilePath(dir)); err != nil {
		// On Windows rename over existing file can occasionally fail if briefly read; fallback.
		_ = os.Remove(DaemonFilePath(dir))
		if err2 := os.Rename(tmp, DaemonFilePath(dir)); err2 != nil {
			_ = os.Remove(tmp)
			return err2
		}
	}
	return nil
}

// RemoveDaemonInfo removes daemon.json only if its PID matches the given pid.
func RemoveDaemonInfo(dir string, pid int) {
	info, err := ReadDaemonInfo(dir)
	if err != nil {
		return
	}
	if info.PID == pid {
		_ = os.Remove(DaemonFilePath(dir))
	}
}

// NormalizeRoom normalizes and validates a room name (e.g. "#Auth-Refactor" -> "auth-refactor").
func NormalizeRoom(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	s = strings.TrimPrefix(s, "#")
	s = strings.ToLower(s)
	if s == "" {
		return "", errors.New("room name cannot be empty")
	}
	if !slugRe.MatchString(s) {
		return "", fmt.Errorf("invalid room name %q: use 1-64 lowercase alphanumeric characters, '.', '_' or '-'", raw)
	}
	return s, nil
}

// NormalizeHandle normalizes and validates a member handle (e.g. "@Codex" -> "codex").
func NormalizeHandle(raw string) (string, error) {
	s := strings.TrimSpace(raw)
	s = strings.TrimPrefix(s, "@")
	s = strings.ToLower(s)
	if s == "" {
		return "", errors.New("handle cannot be empty")
	}
	if s == "all" {
		return "", errors.New("handle 'all' is reserved for room-wide mentions")
	}
	if !slugRe.MatchString(s) {
		return "", fmt.Errorf("invalid handle %q: use 1-64 lowercase alphanumeric characters, '.', '_' or '-'", raw)
	}
	return s, nil
}

// NormalizePattern normalizes a file path or glob pattern for cross-platform matching.
func NormalizePattern(raw string) string {
	s := strings.TrimSpace(raw)
	s = strings.ReplaceAll(s, "\\", "/")
	s = strings.TrimPrefix(s, "./")
	for strings.Contains(s, "//") {
		s = strings.ReplaceAll(s, "//", "/")
	}
	return s
}
