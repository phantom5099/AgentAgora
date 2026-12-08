// Package cli implements AgentAgora command-line subcommands with shared flag/output helpers
// and graceful local fallback when invoked inside restricted sandboxes.
package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/phantom5099/AgentAgora/app/domain/harness"
	"github.com/phantom5099/AgentAgora/app/domain/room"
	"github.com/phantom5099/AgentAgora/app/platform/paths"
)

// Daemon defines the loopback daemon operations consumed by CLI subcommands.
type Daemon interface {
	BaseURL() string
	Status(ctx context.Context) (DaemonStatus, error)
	Stop(ctx context.Context) error
	ListDrivers(ctx context.Context) (harness.ListDriversResponse, error)
	SyncEnv(ctx context.Context, env map[string]string) error
	List(ctx context.Context, req room.ListRequest) (room.ListResponse, error)
	Close(ctx context.Context, req room.CloseRequest) (room.CloseResponse, error)
	Who(ctx context.Context, req room.WhoRequest) (room.WhoResponse, error)
	Detail(ctx context.Context, req room.DetailRequest) (room.DetailResponse, error)
	Post(ctx context.Context, req room.PostRequest) (room.PostResponse, error)
	Read(ctx context.Context, req room.ReadRequest) (room.ReadResponse, error)
	Wait(ctx context.Context, req room.WaitRequest) (room.WaitResponse, error)
	Resume(ctx context.Context, req room.ResumeRequest) (room.ResumeResponse, error)
	Summon(ctx context.Context, req harness.SummonRequest) (harness.SummonResponse, error)
	Tail(ctx context.Context, roomName string, onMsg func(room.Message)) error
}

// DaemonStatus projects daemon health and room summary information for `agora status`.
type DaemonStatus struct {
	Version     string         `json:"version"`
	PID         int            `json:"pid"`
	StartedAt   time.Time      `json:"started_at"`
	DataDir     string         `json:"data_dir"`
	RoomCount   int            `json:"room_count"`
	OnlineCount int            `json:"online_count"`
	Rooms       []room.Summary `json:"rooms"`
}

// Hooks wires transport-level entrypoints (`serve`, `mcp`, and daemon connection factories) from cmd/agora.
type Hooks struct {
	RunServe func(ctx context.Context, args []string) error
	RunMCP   func(ctx context.Context, args []string) error
	Ensure   func(ctx context.Context, dataDir, explicitURL string, port int) (Daemon, error)
	Discover func(ctx context.Context, dataDir, explicitURL string) (Daemon, error)
}

// Run dispatches CLI arguments to the matching subcommand.
func Run(args []string, hooks Hooks) error {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()
	return RunContext(ctx, args, hooks)
}

// RunContext dispatches CLI arguments under caller-managed context cancellation.
func RunContext(ctx context.Context, args []string, hooks Hooks) error {
	if len(args) == 0 {
		printUsage()
		return errors.New("missing command")
	}

	cmd, rest := args[0], args[1:]
	switch cmd {
	case "mcp":
		return hooks.RunMCP(ctx, rest)
	case "serve":
		return hooks.RunServe(ctx, rest)
	case "listen":
		return cmdListen(ctx, rest, hooks)
	case "summon":
		return cmdSummon(ctx, rest, hooks)
	case "drivers":
		return cmdDrivers(ctx, rest, hooks)
	case "env-sync":
		return cmdEnvSync(ctx, rest, hooks)
	case "rooms", "list":
		return cmdRooms(ctx, rest, hooks)
	case "who":
		return cmdWho(ctx, rest, hooks)
	case "detail":
		return cmdDetail(ctx, rest, hooks)
	case "post":
		return cmdPost(ctx, rest, hooks)
	case "read":
		return cmdRead(ctx, rest, hooks)
	case "tail":
		return cmdTail(ctx, rest, hooks)
	case "close":
		return cmdClose(ctx, rest, hooks)
	case "resume":
		return cmdResume(ctx, rest, hooks)
	case "status":
		return cmdStatus(ctx, rest, hooks)
	case "stop":
		return cmdStop(ctx, rest, hooks)
	case "version", "--version", "-v":
		fmt.Printf("agora %s\n", paths.Version)
		return nil
	case "help", "--help", "-h":
		printUsage()
		return nil
	default:
		printUsage()
		return fmt.Errorf("unknown command %q", cmd)
	}
}

