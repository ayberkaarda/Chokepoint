package capture

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"path/filepath"
	"testing"
	"time"
)

func openTestDB(t *testing.T, path string, opts ...SQLiteOption) *SQLite {
	t.Helper()
	db, err := OpenSQLite(path, opts...)
	if err != nil {
		t.Fatal(err)
	}
	return db
}

func countRows(t *testing.T, path string) int {
	t.Helper()
	db := openTestDB(t, path)
	defer db.Close()
	var n int
	if err := db.db.QueryRowContext(context.Background(), "SELECT COUNT(*) FROM captures").Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestSQLiteRoundTripAndReload(t *testing.T) {
	path := filepath.Join(t.TempDir(), "capture.db")
	db := openTestDB(t, path)
	s, err := Open(WithCapacity(3), WithPersister(db))
	if err != nil {
		t.Fatal(err)
	}
	var added []string
	for i := 0; i < 5; i++ {
		added = append(added, s.Add(Entry{
			Path: fmt.Sprintf("/p/%d", i), Status: 200, Duration: time.Duration(i) * time.Millisecond,
			ReqHeader: http.Header{"Authorization": {"secret"}},
			RespBody:  []byte{0xff, byte(i)},
		}))
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal("second Close:", err)
	}
	if err := db.Err(); err != nil {
		t.Fatal(err)
	}
	if n := countRows(t, path); n != 3 {
		t.Fatalf("rows = %d, want 3 (retained to capacity)", n)
	}

	db2 := openTestDB(t, path)
	s2, err := Open(WithCapacity(10), WithPersister(db2), WithClock(func() time.Time { return time.Unix(1, 0) }))
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	if s2.Len() != 3 {
		t.Fatalf("reloaded %d entries, want 3", s2.Len())
	}
	if got, want := ids(s2.List(Filter{}, 10, "")), []string{added[4], added[3], added[2]}; fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("reloaded = %v, want %v", got, want)
	}
	e, ok := s2.Get(added[4])
	if !ok || e.Path != "/p/4" || e.Duration != 4*time.Millisecond || !bytes.Equal(e.RespBody, []byte{0xff, 4}) ||
		e.ReqHeader.Get("Authorization") != RedactedValue {
		t.Fatalf("reloaded entry = %+v", e)
	}
	// New IDs continue after the loaded ones even with a clock behind them.
	if id := s2.Add(Entry{}); id <= added[4] {
		t.Fatalf("new id %s not after %s", id, added[4])
	}
}

func TestSQLiteMaxRowsAndMigration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "capture.db")
	s := New(WithCapacity(100), WithPersister(openTestDB(t, path, WithMaxRows(4))))
	for i := 0; i < 50; i++ {
		s.Add(Entry{Path: fmt.Sprint(i)})
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if n := countRows(t, path); n != 4 {
		t.Fatalf("rows = %d, want 4", n)
	}
	db := openTestDB(t, path)
	var version int
	var mode string
	ctx := context.Background()
	if err := db.db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		t.Fatal(err)
	}
	if err := db.db.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&mode); err != nil {
		t.Fatal(err)
	}
	if version != schemaVersion || mode != "wal" {
		t.Fatalf("version %d, mode %q", version, mode)
	}
	if _, err := db.db.ExecContext(ctx, "PRAGMA user_version = 99"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.db.ExecContext(ctx, "INSERT INTO captures VALUES ('zzzz', 0, 'not json')"); err != nil {
		t.Fatal(err)
	}
	entries, err := db.Load(10)
	if err != nil || len(entries) != 4 || db.Err() == nil {
		t.Fatalf("Load with a bad row = %d entries, %v, Err %v", len(entries), err, db.Err())
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenSQLite(path); err == nil {
		t.Fatal("opened a database with a newer schema")
	}
}

func TestSQLiteQueueOverflow(t *testing.T) {
	path := filepath.Join(t.TempDir(), "capture.db")
	db := openTestDB(t, path, WithQueueSize(2), WithFlushInterval(0))
	release := make(chan struct{})
	started := make(chan struct{}, 1)
	db.beforeWrite = func() {
		select {
		case started <- struct{}{}:
		default:
		}
		<-release
	}
	s := New(WithPersister(db))
	s.Add(Entry{Path: "/first"}) // taken by the writer, which then stalls
	<-started
	done := make(chan struct{})
	go func() {
		for i := 0; i < 10; i++ {
			s.Add(Entry{Path: "/more"})
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Add blocked on a full queue")
	}
	// The queue keeps the newest two; the eight older ones are skipped.
	if st := s.Stats(); st.Skipped != 8 || st.Dropped != 0 || st.Len != 11 || !st.Persistent {
		t.Fatalf("stats = %+v, want 8 skipped of 11", st)
	}
	close(release)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if n := countRows(t, path); n != 3 {
		t.Fatalf("rows = %d, want 3", n)
	}
	if db.Save(Entry{ID: "x"}) {
		t.Fatal("Save after Close succeeded")
	}
}

func TestLoadErrorLeavesStoreEmpty(t *testing.T) {
	db := openTestDB(t, filepath.Join(t.TempDir(), "capture.db"))
	if err := db.db.Close(); err != nil {
		t.Fatal(err)
	}
	s, err := Open(WithPersister(db))
	if err == nil || s.LoadErr() == nil || s.Len() != 0 {
		t.Fatalf("Open with a closed database = %v, %d entries", err, s.Len())
	}
	s.Add(Entry{})
	if s.Len() != 1 {
		t.Fatal("store unusable after a load error")
	}
	_ = s.Close()
}

func TestClear(t *testing.T) {
	path := filepath.Join(t.TempDir(), "capture.db")
	s := New(WithCapacity(5), WithPersister(openTestDB(t, path)))
	var last string
	for i := 0; i < 8; i++ {
		last = s.Add(Entry{Path: fmt.Sprint(i)})
	}
	if n := s.Clear(); n != 5 || s.Len() != 0 {
		t.Fatalf("Clear = %d, Len = %d", n, s.Len())
	}
	if _, ok := s.Get(last); ok {
		t.Fatal("cleared entry still readable")
	}
	after := s.Add(Entry{Path: "/after"})
	if after <= last {
		t.Fatalf("id after Clear %s <= %s", after, last)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s2 := New(WithPersister(openTestDB(t, path)))
	defer s2.Close()
	if got := ids(s2.List(Filter{}, 10, "")); fmt.Sprint(got) != fmt.Sprint([]string{after}) {
		t.Fatalf("after restart = %v, want [%s]", got, after)
	}
	if !IsRedacted(RedactedValue) || IsRedacted("Bearer x") {
		t.Fatal("IsRedacted")
	}
}

func TestWithSQLite(t *testing.T) {
	path := filepath.Join(t.TempDir(), "capture.db")
	s, err := Open(WithSQLite(path, WithQueueSize(8)))
	if err != nil {
		t.Fatal(err)
	}
	id := s.Add(Entry{Path: "/kept"})
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s2, err := Open(WithSQLite(path))
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	if e, ok := s2.Get(id); !ok || e.Path != "/kept" || !s2.Stats().Persistent {
		t.Fatalf("reloaded = %+v, %v", e, ok)
	}
	bad, err := Open(WithSQLite(filepath.Join(t.TempDir(), "missing", "dir", "x.db")))
	if err == nil || bad.Stats().Persistent {
		t.Fatal("bad path opened")
	}
	bad.Add(Entry{})
	_ = bad.Close()
}
