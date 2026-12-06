package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	_ "github.com/ncruces/go-sqlite3/driver"

	"github.com/agentagora/agentagora/internal/config"
	"github.com/agentagora/agentagora/internal/model"
)

var (
	ErrRoomNotFound     = errors.New("room not found")
	ErrMemberNotFound   = errors.New("member not found")
	ErrHandleInUse      = errors.New("handle already active in room")
	ErrVersionConflict  = errors.New("state version conflict")
	ErrInvalidArgument  = errors.New("invalid argument")
)

var mentionRe = regexp.MustCompile(`(?i)(?:^|[\s(\[{"',;:])@([a-z0-9][a-z0-9._-]{0,63})`)

// Store manages durable SQLite state for AgentAgora.
type Store struct {
	db *sql.DB
}

// Open opens (and initializes) the SQLite database at dbPath. Use ":memory:" for tests.
func Open(dbPath string) (*Store, error) {
	dsn := dbPath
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
	// Serialize writes cleanly inside a single local daemon process.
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
	return s.ensureMemberColumns()
}

func (s *Store) ensureMemberColumns() error {
	rows, err := s.db.Query(`PRAGMA table_info(members)`)
	if err != nil {
		return err
	}
	existing := make(map[string]bool)
	for rows.Next() {
		var cid int
		var name, ctype string
		var notNull int
		var dflt sql.NullString
		var pk int
		if err := rows.Scan(&cid, &name, &ctype, &notNull, &dflt, &pk); err != nil {
			rows.Close()
			return err
		}
		existing[name] = true
	}
	rows.Close()

	additions := []struct{ col, ddl string }{
		{"driver", `ALTER TABLE members ADD COLUMN driver TEXT NOT NULL DEFAULT ''`},
		{"external_session_id", `ALTER TABLE members ADD COLUMN external_session_id TEXT NOT NULL DEFAULT ''`},
		{"wake_policy", `ALTER TABLE members ADD COLUMN wake_policy TEXT NOT NULL DEFAULT 'manual'`},
		{"driver_meta_json", `ALTER TABLE members ADD COLUMN driver_meta_json TEXT NOT NULL DEFAULT '{}'`},
	}
	for _, a := range additions {
		if !existing[a.col] {
			if _, err := s.db.Exec(a.ddl); err != nil {
				return fmt.Errorf("migrate column %s: %w", a.col, err)
			}
		}
	}
	return nil
}

func fmtTime(t time.Time) string { return t.UTC().Format(time.RFC3339Nano) }

func parseTime(s string) time.Time {
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return time.Time{}
	}
	return t
}

// ParseMentions extracts @mentions from body plus explicit mentions, deduplicated and normalized.
func ParseMentions(body string, explicit []string, senderHandle string) []string {
	seen := make(map[string]struct{})
	var out []string
	add := func(raw string, allowSelf bool) {
		s := strings.TrimSpace(raw)
		s = strings.TrimPrefix(s, "@")
		s = strings.ToLower(s)
		if s == "" {
			return
		}
		if s == senderHandle && !allowSelf {
			return
		}
		if _, ok := seen[s]; ok {
			return
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	for _, m := range explicit {
		add(m, true)
	}
	for _, match := range mentionRe.FindAllStringSubmatch(body, -1) {
		if len(match) >= 2 {
			add(match[1], false)
		}
	}
	return out
}

// EnsureRoom creates the room if it does not exist, or returns the existing room.
func (s *Store) EnsureRoom(ctx context.Context, roomName, topic string, maxHops int) (model.Room, error) {
	name, err := config.NormalizeRoom(roomName)
	if err != nil {
		return model.Room{}, fmt.Errorf("%w: %v", ErrInvalidArgument, err)
	}
	if maxHops <= 0 {
		maxHops = config.DefaultMaxHops
	}
	now := time.Now().UTC()
	_, err = s.db.ExecContext(ctx, `
		INSERT INTO rooms (name, topic, seq, max_hops, consecutive_wakes, loop_guard_paused, created_at, updated_at)
		VALUES (?, ?, 0, ?, 0, 0, ?, ?)
		ON CONFLICT(name) DO NOTHING
	`, name, strings.TrimSpace(topic), maxHops, fmtTime(now), fmtTime(now))
	if err != nil {
		return model.Room{}, err
	}
	if strings.TrimSpace(topic) != "" {
		_, _ = s.db.ExecContext(ctx, `UPDATE rooms SET topic = ?, updated_at = ? WHERE name = ? AND topic = ''`,
			strings.TrimSpace(topic), fmtTime(now), name)
	}
	return s.GetRoom(ctx, name)
}

func (s *Store) GetRoom(ctx context.Context, roomName string) (model.Room, error) {
	name, err := config.NormalizeRoom(roomName)
	if err != nil {
		return model.Room{}, fmt.Errorf("%w: %v", ErrInvalidArgument, err)
	}
	row := s.db.QueryRowContext(ctx, `
		SELECT name, topic, seq, max_hops, consecutive_wakes, loop_guard_paused, created_at, updated_at
		FROM rooms WHERE name = ?
	`, name)
	var r model.Room
	var paused int
	var createdAt, updatedAt string
	if err := row.Scan(&r.Name, &r.Topic, &r.Seq, &r.MaxHops, &r.ConsecutiveWakes, &paused, &createdAt, &updatedAt); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return model.Room{}, ErrRoomNotFound
		}
		return model.Room{}, err
	}
	r.LoopGuardPaused = paused != 0
	r.CreatedAt = parseTime(createdAt)
	r.UpdatedAt = parseTime(updatedAt)
	return r, nil
}

