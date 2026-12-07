// Package sqlite implements room.Store on pure-Go SQLite in WAL mode.
package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	_ "github.com/ncruces/go-sqlite3/driver"

	"github.com/phantom5099/AgentAgora/app/domain/room"
)

// Store manages serialized SQLite persistence for collaboration rooms.
type Store struct {
	db *sql.DB
}

// Open opens (and migrates) the SQLite database at dbPath, or ":memory:" for isolated tests.
func Open(dbPath string) (*Store, error) {
	var dsn string
	if dbPath == ":memory:" {
		dsn = "file::memory:?cache=shared"
	} else {
		abs, err := filepath.Abs(dbPath)
		if err != nil {
			return nil, fmt.Errorf("resolve db path: %w", err)
		}
		dsn = abs
	}

	db, err := sql.Open("sqlite3", dsn)
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}
	// Single connection serializes writes cleanly within the local daemon without SQLITE_BUSY contention.
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)

	if err := db.Ping(); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("ping sqlite: %w", err)
	}

	pragmas := []string{
		"PRAGMA busy_timeout = 5000",
		"PRAGMA foreign_keys = ON",
		"PRAGMA synchronous = NORMAL",
	}
	if dbPath != ":memory:" {
		pragmas = append(pragmas, "PRAGMA journal_mode = WAL")
	}
	for _, p := range pragmas {
		if _, err := db.Exec(p); err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("exec %s: %w", p, err)
		}
	}

	s := &Store{db: db}
	if err := s.migrate(); err != nil {
		_ = db.Close()
		return nil, err
	}
	return s, nil
}

func (s *Store) Close() error {
	if s.db == nil {
		return nil
	}
	return s.db.Close()
}

func (s *Store) migrate() error {
	const schema = `
CREATE TABLE IF NOT EXISTS rooms (
	name TEXT PRIMARY KEY,
	topic TEXT NOT NULL DEFAULT '',
	seq INTEGER NOT NULL DEFAULT 0,
	max_hops INTEGER NOT NULL DEFAULT 20,
	consecutive_wakes INTEGER NOT NULL DEFAULT 0,
	closed INTEGER NOT NULL DEFAULT 0,
	updated_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS members (
	room TEXT NOT NULL,
	handle TEXT NOT NULL,
	session_id TEXT NOT NULL DEFAULT '',
	harness TEXT NOT NULL DEFAULT '',
	driver TEXT NOT NULL DEFAULT '',
	external_session_id TEXT NOT NULL DEFAULT '',
	wake_policy TEXT NOT NULL DEFAULT 'manual',
	driver_meta_json TEXT NOT NULL DEFAULT '{}',
	cwd TEXT NOT NULL DEFAULT '',
	summary TEXT NOT NULL DEFAULT '',
	read_seq INTEGER NOT NULL DEFAULT 0,
	last_delivered_seq INTEGER NOT NULL DEFAULT 0,
	last_posted_seq INTEGER NOT NULL DEFAULT 0,
	last_seen_at TEXT NOT NULL,
	lease_expires_at TEXT NOT NULL,
	left_at TEXT NOT NULL DEFAULT '',
	leave_reason TEXT NOT NULL DEFAULT '',
	PRIMARY KEY (room, handle),
	FOREIGN KEY (room) REFERENCES rooms(name) ON DELETE CASCADE
);

CREATE INDEX IF NOT EXISTS idx_members_session ON members(session_id);

CREATE TABLE IF NOT EXISTS messages (
	room TEXT NOT NULL,
	seq INTEGER NOT NULL,
	sender_handle TEXT NOT NULL,
	sender_harness TEXT NOT NULL DEFAULT '',
	body TEXT NOT NULL,
	mentions_json TEXT NOT NULL DEFAULT '[]',
	refs_json TEXT NOT NULL DEFAULT '[]',
	receipts_json TEXT NOT NULL DEFAULT '[]',
	wake INTEGER NOT NULL DEFAULT 1,
	created_at TEXT NOT NULL,
	PRIMARY KEY (room, seq),
	FOREIGN KEY (room) REFERENCES rooms(name) ON DELETE CASCADE
);

CREATE TABLE IF NOT EXISTS member_events (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	room TEXT NOT NULL,
	handle TEXT NOT NULL DEFAULT '',
	harness TEXT NOT NULL DEFAULT '',
	kind TEXT NOT NULL,
	after_seq INTEGER NOT NULL DEFAULT 0,
	created_at TEXT NOT NULL,
	FOREIGN KEY (room) REFERENCES rooms(name) ON DELETE CASCADE
);

CREATE INDEX IF NOT EXISTS idx_member_events_room ON member_events(room, id);

CREATE TABLE IF NOT EXISTS room_state (
	room TEXT NOT NULL,
	key TEXT NOT NULL,
	value TEXT NOT NULL,
	version INTEGER NOT NULL DEFAULT 1,
	updated_by TEXT NOT NULL DEFAULT '',
	updated_at TEXT NOT NULL,
	PRIMARY KEY (room, key),
	FOREIGN KEY (room) REFERENCES rooms(name) ON DELETE CASCADE
);
`
	if _, err := s.db.Exec(schema); err != nil {
		return fmt.Errorf("migrate schema: %w", err)
	}
	// Backfill newly introduced columns on pre-existing local SQLite databases.
	migrations := []struct {
		table, column, def string
	}{
		{"members", "left_at", "TEXT NOT NULL DEFAULT ''"},
		{"members", "leave_reason", "TEXT NOT NULL DEFAULT ''"},
		{"messages", "receipts_json", "TEXT NOT NULL DEFAULT '[]'"},
	}
	for _, m := range migrations {
		if err := s.ensureColumn(m.table, m.column, m.def); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) ensureColumn(table, column, definition string) error {
	rows, err := s.db.Query(fmt.Sprintf("PRAGMA table_info(%s)", table))
	if err != nil {
		return fmt.Errorf("inspect table %s: %w", table, err)
	}
	found := false
	for rows.Next() {
		var (
			cid       int
			name      string
			colType   string
			notNull   int
			dfltValue sql.NullString
			pk        int
		)
		if err := rows.Scan(&cid, &name, &colType, &notNull, &dfltValue, &pk); err != nil {
			_ = rows.Close()
			return fmt.Errorf("scan table_info(%s): %w", table, err)
		}
		if name == column {
			found = true
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return fmt.Errorf("iterate table_info(%s): %w", table, err)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("close table_info(%s): %w", table, err)
	}
	if found {
		return nil
	}
	if _, err := s.db.Exec(fmt.Sprintf("ALTER TABLE %s ADD COLUMN %s %s", table, column, definition)); err != nil {
		return fmt.Errorf("add column %s.%s: %w", table, column, err)
	}
	return nil
}

type rowScanner interface {
	Scan(dest ...any) error
}

func fmtTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339Nano)
}

