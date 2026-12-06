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

func (s *Store) ListState(ctx context.Context, roomName string) ([]room.StateEntry, error) {
	rn, err := room.NormalizeRoom(roomName)
	if err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT room, key, value, version, updated_by, updated_at
		FROM room_state WHERE room = ? ORDER BY key ASC
	`, rn)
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

func (s *Store) GetState(ctx context.Context, roomName, key string) (*room.StateEntry, error) {
	rn, err := room.NormalizeRoom(roomName)
	if err != nil {
		return nil, err
	}
	var e room.StateEntry
	var updatedAt string
	err = s.db.QueryRowContext(ctx, `
		SELECT room, key, value, version, updated_by, updated_at
		FROM room_state WHERE room = ? AND key = ?
	`, rn, strings.TrimSpace(key)).Scan(&e.Room, &e.Key, &e.Value, &e.Version, &e.UpdatedBy, &updatedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	e.UpdatedAt = parseTime(updatedAt)
	return &e, nil
}

func (s *Store) SetState(ctx context.Context, roomName, key, value, updatedBy string, expectedVersion *int64) (room.StateEntry, error) {
	rn, err := room.NormalizeRoom(roomName)
	if err != nil {
		return room.StateEntry{}, err
	}
	k := strings.TrimSpace(key)
	if k == "" {
		return room.StateEntry{}, fmt.Errorf("%w: state key cannot be empty", room.ErrInvalidArgument)
	}
	if _, err := s.EnsureRoom(ctx, rn, "", 0, false); err != nil {
		return room.StateEntry{}, err
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return room.StateEntry{}, err
	}
	defer func() { _ = tx.Rollback() }()

	var curVersion int64
	err = tx.QueryRowContext(ctx, `SELECT version FROM room_state WHERE room = ? AND key = ?`, rn, k).Scan(&curVersion)
	exists := true
	if errors.Is(err, sql.ErrNoRows) {
		exists = false
		curVersion = 0
	} else if err != nil {
		return room.StateEntry{}, err
	}

	if expectedVersion != nil && *expectedVersion != curVersion {
		return room.StateEntry{}, fmt.Errorf("%w: key %q has version %d, expected %d", room.ErrVersionConflict, k, curVersion, *expectedVersion)
	}

	now := time.Now().UTC()
	nowStr := fmtTime(now)
	nextVersion := curVersion + 1
	if !exists {
		_, err = tx.ExecContext(ctx, `
			INSERT INTO room_state (room, key, value, version, updated_by, updated_at)
			VALUES (?, ?, ?, ?, ?, ?)
		`, rn, k, value, nextVersion, updatedBy, nowStr)
	} else {
		_, err = tx.ExecContext(ctx, `
			UPDATE room_state SET value = ?, version = ?, updated_by = ?, updated_at = ?
			WHERE room = ? AND key = ?
		`, value, nextVersion, updatedBy, nowStr, rn, k)
	}
	if err != nil {
		return room.StateEntry{}, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE rooms SET updated_at = ? WHERE name = ?`, nowStr, rn); err != nil {
		return room.StateEntry{}, err
	}
	if err := tx.Commit(); err != nil {
		return room.StateEntry{}, err
	}
	return room.StateEntry{
		Room:      rn,
		Key:       k,
		Value:     value,
		Version:   nextVersion,
		UpdatedBy: updatedBy,
		UpdatedAt: now,
	}, nil
}

func (s *Store) DeleteState(ctx context.Context, roomName, key string) (bool, error) {
	rn, err := room.NormalizeRoom(roomName)
	if err != nil {
		return false, err
	}
	res, err := s.db.ExecContext(ctx, `DELETE FROM room_state WHERE room = ? AND key = ?`, rn, strings.TrimSpace(key))
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n > 0, nil
}
