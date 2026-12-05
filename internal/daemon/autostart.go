package daemon

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"time"

	"github.com/agentagora/agentagora/internal/config"
)

// DiscoverClient tries to connect to an already-running local daemon without spawning one.
func DiscoverClient(ctx context.Context, dataDir string, explicitURL string) (*Client, error) {
	if explicitURL != "" {
		cli := NewClient(explicitURL)
		if err := cli.Health(ctx); err != nil {
			return nil, fmt.Errorf("connect to daemon %s: %w", explicitURL, err)
		}
		return cli, nil
	}

	// 1. Try daemon.json first.
	if info, err := config.ReadDaemonInfo(dataDir); err == nil {
		cli := NewClient(info.BaseURL())
		hctx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
		err := cli.Health(hctx)
		cancel()
		if err == nil {
			return cli, nil
		}
	}

	// 2. Fallback to default loopback port.
	defaultURL := fmt.Sprintf("http://%s:%d", config.DefaultHost, config.DefaultPort)
	cli := NewClient(defaultURL)
	hctx, cancel := context.WithTimeout(ctx, 1500*time.Millisecond)
	err := cli.Health(hctx)
	cancel()
	if err == nil {
		return cli, nil
	}
	return nil, fmt.Errorf("agentagora daemon is not running")
}

// EnsureDaemon discovers a running daemon or transparently auto-spawns one in the background.
// The returned Client is self-healing: if the daemon later restarts or exits, subsequent
// requests automatically rediscover/respawn it once.
func EnsureDaemon(ctx context.Context, dataDir string, explicitURL string, port int) (*Client, error) {
	cli, err := ensureDaemonOnce(ctx, dataDir, explicitURL, port)
	if err != nil {
		return nil, err
	}
	if explicitURL == "" {
		cli.SetAutoHeal(func(hctx context.Context) (string, error) {
			healed, err := ensureDaemonOnce(hctx, dataDir, "", port)
			if err != nil {
				return "", err
			}
			return healed.BaseURL(), nil
		})
	}
	return cli, nil
}

func ensureDaemonOnce(ctx context.Context, dataDir string, explicitURL string, port int) (*Client, error) {
	if cli, err := DiscoverClient(ctx, dataDir, explicitURL); err == nil {
		return cli, nil
	}
	if explicitURL != "" {
		return nil, fmt.Errorf("cannot reach explicit daemon URL %s", explicitURL)
	}

	if err := config.EnsureDataDir(dataDir); err != nil {
		return nil, err
	}
	if port <= 0 {
		port = config.DefaultPort
	}

	exe, err := os.Executable()
	if err != nil {
		return nil, fmt.Errorf("resolve executable path: %w", err)
	}

	startWith := func(breakaway bool) (*exec.Cmd, error) {
		logFile, err := os.OpenFile(config.DaemonLogPath(dataDir), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
		if err != nil {
			return nil, fmt.Errorf("open daemon log: %w", err)
		}
		defer logFile.Close()

		cmd := exec.Command(exe, "serve", "--port", strconv.Itoa(port), "--data-dir", dataDir)
		cmd.Stdout = logFile
		cmd.Stderr = logFile
		cmd.Stdin = nil
		configureDetachedProcess(cmd, breakaway)
		if err := cmd.Start(); err != nil {
			return nil, err
		}
		return cmd, nil
	}

	// Prefer breaking away from parent Windows Job Object so daemon survives CLI subshell exit;
	// fall back cleanly if parent job disallows breakaway.
	cmd, err := startWith(true)
	if err != nil {
		cmd, err = startWith(false)
		if err != nil {
			return nil, fmt.Errorf("auto-start daemon: %w", err)
		}
	}
	_ = cmd.Process.Release()

	deadline := time.Now().Add(8 * time.Second)
	for time.Now().Before(deadline) {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if cli, err := DiscoverClient(ctx, dataDir, ""); err == nil {
			return cli, nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	return nil, fmt.Errorf("timed out waiting for agentagora daemon to start (check %s)", config.DaemonLogPath(dataDir))
}
