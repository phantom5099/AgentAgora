package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"strings"
	"time"

	"github.com/phantom5099/AgentAgora/app/domain/room"
)

func scanMember(sc rowScanner) (room.Member, error) {
	var m room.Member
	var metaJSON, joinedAt, lastSeenAt, leaseExp string
	var offline int
	if err := sc.Scan(
		&m.Room, &m.Handle, &m.SessionID, &m.Harness, &m.Driver, &m.ExternalSessionID, &m.WakePolicy, &metaJSON,
		&m.CWD, &m.Branch, &m.Summary,
		&m.ReadSeq, &m.AckedSeq, &m.LastDeliveredSeq, &m.LastPostedSeq,
		&joinedAt, &lastSeenAt, &leaseExp, &offline,
	); err != nil {
		return room.Member{}, err
	}
	if metaJSON != "" && metaJSON != "{}" {
		_ = json.Unmarshal([]byte(metaJSON), &m.DriverMeta)
	}
	m.JoinedAt = parseTime(joinedAt)
	m.LastSeenAt = parseTime(lastSeenAt)
	m.LeaseExpiresAt = parseTime(leaseExp)
	m.Offline = offline != 0
	return m, nil
}

func mergeMeta(base, extra map[string]string) string {
	merged := make(map[string]string)
	maps.Copy(merged, base)
	for k, v := range extra {
		if v != "" {
			merged[k] = v
		}
	}
	raw, _ := json.Marshal(merged)
	return string(raw)
}

func pickNonEmpty(val, fallback string) string {
	if val != "" {
		return val
	}
	return fallback
}

// JoinMember enters or refreshes a real participant's lease in a room, reopening the room if closed.
func (s *Store) JoinMember(ctx context.Context, req room.JoinRequest, isWaiting func(room, handle string) bool) (room.Room, room.Member, error) {
	rn, err := room.NormalizeRoom(req.Room)
	if err != nil {
		return room.Room{}, room.Member{}, err
	}
	h, err := room.NormalizeHandle(req.Handle)
	if err != nil {
		return room.Room{}, room.Member{}, err
	}

	rm, err := s.EnsureRoom(ctx, rn, req.Topic, req.MaxHops, true)
	if err != nil {
		return room.Room{}, room.Member{}, err
	}
	if req.MaxHops > 0 && req.MaxHops != rm.MaxHops {
		_, _ = s.db.ExecContext(ctx, `UPDATE rooms SET max_hops = ?, updated_at = ? WHERE name = ?`,
			req.MaxHops, fmtTime(time.Now().UTC()), rn)
		rm.MaxHops = req.MaxHops
	}

	now := time.Now().UTC()
	leaseExp := now.Add(room.DefaultLease)

	existing, err := s.GetMember(ctx, rn, h)
	if err != nil && !errors.Is(err, room.ErrMemberNotFound) {
		return room.Room{}, room.Member{}, err
	}

	if err == nil {
		stillLive := !existing.Offline && ((!existing.LeaseExpiresAt.IsZero() && existing.LeaseExpiresAt.After(now)) || (isWaiting != nil && isWaiting(rn, h)))
		if stillLive && !req.Force && req.SessionID != "" && existing.SessionID != "" && existing.SessionID != req.SessionID {
			return room.Room{}, room.Member{}, fmt.Errorf("%w: handle %q is already active in room %q (harness=%q, cwd=%q); pick another handle or pass force=true",
				room.ErrHandleInUse, h, rn, existing.Harness, existing.CWD)
		}

		drv := pickNonEmpty(strings.ToLower(strings.TrimSpace(req.Driver)), existing.Driver)
		extSID := pickNonEmpty(strings.TrimSpace(req.ExternalSessionID), existing.ExternalSessionID)
		wakePol := room.NormalizeWakePolicy(req.WakePolicy, existing.WakePolicy)
		metaJSON := mergeMeta(existing.DriverMeta, req.DriverMeta)

		_, err = s.db.ExecContext(ctx, `
			UPDATE members
			SET session_id = ?, harness = ?, driver = ?, external_session_id = ?, wake_policy = ?, driver_meta_json = ?,
				cwd = ?, branch = ?, summary = ?,
				last_seen_at = ?, lease_expires_at = ?, offline = 0
			WHERE room = ? AND handle = ?
		`, pickNonEmpty(req.SessionID, existing.SessionID), pickNonEmpty(req.Harness, existing.Harness),
			drv, extSID, wakePol, metaJSON,
			pickNonEmpty(req.CWD, existing.CWD), pickNonEmpty(req.Branch, existing.Branch), pickNonEmpty(req.Summary, existing.Summary),
			fmtTime(now), fmtTime(leaseExp), rn, h)
		if err != nil {
			return room.Room{}, room.Member{}, err
		}
	} else {
		drv := strings.ToLower(strings.TrimSpace(req.Driver))
		extSID := strings.TrimSpace(req.ExternalSessionID)
		wakePol := room.NormalizeWakePolicy(req.WakePolicy, "manual")
		metaJSON := mergeMeta(nil, req.DriverMeta)

		_, err = s.db.ExecContext(ctx, `
			INSERT INTO members (
				room, handle, session_id, harness, driver, external_session_id, wake_policy, driver_meta_json,
				cwd, branch, summary,
				read_seq, acked_seq, last_delivered_seq, last_posted_seq,
				joined_at, last_seen_at, lease_expires_at, offline
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 0, 0, ?, ?, ?, 0)
		`, rn, h, req.SessionID, req.Harness, drv, extSID, wakePol, metaJSON,
			req.CWD, req.Branch, req.Summary,
			rm.Seq, rm.Seq, fmtTime(now), fmtTime(now), fmtTime(leaseExp))
		if err != nil {
			return room.Room{}, room.Member{}, err
		}
	}

	_, _ = s.db.ExecContext(ctx, `UPDATE rooms SET updated_at = ? WHERE name = ?`, fmtTime(now), rn)
	member, err := s.GetMember(ctx, rn, h)
	return rm, member, err
}