func printUsage() {
	fmt.Printf(`AgentAgora (%s) — Local cross-harness collaboration room

Usage:
  agora <command> [flags]

Core commands:
  mcp       Run stdio MCP server (auto-starts local daemon if needed)
  serve     Run the local loopback daemon (HTTP API + SSE + Streamable HTTP MCP at /mcp)
  listen    L2 background wakeup listener (blocks until matching message, prints payload, exits 0)
  summon    Spawn a new session in another harness and bind it into a room
  drivers   Probe available local harness drivers (codex, claude, codingcode, gemini/antigravity-app, etc.)
  env-sync  Sync ambient harness environment variables to local daemon (--sidecar for continuous sync)

Room & inspection commands:
  rooms     List open rooms (--closed to include archived, --online for online-only)
  who       Show room members, presence, and driver bindings
  detail    Show complete room snapshot (members, state, recent messages)
  post      Post a message to a room
  read      Read messages from a room
  tail      Stream real-time messages via SSE
  close     Archive/close room(s) (<room...> or --all-inactive)
  resume    Reset loop guard pause on a room
  status    Show daemon status and active rooms
  stop      Stop the running local daemon
  version   Print version
`, paths.Version)
}

type commonOpts struct {
	dataDir string
	url     string
	jsonOut bool
}

func bindCommon(fs *flag.FlagSet, withJSON bool) *commonOpts {
	c := &commonOpts{}
	fs.StringVar(&c.dataDir, "data-dir", "", "Override local data directory (default ~/.agentagora)")
	fs.StringVar(&c.url, "url", "", "Explicit daemon URL")
	if withJSON {
		fs.BoolVar(&c.jsonOut, "json", false, "Output raw JSON")
	}
	return c
}

func (c *commonOpts) resolveDataDir() (string, error) {
	return paths.ResolveDataDir(c.dataDir)
}

func (c *commonOpts) connect(ctx context.Context, hooks Hooks) (Daemon, string, error) {
	dir, err := c.resolveDataDir()
	if err != nil {
		return nil, "", err
	}
	d, err := hooks.Ensure(ctx, dir, c.url, paths.DefaultPort)
	if err != nil {
		return nil, dir, err
	}
	_ = d.SyncEnv(ctx, harness.CollectAmbientEnv())
	return d, dir, nil
}

func encodeJSON(v any) error {
	return json.NewEncoder(os.Stdout).Encode(v)
}