// ListRooms returns all rooms sorted by most recent activity.
func (s *Store) ListRooms(ctx context.Context) ([]model.Room, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT name, topic, seq, max_hops, consecutive_wakes, loop_guard_paused, created_at, updated_at
		FROM rooms ORDER BY updated_at DESC, name ASC
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var rooms []model.Room
	for rows.Next() {
		var r model.Room
		var paused int
		var createdAt, updatedAt string
		if err := rows.Scan(&r.Name, &r.Topic, &r.Seq, &r.MaxHops, &r.ConsecutiveWakes, &paused, &createdAt, &updatedAt); err != nil {
			return nil, err
		}
		r.LoopGuardPaused = paused != 0
		r.CreatedAt = parseTime(createdAt)
		r.UpdatedAt = parseTime(updatedAt)
		rooms = append(rooms, r)
	}
	return rooms, rows.Err()
}

// CountMessages returns the total message count in a room.
func (s *Store) CountMessages(ctx context.Context, room string) (int64, error) {
	var count int64
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM messages WHERE room = ?`, room).Scan(&count)
	return count, err
}

// JoinRoom joins or refreshes a member's presence in a room, creating the room if needed.
func (s *Store) JoinRoom(ctx context.Context, req model.JoinRoomRequest, isWaiting func(room, handle string) bool) (model.Room, model.Member, error) {
	roomName, err := config.NormalizeRoom(req.Room)
	if err != nil {
		return model.Room{}, model.Member{}, fmt.Errorf("%w: %v", ErrInvalidArgument, err)
	}
	handle, err := config.NormalizeHandle(req.Handle)
	if err != nil {
		return model.Room{}, model.Member{}, fmt.Errorf("%w: %v", ErrInvalidArgument, err)
	}

	room, err := s.EnsureRoom(ctx, roomName, req.Topic, req.MaxHops)
	if err != nil {
		return model.Room{}, model.Member{}, err
	}
	if req.MaxHops > 0 && req.MaxHops != room.MaxHops {
		_, _ = s.db.ExecContext(ctx, `UPDATE rooms SET max_hops = ?, updated_at = ? WHERE name = ?`,
			req.MaxHops, fmtTime(time.Now().UTC()), roomName)
		room.MaxHops = req.MaxHops
	}

	now := time.Now().UTC()
	leaseExp := now.Add(config.DefaultLease)

	existing, err := s.GetMember(ctx, roomName, handle)
	if err != nil && !errors.Is(err, ErrMemberNotFound) {
		return model.Room{}, model.Member{}, err
	}

	if err == nil {
		// Check whether handle is held by another live session.
		stillLive := !existing.Offline && (existing.LeaseExpiresAt.After(now) || (isWaiting != nil && isWaiting(roomName, handle)))
		if stillLive && !req.Force && req.SessionID != "" && existing.SessionID != "" && existing.SessionID != req.SessionID {
			return model.Room{}, model.Member{}, fmt.Errorf("%w: handle %q is already active in room %q (harness=%q, cwd=%q); pick another handle or pass force=true",
				ErrHandleInUse, handle, roomName, existing.Harness, existing.CWD)
		}

		harness := req.Harness
		if harness == "" {
			harness = existing.Harness
		}
		cwd := req.CWD
		if cwd == "" {
			cwd = existing.CWD
		}
		branch := req.Branch
		if branch == "" {
			branch = existing.Branch
		}
		summary := req.Summary
		if summary == "" {
			summary = existing.Summary
		}
		sessionID := req.SessionID
		if sessionID == "" {
			sessionID = existing.SessionID
		}
		drv := strings.ToLower(strings.TrimSpace(req.Driver))
		if drv == "" {
			drv = existing.Driver
		}
		extSID := strings.TrimSpace(req.ExternalSessionID)
		if extSID == "" {
			extSID = existing.ExternalSessionID
		}
		wakePol := normalizeWakePolicy(req.WakePolicy, existing.WakePolicy)
		mergedMeta := make(map[string]string)
		for k, v := range existing.DriverMeta {
			mergedMeta[k] = v
		}
		for k, v := range req.DriverMeta {
			if v != "" {
				mergedMeta[k] = v
			}
		}
		metaJSON, _ := json.Marshal(mergedMeta)

		_, err = s.db.ExecContext(ctx, `
			UPDATE members
			SET session_id = ?, harness = ?, driver = ?, external_session_id = ?, wake_policy = ?, driver_meta_json = ?,
				cwd = ?, branch = ?, summary = ?,
				last_seen_at = ?, lease_expires_at = ?, offline = 0
			WHERE room = ? AND handle = ?
		`, sessionID, harness, drv, extSID, wakePol, string(metaJSON), cwd, branch, summary, fmtTime(now), fmtTime(leaseExp), roomName, handle)
		if err != nil {
			return model.Room{}, model.Member{}, err
		}
	} else {
		drv := strings.ToLower(strings.TrimSpace(req.Driver))
		extSID := strings.TrimSpace(req.ExternalSessionID)
		wakePol := normalizeWakePolicy(req.WakePolicy, "manual")
		meta := req.DriverMeta
		if meta == nil {
			meta = map[string]string{}
		}
		metaJSON, _ := json.Marshal(meta)

		_, err = s.db.ExecContext(ctx, `
			INSERT INTO members (
				room, handle, session_id, harness, driver, external_session_id, wake_policy, driver_meta_json,
				cwd, branch, summary,
				read_seq, acked_seq, last_delivered_seq, last_posted_seq,
				joined_at, last_seen_at, lease_expires_at, offline
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 0, 0, ?, ?, ?, 0)
		`, roomName, handle, req.SessionID, req.Harness, drv, extSID, wakePol, string(metaJSON),
			req.CWD, req.Branch, req.Summary,
			room.Seq, room.Seq, fmtTime(now), fmtTime(now), fmtTime(leaseExp))
		if err != nil {
			return model.Room{}, model.Member{}, err
		}
	}

	_, _ = s.db.ExecContext(ctx, `UPDATE rooms SET updated_at = ? WHERE name = ?`, fmtTime(now), roomName)
	member, err := s.GetMember(ctx, roomName, handle)
	if err != nil {
		return model.Room{}, model.Member{}, err
	}
	return room, member, nil
}

func normalizeWakePolicy(raw, fallback string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "auto":
		return "auto"
	case "manual":
		return "manual"
	default:
		if fallback == "auto" {
			return "auto"
		}
		return "manual"
	}
}

// SetMemberDriverBinding updates a member's driver/external_session_id/wake_policy/meta atomically.
func (s *Store) SetMemberDriverBinding(ctx context.Context, roomName, handle, drv, extSessionID, wakePolicy string, meta map[string]string) error {
	existing, err := s.GetMember(ctx, roomName, handle)
	if err != nil {
		return err
	}
	if drv == "" {
		drv = existing.Driver
	}
	if extSessionID == "" {
		extSessionID = existing.ExternalSessionID
	}
	wp := normalizeWakePolicy(wakePolicy, existing.WakePolicy)
	merged := make(map[string]string)
	for k, v := range existing.DriverMeta {
		merged[k] = v
	}
	for k, v := range meta {
		if v != "" {
			merged[k] = v
		}
	}
	metaJSON, _ := json.Marshal(merged)
	_, err = s.db.ExecContext(ctx, `
		UPDATE members SET driver = ?, external_session_id = ?, wake_policy = ?, driver_meta_json = ?
		WHERE room = ? AND handle = ?
	`, strings.ToLower(strings.TrimSpace(drv)), strings.TrimSpace(extSessionID), wp, string(metaJSON), roomName, handle)
	return err
}

func (s *Store) GetMember(ctx context.Context, roomName, handle string) (model.Member, error) {
	row := s.db.QueryRowContext(ctx, `
		SELECT room, handle, session_id, harness, driver, external_session_id, wake_policy, driver_meta_json,
			cwd, branch, summary,
			read_seq, acked_seq, last_delivered_seq, last_posted_seq,
			joined_at, last_seen_at, lease_expires_at, offline
		FROM members WHERE room = ? AND handle = ?
	`, roomName, handle)
	m, err := scanMember(row)
	if errors.Is(err, sql.ErrNoRows) {
		return model.Member{}, ErrMemberNotFound
	}
	return m, err
}

func (s *Store) ListMembers(ctx context.Context, roomName string) ([]model.Member, error) {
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
	defer rows.Close()

	var out []model.Member
	for rows.Next() {
		m, err := scanMember(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

type scanner interface {
	Scan(dest ...any) error
}

func scanMember(sc scanner) (model.Member, error) {
	var m model.Member
	var metaJSON, joinedAt, lastSeenAt, leaseExp string
	var offline int
	if err := sc.Scan(
		&m.Room, &m.Handle, &m.SessionID, &m.Harness, &m.Driver, &m.ExternalSessionID, &m.WakePolicy, &metaJSON,
		&m.CWD, &m.Branch, &m.Summary,
		&m.ReadSeq, &m.AckedSeq, &m.LastDeliveredSeq, &m.LastPostedSeq,
		&joinedAt, &lastSeenAt, &leaseExp, &offline,
	); err != nil {
		return model.Member{}, err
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

// TouchMember refreshes a member's last_seen_at and lease_expires_at (bringing them online if needed).
func (s *Store) TouchMember(ctx context.Context, roomName, handle string) error {
	now := time.Now().UTC()
	_, err := s.db.ExecContext(ctx, `
		UPDATE members SET last_seen_at = ?, lease_expires_at = ?, offline = 0
		WHERE room = ? AND handle = ?
	`, fmtTime(now), fmtTime(now.Add(config.DefaultLease)), roomName, handle)
	return err
}

// LeaveRoom marks a member offline and releases their active file claims in that room.
func (s *Store) LeaveRoom(ctx context.Context, roomName, handle string) (int, error) {
	rn, err := config.NormalizeRoom(roomName)
	if err != nil {
		return 0, fmt.Errorf("%w: %v", ErrInvalidArgument, err)
	}
	h, err := config.NormalizeHandle(handle)
	if err != nil {
		return 0, fmt.Errorf("%w: %v", ErrInvalidArgument, err)
	}
	now := time.Now().UTC()
	_, err = s.db.ExecContext(ctx, `
		UPDATE members SET offline = 1, last_seen_at = ? WHERE room = ? AND handle = ?
	`, fmtTime(now), rn, h)
	if err != nil {
		return 0, err
	}
	res, err := s.db.ExecContext(ctx, `DELETE FROM file_claims WHERE room = ? AND handle = ?`, rn, h)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	return int(n), nil
}

// DisconnectSession marks all memberships belonging to sessionID offline and releases their claims.
func (s *Store) DisconnectSession(ctx context.Context, sessionID string) ([]struct{ Room, Handle string }, error) {
	if strings.TrimSpace(sessionID) == "" {
		return nil, nil
	}
	rows, err := s.db.QueryContext(ctx, `SELECT room, handle FROM members WHERE session_id = ? AND offline = 0`, sessionID)
	if err != nil {
		return nil, err
	}
	var pairs []struct{ Room, Handle string }
	for rows.Next() {
		var p struct{ Room, Handle string }
		if err := rows.Scan(&p.Room, &p.Handle); err != nil {
			rows.Close()
			return nil, err
		}
		pairs = append(pairs, p)
	}
	rows.Close()

	now := time.Now().UTC()
	for _, p := range pairs {
		_, _ = s.db.ExecContext(ctx, `UPDATE members SET offline = 1, last_seen_at = ? WHERE room = ? AND handle = ?`,
			fmtTime(now), p.Room, p.Handle)
		_, _ = s.db.ExecContext(ctx, `DELETE FROM file_claims WHERE room = ? AND handle = ?`, p.Room, p.Handle)
	}
	return pairs, nil
}

// PostMessage persists a new message, updates room sequence & loop guard atomically.
func (s *Store) PostMessage(ctx context.Context, req model.PostMessageRequest) (model.Message, model.Room, bool, error) {
	roomName, err := config.NormalizeRoom(req.Room)
	if err != nil {
		return model.Message{}, model.Room{}, false, fmt.Errorf("%w: %v", ErrInvalidArgument, err)
	}
	handle, err := config.NormalizeHandle(req.Handle)
	if err != nil {
		return model.Message{}, model.Room{}, false, fmt.Errorf("%w: %v", ErrInvalidArgument, err)
	}
	body := strings.TrimSpace(req.Body)
	if body == "" {
		return model.Message{}, model.Room{}, false, fmt.Errorf("%w: message body cannot be empty", ErrInvalidArgument)
	}

	kind := strings.ToLower(strings.TrimSpace(req.Kind))
	if kind == "" {
		kind = "chat"
	}
	wake := true
	if req.Wake != nil {
		wake = *req.Wake
	}

	mentions := ParseMentions(body, req.Mentions, handle)
	mentionsJSON, _ := json.Marshal(mentions)
	refs := req.Refs
	if refs == nil {
		refs = []model.Ref{}
	}
	refsJSON, _ := json.Marshal(refs)

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return model.Message{}, model.Room{}, false, err
	}
	defer func() { _ = tx.Rollback() }()

	now := time.Now().UTC()
	// Auto-create room if posting directly (for CLI ergonomics).
	_, err = tx.ExecContext(ctx, `
		INSERT INTO rooms (name, topic, seq, max_hops, consecutive_wakes, loop_guard_paused, created_at, updated_at)
		VALUES (?, '', 0, ?, 0, 0, ?, ?)
		ON CONFLICT(name) DO NOTHING
	`, roomName, config.DefaultMaxHops, fmtTime(now), fmtTime(now))
	if err != nil {
		return model.Message{}, model.Room{}, false, err
	}

	var room model.Room
	var paused int
	var createdAt, updatedAt string
	err = tx.QueryRowContext(ctx, `
		SELECT name, topic, seq, max_hops, consecutive_wakes, loop_guard_paused, created_at, updated_at
		FROM rooms WHERE name = ?
	`, roomName).Scan(&room.Name, &room.Topic, &room.Seq, &room.MaxHops, &room.ConsecutiveWakes, &paused, &createdAt, &updatedAt)
	if err != nil {
		return model.Message{}, model.Room{}, false, err
	}
	room.LoopGuardPaused = paused != 0
	room.CreatedAt = parseTime(createdAt)
	room.UpdatedAt = now

	// Resolve sender harness from membership if not explicitly provided.
	senderHarness := req.Harness
	var existingHarness string
	err = tx.QueryRowContext(ctx, `SELECT harness FROM members WHERE room = ? AND handle = ?`, roomName, handle).Scan(&existingHarness)
	if errors.Is(err, sql.ErrNoRows) {
		// Auto-register member on post so pure CLI fallback works effortlessly.
		_, err = tx.ExecContext(ctx, `
			INSERT INTO members (
				room, handle, session_id, harness, cwd, branch, summary,
				read_seq, acked_seq, last_delivered_seq, last_posted_seq,
				joined_at, last_seen_at, lease_expires_at, offline
			) VALUES (?, ?, ?, ?, '', '', '', ?, ?, 0, 0, ?, ?, ?, 0)
		`, roomName, handle, req.SessionID, senderHarness, room.Seq, room.Seq, fmtTime(now), fmtTime(now), fmtTime(now.Add(config.DefaultLease)))
		if err != nil {
			return model.Message{}, model.Room{}, false, err
		}
	} else if err != nil {
		return model.Message{}, model.Room{}, false, err
	} else {
		if senderHarness == "" {
			senderHarness = existingHarness
		}
	}

	if req.ResetLoopGuard {
		room.ConsecutiveWakes = 0
		room.LoopGuardPaused = false
	}

	room.Seq++
	suppressedByLoopGuard := false
	effectiveWake := wake
	if wake {
		if room.LoopGuardPaused {
			effectiveWake = false
			suppressedByLoopGuard = true
		} else {
			room.ConsecutiveWakes++
			if room.MaxHops > 0 && room.ConsecutiveWakes > room.MaxHops {
				room.LoopGuardPaused = true
				effectiveWake = false
				suppressedByLoopGuard = true
			}
		}
	}

	pausedInt := 0
	if room.LoopGuardPaused {
		pausedInt = 1
	}
	_, err = tx.ExecContext(ctx, `
		UPDATE rooms SET seq = ?, consecutive_wakes = ?, loop_guard_paused = ?, updated_at = ?
		WHERE name = ?
	`, room.Seq, room.ConsecutiveWakes, pausedInt, fmtTime(now), roomName)
	if err != nil {
		return model.Message{}, model.Room{}, false, err
	}

	wakeInt := 0
	if effectiveWake {
		wakeInt = 1
	}
	_, err = tx.ExecContext(ctx, `
		INSERT INTO messages (room, seq, thread_id, sender_handle, sender_harness, kind, body, mentions_json, refs_json, wake, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, roomName, room.Seq, strings.TrimSpace(req.ThreadID), handle, senderHarness, kind, body, string(mentionsJSON), string(refsJSON), wakeInt, fmtTime(now))
	if err != nil {
		return model.Message{}, model.Room{}, false, err
	}

	// Sender has implicitly seen up to their own message; advance last_posted_seq & lease.
	_, err = tx.ExecContext(ctx, `
		UPDATE members
		SET last_posted_seq = ?,
			read_seq = CASE WHEN read_seq < ? THEN ? ELSE read_seq END,
			acked_seq = CASE WHEN acked_seq < ? THEN ? ELSE acked_seq END,
			last_seen_at = ?,
			lease_expires_at = ?,
			offline = 0
		WHERE room = ? AND handle = ?
	`, room.Seq, room.Seq, room.Seq, room.Seq, room.Seq, fmtTime(now), fmtTime(now.Add(config.DefaultLease)), roomName, handle)
	if err != nil {
		return model.Message{}, model.Room{}, false, err
	}

	if err := tx.Commit(); err != nil {
		return model.Message{}, model.Room{}, false, err
	}

	msg := model.Message{
		Seq:           room.Seq,
		Room:          roomName,
		ThreadID:      strings.TrimSpace(req.ThreadID),
		SenderHandle:  handle,
		SenderHarness: senderHarness,
		Kind:          kind,
		Body:          body,
		Mentions:      mentions,
		Refs:          refs,
		Wake:          effectiveWake,
		CreatedAt:     now,
	}
	return msg, room, suppressedByLoopGuard, nil
}

