package routers

import (
	"cmp"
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
	unmanagedSelect   = `SELECT router_id, tag, entries, names, first_seen, last_seen, ignored_at FROM routing_router_unmanaged WHERE router_id = ?`
)

var (
	ErrNoSuchTag  = errors.New("routers: no such unmanaged tag")
	ErrInvalidTag = errors.New("routers: the tag can't be a service's tag")
	ErrNoOffer    = errors.New("routers: that way of adopting isn't offered")
)

type unmanagedRow struct {
	RouterID  int64 `db:"router_id"`
	Tag       string
	Entries   int
	Names     db.JSON[[]routeros.Entry]
	FirstSeen db.Time `db:"first_seen"`
	LastSeen  db.Time `db:"last_seen"`
	IgnoredAt db.Time `db:"ignored_at"`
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

func dnsEntries(dns []routeros.DNSEntry) []routeros.Entry {
	return store.Map(dns, func(d routeros.DNSEntry) routeros.Entry { return routeros.Entry{Name: d.Name, Exact: !d.Subdomain} })
}
func fwdOK(dns []routeros.DNSEntry, fwd string) bool {
	return !slices.ContainsFunc(dns, func(d routeros.DNSEntry) bool { return d.Type != "FWD" || d.ForwardTo != fwd })
}

func Drift(st State, applied map[string]Applied, n routeros.Names) (out []string) {
	for tag, a := range applied {
		if t := st.Tags[tag]; t.empty() || len(t.List) != a.Suffix+a.Exact || !fwdOK(t.DNS, n.Forwarder) || routeros.EntriesHash(dnsEntries(t.DNS)) != a.Hash {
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
				Type: typ, Payload: syncPayload{RouterID: id}, ResourceKey: resourceKey(id), SkipIfBusy: true, Subject: Subject(id), CreatedBy: r.Info().Actor(),
			})
			return err
		})
		if errors.Is(err, jobs.ErrSkipped) {
			r.Log().Info("Router %d is busy: skipped.", id)
		} else if err != nil {
			return err
		} else {
			queued++
		}
	}
	r.Log().Info("%d of %d routers queued.", queued, len(ids))
	if queued > 0 {
		s.d.Jobs.Kick()
	}
	return nil
}

func (s *Service) stepDrift(ctx context.Context, r *jobs.Run) error {
	_, rt, ok, err := s.loadJob(ctx, r, StateActive)
	if err != nil || !ok {
		return err
	}
	syncID := store.Load(&err, func() (int64, error) { return s.syncRow(ctx, r, rt, syncPayload{}, "drift") })
	st := store.Load(&err, func() (State, error) { return s.readRouter(ctx, r, rt, syncID) })
	repair := store.Load(&err, func() (bool, error) { return s.d.Settings.GetBool(ctx, conf.DriftRepair) })
	if err != nil {
		return err
	}
	plan, _, applied, err := s.plan(ctx, rt, st, Extra{})
	if err != nil {
		return err
	}
	drift := Drift(st, applied, rt.conn().Names)
	r.Log().Info("%s", store.Pick(len(drift) == 0, "No drift: the router holds what Proxier installed.", "Drift: "+strings.Join(drift, ", ")+"."))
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
	err = store.Write(ctx, s.d.DB, func(w *store.Tx) {
		at, joined, tags := db.At(st.ReadAt), strings.Join(drift, ","), strings.Join(drift, ", ")
		saveSyncPlan(w, syncID, rows, at, false)
		w.Exec(`UPDATE routing_syncs SET drift = ?, state = 'done', script = '', finished_at = ? WHERE id = ?`, joined, s.now(), syncID)
		w.Exec(`UPDATE routing_routers SET untagged = ?, infra_pins = ?, read_at = ?, drift = ?, drift_checked_at = ? WHERE id = ?`, st.Untagged, len(st.Pins), at, joined, at, rt.ID)
		s.recordUnmanaged(w, rt, st, UnmanagedTags(st, applied, desired), actor)
		if len(drift) == 0 {
			return
		}
		if repair {
			s.enqSync(w, rt.ID, syncPayload{Trigger: TriggerDrift, Why: []string{"drift: " + tags}}, 0, actor)
		}
		if repair || !slices.Equal(drift, rt.Drift) {
			s.rec(w, "routing.drift_detected", rt.ID, actor, map[string]any{"tags": tags, "repair": repair})
		}
	})
	if err == nil && len(drift) > 0 && repair {
		s.d.Jobs.Kick()
	}
	return err
}

