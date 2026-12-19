package routers

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/tikhonp/proxier/internal/modules/routing/conf"
	"github.com/tikhonp/proxier/internal/modules/routing/routeros"
	"github.com/tikhonp/proxier/internal/modules/routing/selector"
	"github.com/tikhonp/proxier/internal/modules/routing/services"
	"github.com/tikhonp/proxier/internal/modules/routing/snapshot"
	"github.com/tikhonp/proxier/internal/modules/routing/store"
	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/jobs"
)

const (
	DriftEvery        = 6 * time.Hour
	ProbeEvery        = 10 * time.Minute
	AdoptV2fly        = "v2fly"
	AdoptIplist       = "iplist"
	AdoptExisting     = "existing"
	AdoptCustom       = "custom"
	maxUnmanagedNames = 5000
	unmanagedCols     = `router_id, tag, entries, names, first_seen, last_seen, ignored_at`
)

var (
	ErrNoSuchTag  = errors.New("routers: no such unmanaged tag")
	ErrInvalidTag = errors.New("routers: the tag can't be a service's tag")
	ErrNoOffer    = errors.New("routers: that way of adopting isn't offered")
)

type unmanagedRow struct {
	RouterID  int64                     `db:"router_id"`
	Tag       string                    `db:"tag"`
	Entries   int                       `db:"entries"`
	Names     db.JSON[[]routeros.Entry] `db:"names"`
	FirstSeen db.Time                   `db:"first_seen"`
	LastSeen  db.Time                   `db:"last_seen"`
	IgnoredAt db.Time                   `db:"ignored_at"`
}

type UnmanagedTag struct {
	Tag                 string
	Entries             int
	Names               []routeros.Entry
	FirstSeen, LastSeen time.Time
	Ignored             bool
	Catalog             []string
	Existing            *services.Item
}

func Adoptable(tag string) bool { return selector.ValidTag(tag) == nil }

func Drift(st State, applied map[string]Applied, n routeros.Names) []string {
	var out []string
	for tag, a := range applied {
		t := st.Tags[tag]
		if t.empty() {
			out = append(out, tag)
			continue
		}
		es, fwd := make([]routeros.Entry, len(t.DNS)), true
		for i, d := range t.DNS {
			es[i] = routeros.Entry{Name: d.Name, Exact: !d.Subdomain}
			fwd = fwd && d.Type == "FWD" && d.ForwardTo == n.Forwarder
		}
		if !fwd || routeros.EntriesHash(es) != a.Hash || len(t.List) != a.Suffix+a.Exact {
			out = append(out, tag)
		}
	}
	slices.Sort(out)
	return out
}

func (s *Service) fanOut(ctx context.Context, r *jobs.Run, typ, query string, args ...any) error {
	ids, err := db.Select[int64](ctx, s.d.DB.R, query, args...)
	if err != nil {
		return err
	}
	queued := 0
	for _, id := range ids {
		err := s.d.DB.Write(ctx, func(tx *sqlx.Tx) error {
			_, err := s.d.Jobs.Enqueue(ctx, tx, jobs.Request{
				Type: typ, Payload: routerPayload{RouterID: id}, ResourceKey: resourceKey(id), SkipIfBusy: true, Subject: Subject(id), CreatedBy: r.Info().Actor(),
			})
			return err
		})
		switch {
		case errors.Is(err, jobs.ErrSkipped):
			r.Log().Info("Router %d is busy: skipped.", id)
		case err != nil:
			return err
		default:
			queued++
		}
	}
	r.Log().Info("%d of %d routers queued.", queued, len(ids))
	if queued > 0 {
		s.d.Jobs.Kick()
	}
	return nil
}

func (s *Service) driftRound(ctx context.Context, r *jobs.Run) error {
	return s.fanOut(ctx, r, JobDrift, `SELECT id FROM routing_routers WHERE state = 'active' AND connected_at IS NOT NULL ORDER BY id`)
}

