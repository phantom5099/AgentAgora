// Package sqlite 基于纯 Go SQLite（WAL 模式）实现 room.Store 持久化适配器。
//
// 独占设计秘密：
//   - 单连接串行化（MaxOpenConns(1)）与 WAL / busy_timeout 参数配置，消除本地 SQLITE_BUSY 竞争；
//   - 幂等建表与旧版数据库渐进补列迁移；
//   - 房间、成员租约、消息序号与黑板乐观锁的事务落盘契约。
package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	_ "github.com/ncruces/go-sqlite3/driver"

	"github.com/phantom5099/AgentAgora/app/domain/room"
)

// Store 管理协同房间的单连接串行化 SQLite 持久化存储。
type Store struct {
	// db 为受限于单连接（MaxOpenConns=1）的 SQLite 数据库句柄，调用期间须在关闭 rows 后再发起后续查询以防自死锁。
	db *sql.DB
}

// Open 打开并自动迁移 dbPath 处的 SQLite 数据库；传入 ":memory:" 时创建隔离内存库供测试使用。
func Open(ctx context.Context, dbPath string) (*Store, error) {
	var dsn string
	if dbPath == ":memory:" {
		dsn = "file::memory:?cache=shared"
	} else {
		abs, err := filepath.Abs(dbPath)
		if err != nil {
			return nil, fmt.Errorf("resolve db path: %w", err)
		}
		if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
			return nil, fmt.Errorf("create sqlite parent dir: %w", err)
		}
		dsn = abs
	}

	db, err := sql.Open("sqlite3", dsn)
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}
	// 单连接串行化本地守护进程内全部写入，避免并发事务触发 SQLITE_BUSY 锁竞争。
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)

	if err := db.PingContext(ctx); err != nil {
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
		if _, err := db.ExecContext(ctx, p); err != nil {
			_ = db.Close()
			return nil, fmt.Errorf("exec %s: %w", p, err)
		}
	}

	s := &Store{db: db}
	if err := s.migrate(ctx); err != nil {
		_ = db.Close()
		return nil, err
	}
	return s, nil
}

// Close 关闭底层 SQLite 数据库连接，句柄为空时安全返回 nil。
func (s *Store) Close() error {
	if s.db == nil {
		return nil
	}
	return s.db.Close()
}

// migrate 幂等创建核心表结构与索引，并为存量旧数据库补齐新增字段。
func (s *Store) migrate(ctx context.Context) error {
	const schema = `
CREATE TABLE IF NOT EXISTS rooms (
	name TEXT PRIMARY KEY,
	topic TEXT NOT NULL DEFAULT '',
	seq INTEGER NOT NULL DEFAULT 0,
	state_seq INTEGER NOT NULL DEFAULT 0,
	max_hops INTEGER NOT NULL DEFAULT 50,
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

CREATE INDEX IF NOT EXISTS idx_messages_room_sender_seq ON messages(room, sender_handle, seq DESC);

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
	summary TEXT NOT NULL DEFAULT '',
	value TEXT NOT NULL,
	version INTEGER NOT NULL DEFAULT 1,
	updated_seq INTEGER NOT NULL DEFAULT 0,
	updated_by TEXT NOT NULL DEFAULT '',
	updated_at TEXT NOT NULL,
	PRIMARY KEY (room, key),
	FOREIGN KEY (room) REFERENCES rooms(name) ON DELETE CASCADE
);
`
	if _, err := s.db.ExecContext(ctx, schema); err != nil {
		return fmt.Errorf("migrate schema: %w", err)
	}
	// 为历史遗留的本地 SQLite 数据库增量补齐新引入的表字段。
	migrations := []struct {
		table, column, def string
	}{
		{"rooms", "state_seq", "INTEGER NOT NULL DEFAULT 0"},
		{"members", "left_at", "TEXT NOT NULL DEFAULT ''"},
		{"members", "leave_reason", "TEXT NOT NULL DEFAULT ''"},
		{"messages", "receipts_json", "TEXT NOT NULL DEFAULT '[]'"},
		{"room_state", "summary", "TEXT NOT NULL DEFAULT ''"},
		{"room_state", "updated_seq", "INTEGER NOT NULL DEFAULT 0"},
	}
	for _, m := range migrations {
		if err := s.ensureColumn(ctx, m.table, m.column, m.def); err != nil {
			return err
		}
	}
	if _, err := s.db.ExecContext(ctx, `CREATE INDEX IF NOT EXISTS idx_room_state_room_seq ON room_state(room, updated_seq DESC)`); err != nil {
		return fmt.Errorf("create idx_room_state_room_seq: %w", err)
	}
	if err := s.backfillStateSeq(ctx); err != nil {
		return err
	}
	return nil
}

