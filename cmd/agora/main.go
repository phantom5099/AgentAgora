package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/agentagora/agentagora/internal/broker"
	"github.com/agentagora/agentagora/internal/config"
	"github.com/agentagora/agentagora/internal/daemon"
	"github.com/agentagora/agentagora/internal/driver"
	"github.com/agentagora/agentagora/internal/mcpserver"
	"github.com/agentagora/agentagora/internal/model"
	"github.com/agentagora/agentagora/internal/store"
)

func main() {
	if len(os.Args) < 2 {
		printUsage()
		os.Exit(1)
	}

	cmd := os.Args[1]
	args := os.Args[2:]

	var err error
	switch cmd {
	case "mcp":
		err = cmdMCP(args)
	case "serve":
		err = cmdServe(args)
	case "listen":
		err = cmdListen(args)
	case "summon":
		err = cmdSummon(args)
	case "drivers":
		err = cmdDrivers(args)
	case "rooms", "list":
		err = cmdRooms(args)
	case "who":
		err = cmdWho(args)
	case "post":
		err = cmdPost(args)
	case "read":
		err = cmdRead(args)
	case "tail":
		err = cmdTail(args)
	case "status":
		err = cmdStatus(args)
	case "resume":
		err = cmdResume(args)
	case "stop":
		err = cmdStop(args)
	case "version", "--version", "-v":
		fmt.Printf("agora %s\n", config.Version)
	case "help", "--help", "-h":
		printUsage()
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q\n\n", cmd)
		printUsage()
		os.Exit(1)
	}

	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(1)
	}
}

func printUsage() {
	fmt.Printf(`AgentAgora (%s) — Local cross-harness collaboration room

Usage:
  agora <command> [flags]

Core commands:
  mcp      Run stdio MCP server (auto-starts local daemon if needed)
  serve    Run the local loopback daemon (HTTP API + Streamable HTTP MCP at /mcp)
  listen   L2 background wakeup listener (blocks until matching message, prints payload, exits 0)
  summon   Spawn a new session in another harness and bind it into a room
  drivers  Probe available local harness drivers (codex, claude, codingcode, opencode, etc.)

Inspection & CLI fallback commands:
  rooms    List active rooms
  who      Show room members, presence, and active file claims
  post     Post a message to a room (CLI fallback)
  read     Read messages from a room (CLI fallback)
  tail     Stream real-time messages from a room (or all rooms)
  status   Show daemon status and summary of rooms
  resume   Reset loop guard pause on a room
  stop     Stop the running local daemon
  version  Print version
`, config.Version)
}

func resolveDataDir(flagVal string) (string, error) {
	if strings.TrimSpace(flagVal) != "" {
		return flagVal, nil
	}
	return config.DataDir()
}

func signalContext() (context.Context, context.CancelFunc) {
	return signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
}

// cmdMCP runs the MCP stdio bridge, auto-starting the local daemon transparently.
func cmdMCP(args []string) error {
	fs := flag.NewFlagSet("mcp", flag.ContinueOnError)
	dataDirFlag := fs.String("data-dir", "", "Override local data directory (default ~/.agentagora)")
	urlFlag := fs.String("url", "", "Connect to explicit daemon base URL")
	portFlag := fs.Int("port", config.DefaultPort, "Default daemon port if auto-starting")
	if err := fs.Parse(args); err != nil {
		return err
	}

	// Never write stray logs to stdout in stdio MCP mode.
	log.SetOutput(os.Stderr)

	dataDir, err := resolveDataDir(*dataDirFlag)
	if err != nil {
		return err
	}

	ctx, cancel := signalContext()
	defer cancel()

	cli, err := daemon.EnsureDaemon(ctx, dataDir, *urlFlag, *portFlag)
	if err != nil {
		return err
	}
	_ = cli.SyncEnv(ctx, driver.CollectAmbientEnv())

	inst := mcpserver.New(cli)
	defer func() {
		dctx, dcancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer dcancel()
		_ = inst.Close(dctx)
	}()

	err = inst.Server.Run(ctx, &mcp.StdioTransport{})
	if errors.Is(err, context.Canceled) || errors.Is(err, io.EOF) {
		return nil
	}
	return err
}