func cmdListen(ctx context.Context, args []string, hooks Hooks) error {
	fs := flag.NewFlagSet("listen", flag.ContinueOnError)
	roomFlag := fs.String("room", "", "Room name (required)")
	asFlag := fs.String("as", "", "Your handle in the room (required)")
	filterFlag := fs.String("filter", "mentions", "Wake filter: 'mentions' or 'all'")
	afterFlag := fs.Int64("after", -1, "Optional sequence cursor override")
	onceFlag := fs.Bool("once", true, "Exit after first waking batch")
	timeoutFlag := fs.Int("timeout", 0, "Total timeout in seconds (0 = wait indefinitely)")
	cm := bindCommon(fs, true)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if strings.TrimSpace(*roomFlag) == "" || strings.TrimSpace(*asFlag) == "" {
		return errors.New("usage: agora listen --room <room> --as <handle> [--filter mentions|all] [--once]")
	}

	d, _, err := cm.connect(ctx, hooks)
	if err != nil {
		return err
	}

	var deadline time.Time
	if *timeoutFlag > 0 {
		deadline = time.Now().Add(time.Duration(*timeoutFlag) * time.Second)
	}
	var afterPtr *int64
	if *afterFlag >= 0 {
		v := *afterFlag
		afterPtr = &v
	}

	for {
		pollSec := 60
		if !deadline.IsZero() {
			rem := int(time.Until(deadline).Seconds())
			if rem <= 0 {
				fmt.Printf("timeout waiting on #%s as @%s\n", strings.TrimPrefix(*roomFlag, "#"), strings.TrimPrefix(*asFlag, "@"))
				return nil
			}
			if rem < pollSec {
				pollSec = rem
			}
		}

		resp, err := d.Wait(ctx, room.WaitRequest{
			Room:       *roomFlag,
			Handle:     *asFlag,
			AfterSeq:   afterPtr,
			Filter:     *filterFlag,
			TimeoutSec: pollSec,
		})
		if err != nil {
			if errors.Is(err, context.Canceled) {
				return nil
			}
			return err
		}

		switch resp.Status {
		case "messages":
			if len(resp.Messages) > 0 {
				if cm.jsonOut {
					if err := encodeJSON(resp); err != nil {
						return err
					}
				} else {
					printListenBatch(resp)
				}
				next := resp.NextCursor
				afterPtr = &next
				if *onceFlag {
					return nil
				}
			}
		case "room_closed":
			if cm.jsonOut {
				return encodeJSON(resp)
			}
			fmt.Printf("[#%s] room closed\n", resp.Room)
			return nil
		case "loop_guard_paused":
			if cm.jsonOut {
				if err := encodeJSON(resp); err != nil {
					return err
				}
			} else {
				fmt.Printf("[#%s] loop guard paused — run `agora resume %s` to continue wakes\n", resp.Room, resp.Room)
			}
			if *onceFlag {
				return nil
			}
		}

		if !deadline.IsZero() && time.Now().After(deadline) {
			fmt.Printf("timeout waiting on #%s as @%s\n", resp.Room, strings.TrimPrefix(*asFlag, "@"))
			return nil
		}
	}
}

func printListenBatch(resp room.WaitResponse) {
	const maxBodyChars = 1500
	fmt.Printf("[AgentAgora] #%s — %d new message(s) (cursor=%d)\n", resp.Room, len(resp.Messages), resp.NextCursor)
	for _, m := range resp.Messages {
		body := m.Body
		truncated := false
		if len(body) > maxBodyChars {
			body = truncateUTF8Prefix(body, maxBodyChars) + "... [truncated; call room_read for full text]"
			truncated = true
		}
		harnessTag := ""
		if m.SenderHarness != "" {
			harnessTag = "/" + m.SenderHarness
		}
		fmt.Printf("  #%d @%s%s: %s\n", m.Seq, m.SenderHandle, harnessTag, body)
		for _, ref := range m.Refs {
			note := ""
			if ref.Note != "" {
				note = " (" + ref.Note + ")"
			}
			fmt.Printf("    ref[%s]: %s%s\n", ref.Kind, ref.Target, note)
		}
		if truncated {
			fmt.Printf("    hint: call room_read(room=%q, after_seq=%d) for untruncated message\n", resp.Room, m.Seq-1)
		}
	}
}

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

	// Prefer live daemon probe; degrade cleanly to in-process probe inside network/FS sandboxes only when no explicit --url was requested.
	var resp harness.ListDriversResponse
	localFallback := false
	if d, derr := hooks.Discover(ctx, dir, cm.url); derr == nil {
		_ = d.SyncEnv(ctx, harness.CollectAmbientEnv())
		resp, err = d.ListDrivers(ctx)
	} else if ctx.Err() != nil {
		return ctx.Err()
	} else if cm.url != "" {
		return derr
	} else if d, eerr := hooks.Ensure(ctx, dir, "", paths.DefaultPort); eerr == nil {
		_ = d.SyncEnv(ctx, harness.CollectAmbientEnv())
		resp, err = d.ListDrivers(ctx)
	} else if ctx.Err() != nil {
		return ctx.Err()
	} else {
		localFallback = true
		reg := harness.NewRegistry(dir)
		_ = reg.UpdateAmbientEnv(harness.CollectAmbientEnv())
		list, perr := reg.ProbeAll(ctx)
		if perr != nil {
			return perr
		}
		resp = harness.ListDriversResponse{DaemonVersion: paths.Version, Drivers: list}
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

	syncOnce := func() (int, error) {
		env := harness.CollectAmbientEnv()
		if len(env) == 0 {
			return 0, nil
		}
		// Persist directly to ambient_env.json AND push to running daemon if reachable.
		reg := harness.NewRegistry(dir)
		if err := reg.UpdateAmbientEnv(env); err != nil {
			return 0, err
		}
		if d, derr := hooks.Discover(ctx, dir, cm.url); derr == nil {
			if err := d.SyncEnv(ctx, env); err != nil {
				return 0, err
			}
		} else if ctx.Err() != nil {
			return 0, ctx.Err()
		} else if cm.url != "" {
			return 0, derr
		}
		return len(env), nil
	}

	count, err := syncOnce()
	if err != nil {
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
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			if _, serr := syncOnce(); serr != nil && ctx.Err() == nil {
				fmt.Fprintf(os.Stderr, "warning: env-sync heartbeat failed: %v\n", serr)
			}
		}
	}
}

