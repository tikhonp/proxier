package routers

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/tikhonp/proxier/internal/modules/routing/change"
	"github.com/tikhonp/proxier/internal/modules/routing/conf"
	"github.com/tikhonp/proxier/internal/modules/routing/lists"
	"github.com/tikhonp/proxier/internal/modules/routing/own"
	"github.com/tikhonp/proxier/internal/modules/routing/routeros"
	"github.com/tikhonp/proxier/internal/modules/routing/store"
	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/jobs"
	"github.com/tikhonp/proxier/internal/platform/sshx"
)

const (
	StepConnect = "connect"
	StepRead    = "read"
	StepPush    = "push"
	StepVerify  = "verify"

	TriggerChange    = "change"
	TriggerManual    = "manual"
	TriggerInitial   = "initial"
	TriggerDrift     = "drift"
	TriggerResume    = "resume"
	TriggerUnmanaged = "unmanaged"

	MaxScript    = 4 << 20
	CutHere      = "\n… cut here\n"
	PreviewShown = time.Hour
	readTimeout  = 10 * time.Minute
	maxWhy       = 10
	syncSelect   = `SELECT id, router_id, coalesce(job_id, 0) AS job_id, kind, "trigger", state, step, hop, error, read_at, plan, script, added, updated, removed, unchanged, recorded, drift, started_at, finished_at FROM routing_syncs`
)

var syncBackoff = []time.Duration{5 * time.Minute, 15 * time.Minute, time.Hour}

type Sync struct {
	ID                                             int64
	RouterID                                       int64 `db:"router_id"`
	JobID                                          int64 `db:"job_id"`
	Kind, Trigger, State, Step, Hop, Error, Script string
	Added, Updated, Removed, Unchanged, Recorded   int
	ReadAt, StartedAt, FinishedAt                  time.Time `db:"-"`
	Plan                                           []TagPlan `db:"-"`
}

func (s Sync) Pushed() int { return s.Added + s.Updated + s.Removed }

type syncRow struct {
	Sync
	ReadAt     db.Time `db:"read_at"`
	Plan       db.JSON[[]TagPlan]
	Drift      string
	StartedAt  db.Time `db:"started_at"`
	FinishedAt db.Time `db:"finished_at"`
}

func syncOf(r syncRow) Sync {
	out := r.Sync
	out.ReadAt, out.Plan, out.StartedAt, out.FinishedAt = r.ReadAt.Time, r.Plan.V, r.StartedAt.Time, r.FinishedAt.Time
	return out
}

type syncPayload struct {
	RouterID int64    `json:"router_id"`
	SyncID   int64    `json:"sync_id,omitempty"`
	Trigger  string   `json:"trigger,omitempty"`
	Manual   bool     `json:"manual,omitempty"`
	Why      []string `json:"why,omitempty"`
	Remove   []string `json:"remove,omitempty"`
}

type failure struct {
	step, hop, text string
	err             error
}

func (f *failure) Error() string { return f.step + ": " + f.text }
func (f *failure) Unwrap() error { return f.err }