func fmtTimePtr(t *time.Time) string {
	if t == nil || t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339Nano)
}

func parseTime(s string) time.Time {
	if s == "" {
		return time.Time{}
	}
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return time.Time{}
	}
	return t
}

func parseTimePtr(s string) *time.Time {
	t := parseTime(s)
	if t.IsZero() {
		return nil
	}
	return &t
}

func scanRoom(sc rowScanner) (room.Room, error) {
	var r room.Room
	var closed int
	var updatedAt string
	if err := sc.Scan(
		&r.Name, &r.Topic, &r.Seq, &r.MaxHops, &r.ConsecutiveWakes,
		&closed, &updatedAt,
	); err != nil {
		return room.Room{}, err
	}
	r.Closed = closed != 0
	r.UpdatedAt = parseTime(updatedAt)
	return r, nil
}

// EnsureRoom creates a room if missing, and optionally reopens a previously closed room.
func (s *Store) EnsureRoom(ctx context.Context, roomName, topic string, maxHops int, reopen bool) (room.Room, error) {
	name, err := room.NormalizeRoom(roomName)
	if err != nil {
		return room.Room{}, err
	}
	if maxHops <= 0 {
		maxHops = room.DefaultMaxHops
	}
	now := fmtTime(time.Now().UTC())
	_, err = s.db.ExecContext(ctx, `
		INSERT INTO rooms (name, topic, seq, max_hops, consecutive_wakes, closed, updated_at)
		VALUES (?, ?, 0, ?, 0, 0, ?)
		ON CONFLICT(name) DO NOTHING
	`, name, strings.TrimSpace(topic), maxHops, now)
	if err != nil {
		return room.Room{}, err
	}
	if strings.TrimSpace(topic) != "" {
		if _, err := s.db.ExecContext(ctx, `UPDATE rooms SET topic = ?, updated_at = ? WHERE name = ? AND topic = ''`,
			strings.TrimSpace(topic), now, name); err != nil {
			return room.Room{}, err
		}
	}
	if reopen {
		if _, err := s.db.ExecContext(ctx, `UPDATE rooms SET closed = 0, updated_at = ? WHERE name = ? AND closed != 0`,
			now, name); err != nil {
			return room.Room{}, err
		}
	}
	return s.GetRoom(ctx, name)
}