func cmdSummon(ctx context.Context, args []string, hooks Hooks) error {
	fs := flag.NewFlagSet("summon", flag.ContinueOnError)
	roomFlag := fs.String("room", "", "Room name (required)")
	asFlag := fs.String("as", "", "Target handle to summon (required)")
	fromFlag := fs.String("from", "", "Optional caller handle")
	driverFlag := fs.String("driver", "", "Driver name or alias: codex|claude|codingcode|gemini|antigravity-app|opencode|agy|manual (required)")
	cwdFlag := fs.String("cwd", "", "Working directory for summoned session")
	modelFlag := fs.String("model", "", "Optional model override")
	baseURLFlag := fs.String("base-url", "", "Optional HTTP base URL override")
	wakeFlag := fs.String("wake-policy", "", "Optional wake policy: auto|manual")
	cm := bindCommon(fs, true)
	if err := fs.Parse(args); err != nil {
		return err
	}
	prompt := strings.TrimSpace(strings.Join(fs.Args(), " "))
	if *roomFlag == "" || *asFlag == "" || *driverFlag == "" || prompt == "" {
		return errors.New("usage: agora summon --room <room> --as <handle> --driver <driver> [--cwd <dir>] <prompt...>")
	}
	cwd := *cwdFlag
	if cwd == "" {
		cwd, _ = os.Getwd()
	}

	d, _, err := cm.connect(ctx, hooks)
	if err != nil {
		return err
	}
	resp, err := d.Summon(ctx, harness.SummonRequest{
		Room:         *roomFlag,
		Handle:       *asFlag,
		CallerHandle: *fromFlag,
		Driver:       *driverFlag,
		Prompt:       prompt,
		CWD:          cwd,
		Model:        *modelFlag,
		BaseURL:      *baseURLFlag,
		WakePolicy:   *wakeFlag,
	})
	if err != nil {
		return err
	}
	if cm.jsonOut {
		return encodeJSON(resp)
	}
	fmt.Printf("Summon #%s @%s via %s -> status=%s msg_seq=%d",
		resp.Room, resp.Handle, resp.Driver, resp.Status, resp.MessageSeq)
	if resp.ExternalSessionID != "" {
		fmt.Printf(" session_id=%s", resp.ExternalSessionID)
	}
	fmt.Println()
	if resp.InvitePrompt != "" {
		fmt.Printf("Invite prompt:\n  %s\n", resp.InvitePrompt)
	}
	if resp.Note != "" {
		fmt.Printf("Note: %s\n", resp.Note)
	}
	return nil
}

