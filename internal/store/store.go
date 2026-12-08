// Package store saves patterns, recent raw lines and read positions in a
// single SQLite file, so Quell keeps its counts across restarts and other
// commands (the MCP server, the web page) can read them.
package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/garimatanejaa/quell/internal/patterns"
)

// DefaultPath is where Quell keeps its database, relative to the
// directory it runs in.
const DefaultPath = ".quell/quell.db"

const schema = `
CREATE TABLE IF NOT EXISTS patterns (
	id          INTEGER PRIMARY KEY,
	template    TEXT    NOT NULL,
	count       INTEGER NOT NULL,
	level       TEXT    NOT NULL DEFAULT '',
	levels      TEXT    NOT NULL DEFAULT '{}',
	is_error    INTEGER NOT NULL DEFAULT 0,
	first_seen  TEXT    NOT NULL,
	last_seen   TEXT    NOT NULL,
	source      TEXT    NOT NULL DEFAULT '',
	first_line  INTEGER NOT NULL DEFAULT 0,
	last_line   INTEGER NOT NULL DEFAULT 0,
	sample      TEXT    NOT NULL DEFAULT '',
	slots       TEXT    NOT NULL DEFAULT '[]',
	logger      TEXT    NOT NULL DEFAULT '',
	traces      INTEGER NOT NULL DEFAULT 0,
	next        TEXT    NOT NULL DEFAULT '{}',
	service     TEXT    NOT NULL DEFAULT ''
);
CREATE TABLE IF NOT EXISTS lines (
	id          INTEGER PRIMARY KEY AUTOINCREMENT,
	pattern_id  INTEGER NOT NULL,
	seen        TEXT    NOT NULL,
	source      TEXT    NOT NULL,
	line        INTEGER NOT NULL,
	raw         TEXT    NOT NULL,
	service     TEXT    NOT NULL DEFAULT '',
	trace_id    TEXT    NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS lines_pattern ON lines (pattern_id, seen);
CREATE INDEX IF NOT EXISTS lines_seen ON lines (seen);
CREATE TABLE IF NOT EXISTS sources (
	path        TEXT PRIMARY KEY,
	byte_offset INTEGER NOT NULL,
	line        INTEGER NOT NULL DEFAULT 0,
	updated     TEXT NOT NULL
);
`

// Store is an open Quell database.
type Store struct {
	db *sql.DB
}

// Open opens (or creates) the database at path, creating its directory.
func Open(path string) (*Store, error) {
	if dir := filepath.Dir(path); dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, err
		}
	}
	dsn := "file:" + path + "?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)"
	db, err := sql.Open(driverName, dsn)
	if err != nil {
		return nil, err
	}
	// One writer at a time; SQLite serializes writes anyway.
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("setting up %s: %w", path, err)
	}
	if err := migrate(db); err != nil {
		db.Close()
		return nil, fmt.Errorf("upgrading %s: %w", path, err)
	}
	return &Store{db: db}, nil
}

// migrate adds columns that databases from older Quell versions lack.
func migrate(db *sql.DB) error {
	for _, t := range []struct {
		table string
		cols  []struct{ name, def string }
	}{
		{"patterns", []struct{ name, def string }{
			{"last_line", "INTEGER NOT NULL DEFAULT 0"},
			{"slots", "TEXT NOT NULL DEFAULT '[]'"},
			{"logger", "TEXT NOT NULL DEFAULT ''"},
			{"traces", "INTEGER NOT NULL DEFAULT 0"},
			{"next", "TEXT NOT NULL DEFAULT '{}'"},
			{"service", "TEXT NOT NULL DEFAULT ''"},
		}},
		{"lines", []struct{ name, def string }{
			{"service", "TEXT NOT NULL DEFAULT ''"},
			{"trace_id", "TEXT NOT NULL DEFAULT ''"},
		}},
	} {
		have, err := columns(db, t.table)
		if err != nil {
			return err
		}
		for _, c := range t.cols {
			if !have[c.name] {
				if _, err := db.Exec(`ALTER TABLE ` + t.table + ` ADD COLUMN ` + c.name + ` ` + c.def); err != nil {
					return err
				}
			}
		}
	}
	// Made after the columns exist, for databases that just got them.
	if _, err := db.Exec(`CREATE INDEX IF NOT EXISTS lines_trace ON lines (trace_id) WHERE trace_id != '';
		CREATE INDEX IF NOT EXISTS lines_service ON lines (service, seen)`); err != nil {
		return err
	}
	return fixTimes(db)
}

