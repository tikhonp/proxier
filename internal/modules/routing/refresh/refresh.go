// Package refresh keeps upstream services current: daily rounds, on-demand refresh,
// safety checks, accept/dismiss decisions, and digests.
package refresh

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/tikhonp/proxier/internal/modules/routing/change"
	"github.com/tikhonp/proxier/internal/modules/routing/conf"
	"github.com/tikhonp/proxier/internal/modules/routing/lists"
	"github.com/tikhonp/proxier/internal/modules/routing/selector"
	"github.com/tikhonp/proxier/internal/modules/routing/services"
	"github.com/tikhonp/proxier/internal/modules/routing/snapshot"
	"github.com/tikhonp/proxier/internal/modules/routing/sources"
	"github.com/tikhonp/proxier/internal/modules/routing/store"
	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/jobs"
	"github.com/tikhonp/proxier/internal/platform/settings"
)

var (
	ErrNotWaiting = errors.New("refresh: the snapshot isn't waiting for a decision")
	RoundSubject  = events.Subject{Type: "routing", ID: "refresh"}
)

const (
	Same, Accepted, Rejected, Failed = "same", "accepted", "rejected", "failed"
	FailingAfter                     = 3
	ReasonEmpty, ReasonShrink        = "empty", "shrink"
	JobRefresh, JobRound             = "routing.refresh", "routing.refresh_round"
)

type Outcome struct {
	ServiceID      int64
	Tag, Result    string
	Added, Removed int
	Err            error
}
type Digest struct{ Changed, Added, Removed, Rejected, Failing, StillFailing, Services int }

func (d Digest) Payload() map[string]any {
	return map[string]any{"changed": d.Changed, "added": d.Added, "removed": d.Removed, "rejected": d.Rejected, "failing": d.Failing, "still_failing": d.StillFailing, "services": d.Services}
}

type refreshPayload struct {
	ServiceID int64 `json:"service_id"`
}
type roundPayload struct {
	Done     []int64         `json:"done,omitempty"`
	Failed   map[string]bool `json:"failed,omitempty"`
	Services int             `json:"services"`
}
type Deps struct {
	DB       *db.DB
	Events   *events.Catalog
	Settings *settings.Store
	Jobs     *jobs.System
	Services *services.Service
	Lists    *lists.Service
	Resolver *sources.Resolver
	Marker   change.Marker
	Now      func() time.Time
	Log      *slog.Logger
}
type Service struct{ d Deps }

func New(d Deps) *Service { store.InitDeps(&d.Now, &d.Log, &d.Marker); return &Service{d: d} }
func (s *Service) rec(w *store.Tx, typ string, sub events.Subject, actor string, p map[string]any) {
	w.Record(s.d.Events, s.d.Now, typ, sub, actor, p)
}
func (s *Service) Waiting(ctx context.Context, serviceID int64) (services.Snapshot, bool, error) {
	r, ok, err := store.Waiting(ctx, s.d.DB.R, serviceID)
	return services.FromRow(r), ok, err
}
func (s *Service) States(ctx context.Context) (map[int64]string, error) {
	return store.States(ctx, s.d.DB.R)
}
func (s *Service) State(ctx context.Context, serviceID int64) (string, error) {
	all, err := store.States(ctx, s.d.DB.R)
	if err != nil {
		return "", err
	}
	if st, ok := all[serviceID]; ok {
		return st, nil
	}
	return "", services.ErrNotFound
}
func (s *Service) LastDigest(ctx context.Context) (events.Event, bool, error) {
	list, err := events.List(ctx, s.d.DB.R, events.Filter{Type: "routing.refresh_digest", Limit: 1})
	if err != nil || len(list) == 0 {
		return events.Event{}, false, err
	}
	return list[0], true, nil
}

