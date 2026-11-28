// Package logstore is the lab's log store: every service's own lines,
// gathered by the lab API (docs/api/lab-api.md, GET /v1/logs) and kept in
// one SQLite file beside the lab's database, so a line outlives the process
// that printed it — the last lines of a service that crashed are the ones
// worth reading.
//
// It is a window onto the current run, not an archive: a line is pruned
// once it is older than the lab's age limit (a day by default) or the store
// holds more lines than its cap, and anyone may delete lines outright.
// Lines get an id as they are stored, and ids only ever grow, so a reader's
// cursor never skips a line and never sees one twice, whatever is deleted
// around it.
package logstore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

// Line is one stored log line.
type Line struct {
	// ID is the store's own, in the order lines were stored.
	ID      int64  `json:"id"`
	Service string `json:"service"`
	// Env is the environment a platform pushed the line in, when not the
	// default; a lab service's lines have none.
	Env string `json:"env,omitempty"`
	// Seq is the line's number in its service's own ring (GET /sim/logs);
	// zero for a pushed line.
	Seq  int64     `json:"seq"`
	At   time.Time `json:"at"`
	Text string    `json:"text"`
}

// Cursor is where the lab has read a service's ring up to.
type Cursor struct {
	// Seq is the last line read.
	Seq int64
	// StartedAt is when the service's process started, as its ring said:
	// a different one is a restart, and its ring is read from the start.
	StartedAt string
	// Missed counts lines the ring let go before the lab read them, since
	// the service's lines were last deleted.
	Missed int64
}

// Store is the log store, safe for concurrent use.
type Store struct {
	sql *sql.DB
}

// Open opens (creating) the store at path; ":memory:" keeps it in memory.
func Open(path string) (*Store, error) {
	dsn := path
	if path != ":memory:" {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return nil, fmt.Errorf("logstore: %w", err)
		}
		dsn = "file:" + path + "?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)"
	}
	s, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("logstore: open %s: %w", path, err)
	}
	// One connection: SQLite serialises writers anyway, and an in-memory
	// database is per connection.
	s.SetMaxOpenConns(1)
	st := &Store{sql: s}
	if err := st.migrate(); err != nil {
		s.Close()
		return nil, err
	}
	return st, nil
}

// Close closes it.
func (s *Store) Close() error { return s.sql.Close() }

func (s *Store) migrate() error {
	// AUTOINCREMENT, not a plain rowid: deleting the newest lines must not
	// let their ids be given out again, or a reader's cursor would skip the
	// lines that took them.
	_, err := s.sql.Exec(`
CREATE TABLE IF NOT EXISTS lines (
	id      INTEGER PRIMARY KEY AUTOINCREMENT,
	service TEXT    NOT NULL,
	env     TEXT    NOT NULL DEFAULT '',
	seq     INTEGER NOT NULL DEFAULT 0,
	at_ns   INTEGER NOT NULL,
	text    TEXT    NOT NULL
);
CREATE INDEX IF NOT EXISTS lines_service ON lines (service, id);
CREATE INDEX IF NOT EXISTS lines_at ON lines (at_ns);
CREATE TABLE IF NOT EXISTS cursors (
	service    TEXT PRIMARY KEY,
	seq        INTEGER NOT NULL,
	started_at TEXT    NOT NULL DEFAULT '',
	missed     INTEGER NOT NULL DEFAULT 0
);
CREATE TABLE IF NOT EXISTS meta (
	key   TEXT PRIMARY KEY,
	value INTEGER NOT NULL
);`)
	if err != nil {
		return fmt.Errorf("logstore: migrate: %w", err)
	}
	return nil
}

