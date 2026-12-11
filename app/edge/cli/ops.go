// 本文件实现面向守护进程运维与宿主环境探测同步的 CLI 子命令族（drivers、env-sync、status 与 stop）。
package cli

import (
	"context"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/phantom5099/AgentAgora/app/domain/harness"
	"github.com/phantom5099/AgentAgora/app/platform/paths"
	"github.com/phantom5099/AgentAgora/app/platform/proc"
)

// cmdDrivers 实现 `agora drivers` 子命令：优先经守护进程探测驱动，
// 未指定 --url 且处于受限沙盒连不上守护进程时优雅降级为进程内本地探测。
func cmdDrivers(ctx context.Context, args []string, hooks Hooks) error {
	fs := flag.NewFlagSet("drivers", flag.ContinueOnError)
	cm := bindCommon(fs, true)
	if err := fs.Parse(args); err != nil {
		return err
	}

	dir, err := cm.resolveDataDir()
	if err != nil {
		return err
	}

	// 优先走在线守护进程探测；仅当未显式指定 --url 时，在受限网络/文件沙盒内降级为进程内探测。
	var resp harness.ListDriversResponse
	localFallback := false
	if d, derr := hooks.discoverDaemon(ctx, dir, cm.url); derr == nil {
		if err := d.SyncAmbientEnv(ctx); err != nil {
			return err
		}
		resp, err = d.ListDrivers(ctx)
	} else if ctx.Err() != nil {
		return ctx.Err()
	} else if cm.url != "" {
		return derr
	} else if d, eerr := hooks.ensureDaemon(ctx, dir, "", paths.DefaultPort); eerr == nil {
		resp, err = d.ListDrivers(ctx)
	} else if ctx.Err() != nil {
		return ctx.Err()
	} else {
		localFallback = true
		resp, err = harness.ProbeLocalDrivers(ctx, dir)
	}
	if err != nil {
		return err
	}

	if cm.jsonOut {
		return encodeJSON(resp)
	}
	if localFallback {
		fmt.Fprintln(os.Stderr, "note: daemon unreachable in current environment; showing local in-process driver probe")
	}
	for _, drv := range resp.Drivers {
		state := "UNAVAILABLE"
		if drv.Available {
			state = "READY"
		}
		target := drv.ResolvedTarget
		if !drv.Available && drv.Note != "" {
			target = drv.Note
		}
		aliasPart := ""
		if len(drv.Aliases) > 0 {
			aliasPart = fmt.Sprintf(" (aliases: %s)", strings.Join(drv.Aliases, ","))
		}
		fmt.Printf("%-26s [%-11s] mode=%-6s spawn=%-5v wake=%-5v %s\n",
			drv.Name+aliasPart, state, drv.Mode, drv.SupportsSpawn, drv.SupportsWake, target)
	}
	return nil
}

// cmdEnvSync 实现 `agora env-sync` 子命令，支持一次性或 --sidecar 周期性同步白名单宿主环境变量，
// 并在 --sidecar 模式下随父进程退出自动收敛，避免宿主关闭后残留孤儿进程。
func cmdEnvSync(ctx context.Context, args []string, hooks Hooks) error {
	fs := flag.NewFlagSet("env-sync", flag.ContinueOnError)
	sidecarFlag := fs.Bool("sidecar", false, "Run continuously as a host-managed sidecar, syncing ambient env periodically")
	intervalFlag := fs.Int("interval", 30, "Heartbeat sync interval in seconds when --sidecar is set")
	cm := bindCommon(fs, true)
	if err := fs.Parse(args); err != nil {
		return err
	}

	dir, err := cm.resolveDataDir()
	if err != nil {
		return err
	}

	runCtx := ctx
	if *sidecarFlag {
		var stopWatch context.CancelFunc
		runCtx, stopWatch = proc.WatchParent(ctx)
		defer stopWatch()
		if runCtx.Err() != nil {
			return nil
		}
	}

	syncOnce := func(sctx context.Context) (int, error) {
		env := harness.CollectAmbientEnv()
		if len(env) == 0 {
			return 0, nil
		}
		// 先原子落盘至 ambient_env.json，再向运行中的本地守护进程推送同步。
		if err := harness.PersistAmbientEnv(dir, env); err != nil {
			return 0, err
		}
		if d, derr := hooks.discoverDaemon(sctx, dir, cm.url); derr == nil {
			if err := d.SyncEnv(sctx, env); err != nil {
				return 0, err
			}
		} else if sctx.Err() != nil {
			return 0, sctx.Err()
		} else if cm.url != "" {
			return 0, derr
		}
		return len(env), nil
	}

	count, err := syncOnce(runCtx)
	if err != nil {
		if *sidecarFlag && runCtx.Err() != nil {
			return nil
		}
		return err
	}
	if !*sidecarFlag {
		if cm.jsonOut {
			return encodeJSON(map[string]any{"ok": true, "synced_keys": count})
		}
		fmt.Printf("Synced %d ambient environment variable(s) to %s\n", count, dir)
		return nil
	}

	sec := *intervalFlag
	if sec < 5 {
		sec = 5
	}
	ticker := time.NewTicker(time.Duration(sec) * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-runCtx.Done():
			return nil
		case <-ticker.C:
			if _, serr := syncOnce(runCtx); serr != nil && runCtx.Err() == nil {
				fmt.Fprintf(os.Stderr, "warning: env-sync heartbeat failed: %v\n", serr)
			}
		}
	}
}