func (s *Service) Refresh(ctx context.Context, serviceID int64, inRound bool, actor string) (Outcome, error) {
	it, err := s.d.Services.Get(ctx, serviceID, access.All)
	if err != nil {
		return Outcome{}, err
	}
	if it.Source == selector.Custom {
		return Outcome{}, services.ErrCustom
	}
	out := Outcome{ServiceID: it.ID, Tag: it.Tag}
	acc := store.Load(&err, func() (store.Snapshot, error) { return store.AcceptedSnapshot(ctx, s.d.DB.R, it.ID) })
	sel := store.Load(&err, func() (selector.Selector, error) { return selector.Parse(it.Selector) })
	if err != nil {
		return out, fmt.Errorf("refresh: %s: %w", it.Tag, err)
	}
	// Pin unpinned iplist selectors to their resolved portal so refresh never switches portals silently.
	if sel.Source == selector.Iplist && sel.Portal == "" {
		sel.Portal = cmp.Or(acc.Portal, selector.Portals[0])
	}
	res, rerr := s.d.Resolver.Resolve(ctx, sel)
	if rerr != nil && ctx.Err() != nil {
		return out, ctx.Err()
	}
	minNames := store.Load(&err, func() (int64, error) { return s.d.Settings.GetInt(ctx, conf.ShrinkMin) })
	maxPct := store.Load(&err, func() (int64, error) { return s.d.Settings.GetInt(ctx, conf.ShrinkPct) })
	if err != nil {
		return out, err
	}
	err = store.Write(ctx, s.d.DB, func(w *store.Tx) {
		cur, err := store.GetService(ctx, w.Tx, it.ID, access.All)
		if cur, err = store.NotFound(cur, err, services.ErrNotFound); w.Fail(err) {
			return
		}
		if rerr != nil {
			out.Result, out.Err = Failed, rerr
			text := sources.ErrorText(rerr)
			w.Exec(`UPDATE routing_services SET failures = failures + 1, last_error = ? WHERE id = ?`, text, cur.ID)
			if cur.Failures+1 >= FailingAfter && !cur.FailingNotified {
				w.SetCol("routing_services", "failing_notified", 1, cur.ID)
				s.rec(w, "routing.refresh_failing", services.Subject(cur.ID), actor, map[string]any{"failures": cur.Failures + 1, "error": text})
			}
			return
		}
		s.decide(w, cur, res, inRound, int(minNames), int(maxPct), actor, &out)
	})
	return out, err
}

// Check evaluates the empty/shrink safety rule on old -> new.
func Check(old, new snapshot.Set, minNames, maxLostPct int) (string, int) {
	if new.Count() == 0 {
		return ReasonEmpty, 100
	}
	seen, lost := map[string]bool{}, 0
	for _, n := range slices.Concat(old.Suffix, old.Exact) {
		if seen[n] {
			continue
		}
		seen[n] = true
		if !new.Has(n, false) && !new.Has(n, true) {
			lost++
		}
	}
	if len(seen) == 0 {
		return "", 0
	}
	return store.Pick(len(seen) >= minNames && lost*100 > maxLostPct*len(seen), ReasonShrink, ""), lost * 100 / len(seen)
}

func (s *Service) dismissTx(w *store.Tx, serviceID int64, snap store.Snapshot, auto bool, actor string) {
	w.Exec(`UPDATE routing_snapshots SET dismissed_at = ? WHERE id = ? AND status = 'rejected'`, db.At(s.d.Now()), snap.ID)
	s.rec(w, "routing.snapshot_dismissed", services.Subject(serviceID), actor, map[string]any{"new_count": snap.SuffixCount + snap.ExactCount, "automatic": auto})
}

func (s *Service) decide(w *store.Tx, cur store.Service, res sources.Resolved, inRound bool, minNames, maxPct int, actor string, out *Outcome) {
	now := s.d.Now()
	w.Exec(`UPDATE routing_services SET last_checked_at = ?, failures = 0, last_error = '', failing_notified = 0 WHERE id = ?`, db.At(now), cur.ID)
	acc := store.Load(&w.Err, func() (store.Snapshot, error) { return store.AcceptedSnapshot(w.Ctx, w.Tx, cur.ID) })
	waiting, isWaiting, err := store.Waiting(w.Ctx, w.Tx, cur.ID)
	if w.Fail(err) {
		return
	}
	if res.Set.Hash() == acc.Hash {
		out.Result = Same
		if isWaiting {
			s.dismissTx(w, cur.ID, waiting, true, actor)
		}
		return
	}
	old := acc.Set()
	row := store.NewSnapshot(cur.ID, cur.Selector, res.Portal, res.Kind, res.Set, &old, now)
	row.InRound, out.Added, out.Removed = inRound, row.Added, row.Removed
	if reason, lost := Check(old, res.Set, minNames, maxPct); reason != "" {
		if out.Result = Rejected; isWaiting && waiting.Hash == row.Hash {
			return
		}
		row.Status, row.Reason, row.LostPct, row.AcceptedAt = "rejected", reason, lost, db.Time{}
		w.Do(func() error { return store.InsertSnapshot(w.Ctx, w.Tx, row) })
		s.rec(w, "routing.snapshot_rejected", services.Subject(cur.ID), actor, map[string]any{
			"reason": reason, "old_count": acc.SuffixCount + acc.ExactCount, "new_count": res.Set.Count(), "lost_pct": lost, "in_round": inRound,
		})
		return
	}
	out.Result = Accepted
	w.Do(func() error { return store.Accept(w.Ctx, w.Tx, row) })
	s.rec(w, "routing.snapshot_accepted", services.Subject(cur.ID), actor, map[string]any{
		"added": row.Added, "removed": row.Removed, "suffix": row.SuffixCount, "exact": row.ExactCount, "forced": false, "in_round": inRound,
	})
	w.Mark(s.d.Marker, change.Change{Services: []int64{cur.ID}, Actor: actor, Why: cur.Tag + " changed upstream"})
}

