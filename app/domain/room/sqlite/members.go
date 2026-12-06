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
	var metaJSON, lastSeenAt, leaseExp string
	if err := sc.Scan(
		&m.Room, &m.Handle, &m.SessionID, &m.Harness, &m.Driver, &m.ExternalSessionID, &m.WakePolicy, &metaJSON,
		&m.CWD, &m.Summary,
		&m.ReadSeq, &m.LastDeliveredSeq, &m.LastPostedSeq,
		&lastSeenAt, &leaseExp,
	); err != nil {
		return room.Member{}, err
	}
	if metaJSON != "" && metaJSON != "{}" {
		_ = json.Unmarshal([]byte(metaJSON), &m.DriverMeta)
	}
	m.LastSeenAt = parseTime(lastSeenAt)
	m.LeaseExpiresAt = parseTimePtr(leaseExp)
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
		if _, err := s.db.ExecContext(ctx, `UPDATE rooms SET max_hops = ?, updated_at = ? WHERE name = ?`,
			req.MaxHops, fmtTime(time.Now().UTC()), rn); err != nil {
			return room.Room{}, room.Member{}, err
		}
		rm.MaxHops = req.MaxHops
	}

	now := time.Now().UTC()
	leaseExp := now.Add(room.DefaultLease)

	existing, err := s.GetMember(ctx, rn, h)
	if err != nil && !errors.Is(err, room.ErrMemberNotFound) {
		return room.Room{}, room.Member{}, err
	}

	if err == nil {
		stillLive := (existing.LeaseExpiresAt != nil && existing.LeaseExpiresAt.After(now)) || (isWaiting != nil && isWaiting(rn, h))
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
				cwd = ?, summary = ?,
				last_seen_at = ?, lease_expires_at = ?
			WHERE room = ? AND handle = ?
		`, pickNonEmpty(req.SessionID, existing.SessionID), pickNonEmpty(req.Harness, existing.Harness),
			drv, extSID, wakePol, metaJSON,
			pickNonEmpty(req.CWD, existing.CWD), pickNonEmpty(req.Summary, existing.Summary),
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
				cwd, summary,
				read_seq, last_delivered_seq, last_posted_seq,
				last_seen_at, lease_expires_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 0, 0, ?, ?)
		`, rn, h, req.SessionID, req.Harness, drv, extSID, wakePol, metaJSON,
			req.CWD, req.Summary,
			rm.Seq, fmtTime(now), fmtTime(leaseExp))
		if err != nil {
			return room.Room{}, room.Member{}, err
		}
	}

	if _, err := s.db.ExecContext(ctx, `UPDATE rooms SET updated_at = ? WHERE name = ?`, fmtTime(now), rn); err != nil {
		return room.Room{}, room.Member{}, err
	}
	member, err := s.GetMember(ctx, rn, h)
	return rm, member, err
}

func (s *Store) GetMember(ctx context.Context, roomName, handle string) (room.Member, error) {
	row := s.db.QueryRowContext(ctx, `
		SELECT room, handle, session_id, harness, driver, external_session_id, wake_policy, driver_meta_json,
			cwd, summary,
			read_seq, last_delivered_seq, last_posted_seq,
			last_seen_at, lease_expires_at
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
			cwd, summary,
			read_seq, last_delivered_seq, last_posted_seq,
			last_seen_at, lease_expires_at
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
		UPDATE members SET last_seen_at = ?, lease_expires_at = ?
		WHERE room = ? AND handle = ?
	`, fmtTime(now), fmtTime(now.Add(room.DefaultLease)), roomName, handle)
	return err
}

func (s *Store) LeaveMember(ctx context.Context, roomName, handle string) error {
	now := fmtTime(time.Now().UTC())
	_, err := s.db.ExecContext(ctx, `
		UPDATE members SET lease_expires_at = '', last_seen_at = ? WHERE room = ? AND handle = ?
	`, now, roomName, handle)
	return err
}

