package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/phantom5099/AgentAgora/app/domain/room"
)

func scanMessage(sc rowScanner) (room.Message, error) {
	var m room.Message
	var mentionsJSON, refsJSON, receiptsJSON, createdAt string
	var wake int
	if err := sc.Scan(
		&m.Seq, &m.Room, &m.SenderHandle, &m.SenderHarness,
		&m.Body, &mentionsJSON, &refsJSON, &receiptsJSON, &wake, &createdAt,
	); err != nil {
		return room.Message{}, err
	}
	_ = json.Unmarshal([]byte(mentionsJSON), &m.Mentions)
	_ = json.Unmarshal([]byte(refsJSON), &m.Refs)
	if receiptsJSON != "" && receiptsJSON != "[]" {
		_ = json.Unmarshal([]byte(receiptsJSON), &m.Receipts)
	}
	m.Wake = wake != 0
	m.CreatedAt = parseTime(createdAt)
	return m, nil
}

func (s *Store) PostMessage(ctx context.Context, req room.PostRequest) (room.Message, room.Room, bool, error) {
	rn, err := room.NormalizeRoom(req.Room)
	if err != nil {
		return room.Message{}, room.Room{}, false, err
	}
	h, err := room.NormalizeHandle(req.Handle)
	if err != nil {
		return room.Message{}, room.Room{}, false, err
	}
	body := strings.TrimSpace(req.Body)
	if body == "" {
		return room.Message{}, room.Room{}, false, fmt.Errorf("%w: message body cannot be empty", room.ErrInvalidArgument)
	}

	wake := true
	if req.Wake != nil {
		wake = *req.Wake
	}

	mentions := room.ParseMentions(body, req.Mentions, h)
	mentionsJSON, _ := json.Marshal(mentions)
	refs := req.Refs
	if refs == nil {
		refs = []room.Ref{}
	}
	refsJSON, _ := json.Marshal(refs)

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return room.Message{}, room.Room{}, false, err
	}
	defer func() { _ = tx.Rollback() }()

	now := time.Now().UTC()
	nowStr := fmtTime(now)
	_, err = tx.ExecContext(ctx, `
		INSERT INTO rooms (name, topic, seq, max_hops, consecutive_wakes, closed, updated_at)
		VALUES (?, '', 0, ?, 0, 0, ?)
		ON CONFLICT(name) DO NOTHING
	`, rn, room.DefaultMaxHops, nowStr)
	if err != nil {
		return room.Message{}, room.Room{}, false, err
	}

	row := tx.QueryRowContext(ctx, `
		SELECT name, topic, seq, max_hops, consecutive_wakes, closed, updated_at
		FROM rooms WHERE name = ?
	`, rn)
	rm, err := scanRoom(row)
	if err != nil {
		return room.Message{}, room.Room{}, false, err
	}
	rm.Closed = false
	rm.UpdatedAt = now

	senderHarness := req.Harness
	var existingHarness string
	err = tx.QueryRowContext(ctx, `SELECT harness FROM members WHERE room = ? AND handle = ?`, rn, h).Scan(&existingHarness)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		_, err = tx.ExecContext(ctx, `
			INSERT INTO members (
				room, handle, session_id, harness, cwd, summary,
				read_seq, last_delivered_seq, last_posted_seq,
				last_seen_at, lease_expires_at
			) VALUES (?, ?, ?, ?, '', '', ?, 0, 0, ?, ?)
		`, rn, h, req.SessionID, senderHarness, rm.Seq, nowStr, fmtTime(now.Add(room.DefaultLease)))
		if err != nil {
			return room.Message{}, room.Room{}, false, err
		}
	case err != nil:
		return room.Message{}, room.Room{}, false, err
	case senderHarness == "":
		senderHarness = existingHarness
	}

	if req.ResetLoopGuard {
		rm.ConsecutiveWakes = 0
	}

	rm.Seq++
	suppressed := false
	effectiveWake := wake
	if wake {
		if rm.IsLoopGuardPaused() {
			effectiveWake = false
			suppressed = true
		} else {
			rm.ConsecutiveWakes++
			if rm.IsLoopGuardPaused() {
				effectiveWake = false
				suppressed = true
			}
		}
	}

	if _, err := tx.ExecContext(ctx, `
		UPDATE rooms SET seq = ?, consecutive_wakes = ?, closed = 0, updated_at = ?
		WHERE name = ?
	`, rm.Seq, rm.ConsecutiveWakes, nowStr, rn); err != nil {
		return room.Message{}, room.Room{}, false, err
	}

	wakeInt := 0
	if effectiveWake {
		wakeInt = 1
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO messages (room, seq, sender_handle, sender_harness, body, mentions_json, refs_json, wake, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, rn, rm.Seq, h, senderHarness, body, string(mentionsJSON), string(refsJSON), wakeInt, nowStr); err != nil {
		return room.Message{}, room.Room{}, false, err
	}

	if _, err := tx.ExecContext(ctx, `
		UPDATE members
		SET last_posted_seq = ?,
			read_seq = CASE WHEN read_seq < ? THEN ? ELSE read_seq END,
			last_seen_at = ?, lease_expires_at = ?, left_at = '', leave_reason = ''
		WHERE room = ? AND handle = ?
	`, rm.Seq, rm.Seq, rm.Seq, nowStr, fmtTime(now.Add(room.DefaultLease)), rn, h); err != nil {
		return room.Message{}, room.Room{}, false, err
	}

	if err := tx.Commit(); err != nil {
		return room.Message{}, room.Room{}, false, err
	}

	msg := room.Message{
		Seq:           rm.Seq,
		Room:          rn,
		SenderHandle:  h,
		SenderHarness: senderHarness,
		Body:          body,
		Mentions:      mentions,
		Refs:          refs,
		Wake:          effectiveWake,
		CreatedAt:     now,
	}
	return msg, rm, suppressed, nil
}