// cmdStatus 实现 `agora status` 子命令，探查本地守护进程存活状态并输出活跃房间概览。
func cmdStatus(ctx context.Context, args []string, hooks Hooks) error {
	fs := flag.NewFlagSet("status", flag.ContinueOnError)
	cm := bindCommon(fs, true)
	if err := fs.Parse(args); err != nil {
		return err
	}
	dir, err := cm.resolveDataDir()
	if err != nil {
		return err
	}
	d, derr := hooks.discoverDaemon(ctx, dir, cm.url)
	if derr != nil {
		if cerr := ctx.Err(); cerr != nil {
			return cerr
		}
		if cm.url != "" {
			return derr
		}
		if cm.jsonOut {
			return encodeJSON(map[string]any{
				"running": false,
				"version": paths.Version,
			})
		}
		fmt.Println("AgentAgora daemon: NOT RUNNING")
		return nil
	}
	if err := d.SyncAmbientEnv(ctx); err != nil {
		return err
	}
	st, err := d.Status(ctx)
	if err != nil {
		return err
	}
	if cm.jsonOut {
		return encodeJSON(st)
	}
	fmt.Printf("AgentAgora daemon v%s — RUNNING (pid=%d, url=%s, mcp=%s/mcp)\n", st.Version, st.PID, d.BaseURL(), d.BaseURL())
	if st.MobileListen != "" {
		fmt.Printf("Mobile surface: http://%s (auth required)\n", st.MobileListen)
	}
	fmt.Printf("Data dir: %s | Open rooms: %d | Online members: %d\n", st.DataDir, st.RoomCount, st.OnlineCount)
	for _, r := range st.Rooms {
		fmt.Printf("  #%-24s msgs=%-4d online=%d\n", r.Name, r.Seq, len(r.OnlineMembers))
	}
	return nil
}

// cmdStop 实现 `agora stop` 子命令，向运行中的本地守护进程发送优雅停机请求。
func cmdStop(ctx context.Context, args []string, hooks Hooks) error {
	fs := flag.NewFlagSet("stop", flag.ContinueOnError)
	cm := bindCommon(fs, true)
	if err := fs.Parse(args); err != nil {
		return err
	}
	dir, err := cm.resolveDataDir()
	if err != nil {
		return err
	}
	d, derr := hooks.discoverDaemon(ctx, dir, cm.url)
	if derr != nil {
		if cerr := ctx.Err(); cerr != nil {
			return cerr
		}
		if cm.url != "" {
			return derr
		}
		if cm.jsonOut {
			return encodeJSON(map[string]any{"stopping": false, "already_stopped": true})
		}
		fmt.Println("AgentAgora daemon is already stopped.")
		return nil
	}
	if err := d.Stop(ctx); err != nil {
		return err
	}
	if cm.jsonOut {
		return encodeJSON(map[string]any{"stopping": true})
	}
	fmt.Println("AgentAgora daemon stopping.")
	return nil
}
