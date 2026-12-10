package capture

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	_ "modernc.org/sqlite" // pure Go SQLite driver, registered as "sqlite"
)

// Defaults for OpenSQLite.
const (
	DefaultQueueSize = 1024
	// DefaultFlushInterval is how long the writer collects entries before it
	// writes them.
	DefaultFlushInterval = time.Second
	maxBatch             = 256
	schemaVersion        = 1
	// errorLogEvery bounds how often write failures are logged.
	errorLogEvery = 10 * time.Second
)

// SQLiteOption configures OpenSQLite.
type SQLiteOption func(*sqliteOptions)

type sqliteOptions struct {
	maxRows   int
	queueSize int
	flush     time.Duration
	log       *slog.Logger
}

// WithFlushInterval sets how long the writer collects entries before each
// write (default one second; zero writes as soon as it can). Longer
// intervals write fewer rows under load: only the newest queue-size entries
// of an interval are written.
func WithFlushInterval(d time.Duration) SQLiteOption {
	return func(o *sqliteOptions) {
		if d >= 0 {
			o.flush = d
		}
	}
}

// WithLogger logs write failures to l: the first one at once, later ones at
// most every ten seconds with a count of the entries lost since.
func WithLogger(l *slog.Logger) SQLiteOption {
	return func(o *sqliteOptions) { o.log = l }
}

// WithMaxRows sets how many of the newest rows the database keeps. Without
// it the database keeps as many rows as the store's capacity.
func WithMaxRows(n int) SQLiteOption {
	return func(o *sqliteOptions) {
		if n > 0 {
			o.maxRows = n
		}
	}
}

// WithQueueSize sets how many entries may wait to be written (default
// 1024; WithSQLite defaults it to the store's capacity when that is larger).
// When more arrive within one flush interval, the oldest waiting entries are
// skipped. With a queue at least as large as the store's capacity, as
// WithSQLite sets it, they are entries the ring has evicted too, so the
// database still ends up with what the ring holds; a smaller queue can leave
// gaps.
func WithQueueSize(n int) SQLiteOption {
	return func(o *sqliteOptions) {
		if n > 0 {
			o.queueSize = n
		}
	}
}

// SQLite is a Persister backed by a SQLite database file. Entries are
// collected in a bounded queue that keeps the newest ones and are written by
// one background goroutine in batches, once per flush interval, so a busy
// proxy writes at most about queue-size rows per interval however many
// requests it serves.
type SQLite struct {
	db      *sql.DB
	maxRows atomic.Int64
	flush   time.Duration
	wake    chan struct{} // capacity 1: entries are waiting
	quit    chan struct{} // closed by Close
	done    chan struct{}

	mu      sync.Mutex // guards the queue ring and closed
	ring    []Entry
	start   int
	n       int
	closed  bool
	skipped atomic.Uint64 // entries replaced by newer ones before a flush

	errMu   sync.Mutex
	lastErr error

	log        *slog.Logger
	failed     atomic.Uint64 // entries lost to failed writes
	lastLog    time.Time     // guarded by errMu
	unreported uint64        // failed entries not logged yet; guarded by errMu

	// wmu makes a batch write and ClearThrough exclusive. floor is the
	// highest cleared ID; entries at or below it are never written.
	wmu        sync.Mutex
	floor      string
	sincePrune int // rows written since the last prune; guarded by wmu

	// beforeWrite, when set, runs before each batch. Tests use it to stall
	// the writer.
	beforeWrite func()
}

// OpenSQLite opens or creates the database at path, switches it to WAL mode,
// migrates its schema and starts the writer. The file is created readable
// by its owner only (0600), and an existing file is restricted to that;
// SQLite gives the WAL and shared-memory files the database file's mode.
// A path containing "?" or "#" is refused: it could not be told apart from
// connection parameters.
func OpenSQLite(path string, opts ...SQLiteOption) (*SQLite, error) {
	o := sqliteOptions{queueSize: DefaultQueueSize, flush: DefaultFlushInterval}
	for _, opt := range opts {
		opt(&o)
	}
	if path == "" || strings.ContainsAny(path, "?#") || strings.HasPrefix(path, "file:") {
		return nil, fmt.Errorf("capture: sqlite path %q: want a plain file path without ?, # or a file: prefix", path)
	}
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600) //nolint:gosec // G304: the path is the operator's own setting
	if err != nil {
		return nil, fmt.Errorf("capture: open sqlite: %w", err)
	}
	err = f.Chmod(0o600)
	_ = f.Close()
	if err != nil {
		return nil, fmt.Errorf("capture: restrict sqlite file mode: %w", err)
	}
	dsn := path + "?_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)"
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("capture: open sqlite: %w", err)
	}
	// One connection: the writer is the only writer, and the pragmas above
	// are set per connection.
	db.SetMaxOpenConns(1)
	if err := migrate(db); err != nil {
		_ = db.Close()
		return nil, err
	}
	s := &SQLite{
		db:    db,
		flush: o.flush,
		ring:  make([]Entry, o.queueSize),
		wake:  make(chan struct{}, 1),
		quit:  make(chan struct{}),
		done:  make(chan struct{}),
		log:   o.log,
	}
	s.maxRows.Store(int64(o.maxRows))
	go s.run()
	return s, nil
}