func (s *Service) probeRound(ctx context.Context, r *jobs.Run) error {
	return s.fanOut(ctx, r, JobProbe, `SELECT id FROM routing_routers WHERE state = 'awaiting' AND awaiting_until > ? ORDER BY id`, s.now())
}

func (s *Service) stepDrift(ctx context.Context, r *jobs.Run) error {
	p, err := decodePayload[routerPayload](r)
	if err != nil {
		return err
	}
	rt, ok, err := s.loadJobRouter(ctx, r, p.RouterID, StateActive)
	if err != nil || !ok {
		return err
	}
	syncID, err := s.syncRow(ctx, r, rt, syncPayload{}, "drift")
	if err != nil {
		return err
	}
	st, err := s.readRouter(ctx, r, rt, syncID)
	if err != nil {
		return err
	}
	applied, err := s.Applied(ctx, rt.ID)
	if err != nil {
		return err
	}
	plan, _, err := s.plan(ctx, rt, st, Extra{})
	if err != nil {
		return err
	}
	drift := Drift(st, applied, connOf(rt).Names)
	repair, err := s.d.Settings.GetBool(ctx, conf.DriftRepair)
	if err != nil {
		return err
	}
	if len(drift) == 0 {
		r.Log().Info("No drift: the router holds what Proxier installed.")
	} else {
		r.Log().Info("Drift: %s.", strings.Join(drift, ", "))
	}
	rows := store.Map(drift, func(tag string) TagPlan {
		a := applied[tag]
		return TagPlan{Tag: tag, Want: a.Suffix + a.Exact, Have: st.Tags[tag].Entries(), Action: Update, Why: WhyDrift}
	})
	desired := map[string]bool{}
	for _, tp := range plan {
		if tp.Want >= 0 {
			desired[tp.Tag] = true
		}
	}
	actor := r.Info().Actor()
	err = s.d.DB.Write(ctx, func(tx *sqlx.Tx) error {
		at, joined := db.At(st.ReadAt), strings.Join(drift, ",")
		if err := saveSyncPlan(ctx, tx, syncID, rows, at, false); err != nil {
			return err
		}
		if err := db.Exec(ctx, tx, `UPDATE routing_syncs SET drift = ?, state = 'done', script = '', finished_at = ? WHERE id = ?`, joined, s.now(), syncID); err != nil {
			return err
		}
		if err := db.Exec(ctx, tx, `UPDATE routing_routers SET untagged = ?, infra_pins = ?, read_at = ?, drift = ?, drift_checked_at = ? WHERE id = ?`, st.Untagged, len(st.Pins), at, joined, at, rt.ID); err != nil {
			return err
		}
		if err := s.recordUnmanaged(ctx, tx, rt, st, UnmanagedTags(st, applied, desired), actor); err != nil {
			return err
		}
		tags := strings.Join(drift, ", ")
		switch {
		case len(drift) == 0:
			return nil
		case repair:
			if _, err := s.enqueueSync(ctx, tx, rt.ID, syncPayload{Trigger: TriggerDrift, Why: []string{"drift: " + tags}}, 0, actor); err != nil {
				return err
			}
			return s.record(ctx, tx, "routing.drift_detected", rt.ID, actor, map[string]any{"tags": tags, "repair": true})
		case !slices.Equal(drift, rt.Drift):
			return s.record(ctx, tx, "routing.drift_detected", rt.ID, actor, map[string]any{"tags": tags, "repair": false})
		}
		return nil
	})
	if err == nil && len(drift) > 0 && repair {
		s.d.Jobs.Kick()
	}
	return err
}

func (s *Service) Repair(ctx context.Context, id int64, scope access.Scope, actor string) (int64, error) {
	if _, err := s.toChange(ctx, id, scope); err != nil {
		return 0, err
	}
	return s.syncAtOnce(ctx, id, syncPayload{Trigger: TriggerDrift, Why: []string{"repair"}}, actor)
}