// cmdServe runs the loopback HTTP + Streamable HTTP MCP daemon in the foreground.
func cmdServe(args []string) error {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	hostFlag := fs.String("host", config.DefaultHost, "Bind address (loopback recommended)")
	portFlag := fs.Int("port", config.DefaultPort, "Port to listen on")
	dataDirFlag := fs.String("data-dir", "", "Override local data directory (default ~/.agentagora)")
	if err := fs.Parse(args); err != nil {
		return err
	}

	dataDir, err := resolveDataDir(*dataDirFlag)
	if err != nil {
		return err
	}
	if err := config.EnsureDataDir(dataDir); err != nil {
		return err
	}

	st, err := store.Open(config.DBPath(dataDir))
	if err != nil {
		return err
	}
	defer st.Close()

	br := broker.NewWithDrivers(st, driver.NewRegistry(dataDir))
	defer br.Close()
	srv := daemon.NewServer(br, dataDir, *hostFlag, *portFlag)

	ctx, cancel := signalContext()
	defer cancel()
	return srv.ListenAndServe(ctx)
}

// cmdListen implements L2 non-blocking background wakeup: waits until a matching message arrives,
// prints a concise payload summary directly to stdout (local-only, no leakage concern), and exits 0.
func cmdListen(args []string) error {
	fs := flag.NewFlagSet("listen", flag.ContinueOnError)
	roomFlag := fs.String("room", "", "Room name (required)")
	asFlag := fs.String("as", "", "Your handle in the room (required)")
	filterFlag := fs.String("filter", "mentions", "Wake filter: 'mentions' or 'all'")
	threadFlag := fs.String("thread", "", "Optional thread filter")
	afterFlag := fs.Int64("after", -1, "Optional sequence cursor override")
	onceFlag := fs.Bool("once", true, "Exit after first waking batch (default true for background task wakeup)")
	timeoutFlag := fs.Int("timeout", 0, "Total timeout in seconds (0 = wait indefinitely until matching message)")
	jsonFlag := fs.Bool("json", false, "Output raw JSON instead of concise text")
	dataDirFlag := fs.String("data-dir", "", "Override local data directory")
	urlFlag := fs.String("url", "", "Explicit daemon URL")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if strings.TrimSpace(*roomFlag) == "" || strings.TrimSpace(*asFlag) == "" {
		return errors.New("usage: agora listen --room <room> --as <handle> [--filter mentions|all] [--once]")
	}

	dataDir, err := resolveDataDir(*dataDirFlag)
	if err != nil {
		return err
	}
	ctx, cancel := signalContext()
	defer cancel()

	var deadline time.Time
	if *timeoutFlag > 0 {
		deadline = time.Now().Add(time.Duration(*timeoutFlag) * time.Second)
	}

	cli, err := daemon.EnsureDaemon(ctx, dataDir, *urlFlag, config.DefaultPort)
	if err != nil {
		return err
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

		resp, err := cli.Wait(ctx, model.WaitRequest{
			Room:       *roomFlag,
			Handle:     *asFlag,
			AfterSeq:   afterPtr,
			Filter:     *filterFlag,
			ThreadID:   *threadFlag,
			TimeoutSec: pollSec,
		})
		if err != nil {
			if errors.Is(err, context.Canceled) {
				return nil
			}
			return err
		}

		if resp.Status == "messages" && len(resp.Messages) > 0 {
			if *jsonFlag {
				_ = json.NewEncoder(os.Stdout).Encode(resp)
			} else {
				printListenBatch(resp)
			}
			next := resp.NextCursor
			afterPtr = &next
			if *onceFlag {
				return nil
			}
			continue
		}

		if resp.Status == "loop_guard_paused" {
			fmt.Printf("[#%s] loop guard paused — run `agora resume %s` to continue wakes\n", resp.Room, resp.Room)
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

func printListenBatch(resp model.WaitResponse) {
	const maxBodyChars = 1500
	fmt.Printf("[AgentAgora] #%s — %d new message(s) (cursor=%d)\n", resp.Room, len(resp.Messages), resp.NextCursor)
	for _, m := range resp.Messages {
		body := m.Body
		truncated := false
		if len(body) > maxBodyChars {
			body = body[:maxBodyChars] + "... [truncated; call room_read for full text]"
			truncated = true
		}
		harnessTag := ""
		if m.SenderHarness != "" {
			harnessTag = "/" + m.SenderHarness
		}
		threadTag := ""
		if m.ThreadID != "" {
			threadTag = " thread:" + m.ThreadID
		}
		fmt.Printf("  #%d @%s%s [%s%s]: %s\n", m.Seq, m.SenderHandle, harnessTag, m.Kind, threadTag, body)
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

func cmdRooms(args []string) error {
	fs := flag.NewFlagSet("rooms", flag.ContinueOnError)
	includeEmpty := fs.Bool("all", false, "Include empty/inactive rooms")
	wsFlag := fs.String("workspace", "", "Filter by workspace substring")
	jsonFlag := fs.Bool("json", false, "Output JSON")
	dataDirFlag := fs.String("data-dir", "", "Override local data directory")
	urlFlag := fs.String("url", "", "Explicit daemon URL")
	if err := fs.Parse(args); err != nil {
		return err
	}

	dataDir, err := resolveDataDir(*dataDirFlag)
	if err != nil {
		return err
	}
	ctx, cancel := signalContext()
	defer cancel()

	cli, err := daemon.EnsureDaemon(ctx, dataDir, *urlFlag, config.DefaultPort)
	if err != nil {
		return err
	}
	resp, err := cli.ListRooms(ctx, model.ListRoomsRequest{
		IncludeEmpty: *includeEmpty,
		Workspace:    *wsFlag,
	})
	if err != nil {
		return err
	}
	if *jsonFlag {
		return json.NewEncoder(os.Stdout).Encode(resp)
	}
	if len(resp.Rooms) == 0 {
		fmt.Println("No active rooms.")
		return nil
	}
	for _, r := range resp.Rooms {
		members := make([]string, 0, len(r.OnlineMembers))
		for _, m := range r.OnlineMembers {
			members = append(members, fmt.Sprintf("@%s(%s)", m.Handle, m.Presence))
		}
		paused := ""
		if r.LoopGuardPaused {
			paused = " [LOOP_GUARD_PAUSED]"
		}
		topic := ""
		if r.Topic != "" {
			topic = " — " + r.Topic
		}
		fmt.Printf("#%-20s msgs=%-4d online=%-2d %s%s%s\n",
			r.Name, r.MessageCount, r.OnlineCount, strings.Join(members, ", "), topic, paused)
	}
	return nil
}

func cmdWho(args []string) error {
	fs := flag.NewFlagSet("who", flag.ContinueOnError)
	roomFlag := fs.String("room", "", "Room name")
	allFlag := fs.Bool("all", false, "Include offline members")
	jsonFlag := fs.Bool("json", false, "Output JSON")
	dataDirFlag := fs.String("data-dir", "", "Override local data directory")
	urlFlag := fs.String("url", "", "Explicit daemon URL")
	if err := fs.Parse(args); err != nil {
		return err
	}
	room := *roomFlag
	if room == "" && fs.NArg() > 0 {
		room = fs.Arg(0)
	}
	if room == "" {
		return errors.New("usage: agora who <room> [--all]")
	}

	dataDir, err := resolveDataDir(*dataDirFlag)
	if err != nil {
		return err
	}
	ctx, cancel := signalContext()
	defer cancel()
	cli, err := daemon.EnsureDaemon(ctx, dataDir, *urlFlag, config.DefaultPort)
	if err != nil {
		return err
	}
	resp, err := cli.Who(ctx, model.WhoRequest{Room: room, IncludeOffline: *allFlag})
	if err != nil {
		return err
	}
	if *jsonFlag {
		return json.NewEncoder(os.Stdout).Encode(resp)
	}
	fmt.Printf("Room #%s (seq=%d, wakes=%d/%d, paused=%v)\n",
		resp.Room.Name, resp.Room.Seq, resp.Room.ConsecutiveWakes, resp.Room.MaxHops, resp.Room.LoopGuardPaused)
	for _, m := range resp.Members {
		fmt.Printf("  @%-14s %-8s harness=%-12s branch=%-12s cwd=%s\n",
			m.Handle, m.Presence, m.Harness, m.Branch, m.CWD)
	}
	if len(resp.FileClaims) > 0 {
		fmt.Println("Active file claims:")
		for _, c := range resp.FileClaims {
			fmt.Printf("  @%-14s %s (expires %s) %s\n", c.Handle, c.Pattern, c.ExpiresAt.Local().Format("15:04:05"), c.Reason)
		}
	}
	return nil
}

func cmdPost(args []string) error {
	fs := flag.NewFlagSet("post", flag.ContinueOnError)
	roomFlag := fs.String("room", "", "Room name (required)")
	asFlag := fs.String("as", "", "Sender handle (required)")
	threadFlag := fs.String("thread", "", "Optional thread ID")
	kindFlag := fs.String("kind", "chat", "Message kind: chat|decision|handoff|system")
	noWake := fs.Bool("no-wake", false, "Persist message without waking peers")
	resetGuard := fs.Bool("reset-guard", false, "Reset room loop guard")
	jsonFlag := fs.Bool("json", false, "Output JSON")
	dataDirFlag := fs.String("data-dir", "", "Override local data directory")
	urlFlag := fs.String("url", "", "Explicit daemon URL")
	if err := fs.Parse(args); err != nil {
		return err
	}
	body := strings.TrimSpace(strings.Join(fs.Args(), " "))
	if *roomFlag == "" || *asFlag == "" || body == "" {
		return errors.New("usage: agora post --room <room> --as <handle> [--no-wake] <message...>")
	}

	dataDir, err := resolveDataDir(*dataDirFlag)
	if err != nil {
		return err
	}
	ctx, cancel := signalContext()
	defer cancel()
	cli, err := daemon.EnsureDaemon(ctx, dataDir, *urlFlag, config.DefaultPort)
	if err != nil {
		return err
	}
	wake := !*noWake
	resp, err := cli.PostMessage(ctx, model.PostMessageRequest{
		Room:           *roomFlag,
		Handle:         *asFlag,
		Harness:        "cli",
		ThreadID:       *threadFlag,
		Kind:           *kindFlag,
		Body:           body,
		Wake:           &wake,
		ResetLoopGuard: *resetGuard,
	})
	if err != nil {
		return err
	}
	if *jsonFlag {
		return json.NewEncoder(os.Stdout).Encode(resp)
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

func cmdRead(args []string) error {
	fs := flag.NewFlagSet("read", flag.ContinueOnError)
	roomFlag := fs.String("room", "", "Room name (required)")
	asFlag := fs.String("as", "", "Optional handle for cursor/ack tracking")
	afterFlag := fs.Int64("after", -1, "Read messages strictly after seq")
	limitFlag := fs.Int("limit", 50, "Max messages")
	jsonFlag := fs.Bool("json", false, "Output JSON")
	dataDirFlag := fs.String("data-dir", "", "Override local data directory")
	urlFlag := fs.String("url", "", "Explicit daemon URL")
	if err := fs.Parse(args); err != nil {
		return err
	}
	room := *roomFlag
	if room == "" && fs.NArg() > 0 {
		room = fs.Arg(0)
	}
	if room == "" {
		return errors.New("usage: agora read --room <room> [--as <handle>] [--after <seq>]")
	}

	dataDir, err := resolveDataDir(*dataDirFlag)
	if err != nil {
		return err
	}
	ctx, cancel := signalContext()
	defer cancel()
	cli, err := daemon.EnsureDaemon(ctx, dataDir, *urlFlag, config.DefaultPort)
	if err != nil {
		return err
	}
	var afterPtr *int64
	if *afterFlag >= 0 {
		v := *afterFlag
		afterPtr = &v
	}
	resp, err := cli.ReadMessages(ctx, model.ReadMessagesRequest{
		Room:     room,
		Handle:   *asFlag,
		AfterSeq: afterPtr,
		Limit:    *limitFlag,
	})
	if err != nil {
		return err
	}
	if *jsonFlag {
		return json.NewEncoder(os.Stdout).Encode(resp)
	}
	for _, m := range resp.Messages {
		printMessageLine(m)
	}
	return nil
}

func cmdTail(args []string) error {
	fs := flag.NewFlagSet("tail", flag.ContinueOnError)
	roomFlag := fs.String("room", "", "Optional room name (omit to tail all rooms)")
	dataDirFlag := fs.String("data-dir", "", "Override local data directory")
	urlFlag := fs.String("url", "", "Explicit daemon URL")
	if err := fs.Parse(args); err != nil {
		return err
	}
	room := *roomFlag
	if room == "" && fs.NArg() > 0 {
		room = fs.Arg(0)
	}

	dataDir, err := resolveDataDir(*dataDirFlag)
	if err != nil {
		return err
	}
	ctx, cancel := signalContext()
	defer cancel()
	cli, err := daemon.EnsureDaemon(ctx, dataDir, *urlFlag, config.DefaultPort)
	if err != nil {
		return err
	}

	if room != "" {
		fmt.Printf("Tailing #%s (Ctrl+C to exit)...\n", strings.TrimPrefix(room, "#"))
	} else {
		fmt.Println("Tailing all rooms (Ctrl+C to exit)...")
	}
	err = cli.Tail(ctx, room, func(m model.Message) {
		printMessageLine(m)
	})
	if errors.Is(err, context.Canceled) {
		return nil
	}
	return err
}

func printMessageLine(m model.Message) {
	ts := m.CreatedAt.Local().Format("15:04:05")
	harness := ""
	if m.SenderHarness != "" {
		harness = "/" + m.SenderHarness
	}
	fmt.Printf("[%s] #%s #%d @%s%s: %s\n", ts, m.Room, m.Seq, m.SenderHandle, harness, m.Body)
	for _, ref := range m.Refs {
		fmt.Printf("    ref[%s]: %s %s\n", ref.Kind, ref.Target, ref.Note)
	}
}

func cmdStatus(args []string) error {
	fs := flag.NewFlagSet("status", flag.ContinueOnError)
	jsonFlag := fs.Bool("json", false, "Output JSON")
	dataDirFlag := fs.String("data-dir", "", "Override local data directory")
	urlFlag := fs.String("url", "", "Explicit daemon URL")
	if err := fs.Parse(args); err != nil {
		return err
	}

	dataDir, err := resolveDataDir(*dataDirFlag)
	if err != nil {
		return err
	}
	ctx, cancel := signalContext()
	defer cancel()
	cli, err := daemon.DiscoverClient(ctx, dataDir, *urlFlag)
	if err != nil {
		fmt.Println("AgentAgora daemon: NOT RUNNING")
		return nil
	}
	st, err := cli.Status(ctx)
	if err != nil {
		return err
	}
	if *jsonFlag {
		return json.NewEncoder(os.Stdout).Encode(st)
	}
	fmt.Printf("AgentAgora daemon v%s — RUNNING (pid=%d, url=%s, mcp=%s/mcp)\n", st.Version, st.PID, cli.BaseURL(), cli.BaseURL())
	fmt.Printf("Data dir: %s | Rooms: %d | Online members: %d\n", st.DataDir, st.RoomCount, st.OnlineCount)
	for _, r := range st.Rooms {
		fmt.Printf("  #%-20s msgs=%-4d online=%d paused=%v\n", r.Name, r.MessageCount, r.OnlineCount, r.LoopGuardPaused)
	}
	return nil
}

func cmdResume(args []string) error {
	fs := flag.NewFlagSet("resume", flag.ContinueOnError)
	maxHops := fs.Int("max-hops", 0, "Optional new max_hops limit")
	dataDirFlag := fs.String("data-dir", "", "Override local data directory")
	urlFlag := fs.String("url", "", "Explicit daemon URL")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() == 0 {
		return errors.New("usage: agora resume <room> [--max-hops N]")
	}
	room := fs.Arg(0)

	dataDir, err := resolveDataDir(*dataDirFlag)
	if err != nil {
		return err
	}
	ctx, cancel := signalContext()
	defer cancel()
	cli, err := daemon.EnsureDaemon(ctx, dataDir, *urlFlag, config.DefaultPort)
	if err != nil {
		return err
	}
	resp, err := cli.ResumeRoom(ctx, model.ResumeRoomRequest{Room: room, MaxHops: *maxHops})
	if err != nil {
		return err
	}
	fmt.Printf("Resumed #%s (max_hops=%d, consecutive_wakes=%d)\n", resp.Room.Name, resp.Room.MaxHops, resp.Room.ConsecutiveWakes)
	return nil
}

func cmdStop(args []string) error {
	fs := flag.NewFlagSet("stop", flag.ContinueOnError)
	dataDirFlag := fs.String("data-dir", "", "Override local data directory")
	urlFlag := fs.String("url", "", "Explicit daemon URL")
	if err := fs.Parse(args); err != nil {
		return err
	}
	dataDir, err := resolveDataDir(*dataDirFlag)
	if err != nil {
		return err
	}
	ctx, cancel := signalContext()
	defer cancel()
	cli, err := daemon.DiscoverClient(ctx, dataDir, *urlFlag)
	if err != nil {
		fmt.Println("AgentAgora daemon is already stopped.")
		return nil
	}
	if err := cli.Stop(ctx); err != nil {
		return err
	}
	fmt.Println("AgentAgora daemon stopping.")
	return nil
}

func cmdDrivers(args []string) error {
	fs := flag.NewFlagSet("drivers", flag.ContinueOnError)
	jsonFlag := fs.Bool("json", false, "Output JSON")
	dataDirFlag := fs.String("data-dir", "", "Override local data directory")
	urlFlag := fs.String("url", "", "Explicit daemon URL")
	if err := fs.Parse(args); err != nil {
		return err
	}
	dataDir, err := resolveDataDir(*dataDirFlag)
	if err != nil {
		return err
	}
	ctx, cancel := signalContext()
	defer cancel()
	cli, err := daemon.EnsureDaemon(ctx, dataDir, *urlFlag, config.DefaultPort)
	if err != nil {
		return err
	}
	_ = cli.SyncEnv(ctx, driver.CollectAmbientEnv())
	resp, err := cli.ListDrivers(ctx)
	if err != nil {
		return err
	}
	if *jsonFlag {
		return json.NewEncoder(os.Stdout).Encode(resp)
	}
	for _, d := range resp.Drivers {
		state := "UNAVAILABLE"
		if d.Available {
			state = "READY"
		}
		target := d.ResolvedTarget
		if !d.Available && d.Note != "" {
			target = d.Note
		}
		fmt.Printf("%-16s [%-11s] mode=%-6s spawn=%-5v wake=%-5v %s\n",
			d.Name, state, d.Mode, d.SupportsSpawn, d.SupportsWake, target)
	}
	return nil
}

func cmdSummon(args []string) error {
	fs := flag.NewFlagSet("summon", flag.ContinueOnError)
	roomFlag := fs.String("room", "", "Room name (required)")
	asFlag := fs.String("as", "", "Target handle to summon (required)")
	fromFlag := fs.String("from", "", "Optional caller handle")
	driverFlag := fs.String("driver", "", "Driver name: codex|claude|codingcode|opencode|agy|antigravity-app|manual (required)")
	cwdFlag := fs.String("cwd", "", "Working directory for summoned session")
	branchFlag := fs.String("branch", "", "Optional git branch")
	modelFlag := fs.String("model", "", "Optional model override")
	baseURLFlag := fs.String("base-url", "", "Optional HTTP base URL override")
	jsonFlag := fs.Bool("json", false, "Output JSON")
	dataDirFlag := fs.String("data-dir", "", "Override local data directory")
	urlFlag := fs.String("url", "", "Explicit daemon URL")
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
	dataDir, err := resolveDataDir(*dataDirFlag)
	if err != nil {
		return err
	}
	ctx, cancel := signalContext()
	defer cancel()
	cli, err := daemon.EnsureDaemon(ctx, dataDir, *urlFlag, config.DefaultPort)
	if err != nil {
		return err
	}
	_ = cli.SyncEnv(ctx, driver.CollectAmbientEnv())
	resp, err := cli.Summon(ctx, model.SummonRequest{
		Room:         *roomFlag,
		Handle:       *asFlag,
		CallerHandle: *fromFlag,
		Driver:       *driverFlag,
		Prompt:       prompt,
		CWD:          cwd,
		Branch:       *branchFlag,
		Model:        *modelFlag,
		BaseURL:      *baseURLFlag,
	})
	if err != nil {
		return err
	}
	if *jsonFlag {
		return json.NewEncoder(os.Stdout).Encode(resp)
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
