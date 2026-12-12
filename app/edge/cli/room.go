// 本文件实现面向房间协作、消息流与会话召入的 CLI 子命令族（listen、summon、rooms、who、detail、post、read、tail、close 与 resume）。
package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/phantom5099/AgentAgora/app/domain/room"
)

// cmdListen 实现 `agora listen` 子命令，通过长轮询实现零 Token 占用的 L2 后台唤醒监听。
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

// printListenBatch 将 `agora listen` 收到的唤醒消息批次格式化输出，并对超长正文按 UTF-8 边界截断提示。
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

// truncateUTF8Prefix 按最大字节数截取字符串前缀，并向前对齐至合法 UTF-8 字符边界避免截断乱码。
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

// cmdRooms 实现 `agora rooms` / `agora list` 子命令，列出满足筛选条件的房间摘要。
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

// cmdWho 实现 `agora who` 子命令，展示目标房间的成员在线态、唤醒策略与外部会话绑定详情。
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

// cmdDetail 实现 `agora detail` 子命令，输出房间的完整状态、固定分页黑板索引及近期消息列表。
func cmdDetail(ctx context.Context, args []string, hooks Hooks) error {
	fs := flag.NewFlagSet("detail", flag.ContinueOnError)
	roomFlag := fs.String("room", "", "Room name")
	limitFlag := fs.Int("limit", 50, "Recent message limit")
	statePageFlag := fs.Int("state-page", 1, "Blackboard index page (page 1: 16 most recent, page 2+: 32/page)")
	cm := bindCommon(fs, true)
	if err := fs.Parse(args); err != nil {
		return err
	}
	rn := *roomFlag
	if rn == "" && fs.NArg() > 0 {
		rn = fs.Arg(0)
	}
	if rn == "" {
		return errors.New("usage: agora detail [--limit N] [--state-page N] [--json] <room>")
	}

	d, _, err := cm.connect(ctx, hooks)
	if err != nil {
		return err
	}
	statePage := *statePageFlag
	resp, err := d.Detail(ctx, room.DetailRequest{
		Room:         rn,
		HistoryLimit: *limitFlag,
		StatePage:    &statePage,
	})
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
	curPage := max(resp.StatePage, 1)
	totalPages := max(resp.StateTotalPages, 1)
	fmt.Printf("Members (%d) | State keys (%d, page %d/%d) | Recent messages (%d)\n",
		len(resp.Members), resp.StateTotal, curPage, totalPages, len(resp.RecentMessages))
	for _, st := range resp.State {
		if st.Summary != "" {
			fmt.Printf("  [state] %s (v%d, seq=%d, %d lines, %dB) — %s\n", st.Key, st.Version, st.UpdatedSeq, st.Lines, st.SizeBytes, st.Summary)
		} else {
			fmt.Printf("  [state] %s (v%d, seq=%d, %d lines, %dB)\n", st.Key, st.Version, st.UpdatedSeq, st.Lines, st.SizeBytes)
		}
	}
	if resp.StateOlderCount > 0 {
		nextPage := curPage + 1
		if nextPage >= totalPages {
			fmt.Printf("  ... and %d older state key(s) (next: --state-page %d, 32/page)\n", resp.StateOlderCount, nextPage)
		} else {
			fmt.Printf("  ... and %d older state key(s) (pages %d-%d, 32/page; use --state-page N)\n", resp.StateOlderCount, nextPage, totalPages)
		}
	}
	for _, m := range resp.RecentMessages {
		printMessageLine(m)
	}
	return nil
}

// cmdPost 实现 `agora post` 子命令，向指定房间发送消息并打印投递回执与循环熔断告警。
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

// cmdRead 实现 `agora read` 子命令，按指定游标与上限拉取并展示房间历史消息。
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

// cmdTail 实现 `agora tail` 子命令，经 SSE 实时订阅并流式打印单房间或全房间消息。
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

// printMessageLine 以单行时间轴格式向标准输出打印单条房间消息及其引用指针列表。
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

// cmdClose 实现 `agora close` 子命令，支持软关闭指定房间或通过 --all-inactive 批量归档闲置房间。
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

	closed := make([]string, 0, len(targets))
	seen := make(map[string]struct{}, len(targets))
	if *allInactive {
		resp, err := d.CloseInactive(ctx)
		if err != nil {
			return err
		}
		for _, rn := range resp.Closed {
			seen[rn] = struct{}{}
			closed = append(closed, rn)
		}
	}

	for _, rn := range targets {
		resp, err := d.Close(ctx, room.CloseRequest{Room: rn})
		if err != nil {
			return err
		}
		if _, dup := seen[resp.Room.Name]; !dup {
			seen[resp.Room.Name] = struct{}{}
			closed = append(closed, resp.Room.Name)
		}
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

// cmdResume 实现 `agora resume` 子命令，解除房间循环熔断暂停状态并可选调整最大跳数。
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

// cmdSummon 实现 `agora summon` 子命令，调用守护进程将外部 Harness 新会话召入房间。
func cmdSummon(ctx context.Context, args []string, hooks Hooks) error {
	fs := flag.NewFlagSet("summon", flag.ContinueOnError)
	roomFlag := fs.String("room", "", "Room name (required)")
	asFlag := fs.String("as", "", "Target handle to summon (required)")
	fromFlag := fs.String("from", "", "Optional caller handle")
	driverFlag := fs.String("driver", "", "Driver name or alias: codex|claude|gemini|antigravity-app|opencode|agy|manual (required)")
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
	resp, err := d.Summon(ctx, room.SummonRequest{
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
