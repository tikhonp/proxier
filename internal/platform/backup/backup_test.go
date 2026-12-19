package backup

import (
	"context"
	"errors"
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
	jt := s.JobType()
	if edit != nil {
		edit(&jt)
	}
	r.must(errors.Join(h.Events.Declare(Events...), h.Settings.Register(Section), h.Sys.Register("platform", jt), h.Sys.RegisterSchedules("platform", s.Schedule())))
	r.stop = h.Start(h.Sys)
	return r
}
func (r *rig) must(err error) { r.t.Helper(); r.check(err == nil, "%v", err) }
func (r *rig) check(ok bool, msg string, args ...any) {
	r.t.Helper()
	if !ok {
		r.t.Fatalf(msg, args...)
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
		dbtest.MustExec(t, r.h.DB, `INSERT INTO settings (key, secret_value, updated_at) VALUES ('telegram.bot_token', ?, ?)`, r.h.Vault.SealString("hunter2", "setting:telegram.bot_token"), db.Now())
		id := r.backUp()
		list, err := r.s.List()
		fi, _ := os.Stat(filepath.Join(r.s.Dir(), list[0].Name))
		done := r.events("backup.completed")
		r.check(err == nil && r.h.State(id) == jobs.Succeeded && len(list) == 1 && list[0].Name == "proxier-2026-03-10.db" && list[0].Size > 0 && fi.Mode().Perm() == 0o600 &&
			len(done) == 1 && done[0].Payload["file"] == "proxier-2026-03-10.db" && done[0].Payload["size"].(float64) > 0 && done[0].Subject.String() == fmt.Sprintf("job:%d", id) && len(r.events("backup.failed")) == 0, "snapshot")

		data, _ := os.ReadFile(filepath.Join(r.s.Dir(), list[0].Name))
		copyPath := filepath.Join(t.TempDir(), "proxier.db")
		_ = os.WriteFile(copyPath, data, 0o600)
		cp, err := db.Open(copyPath)
		r.must(err)
		defer func() { _ = cp.Close() }()
		var blob []byte
		r.must(cp.R.Get(&blob, `SELECT secret_value FROM settings WHERE key = 'telegram.bot_token'`))
		got, err := r.h.Vault.OpenString(blob, "setting:telegram.bot_token")
		r.check(err == nil && !strings.Contains(string(blob), "hunter2") && got == "hunter2" && dbtest.Count(t, r.h.DB, `SELECT count(*) FROM settings`) == dbtest.Count(t, cp, `SELECT count(*) FROM settings`), "copy open")

		dbtest.MustExec(t, r.h.DB, `INSERT INTO settings (key, value, updated_at) VALUES ('marker.second', 'yes', ?)`, db.Now())
		r.h.Clock.Advance(2 * time.Hour)
		r.backUp()
		b, _ := os.ReadFile(filepath.Join(r.s.Dir(), "proxier-2026-03-10.db"))
		r.check(len(r.names()) == 1 && strings.Contains(string(b), "marker.second"), "same-day replace")
		_ = r.h.Settings.Set(bg, "admin", "general", map[string]string{"general.time_zone": "Pacific/Auckland"})
		r.backUp()
		r.check(len(r.names()) == 2 && r.names()[0] == "proxier-2026-03-11.db", "auckland: %v", r.names())

		r.stop()
		nextRun := func(tz, tm string) (s string) {
			dbtest.MustExec(t, r.h.DB, `DELETE FROM schedules WHERE name = 'platform.backup'`)
			_ = r.h.Settings.Set(bg, "admin", "general", map[string]string{"general.time_zone": tz})
			if tm != "" {
				_ = r.h.Settings.Set(bg, "admin", "backups", map[string]string{"backups.time": tm})
			}
			_ = r.h.Sys.RunSchedules(bg)
			r.must(r.h.DB.R.Get(&s, `SELECT next_run_at FROM schedules WHERE name = 'platform.backup'`))
			return s
		}
		r.check(nextRun("UTC", "") == "2026-03-11T03:30:00.000Z" && nextRun("Europe/Moscow", "06:00") == "2026-03-11T03:00:00.000Z" &&
			r.h.Settings.Set(bg, "admin", "backups", map[string]string{"backups.time": "25:00"}) != nil, "schedule TZ/validation")
	})

	t.Run("pruning, keep setting, temp leftovers, and failure events", func(t *testing.T) {
		r := newRig(t, nil)
		_ = os.MkdirAll(r.s.Dir(), 0o700)
		for _, n := range []string{".proxier-2026-03-10.db.tmp", "proxier-2026-03-10.db.tmp", "proxier-2026-03-10.db-wal", "notes.txt"} {
			_ = os.WriteFile(filepath.Join(r.s.Dir(), n), []byte("half"), 0o600)
		}
		_, _, err := r.s.Latest()
		r.check(len(r.names()) == 0 && err == ErrNone, "leftovers visible")
		for i := 1; i <= 14; i++ {
			_ = os.WriteFile(filepath.Join(r.s.Dir(), time.Date(2026, 3, 10, 0, 0, 0, 0, time.UTC).AddDate(0, 0, -i).Format(FileLayout)), []byte("old"), 0o600)
		}
		b, rc, err := r.s.Latest()
		r.check(err == nil && b.Name == "proxier-2026-03-09.db", "Latest: %+v %v", b, err)
		_ = rc.Close()

		r.backUp()
		names := r.names()
		_, tmpErr := os.Stat(filepath.Join(r.s.Dir(), ".proxier-2026-03-10.db.tmp"))
		r.check(len(names) == 14 && names[0] == "proxier-2026-03-10.db" && names[13] == "proxier-2026-02-25.db" && os.IsNotExist(tmpErr), "kept 14")
		_ = r.h.Settings.Set(bg, "admin", "backups", map[string]string{"backups.keep": "3"})
		r.h.Clock.Advance(24 * time.Hour)
		r.backUp()
		r.check(len(r.names()) == 3 && r.names()[0] == "proxier-2026-03-11.db", "keep=3")

		f := newRig(t, func(jt *jobs.Type) { jt.MaxAttempts = 1 })
		_ = os.WriteFile(filepath.Join(f.cfg.DataDir, "backups"), []byte("in the way"), 0o600)
		fid := f.backUp()
		bad := f.events("backup.failed")
		typ, _ := f.h.Events.Lookup("backup.failed")
		f.check(f.h.State(fid) == jobs.Failed && len(bad) == 1 && bad[0].Payload["error"] != "" && bad[0].Actor == fmt.Sprintf("job:%d", fid) && len(f.events("job.failed")) == 0 && typ.Notify, "failed")
		if os.Geteuid() != 0 {
			u := newRig(t, nil)
			_ = os.MkdirAll(u.s.Dir(), 0o500)
			t.Cleanup(func() { _ = os.Chmod(u.s.Dir(), 0o700) })
			id := u.backUp()
			msg, _ := u.events("backup.failed")[0].Payload["error"].(string)
			u.check(u.h.State(id) == jobs.Failed && strings.Contains(msg, u.s.Dir()) && strings.Contains(msg, "not writable") && strings.Contains(msg, "uid"), "unwritable: %q", msg)
		}
	})

	t.Run("does not block concurrent writes", func(t *testing.T) {
		r := newRig(t, nil)
		dbtest.MustExec(t, r.h.DB, `CREATE TABLE filler (id INTEGER PRIMARY KEY, data BLOB NOT NULL) STRICT`)
		dbtest.MustExec(t, r.h.DB, `WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < 4000) INSERT INTO filler (data) SELECT zeroblob(8000) FROM n`)
		var stop, snapshotting atomic.Bool
		var during atomic.Int64
		written, done := make(chan struct{}, 1), make(chan struct{})
		go func() {
			defer close(done)
			for !stop.Load() {
				if err := r.h.DB.Write(bg, func(tx *sqlx.Tx) error {
					return db.Exec(bg, tx, `INSERT INTO settings (key, value, updated_at) VALUES ('marker.write', 'x', ?) ON CONFLICT (key) DO UPDATE SET value = excluded.value`, db.Now())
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
		stop.Store(true)
		<-done
		r.check(during.Load() > 0, "no write completed during snapshot")
	})
}
