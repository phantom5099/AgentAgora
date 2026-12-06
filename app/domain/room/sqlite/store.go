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
	loop_guard_paused INTEGER NOT NULL DEFAULT 0,
	closed INTEGER NOT NULL DEFAULT 0,
	closed_at TEXT NOT NULL DEFAULT '',
	closed_by TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL,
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
	branch TEXT NOT NULL DEFAULT '',
	summary TEXT NOT NULL DEFAULT '',
	read_seq INTEGER NOT NULL DEFAULT 0,
	acked_seq INTEGER NOT NULL DEFAULT 0,
	last_delivered_seq INTEGER NOT NULL DEFAULT 0,
	last_posted_seq INTEGER NOT NULL DEFAULT 0,
	joined_at TEXT NOT NULL,
	last_seen_at TEXT NOT NULL,
	lease_expires_at TEXT NOT NULL,
	offline INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY (room, handle),
	FOREIGN KEY (room) REFERENCES rooms(name) ON DELETE CASCADE
);

CREATE INDEX IF NOT EXISTS idx_members_session ON members(session_id);

CREATE TABLE IF NOT EXISTS messages (
	room TEXT NOT NULL,
	seq INTEGER NOT NULL,
	thread_id TEXT NOT NULL DEFAULT '',
	sender_handle TEXT NOT NULL,
	sender_harness TEXT NOT NULL DEFAULT '',
	kind TEXT NOT NULL DEFAULT 'chat',
	body TEXT NOT NULL,
	mentions_json TEXT NOT NULL DEFAULT '[]',
	refs_json TEXT NOT NULL DEFAULT '[]',
	wake INTEGER NOT NULL DEFAULT 1,
	created_at TEXT NOT NULL,
	PRIMARY KEY (room, seq),
	FOREIGN KEY (room) REFERENCES rooms(name) ON DELETE CASCADE
);

CREATE INDEX IF NOT EXISTS idx_messages_room_thread ON messages(room, thread_id, seq);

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

CREATE TABLE IF NOT EXISTS file_claims (
	id INTEGER PRIMARY KEY AUTOINCREMENT,
	room TEXT NOT NULL,
	handle TEXT NOT NULL,
	pattern TEXT NOT NULL,
	reason TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL,
	expires_at TEXT NOT NULL,
	UNIQUE (room, handle, pattern),
	FOREIGN KEY (room) REFERENCES rooms(name) ON DELETE CASCADE
);

CREATE INDEX IF NOT EXISTS idx_file_claims_room_exp ON file_claims(room, expires_at);
`
	if _, err := s.db.Exec(schema); err != nil {
		return fmt.Errorf("migrate schema: %w", err)
	}
	if err := s.ensureColumns("rooms", []colDef{
		{"closed", `ALTER TABLE rooms ADD COLUMN closed INTEGER NOT NULL DEFAULT 0`},
		{"closed_at", `ALTER TABLE rooms ADD COLUMN closed_at TEXT NOT NULL DEFAULT ''`},
		{"closed_by", `ALTER TABLE rooms ADD COLUMN closed_by TEXT NOT NULL DEFAULT ''`},
	}); err != nil {
		return err
	}
	return s.ensureColumns("members", []colDef{
		{"driver", `ALTER TABLE members ADD COLUMN driver TEXT NOT NULL DEFAULT ''`},
		{"external_session_id", `ALTER TABLE members ADD COLUMN external_session_id TEXT NOT NULL DEFAULT ''`},
		{"wake_policy", `ALTER TABLE members ADD COLUMN wake_policy TEXT NOT NULL DEFAULT 'manual'`},
		{"driver_meta_json", `ALTER TABLE members ADD COLUMN driver_meta_json TEXT NOT NULL DEFAULT '{}'`},
	})
}

type colDef struct {
	col string
	ddl string
}

func (s *Store) ensureColumns(table string, additions []colDef) error {
	rows, err := s.db.Query(`PRAGMA table_info(` + table + `)`)
	if err != nil {
		return err
	}
	existing := make(map[string]bool)
	for rows.Next() {
		var cid, notNull, pk int
		var name, ctype string
		var dflt sql.NullString
		if err := rows.Scan(&cid, &name, &ctype, &notNull, &dflt, &pk); err != nil {
			_ = rows.Close()
			return err
		}
		existing[name] = true
	}
	_ = rows.Close()

	for _, a := range additions {
		if !existing[a.col] {
			if _, err := s.db.Exec(a.ddl); err != nil {
				return fmt.Errorf("migrate %s.%s: %w", table, a.col, err)
			}
		}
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

func scanRoom(sc rowScanner) (room.Room, error) {
	var r room.Room
	var paused, closed int
	var closedAt, createdAt, updatedAt string
	if err := sc.Scan(
		&r.Name, &r.Topic, &r.Seq, &r.MaxHops, &r.ConsecutiveWakes,
		&paused, &closed, &closedAt, &r.ClosedBy, &createdAt, &updatedAt,
	); err != nil {
		return room.Room{}, err
	}
	r.LoopGuardPaused = paused != 0
	r.Closed = closed != 0
	if ct := parseTime(closedAt); !ct.IsZero() {
		r.ClosedAt = &ct
	}
	r.CreatedAt = parseTime(createdAt)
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
		INSERT INTO rooms (name, topic, seq, max_hops, consecutive_wakes, loop_guard_paused, closed, closed_at, closed_by, created_at, updated_at)
		VALUES (?, ?, 0, ?, 0, 0, 0, '', '', ?, ?)
		ON CONFLICT(name) DO NOTHING
	`, name, strings.TrimSpace(topic), maxHops, now, now)
	if err != nil {
		return room.Room{}, err
	}
	if strings.TrimSpace(topic) != "" {
		_, _ = s.db.ExecContext(ctx, `UPDATE rooms SET topic = ?, updated_at = ? WHERE name = ? AND topic = ''`,
			strings.TrimSpace(topic), now, name)
	}
	if reopen {
		_, _ = s.db.ExecContext(ctx, `UPDATE rooms SET closed = 0, closed_at = '', closed_by = '', updated_at = ? WHERE name = ? AND closed != 0`,
			now, name)
	}
	return s.GetRoom(ctx, name)
}

