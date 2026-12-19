package backup

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/tikhonp/proxier/internal/platform/config"
	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/db/dbtest"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/jobs"
	"github.com/tikhonp/proxier/internal/platform/jobs/jobstest"
)

var bg = context.Background()

type rig struct {
	t    *testing.T
	h    *jobstest.Harness
	s    *Service
	cfg  *config.Config
	stop func()
}

func newRig(t *testing.T, edit func(*jobs.Type)) *rig {
	t.Helper()
	h, cfg := jobstest.New(t), &config.Config{DataDir: t.TempDir(), TZ: time.UTC}
	s := New(h.DB, cfg, h.Settings, h.Events, dbtest.Discard)
	s.Now = h.Clock.Now
	r := &rig{t: t, h: h, s: s, cfg: cfg}
	r.must(h.Events.Declare(Events...))
	r.must(h.Settings.Register(Section))
	jt := s.JobType()
	if edit != nil {
		edit(&jt)
	}
	r.must(h.Sys.Register("platform", jt))
	r.must(h.Sys.RegisterSchedules("platform", s.Schedule()))
	r.stop = h.Start(h.Sys)
	return r
}

func (r *rig) must(err error) {
	r.t.Helper()
	if err != nil {
		r.t.Fatal(err)
	}
}
func (r *rig) backUp() int64 {
	r.t.Helper()
	req := r.s.Request()
	req.CreatedBy = "admin"
	e, err := r.h.Sys.EnqueueNow(bg, req)
	r.must(err)
	r.h.Drain()
	return e.ID
}
func (r *rig) events(typ string) []events.Event {
	r.t.Helper()
	l, err := events.List(bg, r.h.DB.R, events.Filter{Type: typ, Limit: 100})
	r.must(err)
	return l
}
func (r *rig) names() []string {
	r.t.Helper()
	l, err := r.s.List()
	r.must(err)
	out := make([]string, len(l))
	for i, b := range l {
		out[i] = b.Name
	}
	return out
}