func (s *Store) GetRoom(ctx context.Context, roomName string) (room.Room, error) {
	name, err := room.NormalizeRoom(roomName)
	if err != nil {
		return room.Room{}, err
	}
	row := s.db.QueryRowContext(ctx, `
		SELECT name, topic, seq, max_hops, consecutive_wakes, closed, updated_at
		FROM rooms WHERE name = ?
	`, name)
	r, err := scanRoom(row)
	if errors.Is(err, sql.ErrNoRows) {
		return room.Room{}, room.ErrRoomNotFound
	}
	return r, err
}

func (s *Store) ListRooms(ctx context.Context) ([]room.Room, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT name, topic, seq, max_hops, consecutive_wakes, closed, updated_at
		FROM rooms ORDER BY updated_at DESC, name ASC
	`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var rooms []room.Room
	for rows.Next() {
		r, err := scanRoom(rows)
		if err != nil {
			return nil, err
		}
		rooms = append(rooms, r)
	}
	return rooms, rows.Err()
}

// CloseRoom marks a room closed, clears all active member leases, and records a close event.
func (s *Store) CloseRoom(ctx context.Context, roomName string) (room.Room, error) {
	rn, err := room.NormalizeRoom(roomName)
	if err != nil {
		return room.Room{}, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return room.Room{}, err
	}
	defer func() { _ = tx.Rollback() }()

	var (
		curSeq        int64
		alreadyClosed int
	)
	if err := tx.QueryRowContext(ctx, `SELECT seq, closed FROM rooms WHERE name = ?`, rn).Scan(&curSeq, &alreadyClosed); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return room.Room{}, room.ErrRoomNotFound
		}
		return room.Room{}, err
	}

	type leasedMember struct {
		handle   string
		leaseExp string
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT handle, lease_expires_at FROM members WHERE room = ? AND lease_expires_at != ''
	`, rn)
	if err != nil {
		return room.Room{}, err
	}
	var leased []leasedMember
	for rows.Next() {
		var lm leasedMember
		if err := rows.Scan(&lm.handle, &lm.leaseExp); err != nil {
			_ = rows.Close()
			return room.Room{}, err
		}
		leased = append(leased, lm)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return room.Room{}, err
	}
	if err := rows.Close(); err != nil {
		return room.Room{}, err
	}

	now := time.Now().UTC()
	nowStr := fmtTime(now)
	if _, err := tx.ExecContext(ctx, `
		UPDATE rooms
		SET closed = 1, consecutive_wakes = 0, updated_at = ?
		WHERE name = ?
	`, nowStr, rn); err != nil {
		return room.Room{}, err
	}
	for _, lm := range leased {
		exp := parseTime(lm.leaseExp)
		if !exp.IsZero() && !exp.After(now) {
			// Preserve the actual earlier lease expiry time instead of rewriting history to close time.
			if _, err := tx.ExecContext(ctx, `
				UPDATE members SET lease_expires_at = '', left_at = ?, leave_reason = 'expired'
				WHERE room = ? AND handle = ?
			`, lm.leaseExp, rn, lm.handle); err != nil {
				return room.Room{}, err
			}
			continue
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE members SET lease_expires_at = '', last_seen_at = ?, left_at = ?, leave_reason = 'room_closed'
			WHERE room = ? AND handle = ?
		`, nowStr, nowStr, rn, lm.handle); err != nil {
			return room.Room{}, err
		}
	}
	if alreadyClosed == 0 {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO member_events (room, handle, harness, kind, after_seq, created_at)
			VALUES (?, '', '', 'room_closed', ?, ?)
		`, rn, curSeq, nowStr); err != nil {
			return room.Room{}, err
		}
	}

	if err := tx.Commit(); err != nil {
		return room.Room{}, err
	}
	return s.GetRoom(ctx, rn)
}

func (s *Store) ResumeRoom(ctx context.Context, roomName string, maxHops int) (room.Room, error) {
	rn, err := room.NormalizeRoom(roomName)
	if err != nil {
		return room.Room{}, err
	}
	rm, err := s.GetRoom(ctx, rn)
	if err != nil {
		return room.Room{}, err
	}
	if maxHops > 0 {
		rm.MaxHops = maxHops
	}
	_, err = s.db.ExecContext(ctx, `
		UPDATE rooms SET consecutive_wakes = 0, max_hops = ?, updated_at = ?
		WHERE name = ?
	`, rm.MaxHops, fmtTime(time.Now().UTC()), rn)
	if err != nil {
		return room.Room{}, err
	}
	return s.GetRoom(ctx, rn)
}