func (s *Store) GetMember(ctx context.Context, roomName, handle string) (room.Member, error) {
	row := s.db.QueryRowContext(ctx, `
		SELECT room, handle, session_id, harness, driver, external_session_id, wake_policy, driver_meta_json,
			cwd, branch, summary,
			read_seq, acked_seq, last_delivered_seq, last_posted_seq,
			joined_at, last_seen_at, lease_expires_at, offline
		FROM members WHERE room = ? AND handle = ?
	`, roomName, handle)
	m, err := scanMember(row)
	if errors.Is(err, sql.ErrNoRows) {
		return room.Member{}, room.ErrMemberNotFound
	}
	return m, err
}

func (s *Store) ListMembers(ctx context.Context, roomName string) ([]room.Member, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT room, handle, session_id, harness, driver, external_session_id, wake_policy, driver_meta_json,
			cwd, branch, summary,
			read_seq, acked_seq, last_delivered_seq, last_posted_seq,
			joined_at, last_seen_at, lease_expires_at, offline
		FROM members WHERE room = ? ORDER BY handle ASC
	`, roomName)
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

func (s *Store) TouchMember(ctx context.Context, roomName, handle string) error {
	now := time.Now().UTC()
	_, err := s.db.ExecContext(ctx, `
		UPDATE members SET last_seen_at = ?, lease_expires_at = ?, offline = 0
		WHERE room = ? AND handle = ?
	`, fmtTime(now), fmtTime(now.Add(room.DefaultLease)), roomName, handle)
	return err
}

func (s *Store) LeaveMember(ctx context.Context, roomName, handle string) (int, error) {
	now := fmtTime(time.Now().UTC())
	if _, err := s.db.ExecContext(ctx, `
		UPDATE members SET offline = 1, lease_expires_at = '', last_seen_at = ? WHERE room = ? AND handle = ?
	`, now, roomName, handle); err != nil {
		return 0, err
	}
	res, err := s.db.ExecContext(ctx, `DELETE FROM file_claims WHERE room = ? AND handle = ?`, roomName, handle)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return int(n), nil
}

func (s *Store) DisconnectSession(ctx context.Context, sessionID string) error {
	if strings.TrimSpace(sessionID) == "" {
		return nil
	}
	rows, err := s.db.QueryContext(ctx, `SELECT room, handle FROM members WHERE session_id = ? AND offline = 0`, sessionID)
	if err != nil {
		return err
	}
	var pairs []struct{ Room, Handle string }
	for rows.Next() {
		var p struct{ Room, Handle string }
		if err := rows.Scan(&p.Room, &p.Handle); err != nil {
			_ = rows.Close()
			return err
		}
		pairs = append(pairs, p)
	}
	_ = rows.Close()

	now := fmtTime(time.Now().UTC())
	for _, p := range pairs {
		_, _ = s.db.ExecContext(ctx, `UPDATE members SET offline = 1, lease_expires_at = '', last_seen_at = ? WHERE room = ? AND handle = ?`,
			now, p.Room, p.Handle)
		_, _ = s.db.ExecContext(ctx, `DELETE FROM file_claims WHERE room = ? AND handle = ?`, p.Room, p.Handle)
	}
	return nil
}

func (s *Store) SetMemberDriverBinding(ctx context.Context, roomName, handle, drv, extSessionID, wakePolicy string, meta map[string]string) error {
	existing, err := s.GetMember(ctx, roomName, handle)
	if err != nil {
		return err
	}
	drv = pickNonEmpty(strings.ToLower(strings.TrimSpace(drv)), existing.Driver)
	extSessionID = pickNonEmpty(strings.TrimSpace(extSessionID), existing.ExternalSessionID)
	wp := room.NormalizeWakePolicy(wakePolicy, existing.WakePolicy)
	metaJSON := mergeMeta(existing.DriverMeta, meta)

	_, err = s.db.ExecContext(ctx, `
		UPDATE members SET driver = ?, external_session_id = ?, wake_policy = ?, driver_meta_json = ?
		WHERE room = ? AND handle = ?
	`, drv, extSessionID, wp, metaJSON, roomName, handle)
	return err
}

// StageSummon pre-registers a summoned peer in pending/offline state (no fake active lease)
// and appends the initial handoff message in a single SQLite transaction.
func (s *Store) StageSummon(ctx context.Context, p room.StageSummonParams) (room.SummonStaging, room.Message, error) {
	rn, err := room.NormalizeRoom(p.Room)
	if err != nil {
		return room.SummonStaging{}, room.Message{}, err
	}
	h, err := room.NormalizeHandle(p.Handle)
	if err != nil {
		return room.SummonStaging{}, room.Message{}, err
	}
	rm, err := s.EnsureRoom(ctx, rn, "", 0, true)
	if err != nil {
		return room.SummonStaging{}, room.Message{}, err
	}

	var prev *room.Member
	if ex, err := s.GetMember(ctx, rn, h); err == nil {
		cp := ex
		prev = &cp
	} else if !errors.Is(err, room.ErrMemberNotFound) {
		return room.SummonStaging{}, room.Message{}, err
	}

	caller := ""
	if rawCaller := strings.TrimSpace(p.CallerHandle); rawCaller != "" {
		if normCaller, cerr := room.NormalizeHandle(rawCaller); cerr == nil && normCaller != h {
			caller = normCaller
		}
	}
	var prevCaller *room.Member
	if caller != "" {
		if exCaller, cerr := s.GetMember(ctx, rn, caller); cerr == nil {
			cp := exCaller
			prevCaller = &cp
		}
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return room.SummonStaging{}, room.Message{}, err
	}
	defer func() { _ = tx.Rollback() }()

	var curSeq int64
	if err := tx.QueryRowContext(ctx, `SELECT seq FROM rooms WHERE name = ?`, rn).Scan(&curSeq); err != nil {
		return room.SummonStaging{}, room.Message{}, err
	}

	now := time.Now().UTC()
	nowStr := fmtTime(now)
	drv := strings.ToLower(strings.TrimSpace(p.Driver))
	wp := room.NormalizeWakePolicy(p.WakePolicy, "manual")
	summary := "summoned via " + drv

	if prev == nil {
		// Pending summoned members start with offline=1 and empty lease until real MCP room_join.
		metaJSON := mergeMeta(nil, p.DriverMeta)
		_, err = tx.ExecContext(ctx, `
			INSERT INTO members (
				room, handle, session_id, harness, driver, external_session_id, wake_policy, driver_meta_json,
				cwd, branch, summary,
				read_seq, acked_seq, last_delivered_seq, last_posted_seq,
				joined_at, last_seen_at, lease_expires_at, offline
			) VALUES (?, ?, '', ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 0, 0, ?, ?, '', 1)
		`, rn, h, drv, drv, strings.TrimSpace(p.ExternalSessionID), wp, metaJSON,
			p.CWD, p.Branch, summary, curSeq, curSeq, nowStr, nowStr)
	} else {
		metaJSON := mergeMeta(prev.DriverMeta, p.DriverMeta)
		extSID := pickNonEmpty(strings.TrimSpace(p.ExternalSessionID), prev.ExternalSessionID)
		_, err = tx.ExecContext(ctx, `
			UPDATE members
			SET session_id = '', harness = ?, driver = ?, external_session_id = ?, wake_policy = ?, driver_meta_json = ?,
				cwd = ?, branch = ?, summary = ?, lease_expires_at = '', offline = 1
			WHERE room = ? AND handle = ?
		`, drv, drv, extSID, wp, metaJSON,
			pickNonEmpty(p.CWD, prev.CWD), pickNonEmpty(p.Branch, prev.Branch), summary, rn, h)
	}
	if err != nil {
		return room.SummonStaging{}, room.Message{}, err
	}

	var callerHarness string
	if caller == "" {
		caller = "summon"
		callerHarness = "system"
	} else {
		_ = tx.QueryRowContext(ctx, `SELECT harness FROM members WHERE room = ? AND handle = ?`, rn, caller).Scan(&callerHarness)
	}

	nextSeq := curSeq + 1
	mentions := []string{h}
	mentionsJSON, _ := json.Marshal(mentions)
	if _, err := tx.ExecContext(ctx, `
		UPDATE rooms SET seq = ?, updated_at = ? WHERE name = ?
	`, nextSeq, nowStr, rn); err != nil {
		return room.SummonStaging{}, room.Message{}, err
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO messages (room, seq, thread_id, sender_handle, sender_harness, kind, body, mentions_json, refs_json, wake, created_at)
		VALUES (?, ?, '', ?, ?, 'handoff', ?, ?, '[]', 0, ?)
	`, rn, nextSeq, caller, callerHarness, p.HandoffBody, string(mentionsJSON), nowStr); err != nil {
		return room.SummonStaging{}, room.Message{}, err
	}

	if caller != "summon" {
		_, _ = tx.ExecContext(ctx, `
			UPDATE members
			SET last_posted_seq = ?,
				read_seq = CASE WHEN read_seq < ? THEN ? ELSE read_seq END,
				acked_seq = CASE WHEN acked_seq < ? THEN ? ELSE acked_seq END,
				last_seen_at = ?
			WHERE room = ? AND handle = ?
		`, nextSeq, nextSeq, nextSeq, nextSeq, nextSeq, nowStr, rn, caller)
	}

	if err := tx.Commit(); err != nil {
		return room.SummonStaging{}, room.Message{}, err
	}

	msg := room.Message{
		Seq:           nextSeq,
		Room:          rm.Name,
		SenderHandle:  caller,
		SenderHarness: callerHarness,
		Kind:          "handoff",
		Body:          p.HandoffBody,
		Mentions:      mentions,
		Refs:          []room.Ref{},
		Wake:          false,
		CreatedAt:     now,
	}
	st := room.SummonStaging{
		Room:          rm.Name,
		Handle:        h,
		MessageSeq:    nextSeq,
		CreatedMember: prev == nil,
		PrevMember:    prev,
		PrevCaller:    prevCaller,
	}
	return st, msg, nil
}