func (s *Service) Repair(ctx context.Context, id int64, scope access.Scope, actor string) (int64, error) {
	return s.syncAtOnce(ctx, id, scope, syncPayload{Trigger: TriggerDrift, Why: []string{"repair"}}, actor)
}

func (s *Service) stepProbe(ctx context.Context, r *jobs.Run) error {
	_, rt, ok, err := s.loadJob(ctx, r, StateAwaiting)
	if err != nil || !ok {
		return err
	}
	if !rt.AwaitingUntil.After(s.d.Now()) {
		r.Log().Info("%s is no longer probed.", rt.Name)
		return nil
	}
	c := rt.conn()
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
	err = store.Write(ctx, s.d.DB, func(w *store.Tx) { s.activate(w, rt.ID, chk.Version, chk.Board, r.Info().Actor()) })
	if err == nil {
		s.d.Jobs.Kick()
	}
	return err
}

func (s *Service) activate(w *store.Tx, id int64, version, board, actor string) {
	if w.Err != nil {
		return
	}
	if cur, err := getRouterRow(w.Ctx, w.Tx, id, access.All); errors.Is(err, ErrNotFound) || (err == nil && cur.State != StateAwaiting) || w.Fail(err) {
		return
	}
	now := s.now()
	w.Exec(`UPDATE routing_routers SET state = 'active', awaiting_until = NULL, version = ?, board = ?, last_seen_at = ? WHERE id = ?`, version, board, now, id)
	s.connected(w, id, version, board, now, actor, true)
}

// ---- Unmanaged tags ---------------------------------------------------------

func UnmanagedTags(st State, applied map[string]Applied, desired map[string]bool) (out []string) {
	for tag, t := range st.Tags {
		if _, ok := applied[tag]; !ok && !t.empty() && !desired[tag] && !strings.HasPrefix(tag, routeros.InfraPrefix) {
			out = append(out, tag)
		}
	}
	slices.Sort(out)
	return out
}

func (s *Service) recordUnmanaged(w *store.Tx, rt routerRow, st State, tags []string, actor string) {
	if w.Err != nil {
		return
	}
	cur, err := db.Select[unmanagedRow](w.Ctx, w.Tx, unmanagedSelect+` ORDER BY tag`, rt.ID)
	if w.Fail(err) {
		return
	}
	prev := make(map[string]unmanagedRow, len(cur))
	for _, u := range cur {
		prev[u.Tag] = u
	}
	at := db.At(st.ReadAt)
	var shown, fresh []string
	for _, tag := range tags {
		t := st.Tags[tag]
		names := dnsEntries(t.DNS[:min(len(t.DNS), maxUnmanagedNames)])
		routeros.Sort(names)
		first, ignored := at, false
		if p, ok := prev[tag]; ok {
			first, ignored = p.FirstSeen, !p.IgnoredAt.IsZero()
			delete(prev, tag)
		}
		if !ignored {
			shown = append(shown, tag)
			if !slices.Contains(rt.UnmanagedNotified, tag) {
				fresh = append(fresh, tag)
			}
		}
		w.Exec(`INSERT INTO routing_router_unmanaged (router_id, tag, entries, names, first_seen, last_seen) VALUES (?, ?, ?, ?, ?, ?) ON CONFLICT (router_id, tag) DO UPDATE SET entries = excluded.entries, names = excluded.names, last_seen = excluded.last_seen`,
			rt.ID, tag, len(t.DNS), store.JSON(names, "[]"), first, at)
	}
	for tag := range prev {
		delTag(w, "routing_router_unmanaged", rt.ID, tag)
	}
	if !slices.Equal(shown, rt.UnmanagedNotified) {
		w.SetCol("routing_routers", "unmanaged_notified", db.CSV(shown), rt.ID)
	}
	if len(fresh) > 0 {
		s.rec(w, "routing.unmanaged_tags_found", rt.ID, actor, map[string]any{"tags": strings.Join(fresh, ", ")})
	}
}