func (s *Service) stepProbe(ctx context.Context, r *jobs.Run) error {
	p, err := decodePayload[routerPayload](r)
	if err != nil {
		return err
	}
	rt, ok, err := s.loadJobRouter(ctx, r, p.RouterID, StateAwaiting)
	if err != nil || !ok {
		return err
	}
	if !rt.AwaitingUntil.After(s.d.Now()) {
		r.Log().Info("%s is no longer probed.", rt.Name)
		return nil
	}
	c := connOf(rt)
	cl, err := s.d.SSH.Connect(ctx, c.ProbeTarget(rt.ID), r.Log())
	if err != nil {
		return jobs.Permanent(errors.New(ProblemOf(c, err).Text))
	}
	defer func() { _ = cl.Close() }()
	chk, _, err := runCheck(ctx, cl, c.Names)
	if err != nil {
		return jobs.Permanent(fmt.Errorf("the router's check failed: %w", err))
	}
	r.Log().Info("Connected to %s: RouterOS %s on %s.", rt.Name, chk.Version, chk.Board)
	err = s.d.DB.Write(ctx, func(tx *sqlx.Tx) error { return s.activate(ctx, tx, rt.ID, chk.Version, chk.Board, r.Info().Actor()) })
	if err == nil {
		s.d.Jobs.Kick()
	}
	return err
}

func (s *Service) activate(ctx context.Context, tx *sqlx.Tx, id int64, version, board, actor string) error {
	cur, err := getRouterRow(ctx, tx, id, access.All)
	if errors.Is(err, ErrNotFound) || (err == nil && cur.State != StateAwaiting) {
		return nil
	}
	if err != nil {
		return err
	}
	now := s.now()
	if err := db.Exec(ctx, tx, `UPDATE routing_routers SET state = 'active', awaiting_until = NULL, version = ?, board = ?, last_seen_at = ? WHERE id = ?`, version, board, now, id); err != nil {
		return err
	}
	return s.connected(ctx, tx, id, version, board, now, actor, true)
}

// ---- Unmanaged tags ---------------------------------------------------------

func UnmanagedTags(st State, applied map[string]Applied, desired map[string]bool) []string {
	var out []string
	for tag, t := range st.Tags {
		if _, ok := applied[tag]; !ok && !t.empty() && !desired[tag] && !strings.HasPrefix(tag, routeros.InfraPrefix) {
			out = append(out, tag)
		}
	}
	slices.Sort(out)
	return out
}

func (s *Service) recordUnmanaged(ctx context.Context, tx *sqlx.Tx, rt routerRow, st State, tags []string, actor string) error {
	cur, err := db.Select[unmanagedRow](ctx, tx, `SELECT `+unmanagedCols+` FROM routing_router_unmanaged WHERE router_id = ? ORDER BY tag`, rt.ID)
	if err != nil {
		return err
	}
	prev := make(map[string]unmanagedRow, len(cur))
	for _, u := range cur {
		prev[u.Tag] = u
	}
	at := db.At(st.ReadAt)
	var shown []string
	for _, tag := range tags {
		t := st.Tags[tag]
		names := store.Map(t.DNS[:min(len(t.DNS), maxUnmanagedNames)], func(d routeros.DNSEntry) routeros.Entry {
			return routeros.Entry{Name: d.Name, Exact: !d.Subdomain}
		})
		routeros.Sort(names)
		first, ignored := at, false
		if p, ok := prev[tag]; ok {
			first, ignored = p.FirstSeen, !p.IgnoredAt.IsZero()
			delete(prev, tag)
		}
		if !ignored {
			shown = append(shown, tag)
		}
		if err := db.Exec(ctx, tx, `INSERT INTO routing_router_unmanaged (router_id, tag, entries, names, first_seen, last_seen) VALUES (?, ?, ?, ?, ?, ?) ON CONFLICT (router_id, tag) DO UPDATE SET entries = excluded.entries, names = excluded.names, last_seen = excluded.last_seen`,
			rt.ID, tag, len(t.DNS), store.JSON(names, "[]"), first, at); err != nil {
			return err
		}
	}
	for tag := range prev {
		if err := db.Exec(ctx, tx, `DELETE FROM routing_router_unmanaged WHERE router_id = ? AND tag = ?`, rt.ID, tag); err != nil {
			return err
		}
	}
	var fresh []string
	for _, tag := range shown {
		if !slices.Contains(rt.UnmanagedNotified, tag) {
			fresh = append(fresh, tag)
		}
	}
	if !slices.Equal(shown, rt.UnmanagedNotified) {
		if err := store.SetCol(ctx, tx, "routing_routers", "unmanaged_notified", db.CSV(shown), rt.ID); err != nil {
			return err
		}
	}
	if len(fresh) == 0 {
		return nil
	}
	return s.record(ctx, tx, "routing.unmanaged_tags_found", rt.ID, actor, map[string]any{"tags": strings.Join(fresh, ", ")})
}