// ReadMessages returns messages strictly after afterSeq, optionally filtered by thread_id.
func (s *Store) ReadMessages(ctx context.Context, roomName string, afterSeq int64, threadID string, limit int) ([]model.Message, int64, bool, error) {
	rn, err := config.NormalizeRoom(roomName)
	if err != nil {
		return nil, 0, false, fmt.Errorf("%w: %v", ErrInvalidArgument, err)
	}
	room, err := s.GetRoom(ctx, rn)
	if err != nil {
		return nil, 0, false, err
	}
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}

	var rows *sql.Rows
	if strings.TrimSpace(threadID) != "" {
		rows, err = s.db.QueryContext(ctx, `
			SELECT seq, room, thread_id, sender_handle, sender_harness, kind, body, mentions_json, refs_json, wake, created_at
			FROM messages
			WHERE room = ? AND seq > ? AND thread_id = ?
			ORDER BY seq ASC
			LIMIT ?
		`, rn, afterSeq, strings.TrimSpace(threadID), limit+1)
	} else {
		rows, err = s.db.QueryContext(ctx, `
			SELECT seq, room, thread_id, sender_handle, sender_harness, kind, body, mentions_json, refs_json, wake, created_at
			FROM messages
			WHERE room = ? AND seq > ?
			ORDER BY seq ASC
			LIMIT ?
		`, rn, afterSeq, limit+1)
	}
	if err != nil {
		return nil, room.Seq, false, err
	}
	defer rows.Close()

	var msgs []model.Message
	for rows.Next() {
		m, err := scanMessage(rows)
		if err != nil {
			return nil, room.Seq, false, err
		}
		msgs = append(msgs, m)
	}
	if err := rows.Err(); err != nil {
		return nil, room.Seq, false, err
	}
	hasMore := false
	if len(msgs) > limit {
		hasMore = true
		msgs = msgs[:limit]
	}
	return msgs, room.Seq, hasMore, nil
}

