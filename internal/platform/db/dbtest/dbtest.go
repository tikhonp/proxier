// Package dbtest gives tests a real SQLite database in a temporary file, with
// the platform's migrations applied.
package dbtest

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/migrations"
	"github.com/tikhonp/proxier/internal/platform/testwait"
)

type source struct {
	name string
	fs   fs.FS
}

func (s source) Name() string      { return s.name }
func (s source) Migrations() fs.FS { return s.fs }

// Source wraps an embedded migrations filesystem as a db.MigrationSource.
func Source(name string, fsys fs.FS) db.MigrationSource { return source{name, fsys} }

// UpTo returns a MigrationSource containing only the first n *.sql files of src.
func UpTo(t testing.TB, src db.MigrationSource, n int) db.MigrationSource {
	t.Helper()
	files, err := fs.Glob(src.Migrations(), "*.sql")
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(files)
	m := fstest.MapFS{}
	for _, f := range files[:n] {
		b, err := fs.ReadFile(src.Migrations(), f)
		if err != nil {
			t.Fatal(err)
		}
		m[f] = &fstest.MapFile{Data: b}
	}
	return source{src.Name(), m}
}

// MustExec executes query on d.W and fails the test on error.
func MustExec(t testing.TB, d *db.DB, query string, args ...any) {
	t.Helper()
	if _, err := d.W.Exec(query, args...); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
}

// MustFail executes query on d.W and fails the test if it succeeds.
func MustFail(t testing.TB, d *db.DB, what, query string, args ...any) {
	t.Helper()
	if _, err := d.W.Exec(query, args...); err == nil {
		t.Fatalf("%s: expected error, got nil", what)
	}
}

// Count runs a single-int query on d.R and fails the test on error.
func Count(t testing.TB, d *db.DB, query string, args ...any) int {
	t.Helper()
	var n int
	if err := d.R.Get(&n, query, args...); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	return n
}

// RoundTrip migrates src up (after platform migrations when src is a module),
// checks wantTables matching prefix, migrates every version back down, checks
// zero tables remain, and migrates back up again.
func RoundTrip(t testing.TB, src db.MigrationSource, prefix string, wantTables int) {
	t.Helper()
	ctx := context.Background()
	d := OpenEmpty(t)
	sources := []db.MigrationSource{Platform}
	if src.Name() != Platform.Name() {
		sources = append(sources, src)
	}
	if err := db.MigrateUp(ctx, d, Discard, sources...); err != nil {
		t.Fatalf("up: %v", err)
	}
	countTables := func() int {
		if prefix == "" {
			return Count(t, d, `SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name NOT LIKE 'sqlite_%' AND name NOT LIKE '%goose_db_version'`)
		}
		return Count(t, d, `SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name LIKE ?`, prefix+"%")
	}
	if n := countTables(); n != wantTables {
		t.Fatalf("up: %d tables, want %d", n, wantTables)
	}
	files, err := fs.Glob(src.Migrations(), "*.sql")
	if err != nil {
		t.Fatal(err)
	}
	for i := range files {
		if err := db.MigrateDown(ctx, d, Discard, src); err != nil {
			t.Fatalf("down %d: %v", i+1, err)
		}
	}
	if n := countTables(); n != 0 {
		t.Fatalf("after down: %d tables left", n)
	}
	if err := db.MigrateUp(ctx, d, Discard, src); err != nil {
		t.Fatalf("up again: %v", err)
	}
	if n := countTables(); n != wantTables {
		t.Fatalf("up again: %d tables, want %d", n, wantTables)
	}
}