func (s *Service) Unmanaged(ctx context.Context, id int64, scope access.Scope) ([]UnmanagedTag, error) {
	rows, err := db.Select[unmanagedRow](ctx, s.d.DB.R, `SELECT `+unmanagedCols+` FROM routing_router_unmanaged WHERE router_id = ? ORDER BY tag`, id)
	if err != nil {
		return nil, err
	}
	return store.MapErr(rows, func(r unmanagedRow) (UnmanagedTag, error) { return s.unmanagedOf(ctx, r, scope) })
}

func (s *Service) UnmanagedOne(ctx context.Context, id int64, scope access.Scope, tag string) (UnmanagedTag, error) {
	r, err := db.Get[unmanagedRow](ctx, s.d.DB.R, `SELECT `+unmanagedCols+` FROM routing_router_unmanaged WHERE router_id = ? AND tag = ?`, id, tag)
	if r, err = store.NotFound(r, err, ErrNoSuchTag); err != nil {
		return UnmanagedTag{}, err
	}
	return s.unmanagedOf(ctx, r, scope)
}

func (s *Service) unmanagedOf(ctx context.Context, r unmanagedRow, scope access.Scope) (UnmanagedTag, error) {
	u := UnmanagedTag{Tag: r.Tag, Entries: r.Entries, Names: r.Names.V, FirstSeen: r.FirstSeen.Time, LastSeen: r.LastSeen.Time, Ignored: !r.IgnoredAt.IsZero()}
	if s.d.Catalog != nil {
		var err error
		if u.Catalog, err = s.d.Catalog.Offers(ctx, r.Tag); err != nil {
			return u, err
		}
	}
	if it, err := s.d.Services.ByTag(ctx, r.Tag, scope); err == nil {
		u.Existing = &it
	} else if !errors.Is(err, services.ErrNotFound) {
		return u, err
	}
	return u, nil
}

func (s *Service) RemoveUnmanaged(ctx context.Context, id int64, scope access.Scope, tag, actor string) (int64, error) {
	if _, err := s.toChange(ctx, id, scope); err != nil {
		return 0, err
	}
	if ok, err := db.Exists(ctx, s.d.DB.R, `SELECT count(*) FROM routing_router_unmanaged WHERE router_id = ? AND tag = ?`, id, tag); err != nil {
		return 0, err
	} else if !ok {
		return 0, ErrNoSuchTag
	}
	return s.syncAtOnce(ctx, id, syncPayload{Trigger: TriggerUnmanaged, Remove: []string{tag}}, actor)
}