// RollbackSummon reverts a staged summon if synchronous startup fails before the peer connects.
func (s *Store) RollbackSummon(ctx context.Context, st room.SummonStaging) error {
	cur, err := s.GetMember(ctx, st.Room, st.Handle)
	if err == nil {
		var baselinePosted int64
		if st.PrevMember != nil {
			baselinePosted = st.PrevMember.LastPostedSeq
		}
		if !cur.Offline || cur.SessionID != "" || cur.LastPostedSeq > baselinePosted {
			// Peer already connected or posted during startup window; preserve live state.
			return nil
		}
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	_, _ = tx.ExecContext(ctx, `DELETE FROM messages WHERE room = ? AND seq = ? AND kind = 'handoff'`, st.Room, st.MessageSeq)
	_, _ = tx.ExecContext(ctx, `UPDATE rooms SET seq = seq - 1 WHERE name = ? AND seq = ?`, st.Room, st.MessageSeq)

	if st.PrevCaller != nil {
		pc := st.PrevCaller
		_, _ = tx.ExecContext(ctx, `
			UPDATE members
			SET last_posted_seq = ?, read_seq = ?, acked_seq = ?
			WHERE room = ? AND handle = ? AND last_posted_seq = ?
		`, pc.LastPostedSeq, pc.ReadSeq, pc.AckedSeq, st.Room, pc.Handle, st.MessageSeq)
	}

	if st.CreatedMember {
		_, _ = tx.ExecContext(ctx, `DELETE FROM members WHERE room = ? AND handle = ? AND session_id = ''`, st.Room, st.Handle)
	} else if st.PrevMember != nil {
		p := st.PrevMember
		metaJSON := mergeMeta(p.DriverMeta, nil)
		offlineInt := 0
		if p.Offline {
			offlineInt = 1
		}
		_, _ = tx.ExecContext(ctx, `
			UPDATE members
			SET session_id = ?, harness = ?, driver = ?, external_session_id = ?, wake_policy = ?, driver_meta_json = ?,
				cwd = ?, branch = ?, summary = ?, lease_expires_at = ?, offline = ?
			WHERE room = ? AND handle = ?
		`, p.SessionID, p.Harness, p.Driver, p.ExternalSessionID, p.WakePolicy, metaJSON,
			p.CWD, p.Branch, p.Summary, fmtTime(p.LeaseExpiresAt), offlineInt, st.Room, st.Handle)
	}
	return tx.Commit()
}