func (s *Service) JobTypes() []jobs.Type {
	syncJob := func(name string, attempts int, quiet bool, merge func(json.RawMessage, json.RawMessage) (json.RawMessage, error), steps ...jobs.Step) jobs.Type {
		return jobs.Type{
			Name: name, Queue: jobs.Routers, MaxAttempts: attempts, Backoff: store.Pick(attempts > 1, syncBackoff, nil), Quiet: quiet, Merge: merge, Steps: steps,
			OnFailed: func(ctx context.Context, tx *sqlx.Tx, j jobs.Info, err error) error {
				return s.endJobSyncs(ctx, tx, j.ID, "failed", err.Error())
			},
			OnCancelled: func(ctx context.Context, tx *sqlx.Tx, j jobs.Info, _ string) error {
				return s.endJobSyncs(ctx, tx, j.ID, "cancelled", "")
			},
		}
	}
	round := func(name, typ, query string, args ...func() any) jobs.Type {
		return jobs.Type{Name: name, Queue: jobs.Routers, MaxAttempts: 1, Quiet: true, Steps: []jobs.Step{{Name: "enqueue", Run: func(ctx context.Context, r *jobs.Run) error {
			var vals []any
			for _, a := range args {
				vals = append(vals, a())
			}
			return s.fanOut(ctx, r, typ, query, vals...)
		}}}}
	}
	return []jobs.Type{
		round(JobDriftRound, JobDrift, `SELECT id FROM routing_routers WHERE state = 'active' AND connected_at IS NOT NULL ORDER BY id`),
		syncJob(JobDrift, 1, true, nil, jobs.CancellableStep("check", s.stepDrift)),
		round(JobProbeRound, JobProbe, `SELECT id FROM routing_routers WHERE state = 'awaiting' AND awaiting_until > ? ORDER BY id`, func() any { return s.now() }),
		{Name: JobProbe, Queue: jobs.Routers, MaxAttempts: 1, Quiet: true, Steps: []jobs.Step{{Name: "probe", Run: s.stepProbe}}, OnFailed: func(context.Context, *sqlx.Tx, jobs.Info, error) error { return nil }},
		syncJob(JobRemove, 4, false, nil, jobs.CancellableStep("connect", s.stepConnect), jobs.CancellableStep("remove", s.stepSync), jobs.Step{Name: "delete", Run: s.stepDelete}),
		syncJob(JobSync, 4, false, mergeSync, jobs.CancellableStep("connect", s.stepConnect), jobs.CancellableStep("sync", s.stepSync)),
		syncJob(JobPreview, 1, false, func(q, _ json.RawMessage) (json.RawMessage, error) { return q, nil }, jobs.Step{Name: "read", Run: s.stepPreview}),
		{Name: JobTest, Queue: jobs.Routers, MaxAttempts: 1, Steps: []jobs.Step{{Name: "test", Run: s.stepTest}}, OnFailed: s.testFailed,
			OnCancelled: func(ctx context.Context, tx *sqlx.Tx, j jobs.Info, _ string) error {
				return s.testFailed(ctx, tx, j, errors.New("cancelled"))
			}},
	}
}

func (s *Service) Schedules() []jobs.Schedule {
	drift := jobs.Periodic(JobDriftRound, DriftEvery, 10*time.Minute, "round")
	drift.Setting = conf.DriftEvery
	return []jobs.Schedule{drift, jobs.Periodic(JobProbeRound, ProbeEvery, 0, "round")}
}

func addUnique(dst []string, src []string, limit int) []string {
	for _, v := range src {
		if !slices.Contains(dst, v) && (limit == 0 || len(dst) < limit) {
			dst = append(dst, v)
		}
	}
	return dst
}

func mergeSync(queued, incoming json.RawMessage) (json.RawMessage, error) {
	var a, b syncPayload
	if err := errors.Join(json.Unmarshal(queued, &a), json.Unmarshal(incoming, &b)); err != nil {
		return nil, err
	}
	if b.Manual {
		a.Manual, a.Trigger = true, TriggerManual
	} else if a.Trigger == TriggerChange && b.Trigger != "" {
		a.Trigger = b.Trigger
	}
	a.Why, a.Remove = addUnique(a.Why, b.Why, maxWhy), addUnique(a.Remove, b.Remove, 0)
	return json.Marshal(a)
}

func markChange(routers []int64, actor, why string) change.Change {
	return change.Change{Routers: routers, Actor: actor, Why: why}
}

func (s *Service) enqSync(w *store.Tx, id int64, p syncPayload, delay time.Duration, actor string) jobs.Enqueued {
	p.RouterID = id
	return w.Enq(s.d.Jobs, jobs.Request{
		Type: JobSync, Payload: p, ResourceKey: resourceKey(id), CoalescingKey: resourceKey(id), Delay: delay, Subject: Subject(id), CreatedBy: cmp.Or(actor, events.ActorSystem),
	})
}

func (s *Service) Marker() change.Marker { return marker{s} }

type marker struct{ s *Service }