func (s *Store) UpdateMessageReceipts(ctx context.Context, roomName string, seq int64, receipts []room.DeliveryReceipt) error {
	if len(receipts) == 0 {
		return nil
	}
	raw, err := json.Marshal(receipts)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `
		UPDATE messages SET receipts_json = ? WHERE room = ? AND seq = ?
	`, string(raw), roomName, seq)
	return err
}

func (s *Store) ReadMessages(ctx context.Context, roomName string, afterSeq int64, limit int) ([]room.Message, int64, bool, error) {
	rn, err := room.NormalizeRoom(roomName)
	if err != nil {
		return nil, 0, false, err
	}
	rm, err := s.GetRoom(ctx, rn)
	if err != nil {
		return nil, 0, false, err
	}
	if limit <= 0 {
		limit = 50
	} else if limit > 200 {
		limit = 200
	}

	rows, err := s.db.QueryContext(ctx, `
		SELECT seq, room, sender_handle, sender_harness, body, mentions_json, refs_json, receipts_json, wake, created_at
		FROM messages WHERE room = ? AND seq > ?
		ORDER BY seq ASC LIMIT ?
	`, rn, afterSeq, limit+1)
	if err != nil {
		return nil, rm.Seq, false, err
	}
	defer func() { _ = rows.Close() }()

	var msgs []room.Message
	for rows.Next() {
		m, err := scanMessage(rows)
		if err != nil {
			return nil, rm.Seq, false, err
		}
		msgs = append(msgs, m)
	}
	if err := rows.Err(); err != nil {
		return nil, rm.Seq, false, err
	}
	hasMore := len(msgs) > limit
	if hasMore {
		msgs = msgs[:limit]
	}
	return msgs, rm.Seq, hasMore, nil
}

func (s *Store) RecentMessages(ctx context.Context, roomName string, beforeSeq int64, limit int) ([]room.Message, bool, error) {
	if limit <= 0 {
		limit = 15
	} else if limit > 200 {
		limit = 200
	}
	var (
		rows *sql.Rows
		err  error
	)
	if beforeSeq > 0 {
		rows, err = s.db.QueryContext(ctx, `
			SELECT seq, room, sender_handle, sender_harness, body, mentions_json, refs_json, receipts_json, wake, created_at
			FROM messages WHERE room = ? AND seq < ? ORDER BY seq DESC LIMIT ?
		`, roomName, beforeSeq, limit+1)
	} else {
		rows, err = s.db.QueryContext(ctx, `
			SELECT seq, room, sender_handle, sender_harness, body, mentions_json, refs_json, receipts_json, wake, created_at
			FROM messages WHERE room = ? ORDER BY seq DESC LIMIT ?
		`, roomName, limit+1)
	}
	if err != nil {
		return nil, false, err
	}
	defer func() { _ = rows.Close() }()

	var msgs []room.Message
	for rows.Next() {
		m, err := scanMessage(rows)
		if err != nil {
			return nil, false, err
		}
		msgs = append(msgs, m)
	}
	if err := rows.Err(); err != nil {
		return nil, false, err
	}
	hasMore := len(msgs) > limit
	if hasMore {
		msgs = msgs[:limit]
	}
	slices.Reverse(msgs)
	return msgs, hasMore, nil
}

func (s *Store) RecentGlobalMessages(ctx context.Context, limit int) ([]room.Message, error) {
	if limit <= 0 {
		limit = 50
	} else if limit > 200 {
		limit = 200
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT m.seq, m.room, m.sender_handle, m.sender_harness, m.body, m.mentions_json, m.refs_json, m.receipts_json, m.wake, m.created_at
		FROM messages m
		JOIN rooms r ON r.name = m.room
		WHERE r.closed = 0
		ORDER BY m.rowid DESC
		LIMIT ?
	`, limit)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var msgs []room.Message
	for rows.Next() {
		m, err := scanMessage(rows)
		if err != nil {
			return nil, err
		}
		msgs = append(msgs, m)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	slices.Reverse(msgs)
	return msgs, nil
}

func (s *Store) AdvanceCursor(ctx context.Context, roomName, handle string, seq int64, delivered bool) error {
	now := time.Now().UTC()
	nowStr := fmtTime(now)
	expStr := fmtTime(now.Add(room.DefaultLease))
	if delivered {
		_, err := s.db.ExecContext(ctx, `
			UPDATE members
			SET read_seq = CASE WHEN read_seq < ? THEN ? ELSE read_seq END,
				last_delivered_seq = CASE WHEN last_delivered_seq < ? THEN ? ELSE last_delivered_seq END,
				last_seen_at = ?, lease_expires_at = ?, left_at = '', leave_reason = ''
			WHERE room = ? AND handle = ?
		`, seq, seq, seq, seq, nowStr, expStr, roomName, handle)
		return err
	}
	_, err := s.db.ExecContext(ctx, `
		UPDATE members
		SET read_seq = CASE WHEN read_seq < ? THEN ? ELSE read_seq END,
			last_seen_at = ?, lease_expires_at = ?, left_at = '', leave_reason = ''
		WHERE room = ? AND handle = ?
	`, seq, seq, nowStr, expStr, roomName, handle)
	return err
}