// RecentMessages returns the last N messages in ascending seq order.
func (s *Store) RecentMessages(ctx context.Context, roomName string, limit int) ([]model.Message, error) {
	if limit <= 0 {
		limit = 15
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT seq, room, thread_id, sender_handle, sender_harness, kind, body, mentions_json, refs_json, wake, created_at
		FROM messages
		WHERE room = ?
		ORDER BY seq DESC
		LIMIT ?
	`, roomName, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var msgs []model.Message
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

func scanMessage(sc scanner) (model.Message, error) {
	var m model.Message
	var mentionsJSON, refsJSON, createdAt string
	var wake int
	if err := sc.Scan(
		&m.Seq, &m.Room, &m.ThreadID, &m.SenderHandle, &m.SenderHarness,
		&m.Kind, &m.Body, &mentionsJSON, &refsJSON, &wake, &createdAt,
	); err != nil {
		return model.Message{}, err
	}
	_ = json.Unmarshal([]byte(mentionsJSON), &m.Mentions)
	_ = json.Unmarshal([]byte(refsJSON), &m.Refs)
	m.Wake = wake != 0
	m.CreatedAt = parseTime(createdAt)
	return m, nil
}

// AdvanceCursor updates a member's read_seq (and acked_seq if ack=true) and optionally marks last_delivered_seq.
func (s *Store) AdvanceCursor(ctx context.Context, roomName, handle string, seq int64, ack, delivered bool) error {
	now := time.Now().UTC()
	if ack && delivered {
		_, err := s.db.ExecContext(ctx, `
			UPDATE members
			SET read_seq = CASE WHEN read_seq < ? THEN ? ELSE read_seq END,
				acked_seq = CASE WHEN acked_seq < ? THEN ? ELSE acked_seq END,
				last_delivered_seq = CASE WHEN last_delivered_seq < ? THEN ? ELSE last_delivered_seq END,
				last_seen_at = ?, lease_expires_at = ?, offline = 0
			WHERE room = ? AND handle = ?
		`, seq, seq, seq, seq, seq, seq, fmtTime(now), fmtTime(now.Add(config.DefaultLease)), roomName, handle)
		return err
	}
	if ack {
		_, err := s.db.ExecContext(ctx, `
			UPDATE members
			SET read_seq = CASE WHEN read_seq < ? THEN ? ELSE read_seq END,
				acked_seq = CASE WHEN acked_seq < ? THEN ? ELSE acked_seq END,
				last_seen_at = ?, lease_expires_at = ?, offline = 0
			WHERE room = ? AND handle = ?
		`, seq, seq, seq, seq, fmtTime(now), fmtTime(now.Add(config.DefaultLease)), roomName, handle)
		return err
	}
	_, err := s.db.ExecContext(ctx, `
		UPDATE members
		SET read_seq = CASE WHEN read_seq < ? THEN ? ELSE read_seq END,
			last_seen_at = ?, lease_expires_at = ?, offline = 0
		WHERE room = ? AND handle = ?
	`, seq, seq, fmtTime(now), fmtTime(now.Add(config.DefaultLease)), roomName, handle)
	return err
}

// ResumeRoom resets loop_guard_paused and consecutive_wakes (optionally updating max_hops).
func (s *Store) ResumeRoom(ctx context.Context, roomName string, maxHops int) (model.Room, error) {
	rn, err := config.NormalizeRoom(roomName)
	if err != nil {
		return model.Room{}, fmt.Errorf("%w: %v", ErrInvalidArgument, err)
	}
	room, err := s.GetRoom(ctx, rn)
	if err != nil {
		return model.Room{}, err
	}
	if maxHops > 0 {
		room.MaxHops = maxHops
	}
	now := time.Now().UTC()
	_, err = s.db.ExecContext(ctx, `
		UPDATE rooms SET consecutive_wakes = 0, loop_guard_paused = 0, max_hops = ?, updated_at = ?
		WHERE name = ?
	`, room.MaxHops, fmtTime(now), rn)
	if err != nil {
		return model.Room{}, err
	}
	return s.GetRoom(ctx, rn)
}

// --- Shared Blackboard State ---

func (s *Store) ListState(ctx context.Context, roomName string) ([]model.StateEntry, error) {
	rn, err := config.NormalizeRoom(roomName)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidArgument, err)
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT room, key, value, version, updated_by, updated_at
		FROM room_state WHERE room = ? ORDER BY key ASC
	`, rn)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []model.StateEntry
	for rows.Next() {
		var e model.StateEntry
		var updatedAt string
		if err := rows.Scan(&e.Room, &e.Key, &e.Value, &e.Version, &e.UpdatedBy, &updatedAt); err != nil {
			return nil, err
		}
		e.UpdatedAt = parseTime(updatedAt)
		out = append(out, e)
	}
	return out, rows.Err()
}

