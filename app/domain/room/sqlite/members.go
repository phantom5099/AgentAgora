package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/phantom5099/AgentAgora/app/domain/room"
)

func scanMember(sc rowScanner) (room.Member, error) {
	var m room.Member
	var metaJSON, lastSeenAt, leaseExp, leftAt string
	if err := sc.Scan(
		&m.Room, &m.Handle, &m.SessionID, &m.Harness, &m.Driver, &m.ExternalSessionID, &m.WakePolicy, &metaJSON,
		&m.CWD, &m.Summary,
		&m.ReadSeq, &m.LastDeliveredSeq, &m.LastPostedSeq,
		&lastSeenAt, &leaseExp, &leftAt, &m.LeaveReason,
	); err != nil {
		return room.Member{}, err
	}
	if metaJSON != "" && metaJSON != "{}" {
		if err := json.Unmarshal([]byte(metaJSON), &m.DriverMeta); err != nil {
			return room.Member{}, fmt.Errorf("decode driver_meta_json for @%s in #%s: %w", m.Handle, m.Room, err)
		}
	}
	m.LastSeenAt = parseTime(lastSeenAt)
	m.LeaseExpiresAt = parseTimePtr(leaseExp)
	m.LeftAt = parseTimePtr(leftAt)
	return m, nil
}

func mergeMeta(base, extra map[string]string) (string, error) {
	merged := make(map[string]string)
	maps.Copy(merged, base)
	for k, v := range extra {
		if v != "" {
			merged[k] = v
		}
	}
	raw, err := json.Marshal(merged)
	if err != nil {
		return "", fmt.Errorf("encode driver_meta_json: %w", err)
	}
	return string(raw), nil
}

func pickNonEmpty(val, fallback string) string {
	if val != "" {
		return val
	}
	return fallback
}

func resolveWakePolicy(override *room.WakePolicy, existing string) string {
	if override != nil {
		return override.String()
	}
	if existing == room.WakePolicyAuto.String() {
		return room.WakePolicyAuto.String()
	}
	return room.WakePolicyManual.String()
}

// JoinMember enters or refreshes a real participant's lease in a room, reopening the room if closed.
func (s *Store) JoinMember(ctx context.Context, in room.JoinInput, isWaiting func(rn room.RoomName, h room.Handle) bool) (room.Room, room.Member, error) {
	rn := in.Room
	h := in.Handle
	roomStr := rn.String()
	handleStr := h.String()

	rm, err := s.EnsureRoom(ctx, rn, in.Topic, in.MaxHops, true)
	if err != nil {
		return room.Room{}, room.Member{}, err
	}
	if in.MaxHops > 0 && in.MaxHops != rm.MaxHops {
		if _, err := s.db.ExecContext(ctx, `UPDATE rooms SET max_hops = ?, updated_at = ? WHERE name = ?`,
			in.MaxHops, fmtTime(time.Now().UTC()), roomStr); err != nil {
			return room.Room{}, room.Member{}, err
		}
		rm.MaxHops = in.MaxHops
	}

	now := time.Now().UTC()
	leaseExp := now.Add(room.DefaultLease)

	existing, err := s.GetMember(ctx, rn, h)
	if err != nil && !errors.Is(err, room.ErrMemberNotFound) {
		return room.Room{}, room.Member{}, err
	}

	if err == nil {
		stillLive := (existing.LeaseExpiresAt != nil && existing.LeaseExpiresAt.After(now)) || (isWaiting != nil && isWaiting(rn, h))
		if stillLive && !in.Force && in.SessionID != "" && existing.SessionID != "" && existing.SessionID != in.SessionID {
			return room.Room{}, room.Member{}, fmt.Errorf("%w: handle %q is already active in room %q (harness=%q, cwd=%q); pick another handle or pass force=true",
				room.ErrHandleInUse, handleStr, roomStr, existing.Harness, existing.CWD)
		}

		drv := pickNonEmpty(in.Driver, existing.Driver)
		extSID := pickNonEmpty(in.ExternalSessionID, existing.ExternalSessionID)
		wakePol := resolveWakePolicy(in.WakePolicy, existing.WakePolicy)
		metaJSON, merr := mergeMeta(existing.DriverMeta, in.DriverMeta)
		if merr != nil {
			return room.Room{}, room.Member{}, merr
		}

		_, err = s.db.ExecContext(ctx, `
			UPDATE members
			SET session_id = ?, harness = ?, driver = ?, external_session_id = ?, wake_policy = ?, driver_meta_json = ?,
				cwd = ?, summary = ?,
				last_seen_at = ?, lease_expires_at = ?, left_at = '', leave_reason = ''
			WHERE room = ? AND handle = ?
		`, pickNonEmpty(in.SessionID, existing.SessionID), pickNonEmpty(in.Harness, existing.Harness),
			drv, extSID, wakePol, metaJSON,
			pickNonEmpty(in.CWD, existing.CWD), pickNonEmpty(in.Summary, existing.Summary),
			fmtTime(now), fmtTime(leaseExp), roomStr, handleStr)
		if err != nil {
			return room.Room{}, room.Member{}, err
		}
	} else {
		wakePol := resolveWakePolicy(in.WakePolicy, "")
		metaJSON, merr := mergeMeta(nil, in.DriverMeta)
		if merr != nil {
			return room.Room{}, room.Member{}, merr
		}

		_, err = s.db.ExecContext(ctx, `
			INSERT INTO members (
				room, handle, session_id, harness, driver, external_session_id, wake_policy, driver_meta_json,
				cwd, summary,
				read_seq, last_delivered_seq, last_posted_seq,
				last_seen_at, lease_expires_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 0, 0, ?, ?)
		`, roomStr, handleStr, in.SessionID, in.Harness, in.Driver, in.ExternalSessionID, wakePol, metaJSON,
			in.CWD, in.Summary,
			rm.Seq, fmtTime(now), fmtTime(leaseExp))
		if err != nil {
			return room.Room{}, room.Member{}, err
		}
	}

	if _, err := s.db.ExecContext(ctx, `UPDATE rooms SET updated_at = ? WHERE name = ?`, fmtTime(now), roomStr); err != nil {
		return room.Room{}, room.Member{}, err
	}
	member, err := s.GetMember(ctx, rn, h)
	return rm, member, err
}