// fixTimes rewrites line times saved by older versions, which trimmed
// trailing zeros, in the fixed-width form that sorts in time order.
func fixTimes(db *sql.DB) error {
	n := len(fmtTime(time.Time{}))
	rows, err := db.Query(`SELECT id, seen FROM lines WHERE length(seen) != ?`, n)
	if err != nil {
		return err
	}
	type fix struct {
		id   int64
		seen string
	}
	var fixes []fix
	for rows.Next() {
		var f fix
		if err := rows.Scan(&f.id, &f.seen); err != nil {
			rows.Close()
			return err
		}
		fixes = append(fixes, f)
	}
	rows.Close()
	if err := rows.Err(); err != nil || len(fixes) == 0 {
		return err
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, f := range fixes {
		if _, err := tx.Exec(`UPDATE lines SET seen = ? WHERE id = ?`, fmtTime(parseTime(f.seen)), f.id); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func columns(db *sql.DB, table string) (map[string]bool, error) {
	rows, err := db.Query(`SELECT name FROM pragma_table_info('` + table + `')`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	have := map[string]bool{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return nil, err
		}
		have[name] = true
	}
	return have, rows.Err()
}

// Close closes the database.
func (s *Store) Close() error { return s.db.Close() }

const timeFormat = time.RFC3339Nano

// storedTime writes times with a fixed nine-digit fraction, always in
// UTC, so they sort as text in time order: with trailing zeros trimmed,
// "10:00:01Z" would sort after "10:00:01.5Z".
const storedTime = "2006-01-02T15:04:05.000000000Z07:00"

func fmtTime(t time.Time) string { return t.UTC().Format(storedTime) }

func parseTime(s string) time.Time {
	t, _ := time.Parse(timeFormat, s)
	return t
}

// Patterns returns every saved pattern, largest first.
func (s *Store) Patterns(ctx context.Context) ([]patterns.Pattern, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, template, count, level, levels, is_error,
		first_seen, last_seen, source, first_line, last_line, sample, slots, logger, traces, next, service FROM patterns ORDER BY count DESC, id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []patterns.Pattern
	for rows.Next() {
		var p patterns.Pattern
		var levels, first, last, slots, next string
		var isErr int
		if err := rows.Scan(&p.ID, &p.Template, &p.Count, &p.Level, &levels, &isErr,
			&first, &last, &p.Source, &p.First, &p.Last, &p.Sample, &slots, &p.Logger, &p.Traces, &next, &p.Service); err != nil {
			return nil, err
		}
		p.Levels = map[string]int{}
		_ = json.Unmarshal([]byte(levels), &p.Levels)
		_ = json.Unmarshal([]byte(slots), &p.Slots)
		_ = json.Unmarshal([]byte(next), &p.Next)
		p.IsError = isErr != 0
		p.FirstSeen, p.LastSeen = parseTime(first), parseTime(last)
		out = append(out, p)
	}
	return out, rows.Err()
}

// Position is how far Quell has read a source: a byte offset and the
// number of lines before it.
type Position struct {
	Offset int64
	Line   int
}

// Positions returns the saved read position of every source.
func (s *Store) Positions(ctx context.Context) (map[string]Position, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT path, byte_offset, line FROM sources`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]Position{}
	for rows.Next() {
		var path string
		var pos Position
		if err := rows.Scan(&path, &pos.Offset, &pos.Line); err != nil {
			return nil, err
		}
		out[path] = pos
	}
	return out, rows.Err()
}

// Line is one raw log event kept for a while, so agents and people can
// see the real lines behind a pattern.
type Line struct {
	PatternID int
	Seen      time.Time
	Source    string
	Line      int
	Raw       string
	Service   string
	TraceID   string
}

// Batch is everything one save writes, in a single transaction.
type Batch struct {
	Patterns  []patterns.Pattern
	Lines     []Line
	Positions map[string]Position
}

// Save writes a batch: it updates patterns, adds raw lines and moves read
// positions forward, all or nothing.
func (s *Store) Save(ctx context.Context, b Batch) error {
	if len(b.Patterns) == 0 && len(b.Lines) == 0 && len(b.Positions) == 0 {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if len(b.Patterns) > 0 {
		st, err := tx.PrepareContext(ctx, `INSERT INTO patterns
			(id, template, count, level, levels, is_error, first_seen, last_seen, source, first_line, last_line, sample, slots, logger, traces, next, service)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(id) DO UPDATE SET template = excluded.template, count = excluded.count,
				level = excluded.level, levels = excluded.levels, is_error = excluded.is_error,
				last_seen = excluded.last_seen, last_line = excluded.last_line, slots = excluded.slots,
				traces = excluded.traces, next = excluded.next`)
		if err != nil {
			return err
		}
		defer st.Close()
		for _, p := range b.Patterns {
			levels, _ := json.Marshal(p.Levels)
			slots := []byte("[]")
			if len(p.Slots) > 0 {
				slots, _ = json.Marshal(p.Slots)
			}
			next := []byte("{}")
			if len(p.Next) > 0 {
				next, _ = json.Marshal(p.Next)
			}
			if _, err := st.ExecContext(ctx, p.ID, p.Template, p.Count, p.Level, string(levels), boolInt(p.IsError),
				fmtTime(p.FirstSeen), fmtTime(p.LastSeen), p.Source, p.First, p.Last, p.Sample, string(slots), p.Logger,
				p.Traces, string(next), p.Service); err != nil {
				return err
			}
		}
	}

	if len(b.Lines) > 0 {
		st, err := tx.PrepareContext(ctx, `INSERT INTO lines (pattern_id, seen, source, line, raw, service, trace_id) VALUES (?, ?, ?, ?, ?, ?, ?)`)
		if err != nil {
			return err
		}
		defer st.Close()
		for _, l := range b.Lines {
			if _, err := st.ExecContext(ctx, l.PatternID, fmtTime(l.Seen), l.Source, l.Line, l.Raw, l.Service, l.TraceID); err != nil {
				return err
			}
		}
	}

	now := fmtTime(time.Now())
	for path, pos := range b.Positions {
		if _, err := tx.ExecContext(ctx, `INSERT INTO sources (path, byte_offset, line, updated) VALUES (?, ?, ?, ?)
			ON CONFLICT(path) DO UPDATE SET byte_offset = excluded.byte_offset, line = excluded.line,
				updated = excluded.updated`, path, pos.Offset, pos.Line, now); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// Prune deletes raw lines seen before the cutoff. Patterns and their
// counts stay.
func (s *Store) Prune(ctx context.Context, before time.Time) (int64, error) {
	res, err := s.db.ExecContext(ctx, `DELETE FROM lines WHERE seen < ?`, fmtTime(before))
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// Lines returns up to limit raw lines of a pattern, newest first.
func (s *Store) Lines(ctx context.Context, patternID, limit int) ([]Line, error) {
	return s.lines(ctx, `SELECT `+lineCols+` FROM lines
		WHERE pattern_id = ? ORDER BY seen DESC, id DESC LIMIT ?`, patternID, limit)
}

const lineCols = `pattern_id, seen, source, line, raw, service, trace_id`

func (s *Store) lines(ctx context.Context, q string, args ...any) ([]Line, error) {
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Line
	for rows.Next() {
		var l Line
		var seen string
		if err := rows.Scan(&l.PatternID, &seen, &l.Source, &l.Line, &l.Raw, &l.Service, &l.TraceID); err != nil {
			return nil, err
		}
		l.Seen = parseTime(seen)
		out = append(out, l)
	}
	return out, rows.Err()
}

// Trace returns up to limit raw lines of one request, from every
// service, oldest first, so a request can be followed end to end.
func (s *Store) Trace(ctx context.Context, traceID string, limit int) ([]Line, error) {
	return s.lines(ctx, `SELECT `+lineCols+` FROM lines
		WHERE trace_id = ? ORDER BY seen, id LIMIT ?`, traceID, limit)
}

// PruneEach keeps at most keep raw lines per service, the newest, and
// deletes the rest, so one chatty service can't push out the others.
func (s *Store) PruneEach(ctx context.Context, keep int) (int64, error) {
	res, err := s.db.ExecContext(ctx, `DELETE FROM lines WHERE id IN (
		SELECT id FROM (SELECT id, ROW_NUMBER() OVER (PARTITION BY service ORDER BY seen DESC, id DESC) AS n FROM lines)
		WHERE n > ?)`, keep)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// SearchLines returns up to limit raw lines containing text (case
// insensitive), newest first. Lines of the patterns in skip are left out,
// so noisy patterns don't crowd the results.
func (s *Store) SearchLines(ctx context.Context, text string, skip []int, limit int) ([]Line, error) {
	q := `SELECT ` + lineCols + ` FROM lines WHERE instr(lower(raw), lower(?)) > 0`
	args := []any{text}
	for _, id := range skip {
		q += ` AND pattern_id != ?`
		args = append(args, id)
	}
	q += ` ORDER BY seen DESC, id DESC LIMIT ?`
	args = append(args, limit)
	return s.lines(ctx, q, args...)
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