func (s *Store) GetState(ctx context.Context, roomName, key string) (*model.StateEntry, error) {
	rn, err := config.NormalizeRoom(roomName)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidArgument, err)
	}
	var e model.StateEntry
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

// SetState writes a shared blackboard entry with optional optimistic locking (expectedVersion).
func (s *Store) SetState(ctx context.Context, roomName, key, value, updatedBy string, expectedVersion *int64) (model.StateEntry, error) {
	rn, err := config.NormalizeRoom(roomName)
	if err != nil {
		return model.StateEntry{}, fmt.Errorf("%w: %v", ErrInvalidArgument, err)
	}
	k := strings.TrimSpace(key)
	if k == "" {
		return model.StateEntry{}, fmt.Errorf("%w: state key cannot be empty", ErrInvalidArgument)
	}
	if _, err := s.EnsureRoom(ctx, rn, "", 0); err != nil {
		return model.StateEntry{}, err
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return model.StateEntry{}, err
	}
	defer func() { _ = tx.Rollback() }()

	var curVersion int64
	err = tx.QueryRowContext(ctx, `SELECT version FROM room_state WHERE room = ? AND key = ?`, rn, k).Scan(&curVersion)
	exists := true
	if errors.Is(err, sql.ErrNoRows) {
		exists = false
		curVersion = 0
	} else if err != nil {
		return model.StateEntry{}, err
	}

	if expectedVersion != nil && *expectedVersion != curVersion {
		return model.StateEntry{}, fmt.Errorf("%w: key %q has version %d, expected %d", ErrVersionConflict, k, curVersion, *expectedVersion)
	}

	now := time.Now().UTC()
	nextVersion := curVersion + 1
	if !exists {
		_, err = tx.ExecContext(ctx, `
			INSERT INTO room_state (room, key, value, version, updated_by, updated_at)
			VALUES (?, ?, ?, ?, ?, ?)
		`, rn, k, value, nextVersion, updatedBy, fmtTime(now))
	} else {
		_, err = tx.ExecContext(ctx, `
			UPDATE room_state SET value = ?, version = ?, updated_by = ?, updated_at = ?
			WHERE room = ? AND key = ?
		`, value, nextVersion, updatedBy, fmtTime(now), rn, k)
	}
	if err != nil {
		return model.StateEntry{}, err
	}
	_, _ = tx.ExecContext(ctx, `UPDATE rooms SET updated_at = ? WHERE name = ?`, fmtTime(now), rn)
	if err := tx.Commit(); err != nil {
		return model.StateEntry{}, err
	}
	return model.StateEntry{
		Room:      rn,
		Key:       k,
		Value:     value,
		Version:   nextVersion,
		UpdatedBy: updatedBy,
		UpdatedAt: now,
	}, nil
}