func (s *Store) GetMember(ctx context.Context, rn room.RoomName, h room.Handle) (room.Member, error) {
	row := s.db.QueryRowContext(ctx, `
		SELECT room, handle, session_id, harness, driver, external_session_id, wake_policy, driver_meta_json,
			cwd, summary,
			read_seq, last_delivered_seq, last_posted_seq,
			last_seen_at, lease_expires_at, left_at, leave_reason
		FROM members WHERE room = ? AND handle = ?
	`, rn.String(), h.String())
	m, err := scanMember(row)
	if errors.Is(err, sql.ErrNoRows) {
		return room.Member{}, room.ErrMemberNotFound
	}
	return m, err
}

func (s *Store) ListMembers(ctx context.Context, rn room.RoomName) ([]room.Member, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT room, handle, session_id, harness, driver, external_session_id, wake_policy, driver_meta_json,
			cwd, summary,
			read_seq, last_delivered_seq, last_posted_seq,
			last_seen_at, lease_expires_at, left_at, leave_reason
		FROM members WHERE room = ? ORDER BY handle ASC
	`, rn.String())
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var out []room.Member
	for rows.Next() {
		m, err := scanMember(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

func (s *Store) TouchMember(ctx context.Context, rn room.RoomName, h room.Handle) error {
	now := time.Now().UTC()
	_, err := s.db.ExecContext(ctx, `
		UPDATE members SET last_seen_at = ?, lease_expires_at = ?, left_at = '', leave_reason = ''
		WHERE room = ? AND handle = ?
	`, fmtTime(now), fmtTime(now.Add(room.DefaultLease)), rn.String(), h.String())
	return err
}

func (s *Store) LeaveMember(ctx context.Context, rn room.RoomName, h room.Handle) error {
	roomStr := rn.String()
	handleStr := h.String()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	var harness, leaseExp string
	err = tx.QueryRowContext(ctx, `
		SELECT harness, lease_expires_at FROM members WHERE room = ? AND handle = ?
	`, roomStr, handleStr).Scan(&harness, &leaseExp)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}

	if leaseExp == "" {
		return nil
	}

	var roomSeq int64
	if err := tx.QueryRowContext(ctx, `SELECT seq FROM rooms WHERE name = ?`, roomStr).Scan(&roomSeq); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}

	nowStr := fmtTime(time.Now().UTC())
	if _, err := tx.ExecContext(ctx, `
		UPDATE members SET lease_expires_at = '', last_seen_at = ?, left_at = ?, leave_reason = 'left'
		WHERE room = ? AND handle = ?
	`, nowStr, nowStr, roomStr, handleStr); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO member_events (room, handle, harness, kind, after_seq, created_at)
		VALUES (?, ?, ?, 'left', ?, ?)
	`, roomStr, handleStr, harness, roomSeq, nowStr); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Store) DisconnectSession(ctx context.Context, sessionID string) ([]room.RoomName, error) {
	if strings.TrimSpace(sessionID) == "" {
		return nil, nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	type discTarget struct {
		room     string
		handle   string
		harness  string
		leaseExp string
		roomSeq  int64
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT m.room, m.handle, m.harness, m.lease_expires_at, r.seq
		FROM members m
		JOIN rooms r ON r.name = m.room
		WHERE m.session_id = ? AND m.lease_expires_at != ''
		ORDER BY m.room ASC, m.handle ASC
	`, sessionID)
	if err != nil {
		return nil, err
	}
	var targets []discTarget
	for rows.Next() {
		var t discTarget
		if err := rows.Scan(&t.room, &t.handle, &t.harness, &t.leaseExp, &t.roomSeq); err != nil {
			_ = rows.Close()
			return nil, err
		}
		targets = append(targets, t)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if len(targets) == 0 {
		return nil, nil
	}

	now := time.Now().UTC()
	nowStr := fmtTime(now)
	seenRooms := make(map[string]struct{}, len(targets))
	var rooms []room.RoomName
	for _, t := range targets {
		if _, ok := seenRooms[t.room]; !ok {
			seenRooms[t.room] = struct{}{}
			if parsed, perr := room.ParseRoomName(t.room); perr == nil {
				rooms = append(rooms, parsed)
			}
		}
		exp := parseTime(t.leaseExp)
		if !exp.IsZero() && !exp.After(now) {
			if _, err := tx.ExecContext(ctx, `
				UPDATE members SET lease_expires_at = '', left_at = ?, leave_reason = 'expired'
				WHERE room = ? AND handle = ?
			`, t.leaseExp, t.room, t.handle); err != nil {
				return nil, err
			}
			continue
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE members SET lease_expires_at = '', last_seen_at = ?, left_at = ?, leave_reason = 'disconnected'
			WHERE room = ? AND handle = ?
		`, nowStr, nowStr, t.room, t.handle); err != nil {
			return nil, err
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO member_events (room, handle, harness, kind, after_seq, created_at)
			VALUES (?, ?, ?, 'disconnected', ?, ?)
		`, t.room, t.handle, t.harness, t.roomSeq, nowStr); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return rooms, nil
}

func (s *Store) ListMemberEvents(ctx context.Context, rn room.RoomName, minSeq, maxSeq int64, limit int) ([]room.MemberEvent, error) {
	if limit <= 0 {
		limit = 200
	} else if limit > 500 {
		limit = 500
	}
	query := `SELECT id, room, handle, harness, kind, after_seq, created_at FROM member_events WHERE room = ?`
	args := []any{rn.String()}
	if minSeq > 0 {
		query += ` AND after_seq >= ?`
		args = append(args, minSeq)
	}
	if maxSeq > 0 {
		query += ` AND after_seq < ?`
		args = append(args, maxSeq)
	}
	query += ` ORDER BY id DESC LIMIT ?`
	args = append(args, limit)

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var events []room.MemberEvent
	for rows.Next() {
		var ev room.MemberEvent
		var createdAt string
		if err := rows.Scan(&ev.ID, &ev.Room, &ev.Handle, &ev.Harness, &ev.Kind, &ev.AfterSeq, &createdAt); err != nil {
			return nil, err
		}
		ev.CreatedAt = parseTime(createdAt)
		events = append(events, ev)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	slices.Reverse(events)
	return events, nil
}

func (s *Store) SetMemberDriverBinding(ctx context.Context, rn room.RoomName, h room.Handle, drv, extSessionID string, wakePolicy *room.WakePolicy, meta map[string]string) error {
	existing, err := s.GetMember(ctx, rn, h)
	if err != nil {
		return err
	}
	drv = pickNonEmpty(drv, existing.Driver)
	extSessionID = pickNonEmpty(extSessionID, existing.ExternalSessionID)
	wp := resolveWakePolicy(wakePolicy, existing.WakePolicy)
	metaJSON, err := mergeMeta(existing.DriverMeta, meta)
	if err != nil {
		return err
	}

	_, err = s.db.ExecContext(ctx, `
		UPDATE members SET driver = ?, external_session_id = ?, wake_policy = ?, driver_meta_json = ?
		WHERE room = ? AND handle = ?
	`, drv, extSessionID, wp, metaJSON, rn.String(), h.String())
	return err
}

// StageSummon pre-registers a summoned peer in pending/offline state (no fake active lease)
// and appends the initial handoff message in a single SQLite transaction.
func (s *Store) StageSummon(ctx context.Context, in room.StagedSummonInput) (room.SummonStaging, room.Message, error) {
	rn := in.Room
	h := in.Handle
	roomStr := rn.String()
	handleStr := h.String()

	if _, err := s.EnsureRoom(ctx, rn, "", 0, true); err != nil {
		return room.SummonStaging{}, room.Message{}, err
	}

	var prev *room.Member
	if ex, err := s.GetMember(ctx, rn, h); err == nil {
		cp := ex
		prev = &cp
	} else if !errors.Is(err, room.ErrMemberNotFound) {
		return room.SummonStaging{}, room.Message{}, err
	}

	var prevCaller *room.Member
	if !in.CallerHandle.IsZero() {
		if exCaller, cerr := s.GetMember(ctx, rn, in.CallerHandle); cerr == nil {
			cp := exCaller
			prevCaller = &cp
		} else if !errors.Is(cerr, room.ErrMemberNotFound) {
			return room.SummonStaging{}, room.Message{}, cerr
		}
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return room.SummonStaging{}, room.Message{}, err
	}
	defer func() { _ = tx.Rollback() }()

	var curSeq int64
	if err := tx.QueryRowContext(ctx, `SELECT seq FROM rooms WHERE name = ?`, roomStr).Scan(&curSeq); err != nil {
		return room.SummonStaging{}, room.Message{}, err
	}

	now := time.Now().UTC()
	nowStr := fmtTime(now)
	drv := in.Driver
	wp := in.WakePolicy.String()
	summary := "summoned via " + drv

	if prev == nil {
		// Pending summoned members start with empty lease_expires_at until real MCP room_join.
		metaJSON, merr := mergeMeta(nil, in.DriverMeta)
		if merr != nil {
			return room.SummonStaging{}, room.Message{}, merr
		}
		_, err = tx.ExecContext(ctx, `
			INSERT INTO members (
				room, handle, session_id, harness, driver, external_session_id, wake_policy, driver_meta_json,
				cwd, summary,
				read_seq, last_delivered_seq, last_posted_seq,
				last_seen_at, lease_expires_at
			) VALUES (?, ?, '', ?, ?, ?, ?, ?, ?, ?, ?, 0, 0, ?, '')
		`, roomStr, handleStr, drv, drv, in.ExternalSessionID, wp, metaJSON,
			in.CWD, summary, curSeq, nowStr)
	} else {
		metaJSON, merr := mergeMeta(prev.DriverMeta, in.DriverMeta)
		if merr != nil {
			return room.SummonStaging{}, room.Message{}, merr
		}
		extSID := pickNonEmpty(in.ExternalSessionID, prev.ExternalSessionID)
		_, err = tx.ExecContext(ctx, `
			UPDATE members
			SET session_id = '', harness = ?, driver = ?, external_session_id = ?, wake_policy = ?, driver_meta_json = ?,
				cwd = ?, summary = ?, lease_expires_at = '', left_at = '', leave_reason = ''
			WHERE room = ? AND handle = ?
		`, drv, drv, extSID, wp, metaJSON,
			pickNonEmpty(in.CWD, prev.CWD), summary, roomStr, handleStr)
	}
	if err != nil {
		return room.SummonStaging{}, room.Message{}, err
	}

	caller := in.CallerHandle.String()
	var callerHarness string
	if caller == "" {
		caller = "summon"
		callerHarness = "system"
	} else {
		if err := tx.QueryRowContext(ctx, `SELECT harness FROM members WHERE room = ? AND handle = ?`, roomStr, caller).Scan(&callerHarness); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return room.SummonStaging{}, room.Message{}, err
		}
	}

	nextSeq := curSeq + 1
	mentions := []string{handleStr}
	mentionsJSON, err := json.Marshal(mentions)
	if err != nil {
		return room.SummonStaging{}, room.Message{}, fmt.Errorf("encode mentions_json: %w", err)
	}
	receiptStatus := in.ReceiptStatus
	if receiptStatus == "" {
		receiptStatus = "summoned"
	}
	receipts := []room.DeliveryReceipt{{
		Handle: handleStr,
		Status: receiptStatus,
		Note:   "driver=" + drv,
	}}
	receiptsJSON, err := json.Marshal(receipts)
	if err != nil {
		return room.SummonStaging{}, room.Message{}, fmt.Errorf("encode receipts_json: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE rooms SET seq = ?, updated_at = ? WHERE name = ?
	`, nextSeq, nowStr, roomStr); err != nil {
		return room.SummonStaging{}, room.Message{}, err
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO messages (room, seq, sender_handle, sender_harness, body, mentions_json, refs_json, receipts_json, wake, created_at)
		VALUES (?, ?, ?, ?, ?, ?, '[]', ?, 0, ?)
	`, roomStr, nextSeq, caller, callerHarness, in.HandoffBody, string(mentionsJSON), string(receiptsJSON), nowStr); err != nil {
		return room.SummonStaging{}, room.Message{}, err
	}

	if caller != "summon" {
		if _, err := tx.ExecContext(ctx, `
			UPDATE members
			SET last_posted_seq = ?,
				read_seq = CASE WHEN read_seq < ? THEN ? ELSE read_seq END,
				last_seen_at = ?
			WHERE room = ? AND handle = ?
		`, nextSeq, nextSeq, nextSeq, nowStr, roomStr, caller); err != nil {
			return room.SummonStaging{}, room.Message{}, err
		}
	}

	if err := tx.Commit(); err != nil {
		return room.SummonStaging{}, room.Message{}, err
	}

	msg := room.Message{
		Seq:           nextSeq,
		Room:          roomStr,
		SenderHandle:  caller,
		SenderHarness: callerHarness,
		Body:          in.HandoffBody,
		Mentions:      mentions,
		Refs:          []room.Ref{},
		Receipts:      receipts,
		Wake:          false,
		CreatedAt:     now,
	}
	st := room.NewSummonStaging(rn, h, nextSeq, prev, prevCaller)
	return st, msg, nil
}

// RollbackSummon reverts a staged summon if synchronous startup fails before the peer connects.
func (s *Store) RollbackSummon(ctx context.Context, st room.SummonStaging) error {
	rn := st.Room()
	h := st.Handle()
	roomStr := rn.String()
	handleStr := h.String()
	prev := st.PrevMember()

	cur, err := s.GetMember(ctx, rn, h)
	if err != nil && !errors.Is(err, room.ErrMemberNotFound) {
		return err
	}
	if err == nil {
		var baselinePosted int64
		if prev != nil {
			baselinePosted = prev.LastPostedSeq
		}
		if cur.LeaseExpiresAt != nil || cur.SessionID != "" || cur.LastPostedSeq > baselinePosted {
			// Peer already connected or posted during startup window; preserve live state.
			return nil
		}
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx, `DELETE FROM messages WHERE room = ? AND seq = ?`, roomStr, st.MessageSeq()); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE rooms SET seq = seq - 1 WHERE name = ? AND seq = ?`, roomStr, st.MessageSeq()); err != nil {
		return err
	}

	if pc := st.PrevCaller(); pc != nil {
		if _, err := tx.ExecContext(ctx, `
			UPDATE members
			SET last_posted_seq = ?, read_seq = ?
			WHERE room = ? AND handle = ? AND last_posted_seq = ?
		`, pc.LastPostedSeq, pc.ReadSeq, roomStr, pc.Handle, st.MessageSeq()); err != nil {
			return err
		}
	}

	if st.CreatedMember() {
		if _, err := tx.ExecContext(ctx, `DELETE FROM members WHERE room = ? AND handle = ? AND session_id = ''`, roomStr, handleStr); err != nil {
			return err
		}
	} else {
		metaJSON, merr := mergeMeta(prev.DriverMeta, nil)
		if merr != nil {
			return merr
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE members
			SET session_id = ?, harness = ?, driver = ?, external_session_id = ?, wake_policy = ?, driver_meta_json = ?,
				cwd = ?, summary = ?, lease_expires_at = ?, left_at = ?, leave_reason = ?
			WHERE room = ? AND handle = ?
		`, prev.SessionID, prev.Harness, prev.Driver, prev.ExternalSessionID, prev.WakePolicy, metaJSON,
			prev.CWD, prev.Summary, fmtTimePtr(prev.LeaseExpiresAt), fmtTimePtr(prev.LeftAt), prev.LeaveReason, roomStr, handleStr); err != nil {
			return err
		}
	}
	return tx.Commit()
}