func (m marker) Mark(ctx context.Context, tx *sqlx.Tx, c change.Change) error {
	var conds []string
	var args []any
	add := func(sql string, ids []int64) {
		if len(ids) > 0 {
			conds, args = append(conds, sql), append(args, ids)
		}
	}
	add(`list_id IN (?)`, c.Lists)
	add(`list_id IN (SELECT list_id FROM routing_list_services WHERE service_id IN (?))`, c.Services)
	add(`id IN (?)`, c.Routers)
	if len(conds) == 0 {
		return nil
	}
	ids, err := db.SelectIn[int64](ctx, tx, `SELECT id FROM routing_routers WHERE state = 'active' AND connected_at IS NOT NULL AND (`+strings.Join(conds, " OR ")+`) ORDER BY id`, args...)
	if err != nil || len(ids) == 0 {
		return err
	}
	delay, err := m.s.d.Settings.GetDuration(ctx, conf.SyncDelay)
	if err != nil {
		return err
	}
	w, p := &store.Tx{Ctx: ctx, Tx: tx}, syncPayload{Trigger: TriggerChange, Why: store.Pick[[]string](c.Why != "", []string{c.Why}, nil)}
	for _, id := range ids {
		m.s.enqSync(w, id, p, delay, c.Actor)
	}
	return w.Err
}

func (s *Service) SyncNow(ctx context.Context, id int64, scope access.Scope, actor string) (int64, error) {
	return s.syncAtOnce(ctx, id, scope, syncPayload{Trigger: TriggerManual, Manual: true}, actor)
}

func (s *Service) syncAtOnce(ctx context.Context, id int64, scope access.Scope, p syncPayload, actor string) (int64, error) {
	var e jobs.Enqueued
	if err := s.writeRouter(ctx, id, scope, func(w *store.Tx, r routerRow) {
		if r.State != StateActive && w.Fail(ErrNotActive) {
			return
		}
		e = s.enqSync(w, id, p, 0, actor)
	}); err != nil {
		return 0, err
	}
	if e.Merged {
		if err := s.d.Jobs.RunNow(ctx, e.ID); err != nil && !errors.Is(err, jobs.ErrNotActive) {
			return 0, err
		}
	}
	s.d.Jobs.Kick()
	return e.ID, nil
}

func (s *Service) Preview(ctx context.Context, id int64, scope access.Scope, actor string) (syncID int64, err error) {
	err = s.writeRouter(ctx, id, scope, func(w *store.Tx, rt routerRow) {
		if rt.State != StateActive && w.Fail(ErrNotActive) {
			return
		}
		syncID = w.Insert(`INSERT INTO routing_syncs (router_id, kind, "trigger", state, started_at) VALUES (?, 'preview', '', 'running', ?)`, id, s.now())
		e := w.Enq(s.d.Jobs, jobs.Request{
			Type: JobPreview, Payload: syncPayload{RouterID: id, SyncID: syncID}, ResourceKey: resourceKey(id),
			CoalescingKey: fmt.Sprintf("preview:%d", id), Subject: Subject(id), CreatedBy: actor,
		})
		if !e.Merged {
			w.SetCol("routing_syncs", "job_id", e.ID, syncID)
			return
		}
		w.DeleteByID("routing_syncs", syncID)
		syncID = store.Load(&w.Err, func() (int64, error) {
			return db.Get[int64](ctx, w.Tx, `SELECT id FROM routing_syncs WHERE router_id = ? AND kind = 'preview' AND state = 'running' AND id <> ? ORDER BY id DESC LIMIT 1`, id, syncID)
		})
	})
	if err == nil {
		s.d.Jobs.Kick()
	}
	return syncID, err
}

func (s *Service) loadJob(ctx context.Context, r *jobs.Run, wantState string) (syncPayload, routerRow, bool, error) {
	p, err := store.Payload[syncPayload](r)
	if err != nil {
		return p, routerRow{}, false, err
	}
	rt, err := getRouterRow(ctx, s.d.DB.R, p.RouterID, access.All)
	if errors.Is(err, ErrNotFound) {
		r.Log().Info("Router %d no longer exists.", p.RouterID)
		return p, rt, false, nil
	}
	if err != nil || (wantState != "" && rt.State != wantState) {
		if err == nil {
			r.Log().Info("%s is %s: skipped.", rt.Name, rt.State)
		}
		return p, rt, false, err
	}
	return p, rt, true, nil
}

