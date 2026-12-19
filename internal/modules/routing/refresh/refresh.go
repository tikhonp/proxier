// Package refresh keeps upstream services current: daily rounds, on-demand refresh,
// safety checks, accept/dismiss decisions, and digests.
package refresh

import (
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
	Same         = "same"
	Accepted     = "accepted"
	Rejected     = "rejected"
	Failed       = "failed"
	FailingAfter = 3
	ReasonEmpty  = "empty"
	ReasonShrink = "shrink"
	JobRefresh   = "routing.refresh"
	JobRound     = "routing.refresh_round"
)

type Outcome struct {
	ServiceID      int64
	Tag, Result    string
	Added, Removed int
	Err            error
}
type Digest struct {
	Changed, Added, Removed, Rejected, Failing, StillFailing, Services int
}

func (d Digest) Payload() map[string]any {
	return map[string]any{
		"changed": d.Changed, "added": d.Added, "removed": d.Removed, "rejected": d.Rejected,
		"failing": d.Failing, "still_failing": d.StillFailing, "services": d.Services,
	}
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

func New(d Deps) *Service {
	if d.Now == nil {
		d.Now = time.Now
	}
	if d.Marker == nil {
		d.Marker = change.None{}
	}
	if d.Log == nil {
		d.Log = slog.Default()
	}
	return &Service{d: d}
}

func (s *Service) record(ctx context.Context, tx *sqlx.Tx, typ string, sub events.Subject, actor string, p map[string]any) error {
	return store.Record(ctx, tx, s.d.Events, s.d.Now, typ, sub, actor, p)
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
	acc, err := store.AcceptedSnapshot(ctx, s.d.DB.R, it.ID)
	if err != nil {
		return out, err
	}
	sel, err := selector.Parse(it.Selector)
	if err != nil {
		return out, fmt.Errorf("refresh: %s: stored selector %q: %w", it.Tag, it.Selector, err)
	}
	// Pin unpinned iplist selectors to their resolved portal so refresh never switches portals silently.
	if sel.Source == selector.Iplist && sel.Portal == "" {
		if sel.Portal = acc.Portal; sel.Portal == "" {
			sel.Portal = selector.Portals[0]
		}
	}
	res, rerr := s.d.Resolver.Resolve(ctx, sel)
	if rerr != nil && ctx.Err() != nil {
		return out, ctx.Err()
	}
	minNames, err := s.d.Settings.GetInt(ctx, conf.ShrinkMin)
	if err != nil {
		return out, err
	}
	maxPct, err := s.d.Settings.GetInt(ctx, conf.ShrinkPct)
	if err != nil {
		return out, err
	}
	return out, s.d.DB.Write(ctx, func(tx *sqlx.Tx) error {
		cur, err := store.GetService(ctx, tx, it.ID, access.All)
		if cur, err = store.NotFound(cur, err, services.ErrNotFound); err != nil {
			return err
		}
		if rerr != nil {
			out.Result, out.Err = Failed, rerr
			return s.failed(ctx, tx, cur, rerr, actor)
		}
		return s.decide(ctx, tx, cur, res, inRound, int(minNames), int(maxPct), actor, &out)
	})
}

func (s *Service) failed(ctx context.Context, tx *sqlx.Tx, cur store.Service, rerr error, actor string) error {
	text := sources.ErrorText(rerr)
	if err := db.Exec(ctx, tx, `UPDATE routing_services SET failures = failures + 1, last_error = ? WHERE id = ?`, text, cur.ID); err != nil {
		return err
	}
	now, err := store.GetService(ctx, tx, cur.ID, access.All)
	if err != nil || now.Failures < FailingAfter || now.FailingNotified {
		return err
	}
	if err := store.SetCol(ctx, tx, "routing_services", "failing_notified", 1, cur.ID); err != nil {
		return err
	}
	return s.record(ctx, tx, "routing.refresh_failing", services.Subject(cur.ID), actor, map[string]any{"failures": now.Failures, "error": text})
}

func (s *Service) Waiting(ctx context.Context, serviceID int64) (services.Snapshot, bool, error) {
	r, ok, err := store.Waiting(ctx, s.d.DB.R, serviceID)
	return services.FromRow(r), ok, err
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

func (s *Service) States(ctx context.Context) (map[int64]string, error) {
	return store.States(ctx, s.d.DB.R)
}

func (s *Service) LastDigest(ctx context.Context) (events.Event, bool, error) {
	list, err := events.List(ctx, s.d.DB.R, events.Filter{Type: "routing.refresh_digest", Limit: 1})
	if err != nil || len(list) == 0 {
		return events.Event{}, false, err
	}
	return list[0], true, nil
}

// Check evaluates the empty/shrink safety rule on old -> new.
func Check(old, new snapshot.Set, minNames, maxLostPct int) (reason string, lostPct int) {
	if new.Count() == 0 {
		return ReasonEmpty, 100
	}
	oldNames := setNames(old)
	if len(oldNames) == 0 {
		return "", 0
	}
	newNames, lost := setNames(new), 0
	for n := range oldNames {
		if !newNames[n] {
			lost++
		}
	}
	pct := lost * 100 / len(oldNames)
	if len(oldNames) >= minNames && lost*100 > maxLostPct*len(oldNames) {
		return ReasonShrink, pct
	}
	return "", pct
}

func setNames(s snapshot.Set) map[string]bool {
	out := make(map[string]bool, s.Count())
	for _, n := range s.Suffix {
		out[n] = true
	}
	for _, n := range s.Exact {
		out[n] = true
	}
	return out
}

func (s *Service) decide(ctx context.Context, tx *sqlx.Tx, cur store.Service, res sources.Resolved, inRound bool, minNames, maxPct int, actor string, out *Outcome) error {
	now := db.At(s.d.Now())
	if err := db.Exec(ctx, tx, `UPDATE routing_services SET last_checked_at = ?, failures = 0, last_error = '', failing_notified = 0 WHERE id = ?`, now, cur.ID); err != nil {
		return err
	}
	acc, err := store.AcceptedSnapshot(ctx, tx, cur.ID)
	if err != nil {
		return err
	}
	waiting, isWaiting, err := store.Waiting(ctx, tx, cur.ID)
	if err != nil {
		return err
	}
	if res.Set.Hash() == acc.Hash {
		out.Result = Same
		if !isWaiting {
			return nil
		}
		if err := db.Exec(ctx, tx, `UPDATE routing_snapshots SET dismissed_at = ? WHERE id = ? AND status = 'rejected'`, now, waiting.ID); err != nil {
			return err
		}
		return s.record(ctx, tx, "routing.snapshot_dismissed", services.Subject(cur.ID), actor, map[string]any{"new_count": waiting.SuffixCount + waiting.ExactCount, "automatic": true})
	}
	old := acc.Set()
	d := snapshot.Compare(old, res.Set)
	out.Added, out.Removed = d.Added(), d.Removed()
	row := store.Snapshot{
		ServiceID: cur.ID, Status: "accepted", Selector: cur.Selector, Portal: res.Portal, Kind: res.Kind,
		Suffix: snapshot.Encode(res.Set.Suffix), Exact: snapshot.Encode(res.Set.Exact), Skipped: db.JSON[[]snapshot.Skipped]{V: res.Set.Skipped},
		SuffixCount: len(res.Set.Suffix), ExactCount: len(res.Set.Exact), Hash: res.Set.Hash(),
		Added: d.Added(), Removed: d.Removed(), InRound: inRound, FetchedAt: now, AcceptedAt: now,
	}
	if reason, lost := Check(old, res.Set, minNames, maxPct); reason != "" {
		out.Result = Rejected
		if isWaiting && waiting.Hash == row.Hash {
			return nil
		}
		row.Status, row.Reason, row.LostPct, row.AcceptedAt = "rejected", reason, lost, db.Time{}
		if _, err := store.InsertSnapshot(ctx, tx, row); err != nil {
			return err
		}
		return s.record(ctx, tx, "routing.snapshot_rejected", services.Subject(cur.ID), actor, map[string]any{
			"reason": reason, "old_count": acc.SuffixCount + acc.ExactCount, "new_count": res.Set.Count(), "lost_pct": lost, "in_round": inRound,
		})
	}
	out.Result = Accepted
	if _, err := store.Accept(ctx, tx, row); err != nil {
		return err
	}
	if err := s.record(ctx, tx, "routing.snapshot_accepted", services.Subject(cur.ID), actor, map[string]any{
		"added": d.Added(), "removed": d.Removed(), "suffix": len(res.Set.Suffix), "exact": len(res.Set.Exact), "forced": false, "in_round": inRound,
	}); err != nil {
		return err
	}
	return s.d.Marker.Mark(ctx, tx, change.Change{Services: []int64{cur.ID}, Actor: actor, Why: cur.Tag + " changed upstream"})
}

func (s *Service) Accept(ctx context.Context, serviceID, snapshotID int64, actor string) error {
	return s.d.DB.Write(ctx, func(tx *sqlx.Tx) error {
		cur, w, err := s.waitingIn(ctx, tx, serviceID, snapshotID)
		if err != nil {
			return err
		}
		acc, err := store.AcceptedSnapshot(ctx, tx, serviceID)
		if err != nil {
			return err
		}
		d := snapshot.Compare(acc.Set(), w.Set())
		if err := db.Exec(ctx, tx, `UPDATE routing_snapshots SET status = 'superseded' WHERE service_id = ? AND status = 'accepted'`, serviceID); err != nil {
			return err
		}
		if err := db.Exec(ctx, tx, `UPDATE routing_snapshots SET status = 'accepted', forced_by = ?, accepted_at = ?, added = ?, removed = ? WHERE id = ? AND service_id = ?`, actor, db.At(s.d.Now()), d.Added(), d.Removed(), w.ID, serviceID); err != nil {
			return err
		}
		if err := s.record(ctx, tx, "routing.snapshot_accepted", services.Subject(serviceID), actor, map[string]any{
			"added": d.Added(), "removed": d.Removed(), "suffix": w.SuffixCount, "exact": w.ExactCount, "forced": true, "in_round": false,
		}); err != nil {
			return err
		}
		return s.d.Marker.Mark(ctx, tx, change.Change{Services: []int64{serviceID}, Actor: actor, Why: cur.Tag + " accepted anyway"})
	})
}

func (s *Service) Dismiss(ctx context.Context, serviceID, snapshotID int64, actor string) error {
	return s.d.DB.Write(ctx, func(tx *sqlx.Tx) error {
		_, w, err := s.waitingIn(ctx, tx, serviceID, snapshotID)
		if err != nil {
			return err
		}
		if err := db.Exec(ctx, tx, `UPDATE routing_snapshots SET dismissed_at = ? WHERE id = ? AND status = 'rejected'`, db.At(s.d.Now()), w.ID); err != nil {
			return err
		}
		return s.record(ctx, tx, "routing.snapshot_dismissed", services.Subject(serviceID), actor, map[string]any{"new_count": w.SuffixCount + w.ExactCount, "automatic": false})
	})
}

func (s *Service) waitingIn(ctx context.Context, tx *sqlx.Tx, serviceID, snapshotID int64) (store.Service, store.Snapshot, error) {
	cur, err := store.GetService(ctx, tx, serviceID, access.All)
	if cur, err = store.NotFound(cur, err, services.ErrNotFound); err != nil {
		return cur, store.Snapshot{}, err
	}
	w, ok, err := store.Waiting(ctx, tx, serviceID)
	if err != nil {
		return cur, w, err
	}
	if !ok || w.ID != snapshotID {
		return cur, w, ErrNotWaiting
	}
	return cur, w, nil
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
	if err := s.d.DB.Write(ctx, func(tx *sqlx.Tx) error {
		for _, id := range ids {
			if _, err := s.d.Jobs.Enqueue(ctx, tx, refreshRequest(id, actor)); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return 0, err
	}
	s.d.Jobs.Kick()
	return len(ids), nil
}

func (s *Service) ActiveJob(ctx context.Context, serviceID int64) (int64, error) {
	held, err := s.d.Jobs.Holding(ctx, resourceKey(serviceID))
	if err != nil {
		return 0, err
	}
	for _, h := range held {
		if h.Type == JobRefresh {
			return h.ID, nil
		}
	}
	return 0, nil
}

func (s *Service) JobTypes() []jobs.Type {
	return []jobs.Type{
		{Name: JobRefresh, Queue: jobs.Refresh, MaxAttempts: 1, Steps: []jobs.Step{{Name: "refresh", Run: s.runRefresh}}},
		{Name: JobRound, Queue: jobs.Refresh, MaxAttempts: 1, Steps: []jobs.Step{{Name: "refresh", Run: s.runRound}, {Name: "digest", Run: s.runDigest}}},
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
	var p refreshPayload
	if err := r.Payload(&p); err != nil {
		return jobs.Permanent(err)
	}
	out, err := s.Refresh(ctx, p.ServiceID, false, r.Info().Actor())
	if errors.Is(err, services.ErrNotFound) || errors.Is(err, services.ErrCustom) {
		r.Log().Info("service %d is gone or custom: nothing to refresh", p.ServiceID)
		return nil
	}
	if err != nil {
		return err
	}
	logOutcome(r, out)
	return nil
}

func (s *Service) runRound(ctx context.Context, r *jobs.Run) error {
	var p roundPayload
	if err := r.Payload(&p); err != nil {
		return jobs.Permanent(err)
	}
	if p.Failed == nil {
		p.Failed = map[string]bool{}
	}
	ids, err := db.Select[int64](ctx, s.d.DB.R, `SELECT s.id FROM routing_services s WHERE s.source <> 'custom' AND EXISTS (SELECT 1 FROM routing_list_services m WHERE m.service_id = s.id) ORDER BY s.id`)
	if err != nil {
		return err
	}
	p.Services = len(ids)
	for _, id := range ids {
		if slices.Contains(p.Done, id) {
			continue
		}
		out, err := s.Refresh(ctx, id, true, r.Info().Actor())
		switch {
		case errors.Is(err, services.ErrNotFound) || errors.Is(err, services.ErrCustom):
		case err != nil:
			return err
		default:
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
	var p roundPayload
	if err := r.Payload(&p); err != nil {
		return jobs.Permanent(err)
	}
	actor, d := r.Info().Actor(), Digest{Services: p.Services}
	for _, f := range p.Failed {
		if f {
			d.Failing++
		} else {
			d.StillFailing++
		}
	}
	acc, err := events.List(ctx, s.d.DB.R, events.Filter{Type: "routing.snapshot_accepted", Actor: actor, Limit: 100000})
	if err != nil {
		return err
	}
	for _, e := range acc {
		d.Changed++
		d.Added += events.Int(e.Payload, "added")
		d.Removed += events.Int(e.Payload, "removed")
	}
	rej, err := events.List(ctx, s.d.DB.R, events.Filter{Type: "routing.snapshot_rejected", Actor: actor, Limit: 100000})
	if err != nil {
		return err
	}
	d.Rejected = len(rej)
	r.Log().Info("%d services: %d changed (+%d −%d), %d held back, %d started failing, %d still failing",
		d.Services, d.Changed, d.Added, d.Removed, d.Rejected, d.Failing, d.StillFailing)
	return s.d.DB.Write(ctx, func(tx *sqlx.Tx) error {
		return s.record(ctx, tx, "routing.refresh_digest", RoundSubject, actor, d.Payload())
	})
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
