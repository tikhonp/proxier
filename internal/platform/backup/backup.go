// Package backup writes nightly snapshots of the database (docs/deployment.md):
// a consistent copy made with VACUUM INTO into /data/backups, the newest 14
// kept. Secrets in a copy stay sealed, so restoring needs the same master key.
package backup

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/tikhonp/proxier/internal/platform/config"
	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/jobs"
	"github.com/tikhonp/proxier/internal/platform/settings"
)

const (
	JobType    = "platform.backup"
	FileLayout = "proxier-2006-01-02.db"
)

var (
	namePattern = regexp.MustCompile(`^proxier-\d{4}-\d{2}-\d{2}\.db$`)
	tmpPattern  = regexp.MustCompile(`^\.proxier-\d{4}-\d{2}-\d{2}\.db\.tmp$`)
	ErrNone     = errors.New("backup: no backups yet")
)

var Section = settings.Section{
	Name: "backups", Module: "platform",
	Fields: []settings.Field{
		{Key: "backups.time", Kind: settings.String, Default: "03:30", MaxLen: 5, Validate: validClock},
		{Key: "backups.keep", Kind: settings.Int, Default: "14", Min: 1, Max: 90},
	},
}

func validClock(v string) error {
	if _, err := time.Parse("15:04", v); err != nil || len(v) != 5 {
		return errors.New("must be a time like 03:30")
	}
	return nil
}

var Events = []events.Type{
	{Name: "backup.completed", Module: "platform", Description: "A database backup was written."},
	{Name: "backup.failed", Module: "platform", Notify: true, Emoji: "🔴", Description: "A database backup failed."},
}

type Backup struct {
	Name    string // "proxier-2026-10-07.db"
	Size    int64
	ModTime time.Time
}

type Service struct {
	Now func() time.Time

	d   *db.DB
	cfg *config.Config
	st  *settings.Store
	ev  *events.Catalog
	log *slog.Logger
}

func New(d *db.DB, cfg *config.Config, st *settings.Store, ev *events.Catalog, log *slog.Logger) *Service {
	return &Service{Now: time.Now, d: d, cfg: cfg, st: st, ev: ev, log: log}
}

func (s *Service) Dir() string { return filepath.Join(s.cfg.DataDir, "backups") }

func (s *Service) JobType() jobs.Type {
	return jobs.Type{
		Name: JobType, Queue: jobs.Maintenance, MaxAttempts: 2, Backoff: []time.Duration{15 * time.Minute},
		Steps:    []jobs.Step{{Name: "snapshot", Run: s.snapshot}, {Name: "prune", Run: s.prune}},
		OnFailed: s.onFailed,
	}
}

func (s *Service) Schedule() jobs.Schedule {
	return jobs.Schedule{
		Name: JobType, At: "03:30", Setting: "backups.time",
		Request: func(context.Context) (jobs.Request, error) { return s.Request(), nil },
	}
}

func (s *Service) Request() jobs.Request {
	return jobs.Request{Type: JobType, CoalescingKey: JobType}
}

type payload struct {
	File string `json:"file"`
	Size int64  `json:"size"`
}

func (s *Service) snapshot(ctx context.Context, r *jobs.Run) error {
	dir := s.Dir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	name := s.Now().In(s.st.Location(ctx, s.cfg.TZ)).Format(FileLayout)
	tmp := filepath.Join(dir, "."+name+".tmp")
	_ = os.Remove(tmp)
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if errors.Is(err, os.ErrPermission) {
		return jobs.Permanent(notWritable(dir))
	}
	if err != nil {
		return err
	}
	_ = f.Close()
	if err := s.d.VacuumInto(ctx, tmp); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("snapshot: %w", err)
	}
	if sf, err := os.Open(tmp); err != nil {
		_ = os.Remove(tmp)
		return err
	} else {
		syncErr := sf.Sync()
		_ = sf.Close()
		if syncErr != nil {
			_ = os.Remove(tmp)
			return syncErr
		}
	}
	dest := filepath.Join(dir, name)
	if err := os.Rename(tmp, dest); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	fi, err := os.Stat(dest)
	if err != nil {
		return err
	}
	r.Log().Info("Wrote %s (%d bytes)", name, fi.Size())
	return r.SavePayload(ctx, payload{File: name, Size: fi.Size()})
}

func notWritable(dir string) error {
	owner := ""
	if fi, err := os.Stat(dir); err == nil {
		if st, ok := fi.Sys().(*syscall.Stat_t); ok {
			owner = fmt.Sprintf(", owned by uid %d with mode %v", st.Uid, fi.Mode().Perm())
		}
	}
	return fmt.Errorf("the backup directory %s is not writable by uid %d%s: chown it to %d", dir, os.Geteuid(), owner, os.Geteuid())
}

func (s *Service) prune(ctx context.Context, r *jobs.Run) error {
	keep, err := s.st.GetInt(ctx, "backups.keep")
	if err != nil {
		return err
	}
	list, err := s.List()
	if err != nil {
		return err
	}
	for _, b := range list[min(int(keep), len(list)):] {
		if err := os.Remove(filepath.Join(s.Dir(), b.Name)); err != nil && !os.IsNotExist(err) {
			return err
		}
		r.Log().Info("Removed %s", b.Name)
	}
	entries, _ := os.ReadDir(s.Dir())
	for _, e := range entries {
		if tmpPattern.MatchString(e.Name()) {
			_ = os.Remove(filepath.Join(s.Dir(), e.Name()))
		}
	}
	var p payload
	if err := r.Payload(&p); err != nil {
		return jobs.Permanent(err)
	}
	return s.d.Write(ctx, func(tx *sqlx.Tx) error {
		_, err := s.ev.Record(ctx, tx, events.Event{
			Type: "backup.completed", Subject: events.IntSubject("job", r.Info().ID), Actor: r.Info().Actor(),
			Payload: map[string]any{"file": p.File, "size": p.Size},
		})
		return err
	})
}

func (s *Service) onFailed(ctx context.Context, tx *sqlx.Tx, j jobs.Info, err error) error {
	msg := err.Error()
	if r := []rune(msg); len(r) > 500 {
		msg = string(r[:500])
	}
	_, rerr := s.ev.Record(ctx, tx, events.Event{
		Type: "backup.failed", Subject: events.IntSubject("job", j.ID), Actor: j.Actor(),
		Payload: map[string]any{"error": msg},
	})
	return rerr
}

// List returns the backups, newest first. Half-written files are not listed.
func (s *Service) List() ([]Backup, error) {
	entries, err := os.ReadDir(s.Dir())
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []Backup
	for _, e := range entries {
		if e.IsDir() || !namePattern.MatchString(e.Name()) {
			continue
		}
		if fi, err := e.Info(); err == nil {
			out = append(out, Backup{Name: e.Name(), Size: fi.Size(), ModTime: fi.ModTime()})
		}
	}
	slices.SortFunc(out, func(a, b Backup) int { return -strings.Compare(a.Name, b.Name) })
	return out, nil
}

// Latest opens the newest backup. ErrNone when there is none.
func (s *Service) Latest() (Backup, io.ReadCloser, error) {
	for range 3 {
		list, err := s.List()
		if err != nil {
			return Backup{}, nil, err
		}
		if len(list) == 0 {
			return Backup{}, nil, ErrNone
		}
		f, err := os.Open(filepath.Join(s.Dir(), list[0].Name))
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return Backup{}, nil, err
		}
		return list[0], f, nil
	}
	return Backup{}, nil, ErrNone
}