func kindOf(r *jobs.Run) string { return store.Pick(r.Info().Type == JobRemove, "removal", "sync") }
func delTag(w *store.Tx, table string, routerID int64, tag string) {
	w.Exec(`DELETE FROM `+table+` WHERE router_id = ? AND tag = ?`, routerID, tag)
}
func runCheck(ctx context.Context, cl *sshx.Client, names routeros.Names) (routeros.Check, bool, error) {
	res, err := cl.Run(ctx, routeros.CmdCheck(names), sshx.RunOptions{Timeout: time.Minute})
	if err != nil || res.ExitCode != 0 {
		return routeros.Check{}, false, cmp.Or(err, fmt.Errorf("the check exited with %d", res.ExitCode))
	}
	chk, err := routeros.ParseCheck(res.Stdout)
	return chk, true, err
}

func (s *Service) withSync(ctx context.Context, r *jobs.Run, fn func(p syncPayload, rt routerRow, syncID int64, cl *sshx.Client, fail func(error) error) error) error {
	p, rt, ok, err := s.loadJob(ctx, r, store.Pick(r.Info().Type == JobRemove, StateRemoving, StateActive))
	if err != nil || !ok {
		return err
	}
	syncID, err := s.syncRow(ctx, r, rt, p, kindOf(r))
	if err != nil {
		return err
	}
	fail := func(err error) error { return s.fail(ctx, r, rt, syncID, p, err) }
	cl, err := s.connect(ctx, r, rt)
	if err != nil {
		return fail(err)
	}
	defer func() { _ = cl.Close() }()
	return fn(p, rt, syncID, cl, fail)
}

func (s *Service) stepConnect(ctx context.Context, r *jobs.Run) error {
	return s.withSync(ctx, r, func(_ syncPayload, rt routerRow, _ int64, cl *sshx.Client, fail func(error) error) error {
		chk, _, err := runCheck(ctx, cl, rt.conn().Names)
		if err != nil {
			return fail(&failure{step: StepConnect, hop: "router", text: "The router's check failed: " + err.Error() + "." + Untouched, err: err})
		}
		r.Log().Info("Connected to %s: RouterOS %s on %s.", rt.Name, chk.Version, chk.Board)
		return store.Write(ctx, s.d.DB, func(w *store.Tx) {
			now := s.now()
			w.Exec(`UPDATE routing_routers SET version = ?, board = ?, last_seen_at = ? WHERE id = ?`, chk.Version, chk.Board, now, rt.ID)
			if rt.ConnectedAt.IsZero() {
				s.connected(w, rt.ID, chk.Version, chk.Board, now, r.Info().Actor(), false)
			}
		})
	})
}

func saveSyncPlan(w *store.Tx, id int64, plan []TagPlan, at db.Time, count bool) {
	var a, u, rm, un, rec int
	if count {
		a, u, rm, un, rec = Count(plan)
	}
	w.Exec(`UPDATE routing_syncs SET plan = ?, read_at = ?, added = ?, updated = ?, removed = ?, unchanged = ?, recorded = ? WHERE id = ?`,
		store.JSON(plan, "[]"), at, a, u, rm, un, rec, id)
}