// backfillStateSeq 在单一写事务内按真实 updated_at 时间顺序幂等回填存量黑板的单调 updated_seq，并同步各房间的 state_seq 水位。
func (s *Store) backfillStateSeq(ctx context.Context) error {
	// stateSeqSeed 保存存量未编号黑板行排序所需的最小字段快照。
	type stateSeqSeed struct {
		// key 为黑板条目键名。
		key string
		// updatedAt 为解析后的真实 UTC 时间戳，避免 RFC3339Nano 变长文本字典序错排。
		updatedAt time.Time
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin backfill state_seq tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	// 先在事务开头执行水位对齐写语句，在读取存量快照前获取 SQLite 写锁，避免多进程冷启动 TOCTOU 覆盖已编号行。
	if _, err := tx.ExecContext(ctx, `
		UPDATE rooms
		SET state_seq = COALESCE((SELECT MAX(updated_seq) FROM room_state WHERE room_state.room = rooms.name), 0)
		WHERE state_seq < COALESCE((SELECT MAX(updated_seq) FROM room_state WHERE room_state.room = rooms.name), 0)
	`); err != nil {
		return fmt.Errorf("sync rooms.state_seq watermark: %w", err)
	}

	rows, err := tx.QueryContext(ctx, `
		SELECT room, key, updated_at
		FROM room_state
		WHERE updated_seq <= 0
	`)
	if err != nil {
		return fmt.Errorf("query unsequenced room_state: %w", err)
	}
	byRoom := make(map[string][]stateSeqSeed)
	for rows.Next() {
		var rn, key, updatedAtStr string
		if err := rows.Scan(&rn, &key, &updatedAtStr); err != nil {
			_ = rows.Close()
			return fmt.Errorf("scan unsequenced room_state: %w", err)
		}
		byRoom[rn] = append(byRoom[rn], stateSeqSeed{
			key:       key,
			updatedAt: parseTime(updatedAtStr),
		})
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return fmt.Errorf("iterate unsequenced room_state: %w", err)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("close unsequenced room_state: %w", err)
	}

	if len(byRoom) > 0 {
		roomNames := make([]string, 0, len(byRoom))
		for rn := range byRoom {
			roomNames = append(roomNames, rn)
		}
		slices.Sort(roomNames)

		for _, rn := range roomNames {
			var nextSeq int64
			if err := tx.QueryRowContext(ctx, `SELECT state_seq FROM rooms WHERE name = ?`, rn).Scan(&nextSeq); err != nil {
				return fmt.Errorf("read rooms.state_seq for %q: %w", rn, err)
			}
			unsequenced := byRoom[rn]
			slices.SortFunc(unsequenced, func(a, b stateSeqSeed) int {
				if cmp := a.updatedAt.Compare(b.updatedAt); cmp != 0 {
					return cmp
				}
				return strings.Compare(a.key, b.key)
			})
			for _, item := range unsequenced {
				nextSeq++
				if _, err := tx.ExecContext(ctx, `
					UPDATE room_state SET updated_seq = ? WHERE room = ? AND key = ? AND updated_seq <= 0
				`, nextSeq, rn, item.key); err != nil {
					return fmt.Errorf("backfill room_state.updated_seq for %q/%q: %w", rn, item.key, err)
				}
			}
			if _, err := tx.ExecContext(ctx, `UPDATE rooms SET state_seq = ? WHERE name = ? AND state_seq < ?`, nextSeq, rn, nextSeq); err != nil {
				return fmt.Errorf("update rooms.state_seq for %q: %w", rn, err)
			}
		}
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit backfill state_seq tx: %w", err)
	}
	return nil
}

// ensureColumn 通过 PRAGMA table_info 检查列是否存在，缺失时执行 ALTER TABLE 补列。
func (s *Store) ensureColumn(ctx context.Context, table, column, definition string) error {
	rows, err := s.db.QueryContext(ctx, fmt.Sprintf("PRAGMA table_info(%s)", table))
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
	if _, err := s.db.ExecContext(ctx, fmt.Sprintf("ALTER TABLE %s ADD COLUMN %s %s", table, column, definition)); err != nil {
		return fmt.Errorf("add column %s.%s: %w", table, column, err)
	}
	return nil
}

// rowScanner 统一抽象 *sql.Row 与 *sql.Rows 的列扫描能力，便于复用行解码辅助函数。
type rowScanner interface {
	// Scan 将当前数据库行的各列值依次解码到目标指针参数中。
	Scan(dest ...any) error
}

// fmtTime 将非零时间戳统一格式化为 UTC RFC3339Nano 字符串；零值返回空串。
func fmtTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339Nano)
}

// fmtTimePtr 将可空时间指针格式化为 UTC RFC3339Nano 字符串；空指针或零值返回空串。
func fmtTimePtr(t *time.Time) string {
	if t == nil || t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339Nano)
}

