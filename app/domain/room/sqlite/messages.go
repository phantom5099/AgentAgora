// 本文件实现房间消息持久化、投递回执更新、增量/分页读取以及成员阅读与投递游标推进的 SQLite 存储操作。
package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/phantom5099/AgentAgora/app/domain/room"
)

// scanMessage 将单行消息查询结果解码为 room.Message，并反序列化 mentions、refs 与 receipts JSON 字段。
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
	if mentionsJSON != "" && mentionsJSON != "[]" {
		if err := json.Unmarshal([]byte(mentionsJSON), &m.Mentions); err != nil {
			return room.Message{}, fmt.Errorf("decode mentions_json for #%s seq %d: %w", m.Room, m.Seq, err)
		}
	}
	if refsJSON != "" && refsJSON != "[]" {
		if err := json.Unmarshal([]byte(refsJSON), &m.Refs); err != nil {
			return room.Message{}, fmt.Errorf("decode refs_json for #%s seq %d: %w", m.Room, m.Seq, err)
		}
	}
	if receiptsJSON != "" && receiptsJSON != "[]" {
		if err := json.Unmarshal([]byte(receiptsJSON), &m.Receipts); err != nil {
			return room.Message{}, fmt.Errorf("decode receipts_json for #%s seq %d: %w", m.Room, m.Seq, err)
		}
	}
	m.Wake = wake != 0
	m.CreatedAt = parseTime(createdAt)
	return m, nil
}

// PostMessage 在单事务内确保房间与发送者存在、推进房间单调序号、执行 Loop Guard 判定、写入消息并刷新发送者游标与租约。
func (s *Store) PostMessage(ctx context.Context, in room.PostInput) (room.Message, room.Room, bool, error) {
	rn := in.Room.String()
	h := in.Handle.String()

	mentionsJSON, err := json.Marshal(in.Mentions)
	if err != nil {
		return room.Message{}, room.Room{}, false, fmt.Errorf("encode mentions_json: %w", err)
	}
	refs := in.Refs
	if refs == nil {
		refs = []room.Ref{}
	}
	refsJSON, err := json.Marshal(refs)
	if err != nil {
		return room.Message{}, room.Room{}, false, fmt.Errorf("encode refs_json: %w", err)
	}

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

	senderHarness := in.Harness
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
		`, rn, h, in.SessionID, senderHarness, rm.Seq, nowStr, fmtTime(now.Add(room.DefaultLease)))
		if err != nil {
			return room.Message{}, room.Room{}, false, err
		}
	case err != nil:
		return room.Message{}, room.Room{}, false, err
	case senderHarness == "":
		senderHarness = existingHarness
	}

	if in.ResetLoopGuard {
		rm.ConsecutiveWakes = 0
	}

	rm.Seq++
	suppressed := false
	effectiveWake := in.Wake
	if in.Wake {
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
	`, rn, rm.Seq, h, senderHarness, in.Body, string(mentionsJSON), string(refsJSON), wakeInt, nowStr); err != nil {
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
		Body:          in.Body,
		Mentions:      in.Mentions,
		Refs:          refs,
		Wake:          effectiveWake,
		CreatedAt:     now,
	}
	return msg, rm, suppressed, nil
}

// UpdateMessageReceipts 将消息投递与唤醒处置回执序列化写回指定消息记录的 receipts_json 列。
func (s *Store) UpdateMessageReceipts(ctx context.Context, rn room.RoomName, seq int64, receipts []room.DeliveryReceipt) error {
	if len(receipts) == 0 {
		return nil
	}
	raw, err := json.Marshal(receipts)
	if err != nil {
		return err
	}
	_, err = s.db.ExecContext(ctx, `
		UPDATE messages SET receipts_json = ? WHERE room = ? AND seq = ?
	`, string(raw), rn.String(), seq)
	return err
}

// ReadMessages 读取房内序号严格大于 afterSeq 的增量消息，同时返回房间最新序号及是否受 limit 截断标志。
func (s *Store) ReadMessages(ctx context.Context, rn room.RoomName, afterSeq int64, limit int) ([]room.Message, int64, bool, error) {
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
	`, rn.String(), afterSeq, limit+1)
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

// RecentMessages 倒序拉取近期消息（支持 beforeSeq 向上翻页）并反转为序号升序返回，同时报告是否还有更早历史。
func (s *Store) RecentMessages(ctx context.Context, rn room.RoomName, beforeSeq int64, limit int) ([]room.Message, bool, error) {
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
		`, rn.String(), beforeSeq, limit+1)
	} else {
		rows, err = s.db.QueryContext(ctx, `
			SELECT seq, room, sender_handle, sender_harness, body, mentions_json, refs_json, receipts_json, wake, created_at
			FROM messages WHERE room = ? ORDER BY seq DESC LIMIT ?
		`, rn.String(), limit+1)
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

// RecentGlobalMessages 跨所有未关闭房间按全局写入顺序拉取近期消息，反转为时间正序供 Firehose 视图消费。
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

// AdvanceCursor 单调推进成员的 read_seq（delivered 为真时同步推进 last_delivered_seq）并刷新活跃租约。
func (s *Store) AdvanceCursor(ctx context.Context, rn room.RoomName, h room.Handle, seq int64, delivered bool) error {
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
		`, seq, seq, seq, seq, nowStr, expStr, rn.String(), h.String())
		return err
	}
	_, err := s.db.ExecContext(ctx, `
		UPDATE members
		SET read_seq = CASE WHEN read_seq < ? THEN ? ELSE read_seq END,
			last_seen_at = ?, lease_expires_at = ?, left_at = '', leave_reason = ''
		WHERE room = ? AND handle = ?
	`, seq, seq, nowStr, expStr, rn.String(), h.String())
	return err
}