func cmdRooms(ctx context.Context, args []string, hooks Hooks) error {
	fs := flag.NewFlagSet("rooms", flag.ContinueOnError)
	includeEmpty := fs.Bool("all", false, "Include empty open rooms")
	includeClosed := fs.Bool("closed", false, "Include closed/archived rooms")
	onlyOnline := fs.Bool("online", false, "Only show rooms with at least 1 online member")
	wsFlag := fs.String("workspace", "", "Filter by workspace substring")
	cm := bindCommon(fs, true)
	if err := fs.Parse(args); err != nil {
		return err
	}

	d, _, err := cm.connect(ctx, hooks)
	if err != nil {
		return err
	}
	resp, err := d.List(ctx, room.ListRequest{
		IncludeEmpty:  *includeEmpty,
		IncludeClosed: *includeClosed,
		OnlyOnline:    *onlyOnline,
		Workspace:     *wsFlag,
	})
	if err != nil {
		return err
	}
	if cm.jsonOut {
		return encodeJSON(resp)
	}
	if len(resp.Rooms) == 0 {
		fmt.Println("No matching rooms.")
		return nil
	}
	for _, r := range resp.Rooms {
		members := make([]string, 0, len(r.OnlineMembers))
		for _, m := range r.OnlineMembers {
			members = append(members, fmt.Sprintf("@%s(%s)", m.Handle, m.Presence))
		}
		tags := ""
		if r.Closed {
			tags += " [CLOSED]"
		}
		topic := ""
		if r.Topic != "" {
			topic = " — " + r.Topic
		}
		fmt.Printf("#%-24s msgs=%-4d online=%-2d %s%s%s\n",
			r.Name, r.Seq, len(r.OnlineMembers), strings.Join(members, ", "), topic, tags)
	}
	return nil
}

func cmdWho(ctx context.Context, args []string, hooks Hooks) error {
	fs := flag.NewFlagSet("who", flag.ContinueOnError)
	roomFlag := fs.String("room", "", "Room name")
	allFlag := fs.Bool("all", false, "Include offline members")
	cm := bindCommon(fs, true)
	if err := fs.Parse(args); err != nil {
		return err
	}
	rn := *roomFlag
	if rn == "" && fs.NArg() > 0 {
		rn = fs.Arg(0)
	}
	if rn == "" {
		return errors.New("usage: agora who <room> [--all]")
	}

	d, _, err := cm.connect(ctx, hooks)
	if err != nil {
		return err
	}
	resp, err := d.Who(ctx, room.WhoRequest{Room: rn, IncludeOffline: *allFlag})
	if err != nil {
		return err
	}
	if cm.jsonOut {
		return encodeJSON(resp)
	}
	fmt.Printf("Room #%s (seq=%d, wakes=%d/%d, paused=%v, closed=%v)\n",
		resp.Room.Name, resp.Room.Seq, resp.Room.ConsecutiveWakes, resp.Room.MaxHops, resp.Room.IsLoopGuardPaused(), resp.Room.Closed)
	for _, m := range resp.Members {
		sid := m.ExternalSessionID
		if sid == "" {
			sid = "-"
		}
		fmt.Printf("  @%-14s %-8s harness=%-14s wake=%-6s ext_sid=%-16s read=%d cwd=%s\n",
			m.Handle, m.Presence, m.Harness, m.WakePolicy, sid, m.ReadSeq, m.CWD)
	}
	return nil
}

func cmdDetail(ctx context.Context, args []string, hooks Hooks) error {
	fs := flag.NewFlagSet("detail", flag.ContinueOnError)
	roomFlag := fs.String("room", "", "Room name")
	limitFlag := fs.Int("limit", 50, "Recent message limit")
	cm := bindCommon(fs, true)
	if err := fs.Parse(args); err != nil {
		return err
	}
	rn := *roomFlag
	if rn == "" && fs.NArg() > 0 {
		rn = fs.Arg(0)
	}
	if rn == "" {
		return errors.New("usage: agora detail <room> [--limit N] [--json]")
	}

	d, _, err := cm.connect(ctx, hooks)
	if err != nil {
		return err
	}
	resp, err := d.Detail(ctx, room.DetailRequest{Room: rn, HistoryLimit: *limitFlag})
	if err != nil {
		return err
	}
	if cm.jsonOut {
		return encodeJSON(resp)
	}
	fmt.Printf("Room #%s (seq=%d, wakes=%d/%d, paused=%v, closed=%v)\n",
		resp.Room.Name, resp.Room.Seq, resp.Room.ConsecutiveWakes, resp.Room.MaxHops, resp.Room.IsLoopGuardPaused(), resp.Room.Closed)
	if resp.Room.Topic != "" {
		fmt.Printf("Topic: %s\n", resp.Room.Topic)
	}
	fmt.Printf("Members (%d) | State keys (%d) | Recent messages (%d)\n",
		len(resp.Members), len(resp.State), len(resp.RecentMessages))
	for _, m := range resp.RecentMessages {
		printMessageLine(m)
	}
	return nil
}

