// 本文件实现房间共享黑板键值对（含乐观锁版本校验）的 SQLite 持久化操作。
package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/phantom5099/AgentAgora/app/domain/room"
)

// ListState 按键名字典序升序列出指定房间共享黑板的全部条目。
func (s *Store) ListState(ctx context.Context, rn room.RoomName) ([]room.StateEntry, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT room, key, value, version, updated_by, updated_at
		FROM room_state WHERE room = ? ORDER BY key ASC
	`, rn.String())
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var out []room.StateEntry
	for rows.Next() {
		var e room.StateEntry
		var updatedAt string
		if err := rows.Scan(&e.Room, &e.Key, &e.Value, &e.Version, &e.UpdatedBy, &updatedAt); err != nil {
			return nil, err
		}
		e.UpdatedAt = parseTime(updatedAt)
		out = append(out, e)
	}
	return out, rows.Err()
}

// GetState 读取指定房间共享黑板中的单个键条目，不存在时返回 room.ErrStateNotFound。
func (s *Store) GetState(ctx context.Context, rn room.RoomName, key string) (room.StateEntry, error) {
	var e room.StateEntry
	var updatedAt string
	err := s.db.QueryRowContext(ctx, `
		SELECT room, key, value, version, updated_by, updated_at
		FROM room_state WHERE room = ? AND key = ?
	`, rn.String(), key).Scan(&e.Room, &e.Key, &e.Value, &e.Version, &e.UpdatedBy, &updatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return room.StateEntry{}, room.ErrStateNotFound
	}
	if err != nil {
		return room.StateEntry{}, err
	}
	e.UpdatedAt = parseTime(updatedAt)
	return e, nil
}

// SetState 在单事务内校验可选的乐观锁期望版本、写入或更新黑板条目并递增版本号，冲突时返回 room.ErrVersionConflict。
func (s *Store) SetState(ctx context.Context, rn room.RoomName, key, value, updatedBy string, expectedVersion *int64) (room.StateEntry, error) {
	roomStr := rn.String()
	if _, err := s.EnsureRoom(ctx, rn, "", 0, false); err != nil {
		return room.StateEntry{}, err
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return room.StateEntry{}, err
	}
	defer func() { _ = tx.Rollback() }()

	var curVersion int64
	err = tx.QueryRowContext(ctx, `SELECT version FROM room_state WHERE room = ? AND key = ?`, roomStr, key).Scan(&curVersion)
	exists := true
	if errors.Is(err, sql.ErrNoRows) {
		exists = false
		curVersion = 0
	} else if err != nil {
		return room.StateEntry{}, err
	}

	if expectedVersion != nil && *expectedVersion != curVersion {
		return room.StateEntry{}, fmt.Errorf("%w: key %q has version %d, expected %d", room.ErrVersionConflict, key, curVersion, *expectedVersion)
	}

	now := time.Now().UTC()
	nowStr := fmtTime(now)
	nextVersion := curVersion + 1
	if !exists {
		_, err = tx.ExecContext(ctx, `
			INSERT INTO room_state (room, key, value, version, updated_by, updated_at)
			VALUES (?, ?, ?, ?, ?, ?)
		`, roomStr, key, value, nextVersion, updatedBy, nowStr)
	} else {
		_, err = tx.ExecContext(ctx, `
			UPDATE room_state SET value = ?, version = ?, updated_by = ?, updated_at = ?
			WHERE room = ? AND key = ?
		`, value, nextVersion, updatedBy, nowStr, roomStr, key)
	}
	if err != nil {
		return room.StateEntry{}, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE rooms SET updated_at = ? WHERE name = ?`, nowStr, roomStr); err != nil {
		return room.StateEntry{}, err
	}
	if err := tx.Commit(); err != nil {
		return room.StateEntry{}, err
	}
	return room.StateEntry{
		Room:      roomStr,
		Key:       key,
		Value:     value,
		Version:   nextVersion,
		UpdatedBy: updatedBy,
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