// Add stores lines, in the order given, and moves the cursors given to
// where those lines leave them — in one transaction, so a crash between the
// two neither loses the lines nor reads them again.
func (s *Store) Add(ctx context.Context, lines []Line, cursors map[string]Cursor) error {
	if len(lines) == 0 && len(cursors) == 0 {
		return nil
	}
	tx, err := s.sql.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if len(lines) > 0 {
		ins, err := tx.PrepareContext(ctx, `INSERT INTO lines (service, env, seq, at_ns, text) VALUES (?, ?, ?, ?, ?)`)
		if err != nil {
			return err
		}
		defer ins.Close()
		for _, l := range lines {
			if _, err := ins.ExecContext(ctx, l.Service, l.Env, l.Seq, l.At.UnixNano(), l.Text); err != nil {
				return err
			}
		}
	}
	for svc, c := range cursors {
		if _, err := tx.ExecContext(ctx, `
INSERT INTO cursors (service, seq, started_at, missed) VALUES (?, ?, ?, ?)
ON CONFLICT (service) DO UPDATE SET seq = excluded.seq, started_at = excluded.started_at, missed = excluded.missed`,
			svc, c.Seq, c.StartedAt, c.Missed); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// Cursors is where the lab has read each service's ring up to.
func (s *Store) Cursors(ctx context.Context) (map[string]Cursor, error) {
	rows, err := s.sql.QueryContext(ctx, `SELECT service, seq, started_at, missed FROM cursors`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]Cursor{}
	for rows.Next() {
		var svc string
		var c Cursor
		if err := rows.Scan(&svc, &c.Seq, &c.StartedAt, &c.Missed); err != nil {
			return nil, err
		}
		out[svc] = c
	}
	return out, rows.Err()
}

// Query is what Read reads.
type Query struct {
	// Services keeps only their lines; empty is every service's.
	Services []string
	// Q keeps only lines whose text contains it, case-insensitively.
	Q string
	// Since reads the oldest Limit lines after this id; Before the newest
	// Limit lines before it. Neither is the newest Limit lines.
	Since, Before       int64
	HasSince, HasBefore bool
	Limit               int
}

// Page is what Read gives back.
type Page struct {
	// Lines are oldest first.
	Lines []Line
	// Next is the cursor to read on from: the newest line this read looked
	// at, matched or not, so a filtered reader still moves forward.
	Next int64
	// Prev is the cursor to read further back from: the oldest line
	// returned (Before's own when none was).
	Prev int64
	// Older says whether a matching line older than Prev is still held.
	Older bool
}

// Read reads one page.
func (s *Store) Read(ctx context.Context, q Query) (Page, error) {
	if q.Limit < 1 {
		q.Limit = 200
	}
	// The head is the newest id ever given, read first: a line stored while
	// this read runs is after it, and is the next read's.
	head, err := s.head(ctx)
	if err != nil {
		return Page{}, err
	}
	where, args := filter(q)
	page := Page{Lines: []Line{}, Next: head}

	switch {
	case q.HasSince:
		lines, err := s.query(ctx, `id > ? AND id <= ?`+where+` ORDER BY id LIMIT ?`,
			append(append([]any{q.Since, head}, args...), q.Limit)...)
		if err != nil {
			return page, err
		}
		page.Lines = lines
		if len(lines) == q.Limit {
			page.Next = lines[len(lines)-1].ID
		}
		if len(lines) > 0 {
			page.Prev = lines[0].ID
		} else {
			page.Prev = q.Since + 1
		}
		return page, nil
	case q.HasBefore:
		lines, err := s.query(ctx, `id < ?`+where+` ORDER BY id DESC LIMIT ?`,
			append(append([]any{q.Before}, args...), q.Limit)...)
		if err != nil {
			return page, err
		}
		page.Lines = reverse(lines)
		page.Prev = q.Before
	default:
		lines, err := s.query(ctx, `id <= ?`+where+` ORDER BY id DESC LIMIT ?`,
			append(append([]any{head}, args...), q.Limit)...)
		if err != nil {
			return page, err
		}
		page.Lines = reverse(lines)
		page.Prev = head + 1
	}
	if len(page.Lines) > 0 {
		page.Prev = page.Lines[0].ID
	}
	var one int
	err = s.sql.QueryRowContext(ctx, `SELECT 1 FROM lines WHERE id < ?`+where+` LIMIT 1`,
		append([]any{page.Prev}, args...)...).Scan(&one)
	switch {
	case errors.Is(err, sql.ErrNoRows):
	case err != nil:
		return page, err
	default:
		page.Older = true
	}
	return page, nil
}

// filter is q's service and text filters as SQL, each clause led by AND.
func filter(q Query) (string, []any) {
	var where []string
	var args []any
	if len(q.Services) > 0 {
		where = append(where, `service IN (`+strings.TrimSuffix(strings.Repeat("?,", len(q.Services)), ",")+`)`)
		for _, svc := range q.Services {
			args = append(args, svc)
		}
	}
	if t := strings.TrimSpace(q.Q); t != "" {
		// lower() is ASCII-only in SQLite, so the needle is lowered the same
		// way: what matches is exactly what a case-insensitive ASCII match
		// would find.
		where = append(where, `instr(lower(text), ?) > 0`)
		args = append(args, asciiLower(t))
	}
	if len(where) == 0 {
		return "", nil
	}
	return " AND " + strings.Join(where, " AND "), args
}

func asciiLower(s string) string {
	b := []byte(s)
	for i, c := range b {
		if 'A' <= c && c <= 'Z' {
			b[i] = c + 'a' - 'A'
		}
	}
	return string(b)
}

func (s *Store) query(ctx context.Context, where string, args ...any) ([]Line, error) {
	rows, err := s.sql.QueryContext(ctx, `SELECT id, service, env, seq, at_ns, text FROM lines WHERE `+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Line{}
	for rows.Next() {
		var l Line
		var ns int64
		if err := rows.Scan(&l.ID, &l.Service, &l.Env, &l.Seq, &ns, &l.Text); err != nil {
			return nil, err
		}
		l.At = time.Unix(0, ns).UTC()
		out = append(out, l)
	}
	return out, rows.Err()
}

func reverse(lines []Line) []Line {
	for i, j := 0, len(lines)-1; i < j; i, j = i+1, j-1 {
		lines[i], lines[j] = lines[j], lines[i]
	}
	return lines
}

// head is the newest id the store has ever given out; zero before the
// first line.
func (s *Store) head(ctx context.Context) (int64, error) {
	var head int64
	err := s.sql.QueryRowContext(ctx, `SELECT seq FROM sqlite_sequence WHERE name = 'lines'`).Scan(&head)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return head, err
}

// Delete deletes every line of these services, or every line at all when
// none is named, and returns how many went. The lab's place in each
// service's ring stays where it is, so what a service still holds is not
// read back in. Each delete moves the store's generation on: a reader that
// sees it change knows lines it holds are gone.
func (s *Store) Delete(ctx context.Context, services []string) (int64, error) {
	tx, err := s.sql.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	where, args := filter(Query{Services: services})
	res, err := tx.ExecContext(ctx, `DELETE FROM lines WHERE 1=1`+where, args...)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	if _, err := tx.ExecContext(ctx, `UPDATE cursors SET missed = 0 WHERE 1=1`+where, args...); err != nil {
		return 0, err
	}
	if _, err := tx.ExecContext(ctx, `
INSERT INTO meta (key, value) VALUES ('generation', 1)
ON CONFLICT (key) DO UPDATE SET value = value + 1`); err != nil {
		return 0, err
	}
	return n, tx.Commit()
}

// Generation counts the deletes the store has seen.
func (s *Store) Generation(ctx context.Context) (int64, error) {
	var g int64
	err := s.sql.QueryRowContext(ctx, `SELECT value FROM meta WHERE key = 'generation'`).Scan(&g)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return g, err
}

// Prune forgets lines stamped before cutoff, then the oldest lines beyond
// the newest max (max < 1 keeps any number). It returns how many went.
// Pruning is not a delete: it does not move the generation, because what
// it takes is only ever the oldest end.
func (s *Store) Prune(ctx context.Context, cutoff time.Time, max int64) (int64, error) {
	res, err := s.sql.ExecContext(ctx, `DELETE FROM lines WHERE at_ns < ?`, cutoff.UnixNano())
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	if max < 1 {
		return n, nil
	}
	res, err = s.sql.ExecContext(ctx, `
DELETE FROM lines WHERE id <= (SELECT id FROM lines ORDER BY id DESC LIMIT 1 OFFSET ?)`, max)
	if err != nil {
		return n, err
	}
	m, _ := res.RowsAffected()
	return n + m, nil
}

// Services is every service with a line in the store.
func (s *Store) Services(ctx context.Context) ([]string, error) {
	rows, err := s.sql.QueryContext(ctx, `SELECT DISTINCT service FROM lines ORDER BY service`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var svc string
		if err := rows.Scan(&svc); err != nil {
			return nil, err
		}
		out = append(out, svc)
	}
	return out, rows.Err()
}

// Stats is what the store holds.
type Stats struct {
	Lines int64 `json:"lines"`
	// Services counts the lines held per service.
	Services map[string]int64 `json:"services"`
	Oldest   *time.Time       `json:"oldest,omitempty"`
}

// Stats counts what the store holds, per service.
func (s *Store) Stats(ctx context.Context) (Stats, error) {
	st := Stats{Services: map[string]int64{}}
	rows, err := s.sql.QueryContext(ctx, `SELECT service, COUNT(*) FROM lines GROUP BY service`)
	if err != nil {
		return st, err
	}
	defer rows.Close()
	for rows.Next() {
		var svc string
		var n int64
		if err := rows.Scan(&svc, &n); err != nil {
			return st, err
		}
		st.Services[svc] = n
		st.Lines += n
	}
	if err := rows.Err(); err != nil {
		return st, err
	}
	var ns sql.NullInt64
	if err := s.sql.QueryRowContext(ctx, `SELECT MIN(at_ns) FROM lines`).Scan(&ns); err != nil {
		return st, err
	}
	if ns.Valid {
		t := time.Unix(0, ns.Int64).UTC()
		st.Oldest = &t
	}
	return st, nil
}
