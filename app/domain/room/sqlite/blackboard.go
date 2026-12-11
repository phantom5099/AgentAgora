// 本文件实现房间共享黑板键值对（含轻量目录索引、摘要字段与乐观锁版本校验）的 SQLite 持久化操作。
package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/phantom5099/AgentAgora/app/domain/room"
)

// stateMetricSelect 定义基于 value 实时计算 size_bytes 与 lines 的共享 SQL 投影片段，避免落库冗余列导致漂移。
const stateMetricSelect = `
	LENGTH(CAST(value AS BLOB)) AS size_bytes,
	CASE
		WHEN value = '' THEN 0
		WHEN SUBSTR(value, -1) = CHAR(10) THEN LENGTH(value) - LENGTH(REPLACE(value, CHAR(10), ''))
		ELSE LENGTH(value) - LENGTH(REPLACE(value, CHAR(10), '')) + 1
	END AS lines`

// measureStateValue 计算黑板正文的 UTF-8 字节长度与文本行数，与 stateMetricSelect 的 SQL 计算口径严格一致。
func measureStateValue(value string) (int, int) {
	if value == "" {
		return 0, 0
	}
	lines := strings.Count(strings.TrimSuffix(value, "\n"), "\n") + 1
	return len(value), lines
}

// ListStateMeta 按键名字典序升序列出指定房间共享黑板的轻量目录索引（不含正文 Value）。
func (s *Store) ListStateMeta(ctx context.Context, rn room.RoomName) ([]room.StateMeta, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT room, key, summary,`+stateMetricSelect+`, version, updated_by, updated_at
		FROM room_state WHERE room = ? ORDER BY key ASC
	`, rn.String())
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var out []room.StateMeta
	for rows.Next() {
		var m room.StateMeta
		var updatedAt string
		if err := rows.Scan(&m.Room, &m.Key, &m.Summary, &m.SizeBytes, &m.Lines, &m.Version, &m.UpdatedBy, &updatedAt); err != nil {
			return nil, err
		}
		m.UpdatedAt = parseTime(updatedAt)
		out = append(out, m)
	}
	return out, rows.Err()
}

// GetState 读取指定房间共享黑板中的单个键完整条目，不存在时返回 room.ErrStateNotFound。
func (s *Store) GetState(ctx context.Context, rn room.RoomName, key string) (room.StateEntry, error) {
	var e room.StateEntry
	var updatedAt string
	err := s.db.QueryRowContext(ctx, `
		SELECT room, key, summary, value,`+stateMetricSelect+`, version, updated_by, updated_at
		FROM room_state WHERE room = ? AND key = ?
	`, rn.String(), key).Scan(&e.Room, &e.Key, &e.Summary, &e.Value, &e.SizeBytes, &e.Lines, &e.Version, &e.UpdatedBy, &updatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return room.StateEntry{}, room.ErrStateNotFound
	}
	if err != nil {
		return room.StateEntry{}, err
	}
	e.UpdatedAt = parseTime(updatedAt)
	return e, nil
}

// SetState 在单事务内校验可选的乐观锁期望版本、覆盖写入正文与摘要并递增版本号，冲突时返回 room.ErrVersionConflict。
func (s *Store) SetState(ctx context.Context, rn room.RoomName, key, value, summary string, updatedBy room.Handle, expectedVersion *int64) (room.StateMeta, error) {
	roomStr := rn.String()
	updatedByStr := updatedBy.String()
	if _, err := s.EnsureRoom(ctx, rn, "", 0, false); err != nil {
		return room.StateMeta{}, err
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return room.StateMeta{}, err
	}
	defer func() { _ = tx.Rollback() }()

	var curVersion int64
	err = tx.QueryRowContext(ctx, `SELECT version FROM room_state WHERE room = ? AND key = ?`, roomStr, key).Scan(&curVersion)
	exists := true
	if errors.Is(err, sql.ErrNoRows) {
		exists = false
		curVersion = 0
	} else if err != nil {
		return room.StateMeta{}, err
	}

	if expectedVersion != nil && *expectedVersion != curVersion {
		return room.StateMeta{}, fmt.Errorf("%w: key %q has version %d, expected %d", room.ErrVersionConflict, key, curVersion, *expectedVersion)
	}

	now := time.Now().UTC()
	nowStr := fmtTime(now)
	nextVersion := curVersion + 1
	if !exists {
		_, err = tx.ExecContext(ctx, `
			INSERT INTO room_state (room, key, summary, value, version, updated_by, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, ?)
		`, roomStr, key, summary, value, nextVersion, updatedByStr, nowStr)
	} else {
		_, err = tx.ExecContext(ctx, `
			UPDATE room_state SET summary = ?, value = ?, version = ?, updated_by = ?, updated_at = ?
			WHERE room = ? AND key = ?
		`, summary, value, nextVersion, updatedByStr, nowStr, roomStr, key)
	}
	if err != nil {
		return room.StateMeta{}, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE rooms SET updated_at = ? WHERE name = ?`, nowStr, roomStr); err != nil {
		return room.StateMeta{}, err
	}
	if err := tx.Commit(); err != nil {
		return room.StateMeta{}, err
	}
	sizeBytes, lines := measureStateValue(value)
	return room.StateMeta{
		Room:      roomStr,
		Key:       key,
		Summary:   summary,
		SizeBytes: sizeBytes,
		Lines:     lines,
		Version:   nextVersion,
		UpdatedBy: updatedByStr,
		UpdatedAt: now,
	}, nil
}

// DeleteState 删除房间共享黑板中的指定键，并返回是否实际删除了既有记录。
func (s *Store) DeleteState(ctx context.Context, rn room.RoomName, key string) (bool, error) {
	res, err := s.db.ExecContext(ctx, `DELETE FROM room_state WHERE room = ? AND key = ?`, rn.String(), key)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n > 0, nil
}