func (s *Service) stepSync(ctx context.Context, r *jobs.Run) error {
	return s.withSync(ctx, r, func(p syncPayload, rt routerRow, syncID int64, cl *sshx.Client, fail func(error) error) error {
		log, kind, job, names := r.Log(), kindOf(r), strconv.FormatInt(r.Info().ID, 10), rt.conn().Names
		endLeftovers(ctx, cl, rt, log)
		if _, err := cl.Run(ctx, routeros.CmdRemoveSyncFiles(), sshx.RunOptions{Timeout: time.Minute}); err != nil {
			return fail(&failure{step: StepRead, text: "Removing leftover files failed: " + err.Error() + "." + Untouched, err: err})
		}
		st, err := s.read(ctx, cl, names)
		if err != nil {
			return fail(&failure{step: StepRead, text: "Reading the router failed: " + err.Error() + "." + Untouched, err: err})
		}
		plan, view, _, err := s.plan(ctx, rt, st, Extra{Remove: p.Remove, RemoveAll: kind == "removal"})
		if err != nil {
			return err
		}
		logSkips(log, view)
		added, updated, removed, unchanged, recorded := Count(plan)
		log.Info("Plan: %d new, %d updated, %d removed, %d unchanged, %d recorded.", added, updated, removed, unchanged, recorded)
		if err := store.Write(ctx, s.d.DB, func(w *store.Tx) {
			now, at := s.now(), db.At(st.ReadAt)
			saveSyncPlan(w, syncID, plan, at, true)
			w.Exec(`UPDATE routing_routers SET untagged = ?, infra_pins = ?, read_at = ? WHERE id = ?`, st.Untagged, len(st.Pins), at, rt.ID)
			if kind == "sync" {
				s.recordUnmanaged(w, rt, st, unmanagedIn(plan), r.Info().Actor())
			}
			for _, tp := range plan {
				switch tp.Action {
				case Record:
					setApplied(w, rt.ID, tp.Tag, tp.Entries, now)
				case Forget:
					delTag(w, "routing_router_tags", rt.ID, tp.Tag)
				}
			}
		}); err != nil {
			return err
		}
		files := routeros.Files(names, job, fmt.Sprintf("proxier sync · router %s · job #%s", rt.Name, job), Blocks(plan))
		if err := s.push(ctx, r, cl, rt, plan, files, st.DNSTook); err != nil {
			return fail(err)
		}
		if len(files) > 0 {
			if err := s.verify(ctx, cl, names, plan); err != nil {
				return fail(err)
			}
		}
		return store.Write(ctx, s.d.DB, func(w *store.Tx) {
			now := s.now()
			cur, err := getRouterRow(ctx, w.Tx, rt.ID, access.All)
			if w.Fail(err) {
				return
			}
			w.Exec(`UPDATE routing_syncs SET state = 'done', script = '', finished_at = ? WHERE id = ?`, now, syncID)
			for _, tp := range plan {
				if tp.Action == Remove && tp.Why == WhyAsked {
					delTag(w, "routing_router_unmanaged", rt.ID, tp.Tag)
				}
			}
			if kind == "removal" {
				return
			}
			w.Exec(`UPDATE routing_routers SET failures = 0, failure_notified = 0, last_sync_at = ?, last_sync_result = 'synced', last_sync_error = '', drift = '' WHERE id = ?`, now, rt.ID)
			actor := r.Info().Actor()
			if added+updated+removed+recorded > 0 {
				s.rec(w, "routing.router_synced", rt.ID, actor, map[string]any{"added": added, "updated": updated, "removed": removed, "recorded": recorded, "trigger": p.Trigger})
			}
			if cur.Failures > 0 {
				s.rec(w, "routing.router_recovered", rt.ID, actor, map[string]any{"failures": cur.Failures, "notified": cur.FailureNotified})
			}
		})
	})
}

func (s *Service) readRouter(ctx context.Context, r *jobs.Run, rt routerRow, syncID int64) (State, error) {
	cl, err := s.connect(ctx, r, rt)
	if err != nil {
		return State{}, s.readFailed(ctx, rt, syncID, StepConnect, err)
	}
	defer func() { _ = cl.Close() }()
	st, err := s.read(ctx, cl, rt.conn().Names)
	if err != nil {
		return State{}, s.readFailed(ctx, rt, syncID, StepRead, err)
	}
	return st, nil
}

func (s *Service) stepPreview(ctx context.Context, r *jobs.Run) error {
	p, rt, ok, err := s.loadJob(ctx, r, "")
	if err != nil || !ok {
		return err
	}
	if rt.State != StateActive {
		return jobs.Permanent(fmt.Errorf("%s is %s: no preview", rt.Name, rt.State))
	}
	st, err := s.readRouter(ctx, r, rt, p.SyncID)
	if err != nil {
		return err
	}
	plan, view, _, err := s.plan(ctx, rt, st, Extra{})
	if err != nil {
		return err
	}
	logSkips(r.Log(), view)
	script := strings.Join(store.Map(routeros.Files(rt.conn().Names, "preview", fmt.Sprintf("proxier sync · router %s · preview", rt.Name), Blocks(plan)), func(f routeros.File) string { return string(f.Body) }), "\n")
	if len(script) > MaxScript {
		script = script[:MaxScript] + CutHere
	}
	return store.Write(ctx, s.d.DB, func(w *store.Tx) {
		s.recordUnmanaged(w, rt, st, unmanagedIn(plan), r.Info().Actor())
		saveSyncPlan(w, p.SyncID, plan, db.At(st.ReadAt), true)
		w.Exec(`UPDATE routing_syncs SET state = 'done', script = ?, finished_at = ? WHERE id = ?`, script, s.now(), p.SyncID)
	})
}