// parseTime 解析数据库存储的 RFC3339Nano 时间文本；为空或格式异常时返回零值时间。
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

// parseTimePtr 解析数据库存储的可空时间文本；为空或零值时返回 nil。
func parseTimePtr(s string) *time.Time {
	t := parseTime(s)
	if t.IsZero() {
		return nil
	}
	return &t
}

// scanRoom 将单行房间查询结果解码为 room.Room 实体。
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

// EnsureRoom 确保房间存在（不存在则新建）；当原主题为空时补写 topic，reopen 为真时自动重开已关闭房间。
func (s *Store) EnsureRoom(ctx context.Context, rn room.RoomName, topic string, maxHops int, reopen bool) (room.Room, error) {
	name := rn.String()
	if maxHops <= 0 {
		maxHops = room.DefaultMaxHops
	}
	trimmedTopic := strings.TrimSpace(topic)
	now := fmtTime(time.Now().UTC())
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO rooms (name, topic, seq, max_hops, consecutive_wakes, closed, updated_at)
		VALUES (?, ?, 0, ?, 0, 0, ?)
		ON CONFLICT(name) DO NOTHING
	`, name, trimmedTopic, maxHops, now)
	if err != nil {
		return room.Room{}, err
	}
	if trimmedTopic != "" {
		if _, err := s.db.ExecContext(ctx, `UPDATE rooms SET topic = ?, updated_at = ? WHERE name = ? AND topic = ''`,
			trimmedTopic, now, name); err != nil {
			return room.Room{}, err
		}
	}
	if reopen {
		if _, err := s.db.ExecContext(ctx, `UPDATE rooms SET closed = 0, updated_at = ? WHERE name = ? AND closed != 0`,
			now, name); err != nil {
			return room.Room{}, err
		}
	}
	return s.GetRoom(ctx, rn)
}

// GetRoom 按规范化房间名查询单条房间记录，未找到时返回 room.ErrRoomNotFound。
func (s *Store) GetRoom(ctx context.Context, rn room.RoomName) (room.Room, error) {
	row := s.db.QueryRowContext(ctx, `
		SELECT name, topic, seq, max_hops, consecutive_wakes, closed, updated_at
		FROM rooms WHERE name = ?
	`, rn.String())
	r, err := scanRoom(row)
	if errors.Is(err, sql.ErrNoRows) {
		return room.Room{}, room.ErrRoomNotFound
	}
	return r, err
}

// ListRooms 按最近更新时间倒序、名称字典序升序列出所有房间记录。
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

// CloseRoom 在单事务内将房间软关闭归档、清空所有活跃成员租约并写入关房时间线事件。
func (s *Store) CloseRoom(ctx context.Context, rn room.RoomName) (room.Room, error) {
	name := rn.String()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return room.Room{}, err
	}
	defer func() { _ = tx.Rollback() }()

	var (
		curSeq        int64
		alreadyClosed int
	)
	if err := tx.QueryRowContext(ctx, `SELECT seq, closed FROM rooms WHERE name = ?`, name).Scan(&curSeq, &alreadyClosed); err != nil {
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
	`, name)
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
	`, nowStr, name); err != nil {
		return room.Room{}, err
	}
	for _, lm := range leased {
		exp := parseTime(lm.leaseExp)
		if !exp.IsZero() && !exp.After(now) {
			// 保留成员更早实际过期的租约截止时间，不篡改历史离场时间线为关房时刻。
			if err := markExpiredMemberTx(ctx, tx, name, lm.handle, lm.leaseExp); err != nil {
				return room.Room{}, err
			}
			continue
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE members SET lease_expires_at = '', last_seen_at = ?, left_at = ?, leave_reason = 'room_closed'
			WHERE room = ? AND handle = ?
		`, nowStr, nowStr, name, lm.handle); err != nil {
			return room.Room{}, err
		}
	}
	if alreadyClosed == 0 {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO member_events (room, handle, harness, kind, after_seq, created_at)
			VALUES (?, '', '', 'room_closed', ?, ?)
		`, name, curSeq, nowStr); err != nil {
			return room.Room{}, err
		}
	}

	if err := tx.Commit(); err != nil {
		return room.Room{}, err
	}
	return s.GetRoom(ctx, rn)
}

// ResumeRoom 清零房间连续唤醒计数，并在 maxHops 为正时更新 Loop Guard 熔断阈值。
func (s *Store) ResumeRoom(ctx context.Context, rn room.RoomName, maxHops int) (room.Room, error) {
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
	`, rm.MaxHops, fmtTime(time.Now().UTC()), rn.String())
	if err != nil {
		return room.Room{}, err
	}
	return s.GetRoom(ctx, rn)
}