func (s *Store) DeleteState(ctx context.Context, roomName, key string) (bool, error) {
	rn, err := config.NormalizeRoom(roomName)
	if err != nil {
		return false, fmt.Errorf("%w: %v", ErrInvalidArgument, err)
	}
	res, err := s.db.ExecContext(ctx, `DELETE FROM room_state WHERE room = ? AND key = ?`, rn, strings.TrimSpace(key))
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

// --- Advisory File Claims ---

func (s *Store) pruneExpiredClaims(ctx context.Context, roomName string) {
	_, _ = s.db.ExecContext(ctx, `DELETE FROM file_claims WHERE room = ? AND expires_at <= ?`,
		roomName, fmtTime(time.Now().UTC()))
}

func (s *Store) ListFileClaims(ctx context.Context, roomName string) ([]model.FileClaim, error) {
	rn, err := config.NormalizeRoom(roomName)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidArgument, err)
	}
	s.pruneExpiredClaims(ctx, rn)

	rows, err := s.db.QueryContext(ctx, `
		SELECT id, room, handle, pattern, reason, created_at, expires_at
		FROM file_claims WHERE room = ? ORDER BY pattern ASC, handle ASC
	`, rn)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []model.FileClaim
	for rows.Next() {
		var c model.FileClaim
		var createdAt, expiresAt string
		if err := rows.Scan(&c.ID, &c.Room, &c.Handle, &c.Pattern, &c.Reason, &createdAt, &expiresAt); err != nil {
			return nil, err
		}
		c.CreatedAt = parseTime(createdAt)
		c.ExpiresAt = parseTime(expiresAt)
		out = append(out, c)
	}
	return out, rows.Err()
}