func unmanagedIn(plan []TagPlan) (out []string) {
	for _, p := range plan {
		if p.Action == Unmanaged || p.Why == WhyAsked {
			out = append(out, p.Tag)
		}
	}
	return out
}

func (s *Service) syncRow(ctx context.Context, r *jobs.Run, rt routerRow, p syncPayload, kind string) (id int64, err error) {
	if id, ok, err := db.GetOpt[int64](ctx, s.d.DB.R, `SELECT id FROM routing_syncs WHERE job_id = ? AND kind = ? AND state = 'running' ORDER BY id DESC LIMIT 1`, r.Info().ID, kind); err != nil || ok {
		return id, err
	}
	err = store.Write(ctx, s.d.DB, func(w *store.Tx) {
		id = w.Insert(`INSERT INTO routing_syncs (router_id, job_id, kind, "trigger", state, started_at) VALUES (?, ?, ?, ?, 'running', ?)`, rt.ID, db.Nullable(r.Info().ID), kind, p.Trigger, s.now())
	})
	return id, err
}

func (s *Service) connect(ctx context.Context, r *jobs.Run, rt routerRow) (*sshx.Client, error) {
	return s.d.SSH.Connect(ctx, rt.conn().Target(rt.ID), r.Log())
}

func (s *Service) read(ctx context.Context, cl *sshx.Client, n routeros.Names) (State, error) {
	run := func(cmd string) ([]byte, error) {
		res, err := cl.Run(ctx, cmd, sshx.RunOptions{Timeout: readTimeout})
		if err == nil && res.ExitCode != 0 {
			err = fmt.Errorf("exit code %d: %s", res.ExitCode, strings.TrimSpace(string(res.Stderr)))
		}
		return res.Stdout, err
	}
	at, start := s.d.Now(), time.Now()
	dnsOut, err := run(routeros.CmdReadDNS(n))
	took := time.Since(start)
	dns := store.Load(&err, func() ([]routeros.DNSEntry, error) { return routeros.ParseDNS(dnsOut) })
	listOut := store.Load(&err, func() ([]byte, error) { return run(routeros.CmdReadList(n)) })
	list := store.Load(&err, func() ([]routeros.ListEntry, error) { return routeros.ParseList(listOut) })
	if err != nil {
		return State{}, err
	}
	st := Interpret(dns, list, n, at)
	st.DNSTook = took
	return st, nil
}

func (s *Service) plan(ctx context.Context, rt routerRow, st State, x Extra) ([]TagPlan, lists.View, map[string]Applied, error) {
	exclude := make(map[string]string, len(st.Pins))
	for name, comment := range st.Pins {
		exclude[name] = fmt.Sprintf("it is an infra pin (%s) on %s", comment, rt.Name)
	}
	var err error
	view := store.Load(&err, func() (lists.View, error) { return s.d.Lists.View(ctx, rt.ListID, exclude) })
	applied := store.Load(&err, func() (map[string]Applied, error) { return s.Applied(ctx, rt.ID) })
	if err != nil {
		return nil, view, nil, err
	}
	return MakePlan(Desired(view), st, applied, x), view, applied, nil
}

func logSkips(log *jobs.Logger, v lists.View) {
	for _, o := range v.Result.Services {
		for _, d := range o.Dropped {
			if d.Reason == own.ReasonPinned {
				log.Info("%s: skipped, %s.", d.Name, d.Via)
			}
		}
	}
}

func setApplied(w *store.Tx, id int64, tag string, e []routeros.Entry, at db.Time) {
	suffix, exact := routeros.Counts(e)
	w.Exec(`INSERT INTO routing_router_tags (router_id, tag, hash, suffix, exact, applied_at) VALUES (?, ?, ?, ?, ?, ?) ON CONFLICT (router_id, tag) DO UPDATE SET hash = excluded.hash, suffix = excluded.suffix, exact = excluded.exact, applied_at = excluded.applied_at`,
		id, tag, routeros.EntriesHash(e), suffix, exact, at)
}

func failSync(w *store.Tx, syncID int64, f *failure, now db.Time) {
	w.Exec(`UPDATE routing_syncs SET state = 'failed', step = ?, hop = ?, error = ?, finished_at = ? WHERE id = ? AND state = 'running'`, f.step, f.hop, f.text, now, syncID)
}