func migrate(db *sql.DB) error {
	ctx := context.Background()
	var mode string
	if err := db.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&mode); err != nil {
		return fmt.Errorf("capture: sqlite journal mode: %w", err)
	}
	var version int
	if err := db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return fmt.Errorf("capture: sqlite schema version: %w", err)
	}
	if version > schemaVersion {
		return fmt.Errorf("capture: sqlite schema version %d is newer than the supported %d", version, schemaVersion)
	}
	if version == schemaVersion {
		return nil
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("capture: sqlite migrate: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	// Version 0 to 1: the captures table. Each row is an Entry in its JSON
	// shape; id orders rows by capture time.
	stmts := []string{
		`CREATE TABLE IF NOT EXISTS captures (
			id      TEXT PRIMARY KEY,
			time_ns INTEGER NOT NULL,
			data    BLOB NOT NULL
		)`,
		fmt.Sprintf("PRAGMA user_version = %d", schemaVersion),
	}
	for _, q := range stmts {
		if _, err := tx.ExecContext(ctx, q); err != nil {
			return fmt.Errorf("capture: sqlite migrate: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("capture: sqlite migrate: %w", err)
	}
	return nil
}

// Load returns up to max of the newest stored entries, newest first. Rows
// that cannot be decoded are skipped and reported by Err. When WithMaxRows
// was not given, max also becomes the number of rows the database keeps.
func (s *SQLite) Load(max int) ([]Entry, error) {
	if max < 1 {
		return nil, nil
	}
	s.maxRows.CompareAndSwap(0, int64(max))
	rows, err := s.db.QueryContext(context.Background(),
		"SELECT data FROM captures ORDER BY id DESC LIMIT ?", max)
	if err != nil {
		return nil, fmt.Errorf("capture: sqlite load: %w", err)
	}
	defer rows.Close()
	var out []Entry
	skipped := 0
	for rows.Next() {
		var data []byte
		if err := rows.Scan(&data); err != nil {
			return nil, fmt.Errorf("capture: sqlite load: %w", err)
		}
		var e Entry
		if err := json.Unmarshal(data, &e); err != nil || e.ID == "" {
			skipped++
			continue
		}
		out = append(out, e)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("capture: sqlite load: %w", err)
	}
	if skipped > 0 {
		s.setErr(fmt.Errorf("capture: sqlite load: skipped %d unreadable rows", skipped))
	}
	return out, nil
}

// Save queues e for writing. It never blocks; when the queue is full the
// oldest waiting entry is skipped (see WithQueueSize). It returns false only
// after Close.
func (s *SQLite) Save(e Entry) bool {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return false
	}
	if s.n == len(s.ring) {
		s.ring[s.start] = e
		s.start = (s.start + 1) % len(s.ring)
		s.skipped.Add(1)
	} else {
		s.ring[(s.start+s.n)%len(s.ring)] = e
		s.n++
	}
	s.mu.Unlock()
	select {
	case s.wake <- struct{}{}:
	default:
	}
	return true
}

// Skipped returns how many entries were replaced in the queue by newer ones
// before they could be written.
func (s *SQLite) Skipped() uint64 { return s.skipped.Load() }

// take empties the queue and returns its entries, oldest first.
func (s *SQLite) take() []Entry {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Entry, s.n)
	for i := range out {
		j := (s.start + i) % len(s.ring)
		out[i] = s.ring[j]
		s.ring[j] = Entry{} // drop references to bodies
	}
	s.start, s.n = 0, 0
	return out
}

// Failed returns how many entries were lost because a write failed.
func (s *SQLite) Failed() uint64 { return s.failed.Load() }

// writeFailed counts the entries of a failed batch and logs the failure,
// the first at once and later ones at most every errorLogEvery.
func (s *SQLite) writeFailed(n uint64, err error) {
	s.failed.Add(n)
	s.errMu.Lock()
	s.lastErr = err
	s.unreported += n
	now := time.Now()
	var lost uint64
	if s.log != nil && (s.lastLog.IsZero() || now.Sub(s.lastLog) >= errorLogEvery) {
		lost, s.unreported, s.lastLog = s.unreported, 0, now
	}
	s.errMu.Unlock()
	if lost > 0 {
		s.log.Error("capture: sqlite write failed, entries kept in memory only", "err", err, "lost", lost, "lost_total", s.failed.Load())
	}
}

// Err returns the last write or load problem, if any.
func (s *SQLite) Err() error {
	s.errMu.Lock()
	defer s.errMu.Unlock()
	return s.lastErr
}

func (s *SQLite) setErr(err error) {
	s.errMu.Lock()
	s.lastErr = err
	s.errMu.Unlock()
}

// Close writes the queued entries and closes the database. It is
// idempotent.
func (s *SQLite) Close() error {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil
	}
	s.closed = true
	close(s.quit)
	s.mu.Unlock()
	<-s.done
	if err := s.db.Close(); err != nil {
		return fmt.Errorf("capture: close sqlite: %w", err)
	}
	return nil
}