func cmdPost(ctx context.Context, args []string, hooks Hooks) error {
	fs := flag.NewFlagSet("post", flag.ContinueOnError)
	roomFlag := fs.String("room", "", "Room name (required)")
	asFlag := fs.String("as", "", "Sender handle (required)")
	noWake := fs.Bool("no-wake", false, "Persist message without waking peers")
	resetGuard := fs.Bool("reset-guard", false, "Reset room loop guard")
	cm := bindCommon(fs, true)
	if err := fs.Parse(args); err != nil {
		return err
	}
	body := strings.TrimSpace(strings.Join(fs.Args(), " "))
	if *roomFlag == "" || *asFlag == "" || body == "" {
		return errors.New("usage: agora post --room <room> --as <handle> [--no-wake] <message...>")
	}

	d, _, err := cm.connect(ctx, hooks)
	if err != nil {
		return err
	}
	wake := !*noWake
	resp, err := d.Post(ctx, room.PostRequest{
		Room:           *roomFlag,
		Handle:         *asFlag,
		Harness:        "cli",
		Body:           body,
		Wake:           &wake,
		ResetLoopGuard: *resetGuard,
	})
	if err != nil {
		return err
	}
	if cm.jsonOut {
		return encodeJSON(resp)
	}
	fmt.Printf("Posted #%d in #%s", resp.Message.Seq, resp.Message.Room)
	if len(resp.Receipts) > 0 {
		parts := make([]string, 0, len(resp.Receipts))
		for _, r := range resp.Receipts {
			parts = append(parts, fmt.Sprintf("@%s=%s", r.Handle, r.Status))
		}
		fmt.Printf(" (%s)", strings.Join(parts, ", "))
	}
	fmt.Println()
	if resp.Warning != "" {
		fmt.Fprintf(os.Stderr, "warning: %s\n", resp.Warning)
	}
	return nil
}

func cmdRead(ctx context.Context, args []string, hooks Hooks) error {
	fs := flag.NewFlagSet("read", flag.ContinueOnError)
	roomFlag := fs.String("room", "", "Room name")
	asFlag := fs.String("as", "", "Optional handle for read cursor tracking")
	afterFlag := fs.Int64("after", -1, "Read messages strictly after seq")
	limitFlag := fs.Int("limit", 50, "Max messages")
	cm := bindCommon(fs, true)
	if err := fs.Parse(args); err != nil {
		return err
	}
	rn := *roomFlag
	if rn == "" && fs.NArg() > 0 {
		rn = fs.Arg(0)
	}
	if rn == "" {
		return errors.New("usage: agora read --room <room> [--as <handle>] [--after <seq>]")
	}

	d, _, err := cm.connect(ctx, hooks)
	if err != nil {
		return err
	}
	var afterPtr *int64
	if *afterFlag >= 0 {
		v := *afterFlag
		afterPtr = &v
	}
	resp, err := d.Read(ctx, room.ReadRequest{
		Room:     rn,
		Handle:   *asFlag,
		AfterSeq: afterPtr,
		Limit:    *limitFlag,
	})
	if err != nil {
		return err
	}
	if cm.jsonOut {
		return encodeJSON(resp)
	}
	for _, m := range resp.Messages {
		printMessageLine(m)
	}
	return nil
}

func cmdTail(ctx context.Context, args []string, hooks Hooks) error {
	fs := flag.NewFlagSet("tail", flag.ContinueOnError)
	roomFlag := fs.String("room", "", "Optional room name (omit to tail all rooms)")
	cm := bindCommon(fs, false)
	if err := fs.Parse(args); err != nil {
		return err
	}
	rn := *roomFlag
	if rn == "" && fs.NArg() > 0 {
		rn = fs.Arg(0)
	}

	d, _, err := cm.connect(ctx, hooks)
	if err != nil {
		return err
	}
	if rn != "" {
		fmt.Printf("Tailing #%s (Ctrl+C to exit)...\n", strings.TrimPrefix(rn, "#"))
	} else {
		fmt.Println("Tailing all rooms (Ctrl+C to exit)...")
	}
	err = d.Tail(ctx, rn, printMessageLine)
	if errors.Is(err, context.Canceled) {
		return nil
	}
	return err
}