func (s *Service) fail(ctx context.Context, r *jobs.Run, rt routerRow, syncID int64, p syncPayload, err error) error {
	select {
	case <-r.Cancelling():
		return jobs.ErrCancelled
	default:
	}
	if ctx.Err() != nil {
		return err
	}
	f, ok := errors.AsType[*failure](err)
	if !ok {
		pr := ProblemOf(rt.conn(), err)
		f = &failure{step: StepConnect, hop: pr.Hop, text: pr.Text + Untouched, err: err}
	}
	info := r.Info()
	final := jobs.IsPermanent(err) || info.Attempt >= info.MaxAttempts
	r.Log().Error("%s failed: %s", f.step, f.text)
	werr := store.Write(ctx, s.d.DB, func(w *store.Tx) {
		now := s.now()
		cur := store.Load(&w.Err, func() (routerRow, error) { return getRouterRow(ctx, w.Tx, rt.ID, access.All) })
		w.Exec(`UPDATE routing_routers SET failures = failures + 1, last_sync_result = 'failed', last_sync_error = ?, last_sync_at = ?, failure_notified = max(failure_notified, ?) WHERE id = ?`, f.text, now, final, rt.ID)
		failSync(w, syncID, f, now)
		s.rec(w, "routing.router_sync_failed", rt.ID, info.Actor(), map[string]any{"step": f.step, "error": f.text, "consecutive": cur.Failures + 1, "manual": p.Manual, "attempt": info.Attempt, "final": final})
	})
	if werr != nil {
		return errors.Join(werr, err)
	}
	return store.Pick[error](jobs.IsPermanent(err), jobs.Permanent(f), f)
}

func (s *Service) readFailed(ctx context.Context, rt routerRow, syncID int64, step string, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	f := &failure{step: step, text: "Reading the router failed: " + err.Error() + "." + Untouched, err: err}
	if step == StepConnect {
		pr := ProblemOf(rt.conn(), err)
		f.hop, f.text = pr.Hop, pr.Text+Untouched
	}
	werr := store.Write(ctx, s.d.DB, func(w *store.Tx) { failSync(w, syncID, f, s.now()) })
	return errors.Join(werr, jobs.Permanent(f))
}

func (s *Service) endJobSyncs(ctx context.Context, tx *sqlx.Tx, jobID int64, state, text string) error {
	return db.Exec(ctx, tx, `UPDATE routing_syncs SET state = ?, error = CASE WHEN ? <> '' THEN ? ELSE error END, finished_at = ? WHERE job_id = ? AND state = 'running'`, state, text, text, s.now(), jobID)
}

// ---- Push & verify ----------------------------------------------------------

func runScanned(ctx context.Context, cl *sshx.Client, cmd string, opts sshx.RunOptions) error {
	res, err := cl.Run(ctx, cmd, opts)
	if err != nil {
		return err
	}
	return routeros.ScanImport(res.ExitCode, append(append([]byte{}, res.Stdout...), res.Stderr...))
}