func (s *SQLite) run() {
	defer close(s.done)
	for closing := false; ; {
		if !closing {
			select {
			case <-s.wake:
			case <-s.quit:
				closing = true
			}
		}
		if !closing && s.flush > 0 {
			// Collect for one interval; Close cuts the wait short.
			t := time.NewTimer(s.flush)
			select {
			case <-t.C:
			case <-s.quit:
				closing = true
			}
			t.Stop()
		}
		pending := s.take()
		for len(pending) > 0 {
			batch := pending[:min(len(pending), maxBatch)]
			pending = pending[len(batch):]
			if s.beforeWrite != nil {
				s.beforeWrite()
			}
			s.wmu.Lock()
			err := s.write(batch)
			s.wmu.Unlock()
			if err != nil {
				s.writeFailed(uint64(len(batch)), err) //nolint:gosec // G115: a batch length is small and never negative
			}
		}
		if closing {
			s.mu.Lock()
			empty := s.n == 0
			s.mu.Unlock()
			if empty {
				break
			}
		}
	}
	s.wmu.Lock()
	err := s.prune(true)
	s.wmu.Unlock()
	if err != nil {
		s.setErr(err)
	}
}

// ClearThrough deletes stored rows with an ID up to and including id and
// makes the writer skip queued entries in that range. Problems are reported
// by Err.
func (s *SQLite) ClearThrough(id string) {
	s.mu.Lock()
	closed := s.closed
	s.mu.Unlock()
	if closed {
		return
	}
	s.wmu.Lock()
	defer s.wmu.Unlock()
	if id > s.floor {
		s.floor = id
	}
	if _, err := s.db.ExecContext(context.Background(), "DELETE FROM captures WHERE id <= ?", id); err != nil {
		s.setErr(fmt.Errorf("capture: sqlite clear: %w", err))
	}
}

func (s *SQLite) write(batch []Entry) error {
	ctx := context.Background()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("capture: sqlite write: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	stmt, err := tx.PrepareContext(ctx, "INSERT OR REPLACE INTO captures (id, time_ns, data) VALUES (?, ?, ?)")
	if err != nil {
		return fmt.Errorf("capture: sqlite write: %w", err)
	}
	defer stmt.Close()
	for i := range batch {
		if batch[i].ID <= s.floor {
			continue // cleared while queued
		}
		data, err := json.Marshal(batch[i])
		if err != nil {
			return fmt.Errorf("capture: sqlite write %s: %w", batch[i].ID, err)
		}
		if _, err := stmt.ExecContext(ctx, batch[i].ID, batch[i].Time.UnixNano(), data); err != nil {
			return fmt.Errorf("capture: sqlite write %s: %w", batch[i].ID, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("capture: sqlite write: %w", err)
	}
	s.sincePrune += len(batch)
	return s.prune(false)
}

// prune deletes rows beyond the newest maxRows. Unless forced it runs only
// after about a tenth of maxRows new rows, so the table may briefly hold up
// to 10% more rows than the limit.
func (s *SQLite) prune(force bool) error {
	limit := int(s.maxRows.Load())
	if limit < 1 {
		return nil
	}
	if !force && s.sincePrune < max(1, limit/10) {
		return nil
	}
	s.sincePrune = 0
	_, err := s.db.ExecContext(context.Background(),
		"DELETE FROM captures WHERE id <= (SELECT id FROM captures ORDER BY id DESC LIMIT 1 OFFSET ?)", limit)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("capture: sqlite prune: %w", err)
	}
	return nil
}