// WaitFor polls cond until it returns true or timeout (scaled by testwait) expires.
func WaitFor(t testing.TB, timeout time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := testwait.Deadline(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

// Clock is a thread-safe fake clock for tests.
type Clock struct {
	mu sync.Mutex
	t  time.Time
}

// NewClock returns a Clock set to t.
func NewClock(t time.Time) *Clock { return &Clock{t: t} }

func (c *Clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *Clock) Advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

func (c *Clock) Set(t time.Time) {
	c.mu.Lock()
	c.t = t
	c.mu.Unlock()
}

// Platform is the platform's migration source.
var Platform db.MigrationSource = source{"platform", migrations.FS}

// Open returns a migrated database that is closed when the test ends. The
// platform's migrations always run first, then those of extra.
func Open(t testing.TB, extra ...db.MigrationSource) *db.DB {
	t.Helper()
	path := filepath.Join(t.TempDir(), "proxier.db")
	Seed(t, path, append([]db.MigrationSource{Platform}, extra...)...)
	d, err := db.Open(path)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })
	return d
}

// OpenEmpty returns a database with no migrations applied.
func OpenEmpty(t testing.TB) *db.DB {
	t.Helper()
	d, err := db.Open(filepath.Join(t.TempDir(), "proxier.db"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	t.Cleanup(func() { _ = d.Close() })
	return d
}

// Discard is a logger that drops everything.
var Discard = slog.New(slog.NewTextHandler(io.Discard, nil))

var (
	seedsMu sync.Mutex
	seeds   = map[string]*seed{}
)

type seed struct {
	once  sync.Once
	bytes []byte
	err   error
}

// Seed writes to path a database file with every migration of sources
// applied, as db.MigrateUp leaves it. Migrating under -race takes most of a
// second, so each set of migrations runs once per test binary and every test
// gets a copy of the file.
func Seed(t testing.TB, path string, sources ...db.MigrationSource) {
	t.Helper()
	key, err := seedKey(sources)
	if err != nil {
		t.Fatalf("seed: %v", err)
	}
	seedsMu.Lock()
	s, ok := seeds[key]
	if !ok {
		s = &seed{}
		seeds[key] = s
	}
	seedsMu.Unlock()
	s.once.Do(func() { s.bytes, s.err = migrated(sources) })
	if s.err != nil {
		t.Fatalf("seed: %v", s.err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatalf("seed: %v", err)
	}
	if err := os.WriteFile(path, s.bytes, 0o600); err != nil {
		t.Fatalf("seed: %v", err)
	}
}

// seedKey names a set of migrations by its content, so two sources that
// share a name but not their files never share a seed.
func seedKey(sources []db.MigrationSource) (string, error) {
	h := sha256.New()
	for _, src := range sources {
		_, _ = io.WriteString(h, src.Name()+"\x00")
		fsys := src.Migrations()
		if fsys == nil {
			continue
		}
		err := fs.WalkDir(fsys, ".", func(p string, e fs.DirEntry, err error) error {
			if err != nil || e.IsDir() {
				return err
			}
			b, err := fs.ReadFile(fsys, p)
			if err != nil {
				return err
			}
			_, _ = io.WriteString(h, p+"\x00")
			_, _ = h.Write(b)
			return nil
		})
		if err != nil {
			return "", err
		}
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

func migrated(sources []db.MigrationSource) ([]byte, error) {
	dir, err := os.MkdirTemp("", "proxier-seed-")
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	path := filepath.Join(dir, "proxier.db")
	d, err := db.Open(path)
	if err != nil {
		return nil, err
	}
	if err := db.MigrateUp(context.Background(), d, Discard, sources...); err != nil {
		_ = d.Close()
		return nil, err
	}
	// Everything goes into the main file, so the copy needs no -wal beside it.
	if _, err := d.W.Exec(`PRAGMA wal_checkpoint(TRUNCATE)`); err != nil {
		_ = d.Close()
		return nil, err
	}
	if err := d.Close(); err != nil {
		return nil, err
	}
	return os.ReadFile(path)
}

// DownTo rolls src back until its migration v is the newest applied, so a
// test of an old schema holds when later migrations are added: a count back
// from the newest would change meaning with each one.
func DownTo(t testing.TB, d *db.DB, src db.MigrationSource, v int) {
	t.Helper()
	files, err := fs.Glob(src.Migrations(), "*.sql")
	if err != nil {
		t.Fatal(err)
	}
	for range len(files) - v {
		if err := db.MigrateDown(context.Background(), d, Discard, src); err != nil {
			t.Fatalf("down to %d: %v", v, err)
		}
	}
}