func (s *Service) push(ctx context.Context, r *jobs.Run, cl *sshx.Client, rt routerRow, plan []TagPlan, files []routeros.File, dnsTook time.Duration) error {
	log, want := r.Log(), map[string][]routeros.Entry{}
	for _, p := range plan {
		if p.Action == Update {
			want[p.Tag] = p.Entries
		}
	}
	for i, f := range files {
		log.Info("File %d/%d %s: %s.", i+1, len(files), f.Name, strings.Join(store.Map(f.Parts, routeros.Part.Describe), ", "))
		timeout := routeros.UploadTimeout(len(f.Body))
		if err := cl.Put(ctx, f.Name, f.Body, sshx.TransferOptions{Timeout: timeout}); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			msg := store.Pick(errors.Is(err, sshx.ErrTimeout), fmt.Sprintf("Uploading %s did not end within %s.", f.Name, timeout),
				store.Pick(cl.Closed(), fmt.Sprintf("Uploading %s failed: the connection to the router was lost (%v).", f.Name, err),
					fmt.Sprintf("Uploading %s failed (%v): does Proxier's group have the ftp policy?", f.Name, err)))
			return &failure{step: StepPush, text: msg, err: err}
		}
		bound := s.ImportTimeout(f.Domains) + 2*dnsTook.Round(100*time.Millisecond)
		err := runScanned(ctx, cl, routeros.CmdImport(f.Name), sshx.RunOptions{Timeout: bound, Log: log})
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			if cl.Closed() {
				log.Warn("The import of %s ended without an answer from the router; connecting again.", f.Name)
				again, cerr := s.connect(ctx, r, rt)
				if cerr != nil {
					log.Warn("Connecting again: %v", cerr)
					return importFailure(f, bound, err)
				}
				defer func() { _ = again.Close() }()
				cl = again
			}
			endLeftovers(ctx, cl, rt, log)
		}
		if _, rerr := cl.Run(ctx, routeros.CmdRemoveFile(f.Name), sshx.RunOptions{Timeout: time.Minute}); rerr != nil {
			log.Warn("Removing %s: %v", f.Name, rerr)
		}
		if err != nil {
			if st, rerr := s.read(ctx, cl, rt.conn().Names); rerr != nil {
				log.Warn("Reading the router after the failed file: %v", rerr)
			} else if werr := s.applyParts(ctx, rt.ID, f.Parts, want, &st, log); werr != nil {
				log.Warn("Recording what landed: %v", werr)
			}
			return importFailure(f, bound, err)
		}
		if err := s.applyParts(ctx, rt.ID, f.Parts, want, nil, nil); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) applyParts(ctx context.Context, routerID int64, parts []routeros.Part, want map[string][]routeros.Entry, st *State, log *jobs.Logger) error {
	return store.Write(ctx, s.d.DB, func(w *store.Tx) {
		now := s.now()
		for _, p := range parts {
			if !p.Remove && !p.Last() {
				continue
			}
			if st != nil {
				if ok := store.Pick(p.Remove, st.Tags[p.Tag].empty(), Matches(st.Tags[p.Tag], want[p.Tag], st.Names)); !ok {
					continue
				}
				log.Info("%s: %s before the failure.", p.Tag, store.Pick(p.Remove, "removed", "installed"))
			}
			if p.Remove {
				delTag(w, "routing_router_tags", routerID, p.Tag)
			} else {
				setApplied(w, routerID, p.Tag, want[p.Tag], now)
			}
		}
	})
}

func endLeftovers(ctx context.Context, cl *sshx.Client, rt routerRow, log *jobs.Logger) {
	if err := runScanned(ctx, cl, routeros.CmdEndJobs(rt.conn().User), sshx.RunOptions{Timeout: time.Minute}); err != nil && ctx.Err() == nil {
		log.Warn("Ending leftover commands failed: %s.", strings.TrimPrefix(err.Error(), "import: "))
	}
}

func importFailure(f routeros.File, bound time.Duration, err error) *failure {
	text := store.Pick(errors.Is(err, sshx.ErrTimeout), fmt.Sprintf("the import did not end within %s", bound), strings.TrimPrefix(err.Error(), "import: "))
	return &failure{step: StepPush, text: f.Name + ": " + text, err: err}
}

func (s *Service) verify(ctx context.Context, cl *sshx.Client, n routeros.Names, plan []TagPlan) error {
	st, err := s.read(ctx, cl, n)
	if err != nil {
		return &failure{step: StepVerify, text: "Reading the router to verify failed: " + err.Error() + ".", err: err}
	}
	var bad []string
	for _, p := range plan {
		t := st.Tags[p.Tag]
		if p.Action == Update && !Matches(t, p.Entries, st.Names) {
			have := t.Entries()
			if have == len(p.Entries) && t != nil {
				have = len(t.List)
			}
			bad = append(bad, store.Pick(have != len(p.Entries),
				fmt.Sprintf("%s: %d names on the router, %d expected", p.Tag, have, len(p.Entries)),
				fmt.Sprintf("%s: the entries on the router differ from what was pushed", p.Tag)))
		} else if p.Action == Remove && !t.empty() {
			bad = append(bad, fmt.Sprintf("%s: %d names still on the router, 0 expected", p.Tag, t.Entries()))
		}
	}
	if len(bad) == 0 {
		return nil
	}
	text := strings.Join(bad, "; ") + "."
	return &failure{step: StepVerify, text: text, err: fmt.Errorf("verify: %s", text)}
}