func (s *Service) Ignore(ctx context.Context, id int64, scope access.Scope, tag string, ignore bool, actor string) error {
	return s.writeRouter(ctx, id, scope, func(tx *sqlx.Tx, rt routerRow) error {
		u, err := db.Get[unmanagedRow](ctx, tx, `SELECT `+unmanagedCols+` FROM routing_router_unmanaged WHERE router_id = ? AND tag = ?`, id, tag)
		if u, err = store.NotFound(u, err, ErrNoSuchTag); err != nil || u.IgnoredAt.IsZero() != ignore {
			return err
		}
		var at db.Time
		if ignore {
			at = s.now()
		} else if !slices.Contains(rt.UnmanagedNotified, tag) {
			n := append(slices.Clone(rt.UnmanagedNotified), tag)
			slices.Sort(n)
			if err := store.SetCol(ctx, tx, "routing_routers", "unmanaged_notified", db.CSV(n), id); err != nil {
				return err
			}
		}
		if err := db.Exec(ctx, tx, `UPDATE routing_router_unmanaged SET ignored_at = ? WHERE router_id = ? AND tag = ?`, at, id, tag); err != nil {
			return err
		}
		return s.record(ctx, tx, "routing.unmanaged_tag_ignored", id, actor, map[string]any{"tag": tag, "ignored": ignore})
	})
}

func (s *Service) Adopt(ctx context.Context, id int64, scope access.Scope, tag, how, actor string) (int64, error) {
	rt, err := s.toChange(ctx, id, scope)
	if err != nil {
		return 0, err
	}
	u, err := s.UnmanagedOne(ctx, id, scope, tag)
	if err != nil {
		return 0, err
	}
	if !Adoptable(tag) {
		return 0, ErrInvalidTag
	}
	listIDs := []int64{rt.ListID}
	var sid int64
	switch how {
	case AdoptV2fly, AdoptIplist:
		i := slices.IndexFunc(u.Catalog, func(sel string) bool { return strings.HasPrefix(sel, how+":") })
		if i < 0 {
			return 0, ErrNoOffer
		}
		if !scope.Writes(0) {
			return 0, access.Forbidden(access.Routing)
		}
		if sid, err = s.d.Lists.AddNew(ctx, u.Catalog[i], listIDs, scope, actor); err != nil {
			return 0, err
		}
	case AdoptExisting:
		if u.Existing == nil {
			return 0, ErrNoOffer
		}
		sid = u.Existing.ID
		if err := s.d.Lists.Add(ctx, rt.ListID, scope, []int64{sid}, actor); err != nil {
			return 0, err
		}
	case AdoptCustom:
		if u.Existing != nil {
			return 0, &services.TagTakenError{Tag: tag, Existing: *u.Existing}
		}
		var suffix, exact []string
		for _, e := range u.Names {
			if e.Exact {
				exact = append(exact, e.Name)
			} else {
				suffix = append(suffix, e.Name)
			}
		}
		set := snapshot.New(suffix, exact, nil)
		if err := s.d.Lists.CheckSet(ctx, tag, set, listIDs); err != nil {
			s.d.Lists.Refused(ctx, err, actor)
			return 0, err
		}
		if err := s.d.DB.Write(ctx, func(tx *sqlx.Tx) error {
			if sid, err = s.d.Services.CreateCustomTx(ctx, tx, services.Custom{Name: tag, Tag: tag, Origin: "router", Owner: rt.OwnerID}, set, actor); err != nil {
				return err
			}
			return s.d.Lists.AddTx(ctx, tx, rt.ListID, scope, []int64{sid}, actor)
		}); err != nil {
			s.d.Lists.Refused(ctx, err, actor)
			return 0, err
		}
	default:
		return 0, fmt.Errorf("routers: adopt how %q: %w", how, ErrNoOffer)
	}
	if _, err := s.syncAtOnce(ctx, id, syncPayload{Trigger: TriggerUnmanaged, Why: []string{"adopted " + tag}}, actor); err != nil && !errors.Is(err, ErrNotActive) {
		return sid, err
	}
	return sid, nil
}