func (s *Store) DisconnectSession(ctx context.Context, sessionID string) error {
	if strings.TrimSpace(sessionID) == "" {
		return nil
	}
	now := fmtTime(time.Now().UTC())
	_, err := s.db.ExecContext(ctx, `
		UPDATE members SET lease_expires_at = '', last_seen_at = ?
		WHERE session_id = ? AND lease_expires_at != ''
	`, now, sessionID)
	return err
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
		// Pending summoned members start with empty lease_expires_at until real MCP room_join.
		metaJSON := mergeMeta(nil, p.DriverMeta)
		_, err = tx.ExecContext(ctx, `
			INSERT INTO members (
				room, handle, session_id, harness, driver, external_session_id, wake_policy, driver_meta_json,
				cwd, summary,
				read_seq, last_delivered_seq, last_posted_seq,
				last_seen_at, lease_expires_at
			) VALUES (?, ?, '', ?, ?, ?, ?, ?, ?, ?, ?, 0, 0, ?, '')
		`, rn, h, drv, drv, strings.TrimSpace(p.ExternalSessionID), wp, metaJSON,
			p.CWD, summary, curSeq, nowStr)
	} else {
		metaJSON := mergeMeta(prev.DriverMeta, p.DriverMeta)
		extSID := pickNonEmpty(strings.TrimSpace(p.ExternalSessionID), prev.ExternalSessionID)
		_, err = tx.ExecContext(ctx, `
			UPDATE members
			SET session_id = '', harness = ?, driver = ?, external_session_id = ?, wake_policy = ?, driver_meta_json = ?,
				cwd = ?, summary = ?, lease_expires_at = ''
			WHERE room = ? AND handle = ?
		`, drv, drv, extSID, wp, metaJSON,
			pickNonEmpty(p.CWD, prev.CWD), summary, rn, h)
	}
	if err != nil {
		return room.SummonStaging{}, room.Message{}, err
	}

	var callerHarness string
	if caller == "" {
		caller = "summon"
		callerHarness = "system"
	} else {
		if err := tx.QueryRowContext(ctx, `SELECT harness FROM members WHERE room = ? AND handle = ?`, rn, caller).Scan(&callerHarness); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return room.SummonStaging{}, room.Message{}, err
		}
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
		INSERT INTO messages (room, seq, sender_handle, sender_harness, body, mentions_json, refs_json, wake, created_at)
		VALUES (?, ?, ?, ?, ?, ?, '[]', 0, ?)
	`, rn, nextSeq, caller, callerHarness, p.HandoffBody, string(mentionsJSON), nowStr); err != nil {
		return room.SummonStaging{}, room.Message{}, err
	}

	if caller != "summon" {
		if _, err := tx.ExecContext(ctx, `
			UPDATE members
			SET last_posted_seq = ?,
				read_seq = CASE WHEN read_seq < ? THEN ? ELSE read_seq END,
				last_seen_at = ?
			WHERE room = ? AND handle = ?
		`, nextSeq, nextSeq, nextSeq, nowStr, rn, caller); err != nil {
			return room.SummonStaging{}, room.Message{}, err
		}
	}

	if err := tx.Commit(); err != nil {
		return room.SummonStaging{}, room.Message{}, err
	}

	msg := room.Message{
		Seq:           nextSeq,
		Room:          rm.Name,
		SenderHandle:  caller,
		SenderHarness: callerHarness,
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
	if err != nil && !errors.Is(err, room.ErrMemberNotFound) {
		return err
	}
	if err == nil {
		var baselinePosted int64
		if st.PrevMember != nil {
			baselinePosted = st.PrevMember.LastPostedSeq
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

	if _, err := tx.ExecContext(ctx, `DELETE FROM messages WHERE room = ? AND seq = ?`, st.Room, st.MessageSeq); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE rooms SET seq = seq - 1 WHERE name = ? AND seq = ?`, st.Room, st.MessageSeq); err != nil {
		return err
	}

	if st.PrevCaller != nil {
		pc := st.PrevCaller
		if _, err := tx.ExecContext(ctx, `
			UPDATE members
			SET last_posted_seq = ?, read_seq = ?
			WHERE room = ? AND handle = ? AND last_posted_seq = ?
		`, pc.LastPostedSeq, pc.ReadSeq, st.Room, pc.Handle, st.MessageSeq); err != nil {
			return err
		}
	}

	if st.CreatedMember {
		if _, err := tx.ExecContext(ctx, `DELETE FROM members WHERE room = ? AND handle = ? AND session_id = ''`, st.Room, st.Handle); err != nil {
			return err
		}
	} else if st.PrevMember != nil {
		p := st.PrevMember
		metaJSON := mergeMeta(p.DriverMeta, nil)
		if _, err := tx.ExecContext(ctx, `
			UPDATE members
			SET session_id = ?, harness = ?, driver = ?, external_session_id = ?, wake_policy = ?, driver_meta_json = ?,
				cwd = ?, summary = ?, lease_expires_at = ?
			WHERE room = ? AND handle = ?
		`, p.SessionID, p.Harness, p.Driver, p.ExternalSessionID, p.WakePolicy, metaJSON,
			p.CWD, p.Summary, fmtTimePtr(p.LeaseExpiresAt), st.Room, st.Handle); err != nil {
			return err
		}
	}
	return tx.Commit()
}