func (s *Service) Unmanaged(ctx context.Context, id int64, scope access.Scope) ([]UnmanagedTag, error) {
	rows, err := db.Select[unmanagedRow](ctx, s.d.DB.R, unmanagedSelect+` ORDER BY tag`, id)
	if err != nil {
		return nil, err
	}
	return store.MapErr(rows, func(r unmanagedRow) (UnmanagedTag, error) { return s.unmanagedOf(ctx, r, scope) })
}

func (s *Service) UnmanagedOne(ctx context.Context, id int64, scope access.Scope, tag string) (UnmanagedTag, error) {
	r, err := db.Get[unmanagedRow](ctx, s.d.DB.R, unmanagedSelect+` AND tag = ?`, id, tag)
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
	if ok, err := db.Exists(ctx, s.d.DB.R, `SELECT count(*) FROM routing_router_unmanaged WHERE router_id = ? AND tag = ?`, id, tag); err != nil || !ok {
		return 0, cmp.Or(err, ErrNoSuchTag)
	}
	return s.syncAtOnce(ctx, id, scope, syncPayload{Trigger: TriggerUnmanaged, Remove: []string{tag}}, actor)
}

func (s *Service) Ignore(ctx context.Context, id int64, scope access.Scope, tag string, ignore bool, actor string) error {
	return s.writeRouter(ctx, id, scope, func(w *store.Tx, rt routerRow) {
		u, err := db.Get[unmanagedRow](ctx, w.Tx, unmanagedSelect+` AND tag = ?`, id, tag)
		if u, err = store.NotFound(u, err, ErrNoSuchTag); w.Fail(err) || u.IgnoredAt.IsZero() != ignore {
			return
		}
		var at db.Time
		if ignore {
			at = s.now()
		} else if !slices.Contains(rt.UnmanagedNotified, tag) {
			n := append(slices.Clone(rt.UnmanagedNotified), tag)
			slices.Sort(n)
			w.SetCol("routing_routers", "unmanaged_notified", db.CSV(n), id)
		}
		w.Exec(`UPDATE routing_router_unmanaged SET ignored_at = ? WHERE router_id = ? AND tag = ?`, at, id, tag)
		s.rec(w, "routing.unmanaged_tag_ignored", id, actor, map[string]any{"tag": tag, "ignored": ignore})
	})
}

func (s *Service) Adopt(ctx context.Context, id int64, scope access.Scope, tag, how, actor string) (sid int64, err error) {
	rt, err := s.toChange(ctx, id, scope)
	u := store.Load(&err, func() (UnmanagedTag, error) { return s.UnmanagedOne(ctx, id, scope, tag) })
	if err != nil {
		return 0, err
	}
	if !Adoptable(tag) {
		return 0, ErrInvalidTag
	}
	listIDs := []int64{rt.ListID}
	switch how {
	case AdoptV2fly, AdoptIplist:
		i := slices.IndexFunc(u.Catalog, func(sel string) bool { return strings.HasPrefix(sel, how+":") })
		if i < 0 {
			return 0, ErrNoOffer
		}
		if err = store.CanWrite(scope, 0); err == nil {
			sid, err = s.d.Lists.AddNew(ctx, u.Catalog[i], listIDs, scope, actor)
		}
	case AdoptExisting:
		if u.Existing == nil {
			return 0, ErrNoOffer
		}
		sid, err = u.Existing.ID, s.d.Lists.Add(ctx, rt.ListID, scope, []int64{u.Existing.ID}, actor)
	case AdoptCustom:
		if u.Existing != nil {
			return 0, &services.TagTakenError{Tag: tag, Existing: *u.Existing}
		}
		set := snapshot.Build(u.Names, func(e routeros.Entry) (string, bool) { return e.Name, e.Exact }, nil)
		sid, err = s.d.Lists.AddCustom(ctx, scope, services.Custom{Name: tag, Tag: tag, Origin: "router", Owner: rt.OwnerID}, set, listIDs, actor)
	default:
		return 0, fmt.Errorf("routers: adopt how %q: %w", how, ErrNoOffer)
	}
	if err != nil {
		return 0, err
	}
	if _, err := s.syncAtOnce(ctx, id, scope, syncPayload{Trigger: TriggerUnmanaged, Why: []string{"adopted " + tag}}, actor); err != nil && !errors.Is(err, ErrNotActive) {
		return sid, err
	}
	return sid, nil
}