func TestBackupSnapshotRetentionFailuresAndSchedule(t *testing.T) {
	t.Run("snapshot, sealed secrets, replace, TZ, and schedule", func(t *testing.T) {
		r := newRig(t, nil)
		dbtest.MustExec(t, r.h.DB, `INSERT INTO settings (key, secret_value, updated_at) VALUES ('telegram.bot_token', ?, ?)`,
			r.h.Vault.SealString("hunter2", "setting:telegram.bot_token"), db.Now())
		id := r.backUp()
		list, err := r.s.List()
		if err != nil || r.h.State(id) != jobs.Succeeded || len(list) != 1 || list[0].Name != "proxier-2026-03-10.db" || list[0].Size == 0 {
			t.Fatalf("backup: state=%s list=%+v err=%v", r.h.State(id), list, err)
		}
		if fi, _ := os.Stat(filepath.Join(r.s.Dir(), list[0].Name)); fi.Mode().Perm() != 0o600 {
			t.Fatalf("mode %v", fi.Mode().Perm())
		}
		if done := r.events("backup.completed"); len(done) != 1 || done[0].Payload["file"] != "proxier-2026-03-10.db" ||
			done[0].Payload["size"].(float64) <= 0 || done[0].Subject.String() != fmt.Sprintf("job:%d", id) || len(r.events("backup.failed")) != 0 {
			t.Fatalf("completed: %+v", done)
		}

		data, _ := os.ReadFile(filepath.Join(r.s.Dir(), list[0].Name))
		copyPath := filepath.Join(t.TempDir(), "proxier.db")
		_ = os.WriteFile(copyPath, data, 0o600)
		cp, err := db.Open(copyPath)
		r.must(err)
		defer func() { _ = cp.Close() }()
		var blob []byte
		if err := cp.R.Get(&blob, `SELECT secret_value FROM settings WHERE key = 'telegram.bot_token'`); err != nil || strings.Contains(string(blob), "hunter2") {
			t.Fatalf("blob err=%v", err)
		}
		if got, err := r.h.Vault.OpenString(blob, "setting:telegram.bot_token"); err != nil || got != "hunter2" ||
			dbtest.Count(t, r.h.DB, `SELECT count(*) FROM settings`) != dbtest.Count(t, cp, `SELECT count(*) FROM settings`) {
			t.Fatalf("open: %q %v", got, err)
		}

		dbtest.MustExec(t, r.h.DB, `INSERT INTO settings (key, value, updated_at) VALUES ('marker.second', 'yes', ?)`, db.Now())
		r.h.Clock.Advance(2 * time.Hour)
		r.backUp()
		if b, _ := os.ReadFile(filepath.Join(r.s.Dir(), "proxier-2026-03-10.db")); len(r.names()) != 1 || !strings.Contains(string(b), "marker.second") {
			t.Fatal("same-day backup did not replace")
		}
		_ = r.h.Settings.Set(bg, "admin", "general", map[string]string{"general.time_zone": "Pacific/Auckland"})
		r.backUp()
		if names := r.names(); len(names) != 2 || names[0] != "proxier-2026-03-11.db" {
			t.Fatalf("auckland day: %v", names)
		}

		// Schedule follows setting and TZ.
		r.stop()
		dbtest.MustExec(t, r.h.DB, `DELETE FROM schedules WHERE name = 'platform.backup'`)
		_ = r.h.Settings.Set(bg, "admin", "general", map[string]string{"general.time_zone": "UTC"})
		nextRun := func() (s string) {
			r.must(r.h.DB.R.Get(&s, `SELECT next_run_at FROM schedules WHERE name = 'platform.backup'`))
			return s
		}
		_ = r.h.Sys.RunSchedules(bg)
		if got := nextRun(); got != "2026-03-11T03:30:00.000Z" {
			t.Fatalf("default: %s", got)
		}
		dbtest.MustExec(t, r.h.DB, `DELETE FROM schedules WHERE name = 'platform.backup'`)
		_ = r.h.Settings.Set(bg, "admin", "general", map[string]string{"general.time_zone": "Europe/Moscow"})
		_ = r.h.Settings.Set(bg, "admin", "backups", map[string]string{"backups.time": "06:00"})
		_ = r.h.Sys.RunSchedules(bg)
		if got := nextRun(); got != "2026-03-11T03:00:00.000Z" {
			t.Fatalf("06:00 Moscow: %s", got)
		}
		if r.h.Settings.Set(bg, "admin", "backups", map[string]string{"backups.time": "25:00"}) == nil {
			t.Fatal("invalid time accepted")
		}
	})

	t.Run("pruning, keep setting, temp leftovers, and failure events", func(t *testing.T) {
		r := newRig(t, nil)
		_ = os.MkdirAll(r.s.Dir(), 0o700)
		for _, n := range []string{".proxier-2026-03-10.db.tmp", "proxier-2026-03-10.db.tmp", "proxier-2026-03-10.db-wal", "notes.txt"} {
			_ = os.WriteFile(filepath.Join(r.s.Dir(), n), []byte("half"), 0o600)
		}
		if _, _, err := r.s.Latest(); len(r.names()) != 0 || err != ErrNone {
			t.Fatalf("leftovers visible: %v %v", r.names(), err)
		}
		for i := 1; i <= 14; i++ {
			day := time.Date(2026, 3, 10, 0, 0, 0, 0, time.UTC).AddDate(0, 0, -i)
			_ = os.WriteFile(filepath.Join(r.s.Dir(), day.Format(FileLayout)), []byte("old"), 0o600)
		}
		b, rc, err := r.s.Latest()
		if err != nil || b.Name != "proxier-2026-03-09.db" {
			t.Fatalf("Latest: %+v %v", b, err)
		}
		_ = rc.Close()

		r.backUp()
		if names := r.names(); len(names) != 14 || names[0] != "proxier-2026-03-10.db" || names[13] != "proxier-2026-02-25.db" {
			t.Fatalf("kept 14: %v", names)
		}
		if _, err := os.Stat(filepath.Join(r.s.Dir(), ".proxier-2026-03-10.db.tmp")); !os.IsNotExist(err) {
			t.Fatal("tmp leftover not cleaned")
		}
		_ = r.h.Settings.Set(bg, "admin", "backups", map[string]string{"backups.keep": "3"})
		r.h.Clock.Advance(24 * time.Hour)
		r.backUp()
		if names := r.names(); len(names) != 3 || names[0] != "proxier-2026-03-11.db" {
			t.Fatalf("keep=3: %v", names)
		}

		f := newRig(t, func(jt *jobs.Type) { jt.MaxAttempts = 1 })
		_ = os.WriteFile(filepath.Join(f.cfg.DataDir, "backups"), []byte("in the way"), 0o600)
		fid := f.backUp()
		bad := f.events("backup.failed")
		typ, _ := f.h.Events.Lookup("backup.failed")
		if f.h.State(fid) != jobs.Failed || len(bad) != 1 || bad[0].Payload["error"] == "" ||
			bad[0].Actor != fmt.Sprintf("job:%d", fid) || len(f.events("job.failed")) != 0 || !typ.Notify {
			t.Fatalf("failed: state=%s bad=%+v", f.h.State(fid), bad)
		}
		if os.Geteuid() != 0 {
			u := newRig(t, nil)
			_ = os.MkdirAll(u.s.Dir(), 0o500)
			t.Cleanup(func() { _ = os.Chmod(u.s.Dir(), 0o700) })
			id := u.backUp()
			msg, _ := u.events("backup.failed")[0].Payload["error"].(string)
			if u.h.State(id) != jobs.Failed || !strings.Contains(msg, u.s.Dir()) || !strings.Contains(msg, "not writable") || !strings.Contains(msg, "uid") {
				t.Fatalf("unwritable: state=%s msg=%q", u.h.State(id), msg)
			}
		}
	})
}

func TestBackupDoesNotBlockWrites(t *testing.T) {
	r := newRig(t, nil)
	dbtest.MustExec(t, r.h.DB, `CREATE TABLE filler (id INTEGER PRIMARY KEY, data BLOB NOT NULL) STRICT`)
	dbtest.MustExec(t, r.h.DB, `WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < 4000) INSERT INTO filler (data) SELECT zeroblob(8000) FROM n`)
	var snapshotting atomic.Bool
	var during atomic.Int64
	stop, written, done := make(chan struct{}), make(chan struct{}, 1), make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				return
			default:
			}
			if err := r.h.DB.Write(bg, func(tx *sqlx.Tx) error {
				_, err := tx.Exec(`INSERT INTO settings (key, value, updated_at) VALUES ('marker.write', 'x', ?) ON CONFLICT (key) DO UPDATE SET value = excluded.value`, db.Now())
				return err
			}); err != nil {
				t.Error(err)
				return
			}
			select {
			case written <- struct{}{}:
			default:
			}
			if snapshotting.Load() {
				during.Add(1)
			}
			time.Sleep(time.Millisecond)
		}
	}()
	<-written
	snapshotting.Store(true)
	r.backUp()
	snapshotting.Store(false)
	close(stop)
	<-done
	if during.Load() == 0 {
		t.Fatal("no write completed during snapshot")
	}
}