func (s *Service) Accept(ctx context.Context, serviceID, snapshotID int64, actor string) error {
	return store.Write(ctx, s.d.DB, func(w *store.Tx) {
		cur, wait, err := s.waitingIn(ctx, w.Tx, serviceID, snapshotID)
		if w.Fail(err) {
			return
		}
		acc := store.Load(&w.Err, func() (store.Snapshot, error) { return store.AcceptedSnapshot(ctx, w.Tx, serviceID) })
		if w.Err != nil {
			return
		}
		d := snapshot.Compare(acc.Set(), wait.Set())
		w.Exec(`UPDATE routing_snapshots SET status = 'superseded' WHERE service_id = ? AND status = 'accepted'`, serviceID)
		w.Exec(`UPDATE routing_snapshots SET status = 'accepted', forced_by = ?, accepted_at = ?, added = ?, removed = ? WHERE id = ? AND service_id = ?`, actor, db.At(s.d.Now()), d.Added(), d.Removed(), wait.ID, serviceID)
		s.rec(w, "routing.snapshot_accepted", services.Subject(serviceID), actor, map[string]any{
			"added": d.Added(), "removed": d.Removed(), "suffix": wait.SuffixCount, "exact": wait.ExactCount, "forced": true, "in_round": false,
		})
		w.Mark(s.d.Marker, change.Change{Services: []int64{serviceID}, Actor: actor, Why: cur.Tag + " accepted anyway"})
	})
}

func (s *Service) Dismiss(ctx context.Context, serviceID, snapshotID int64, actor string) error {
	return store.Write(ctx, s.d.DB, func(w *store.Tx) {
		if _, wait, err := s.waitingIn(ctx, w.Tx, serviceID, snapshotID); !w.Fail(err) {
			s.dismissTx(w, serviceID, wait, false, actor)
		}
	})
}

func (s *Service) waitingIn(ctx context.Context, tx *sqlx.Tx, serviceID, snapshotID int64) (store.Service, store.Snapshot, error) {
	cur, err := store.GetService(ctx, tx, serviceID, access.All)
	if cur, err = store.NotFound(cur, err, services.ErrNotFound); err != nil {
		return cur, store.Snapshot{}, err
	}
	w, ok, err := store.Waiting(ctx, tx, serviceID)
	if err == nil && (!ok || w.ID != snapshotID) {
		err = ErrNotWaiting
	}
	return cur, w, err
}

// ---- Jobs & schedules -------------------------------------------------------

func resourceKey(id int64) string { return "service:" + strconv.FormatInt(id, 10) }
func refreshRequest(id int64, actor string) jobs.Request {
	k := resourceKey(id)
	return jobs.Request{Type: JobRefresh, Payload: refreshPayload{ServiceID: id}, ResourceKey: k, CoalescingKey: k, CreatedBy: actor}
}

func (s *Service) RefreshNow(ctx context.Context, serviceID int64, actor string) (int64, error) {
	it, err := s.d.Services.Get(ctx, serviceID, access.All)
	if err != nil {
		return 0, err
	}
	if it.Source == selector.Custom {
		return 0, services.ErrCustom
	}
	e, err := s.d.Jobs.EnqueueNow(ctx, refreshRequest(serviceID, actor))
	return e.ID, err
}

func (s *Service) RefreshList(ctx context.Context, listID int64, actor string) (int, error) {
	if _, err := s.d.Lists.Get(ctx, listID, access.All); err != nil {
		return 0, err
	}
	ids, err := db.Select[int64](ctx, s.d.DB.R, `SELECT m.service_id FROM routing_list_services m JOIN routing_services s ON s.id = m.service_id WHERE m.list_id = ? AND s.source <> 'custom' ORDER BY m.position`, listID)
	if err != nil || len(ids) == 0 {
		return 0, err
	}
	if err := store.Write(ctx, s.d.DB, func(w *store.Tx) {
		for _, id := range ids {
			w.Enq(s.d.Jobs, refreshRequest(id, actor))
		}
	}); err != nil {
		return 0, err
	}
	s.d.Jobs.Kick()
	return len(ids), nil
}

func (s *Service) ActiveJob(ctx context.Context, serviceID int64) (int64, error) {
	held, err := s.d.Jobs.Holding(ctx, resourceKey(serviceID))
	for _, h := range held {
		if h.Type == JobRefresh {
			return h.ID, err
		}
	}
	return 0, err
}