// ClaimFiles creates or renews advisory file claims and reports overlaps held by other members.
func (s *Store) ClaimFiles(ctx context.Context, roomName, handle string, patterns []string, reason string, ttlSeconds int) ([]model.FileClaim, []model.FileClaimConflict, error) {
	rn, err := config.NormalizeRoom(roomName)
	if err != nil {
		return nil, nil, fmt.Errorf("%w: %v", ErrInvalidArgument, err)
	}
	h, err := config.NormalizeHandle(handle)
	if err != nil {
		return nil, nil, fmt.Errorf("%w: %v", ErrInvalidArgument, err)
	}
	if _, err := s.EnsureRoom(ctx, rn, "", 0); err != nil {
		return nil, nil, err
	}
	if ttlSeconds <= 0 {
		ttlSeconds = 600 // 10 minutes default
	}
	if ttlSeconds > 86400 {
		ttlSeconds = 86400
	}

	existing, err := s.ListFileClaims(ctx, rn)
	if err != nil {
		return nil, nil, err
	}

	now := time.Now().UTC()
	exp := now.Add(time.Duration(ttlSeconds) * time.Second)
	var conflicts []model.FileClaimConflict

	for _, raw := range patterns {
		pat := config.NormalizePattern(raw)
		if pat == "" {
			continue
		}
		for _, ex := range existing {
			if ex.Handle != h && PatternsOverlap(pat, ex.Pattern) {
				conflicts = append(conflicts, model.FileClaimConflict{
					RequestedPattern: pat,
					ExistingClaim:    ex,
				})
			}
		}
		_, err := s.db.ExecContext(ctx, `
			INSERT INTO file_claims (room, handle, pattern, reason, created_at, expires_at)
			VALUES (?, ?, ?, ?, ?, ?)
			ON CONFLICT(room, handle, pattern) DO UPDATE SET reason = excluded.reason, expires_at = excluded.expires_at
		`, rn, h, pat, strings.TrimSpace(reason), fmtTime(now), fmtTime(exp))
		if err != nil {
			return nil, nil, err
		}
	}

	all, err := s.ListFileClaims(ctx, rn)
	if err != nil {
		return nil, nil, err
	}
	return all, conflicts, nil
}

// ReleaseFiles releases specific patterns (or all claims by handle if patterns is empty).
func (s *Store) ReleaseFiles(ctx context.Context, roomName, handle string, patterns []string) (int, error) {
	rn, err := config.NormalizeRoom(roomName)
	if err != nil {
		return 0, fmt.Errorf("%w: %v", ErrInvalidArgument, err)
	}
	h, err := config.NormalizeHandle(handle)
	if err != nil {
		return 0, fmt.Errorf("%w: %v", ErrInvalidArgument, err)
	}
	if len(patterns) == 0 {
		res, err := s.db.ExecContext(ctx, `DELETE FROM file_claims WHERE room = ? AND handle = ?`, rn, h)
		if err != nil {
			return 0, err
		}
		n, _ := res.RowsAffected()
		return int(n), nil
	}
	total := 0
	for _, raw := range patterns {
		pat := config.NormalizePattern(raw)
		if pat == "" {
			continue
		}
		res, err := s.db.ExecContext(ctx, `DELETE FROM file_claims WHERE room = ? AND handle = ? AND pattern = ?`, rn, h, pat)
		if err != nil {
			return total, err
		}
		n, _ := res.RowsAffected()
		total += int(n)
	}
	return total, nil
}