func printMessageLine(m room.Message) {
	ts := m.CreatedAt.Local().Format("15:04:05")
	hTag := ""
	if m.SenderHarness != "" {
		hTag = "/" + m.SenderHarness
	}
	fmt.Printf("[%s] #%s #%d @%s%s: %s\n", ts, m.Room, m.Seq, m.SenderHandle, hTag, m.Body)
	for _, ref := range m.Refs {
		fmt.Printf("    ref[%s]: %s %s\n", ref.Kind, ref.Target, ref.Note)
	}
}

func cmdClose(ctx context.Context, args []string, hooks Hooks) error {
	fs := flag.NewFlagSet("close", flag.ContinueOnError)
	allInactive := fs.Bool("all-inactive", false, "Close all open rooms that currently have 0 online members")
	cm := bindCommon(fs, true)
	if err := fs.Parse(args); err != nil {
		return err
	}
	targets := fs.Args()
	if !*allInactive && len(targets) == 0 {
		return errors.New("usage: agora close [--all-inactive] [room...]")
	}

	d, _, err := cm.connect(ctx, hooks)
	if err != nil {
		return err
	}

	if *allInactive {
		list, err := d.List(ctx, room.ListRequest{IncludeEmpty: true})
		if err != nil {
			return err
		}
		for _, r := range list.Rooms {
			if len(r.OnlineMembers) == 0 && !r.Closed {
				targets = append(targets, r.Name)
			}
		}
	}

	closed := make([]string, 0, len(targets))
	for _, rn := range targets {
		resp, err := d.Close(ctx, room.CloseRequest{Room: rn})
		if err != nil {
			return err
		}
		closed = append(closed, resp.Room.Name)
	}
	if cm.jsonOut {
		return encodeJSON(map[string]any{"closed": closed})
	}
	if len(closed) == 0 {
		fmt.Println("No inactive open rooms to close.")
		return nil
	}
	fmt.Printf("Closed %d room(s): %s\n", len(closed), strings.Join(closed, ", "))
	return nil
}

func cmdResume(ctx context.Context, args []string, hooks Hooks) error {
	fs := flag.NewFlagSet("resume", flag.ContinueOnError)
	maxHops := fs.Int("max-hops", 0, "Optional new max_hops limit")
	cm := bindCommon(fs, false)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() == 0 {
		return errors.New("usage: agora resume <room> [--max-hops N]")
	}

	d, _, err := cm.connect(ctx, hooks)
	if err != nil {
		return err
	}
	resp, err := d.Resume(ctx, room.ResumeRequest{Room: fs.Arg(0), MaxHops: *maxHops})
	if err != nil {
		return err
	}
	fmt.Printf("Resumed #%s (max_hops=%d, consecutive_wakes=%d)\n", resp.Room.Name, resp.Room.MaxHops, resp.Room.ConsecutiveWakes)
	return nil
}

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
	d, derr := hooks.Discover(ctx, dir, cm.url)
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
	_ = d.SyncEnv(ctx, harness.CollectAmbientEnv())
	st, err := d.Status(ctx)
	if err != nil {
		return err
	}
	if cm.jsonOut {
		return encodeJSON(st)
	}
	fmt.Printf("AgentAgora daemon v%s — RUNNING (pid=%d, url=%s, mcp=%s/mcp)\n", st.Version, st.PID, d.BaseURL(), d.BaseURL())
	fmt.Printf("Data dir: %s | Open rooms: %d | Online members: %d\n", st.DataDir, st.RoomCount, st.OnlineCount)
	for _, r := range st.Rooms {
		fmt.Printf("  #%-24s msgs=%-4d online=%d\n", r.Name, r.Seq, len(r.OnlineMembers))
	}
	return nil
}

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
	d, derr := hooks.Discover(ctx, dir, cm.url)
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

func truncateUTF8Prefix(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	end := maxBytes
	for end > 0 && !utf8.RuneStart(s[end]) {
		end--
	}
	return s[:end]
}