func (s *Service) JobTypes() []jobs.Type {
	return []jobs.Type{
		{Name: JobRefresh, Queue: jobs.Refresh, MaxAttempts: 1, Steps: []jobs.Step{jobs.CancellableStep("refresh", s.runRefresh)}},
		{Name: JobRound, Queue: jobs.Refresh, MaxAttempts: 1, Steps: []jobs.Step{jobs.CancellableStep("refresh", s.runRound), {Name: "digest", Run: s.runDigest}}},
	}
}

func (s *Service) Schedules() []jobs.Schedule {
	return []jobs.Schedule{{
		Name: JobRound, At: "04:00", Setting: conf.RefreshAt, Jitter: 5 * time.Minute,
		Request: func(context.Context) (jobs.Request, error) {
			return jobs.Request{Type: JobRound, CoalescingKey: "round", Subject: RoundSubject}, nil
		},
	}}
}

func (s *Service) runRefresh(ctx context.Context, r *jobs.Run) error {
	p, err := store.Payload[refreshPayload](r)
	if err != nil {
		return err
	}
	out, err := s.Refresh(ctx, p.ServiceID, false, r.Info().Actor())
	if errors.Is(err, services.ErrNotFound) || errors.Is(err, services.ErrCustom) {
		r.Log().Info("service %d is gone or custom: nothing to refresh", p.ServiceID)
		return nil
	}
	if err == nil {
		logOutcome(r, out)
	}
	return err
}

func (s *Service) runRound(ctx context.Context, r *jobs.Run) error {
	p, err := store.Payload[roundPayload](r)
	ids := store.Load(&err, func() ([]int64, error) {
		return db.Select[int64](ctx, s.d.DB.R, `SELECT s.id FROM routing_services s WHERE s.source <> 'custom' AND EXISTS (SELECT 1 FROM routing_list_services m WHERE m.service_id = s.id) ORDER BY s.id`)
	})
	if err != nil {
		return err
	}
	if p.Failed == nil {
		p.Failed = map[string]bool{}
	}
	p.Services = len(ids)
	for _, id := range ids {
		if slices.Contains(p.Done, id) {
			continue
		}
		out, err := s.Refresh(ctx, id, true, r.Info().Actor())
		if err != nil && !errors.Is(err, services.ErrNotFound) && !errors.Is(err, services.ErrCustom) {
			return err
		}
		if err == nil {
			logOutcome(r, out)
			if out.Result == Failed {
				cur, err := store.GetService(ctx, s.d.DB.R, id, access.All)
				if err != nil {
					return err
				}
				p.Failed[out.Tag] = cur.Failures == 1
			}
		}
		p.Done = append(p.Done, id)
		if err := r.SavePayload(ctx, p); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) runDigest(ctx context.Context, r *jobs.Run) error {
	p, err := store.Payload[roundPayload](r)
	actor := r.Info().Actor()
	acc := store.Load(&err, func() ([]events.Event, error) {
		return events.List(ctx, s.d.DB.R, events.Filter{Type: "routing.snapshot_accepted", Actor: actor, Limit: 100000})
	})
	rej := store.Load(&err, func() ([]events.Event, error) {
		return events.List(ctx, s.d.DB.R, events.Filter{Type: "routing.snapshot_rejected", Actor: actor, Limit: 100000})
	})
	if err != nil {
		return err
	}
	d := Digest{Services: p.Services, Rejected: len(rej)}
	for _, f := range p.Failed {
		if f {
			d.Failing++
		} else {
			d.StillFailing++
		}
	}
	for _, e := range acc {
		d.Changed, d.Added, d.Removed = d.Changed+1, d.Added+events.Int(e.Payload, "added"), d.Removed+events.Int(e.Payload, "removed")
	}
	r.Log().Info("%d services: %d changed (+%d −%d), %d held back, %d started failing, %d still failing",
		d.Services, d.Changed, d.Added, d.Removed, d.Rejected, d.Failing, d.StillFailing)
	return store.Write(ctx, s.d.DB, func(w *store.Tx) { s.rec(w, "routing.refresh_digest", RoundSubject, actor, d.Payload()) })
}

func logOutcome(r *jobs.Run, out Outcome) {
	switch out.Result {
	case Failed:
		r.Log().Warn("%s: failed: %s", out.Tag, sources.ErrorText(out.Err))
	case Same:
		r.Log().Info("%s: unchanged", out.Tag)
	default:
		r.Log().Info("%s: %s (+%d −%d)", out.Tag, out.Result, out.Added, out.Removed)
	}
}