func (s *Store) GetRoom(ctx context.Context, roomName string) (room.Room, error) {
	name, err := room.NormalizeRoom(roomName)
	if err != nil {
		return room.Room{}, err
	}
	row := s.db.QueryRowContext(ctx, `
		SELECT name, topic, seq, max_hops, consecutive_wakes, loop_guard_paused, closed, closed_at, closed_by, created_at, updated_at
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
		SELECT name, topic, seq, max_hops, consecutive_wakes, loop_guard_paused, closed, closed_at, closed_by, created_at, updated_at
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

func (s *Store) CountMessages(ctx context.Context, roomName string) (int64, error) {
	var count int64
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM messages WHERE room = ?`, roomName).Scan(&count)
	return count, err
}

// CloseRoom marks a room closed, sets all its members offline, and clears active file claims.
func (s *Store) CloseRoom(ctx context.Context, roomName, closedBy string) (room.Room, int, error) {
	rn, err := room.NormalizeRoom(roomName)
	if err != nil {
		return room.Room{}, 0, err
	}
	if _, err := s.GetRoom(ctx, rn); err != nil {
		return room.Room{}, 0, err
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return room.Room{}, 0, err
	}
	defer func() { _ = tx.Rollback() }()

	now := fmtTime(time.Now().UTC())
	if _, err := tx.ExecContext(ctx, `
		UPDATE rooms
		SET closed = 1, closed_at = ?, closed_by = ?, consecutive_wakes = 0, loop_guard_paused = 0, updated_at = ?
		WHERE name = ?
	`, now, closedBy, now, rn); err != nil {
		return room.Room{}, 0, err
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE members SET offline = 1, lease_expires_at = '', last_seen_at = ? WHERE room = ?
	`, now, rn); err != nil {
		return room.Room{}, 0, err
	}
	res, err := tx.ExecContext(ctx, `DELETE FROM file_claims WHERE room = ?`, rn)
	if err != nil {
		return room.Room{}, 0, err
	}
	released, _ := res.RowsAffected()

	if err := tx.Commit(); err != nil {
		return room.Room{}, 0, err
	}
	rm, err := s.GetRoom(ctx, rn)
	return rm, int(released), err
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
		UPDATE rooms SET consecutive_wakes = 0, loop_guard_paused = 0, max_hops = ?, updated_at = ?
		WHERE name = ?
	`, rm.MaxHops, fmtTime(time.Now().UTC()), rn)
	if err != nil {
		return room.Room{}, err
	}
	return s.GetRoom(ctx, rn)
}
