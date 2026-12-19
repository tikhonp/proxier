package routers

import (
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

type syncRow struct {
	ID         int64              `db:"id"`
	RouterID   int64              `db:"router_id"`
	JobID      int64              `db:"job_id"`
	Kind       string             `db:"kind"`
	Trigger    string             `db:"trigger"`
	State      string             `db:"state"`
	Step       string             `db:"step"`
	Hop        string             `db:"hop"`
	Error      string             `db:"error"`
	ReadAt     db.Time            `db:"read_at"`
	Plan       db.JSON[[]TagPlan] `db:"plan"`
	Script     string             `db:"script"`
	Added      int                `db:"added"`
	Updated    int                `db:"updated"`
	Removed    int                `db:"removed"`
	Unchanged  int                `db:"unchanged"`
	Recorded   int                `db:"recorded"`
	Drift      string             `db:"drift"`
	StartedAt  db.Time            `db:"started_at"`
	FinishedAt db.Time            `db:"finished_at"`
}

type syncPayload struct {
	RouterID int64    `json:"router_id"`
	Trigger  string   `json:"trigger"`
	Manual   bool     `json:"manual,omitempty"`
	Why      []string `json:"why,omitempty"`
	Remove   []string `json:"remove,omitempty"`
}
type previewPayload struct {
	RouterID int64 `json:"router_id"`
	SyncID   int64 `json:"sync_id"`
}
type routerPayload struct {
	RouterID int64 `json:"router_id"`
}
type failure struct {
	step, hop, text string
	err             error
}

func (f *failure) Error() string { return f.step + ": " + f.text }
func (f *failure) Unwrap() error { return f.err }

func decodePayload[T any](r *jobs.Run) (T, error) {
	var p T
	if err := r.Payload(&p); err != nil {
		return p, jobs.Permanent(err)
	}
	return p, nil
}

func (s *Service) JobTypes() []jobs.Type {
	return []jobs.Type{
		{Name: JobDriftRound, Queue: jobs.Routers, MaxAttempts: 1, Quiet: true, Steps: []jobs.Step{{Name: "enqueue", Run: s.driftRound}}},
		{Name: JobDrift, Queue: jobs.Routers, MaxAttempts: 1, Quiet: true,
			Steps: []jobs.Step{jobs.CancellableStep("check", s.stepDrift)}, OnFailed: s.syncJobFailed, OnCancelled: s.syncJobCancelled},
		{Name: JobProbeRound, Queue: jobs.Routers, MaxAttempts: 1, Quiet: true, Steps: []jobs.Step{{Name: "enqueue", Run: s.probeRound}}},
		{Name: JobProbe, Queue: jobs.Routers, MaxAttempts: 1, Quiet: true,
			Steps: []jobs.Step{{Name: "probe", Run: s.stepProbe}}, OnFailed: func(context.Context, *sqlx.Tx, jobs.Info, error) error { return nil }},
		{Name: JobRemove, Queue: jobs.Routers, MaxAttempts: 4, Backoff: syncBackoff,
			Steps:    []jobs.Step{jobs.CancellableStep("connect", s.stepConnect), jobs.CancellableStep("remove", s.stepSync), {Name: "delete", Run: s.stepDelete}},
			OnFailed: s.syncJobFailed, OnCancelled: s.syncJobCancelled},
		{Name: JobSync, Queue: jobs.Routers, MaxAttempts: 4, Backoff: syncBackoff, Merge: mergeSync,
			Steps:    []jobs.Step{jobs.CancellableStep("connect", s.stepConnect), jobs.CancellableStep("sync", s.stepSync)},
			OnFailed: s.syncJobFailed, OnCancelled: s.syncJobCancelled},
		{Name: JobPreview, Queue: jobs.Routers, MaxAttempts: 1, Merge: func(q, _ json.RawMessage) (json.RawMessage, error) { return q, nil },
			Steps: []jobs.Step{{Name: "read", Run: s.stepPreview}}, OnFailed: s.syncJobFailed, OnCancelled: s.syncJobCancelled},
		{Name: JobTest, Queue: jobs.Routers, MaxAttempts: 1,
			Steps: []jobs.Step{{Name: "test", Run: s.stepTest}}, OnFailed: s.testFailed, OnCancelled: s.testCancelled},
	}
}

func (s *Service) Schedules() []jobs.Schedule {
	drift := jobs.Periodic(JobDriftRound, DriftEvery, 10*time.Minute, "round")
	drift.Setting = conf.DriftEvery
	return []jobs.Schedule{drift, jobs.Periodic(JobProbeRound, ProbeEvery, 0, "round")}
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
	for _, w := range b.Why {
		if !slices.Contains(a.Why, w) && len(a.Why) < maxWhy {
			a.Why = append(a.Why, w)
		}
	}
	for _, t := range b.Remove {
		if !slices.Contains(a.Remove, t) {
			a.Remove = append(a.Remove, t)
		}
	}
	return json.Marshal(a)
}

func markChange(routers []int64, actor, why string) change.Change {
	return change.Change{Routers: routers, Actor: actor, Why: why}
}

func (s *Service) enqueueSync(ctx context.Context, tx *sqlx.Tx, id int64, p syncPayload, delay time.Duration, actor string) (jobs.Enqueued, error) {
	p.RouterID = id
	if actor == "" {
		actor = events.ActorSystem
	}
	return s.d.Jobs.Enqueue(ctx, tx, jobs.Request{
		Type: JobSync, Payload: p, ResourceKey: resourceKey(id), CoalescingKey: resourceKey(id), Delay: delay, Subject: Subject(id), CreatedBy: actor,
	})
}

func (s *Service) Marker() change.Marker { return marker{s} }

type marker struct{ s *Service }

func (m marker) Mark(ctx context.Context, tx *sqlx.Tx, c change.Change) error {
	var conds []string
	var args []any
	if len(c.Lists) > 0 {
		conds, args = append(conds, `list_id IN (?)`), append(args, c.Lists)
	}
	if len(c.Services) > 0 {
		conds, args = append(conds, `list_id IN (SELECT list_id FROM routing_list_services WHERE service_id IN (?))`), append(args, c.Services)
	}
	if len(c.Routers) > 0 {
		conds, args = append(conds, `id IN (?)`), append(args, c.Routers)
	}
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
	p := syncPayload{Trigger: TriggerChange}
	if c.Why != "" {
		p.Why = []string{c.Why}
	}
	for _, id := range ids {
		if _, err := m.s.enqueueSync(ctx, tx, id, p, delay, c.Actor); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) SyncNow(ctx context.Context, id int64, scope access.Scope, actor string) (int64, error) {
	if _, err := s.toChange(ctx, id, scope); err != nil {
		return 0, err
	}
	return s.syncAtOnce(ctx, id, syncPayload{Trigger: TriggerManual, Manual: true}, actor)
}

func (s *Service) syncAtOnce(ctx context.Context, id int64, p syncPayload, actor string) (int64, error) {
	var e jobs.Enqueued
	if err := s.writeRouter(ctx, id, access.All, func(tx *sqlx.Tx, r routerRow) error {
		if r.State != StateActive {
			return ErrNotActive
		}
		var err error
		e, err = s.enqueueSync(ctx, tx, id, p, 0, actor)
		return err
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

func (s *Service) Preview(ctx context.Context, id int64, scope access.Scope, actor string) (int64, error) {
	var syncID int64
	err := s.writeRouter(ctx, id, scope, func(tx *sqlx.Tx, rt routerRow) error {
		if rt.State != StateActive {
			return ErrNotActive
		}
		var err error
		if syncID, err = db.Insert(ctx, tx, `INSERT INTO routing_syncs (router_id, kind, "trigger", state, started_at) VALUES (?, 'preview', '', 'running', ?)`, id, s.now()); err != nil {
			return err
		}
		e, err := s.d.Jobs.Enqueue(ctx, tx, jobs.Request{
			Type: JobPreview, Payload: previewPayload{RouterID: id, SyncID: syncID}, ResourceKey: resourceKey(id),
			CoalescingKey: fmt.Sprintf("preview:%d", id), Subject: Subject(id), CreatedBy: actor,
		})
		if err != nil {
			return err
		}
		if !e.Merged {
			return store.SetCol(ctx, tx, "routing_syncs", "job_id", e.ID, syncID)
		}
		if err := store.DeleteByID(ctx, tx, "routing_syncs", syncID); err != nil {
			return err
		}
		syncID, err = db.Get[int64](ctx, tx, `SELECT id FROM routing_syncs WHERE router_id = ? AND kind = 'preview' AND state = 'running' AND id <> ? ORDER BY id DESC LIMIT 1`, id, syncID)
		return err
	})
	if err == nil {
		s.d.Jobs.Kick()
	}
	return syncID, err
}

func (s *Service) loadJobRouter(ctx context.Context, r *jobs.Run, id int64, wantState string) (routerRow, bool, error) {
	rt, err := getRouterRow(ctx, s.d.DB.R, id, access.All)
	if errors.Is(err, ErrNotFound) {
		r.Log().Info("Router %d no longer exists.", id)
		return rt, false, nil
	}
	if err != nil {
		return rt, false, err
	}
	if wantState != "" && rt.State != wantState {
		r.Log().Info("%s is %s: skipped.", rt.Name, rt.State)
		return rt, false, nil
	}
	return rt, true, nil
}

func (s *Service) loadSync(ctx context.Context, r *jobs.Run) (syncPayload, routerRow, bool, error) {
	p, err := decodePayload[syncPayload](r)
	if err != nil {
		return p, routerRow{}, false, err
	}
	want := StateActive
	if r.Info().Type == JobRemove {
		want = StateRemoving
	}
	rt, ok, err := s.loadJobRouter(ctx, r, p.RouterID, want)
	return p, rt, ok, err
}

func kindOf(r *jobs.Run) string {
	if r.Info().Type == JobRemove {
		return "removal"
	}
	return "sync"
}

func runCheck(ctx context.Context, cl *sshx.Client, names routeros.Names) (routeros.Check, bool, error) {
	res, err := cl.Run(ctx, routeros.CmdCheck(names), sshx.RunOptions{Timeout: time.Minute})
	if err != nil {
		return routeros.Check{}, false, err
	}
	if res.ExitCode != 0 {
		return routeros.Check{}, false, fmt.Errorf("the check exited with %d", res.ExitCode)
	}
	chk, err := routeros.ParseCheck(res.Stdout)
	return chk, true, err
}

func (s *Service) stepConnect(ctx context.Context, r *jobs.Run) error {
	p, rt, ok, err := s.loadSync(ctx, r)
	if err != nil || !ok {
		return err
	}
	syncID, err := s.syncRow(ctx, r, rt, p, kindOf(r))
	if err != nil {
		return err
	}
	cl, err := s.connect(ctx, r, rt)
	if err != nil {
		return s.fail(ctx, r, rt, syncID, p, err)
	}
	defer func() { _ = cl.Close() }()
	chk, _, err := runCheck(ctx, cl, connOf(rt).Names)
	if err != nil {
		return s.fail(ctx, r, rt, syncID, p, &failure{step: StepConnect, hop: "router", text: "The router's check failed: " + err.Error() + "." + Untouched, err: err})
	}
	r.Log().Info("Connected to %s: RouterOS %s on %s.", rt.Name, chk.Version, chk.Board)
	return s.d.DB.Write(ctx, func(tx *sqlx.Tx) error {
		now := s.now()
		if err := db.Exec(ctx, tx, `UPDATE routing_routers SET version = ?, board = ?, last_seen_at = ? WHERE id = ?`, chk.Version, chk.Board, now, rt.ID); err != nil || !rt.ConnectedAt.IsZero() {
			return err
		}
		return s.connected(ctx, tx, rt.ID, chk.Version, chk.Board, now, r.Info().Actor(), false)
	})
}

func saveSyncPlan(ctx context.Context, tx *sqlx.Tx, id int64, plan []TagPlan, at db.Time, count bool) error {
	var a, u, rm, un, rec int
	if count {
		a, u, rm, un, rec = Count(plan)
	}
	return db.Exec(ctx, tx, `UPDATE routing_syncs SET plan = ?, read_at = ?, added = ?, updated = ?, removed = ?, unchanged = ?, recorded = ? WHERE id = ?`,
		store.JSON(plan, "[]"), at, a, u, rm, un, rec, id)
}

func (s *Service) stepSync(ctx context.Context, r *jobs.Run) error {
	p, rt, ok, err := s.loadSync(ctx, r)
	if err != nil || !ok {
		return err
	}
	log, kind := r.Log(), kindOf(r)
	syncID, err := s.syncRow(ctx, r, rt, p, kind)
	if err != nil {
		return err
	}
	cl, err := s.connect(ctx, r, rt)
	if err != nil {
		return s.fail(ctx, r, rt, syncID, p, err)
	}
	defer func() { _ = cl.Close() }()
	job, names := strconv.FormatInt(r.Info().ID, 10), connOf(rt).Names
	endLeftovers(ctx, cl, rt, log)
	if _, err := cl.Run(ctx, routeros.CmdRemoveSyncFiles(), sshx.RunOptions{Timeout: time.Minute}); err != nil {
		return s.fail(ctx, r, rt, syncID, p, &failure{step: StepRead, text: "Removing leftover files failed: " + err.Error() + "." + Untouched, err: err})
	}
	st, err := s.read(ctx, cl, names)
	if err != nil {
		return s.fail(ctx, r, rt, syncID, p, &failure{step: StepRead, text: "Reading the router failed: " + err.Error() + "." + Untouched, err: err})
	}
	plan, view, err := s.plan(ctx, rt, st, Extra{Remove: p.Remove, RemoveAll: kind == "removal"})
	if err != nil {
		return err
	}
	logSkips(log, view)
	added, updated, removed, unchanged, recorded := Count(plan)
	log.Info("Plan: %d new, %d updated, %d removed, %d unchanged, %d recorded.", added, updated, removed, unchanged, recorded)
	if err := s.d.DB.Write(ctx, func(tx *sqlx.Tx) error {
		now, at := s.now(), db.At(st.ReadAt)
		if err := saveSyncPlan(ctx, tx, syncID, plan, at, true); err != nil {
			return err
		}
		if err := db.Exec(ctx, tx, `UPDATE routing_routers SET untagged = ?, infra_pins = ?, read_at = ? WHERE id = ?`, st.Untagged, len(st.Pins), at, rt.ID); err != nil {
			return err
		}
		if kind == "sync" {
			if err := s.recordUnmanaged(ctx, tx, rt, st, unmanagedIn(plan), r.Info().Actor()); err != nil {
				return err
			}
		}
		for _, tp := range plan {
			switch tp.Action {
			case Record:
				if err := setApplied(ctx, tx, rt.ID, tp.Tag, tp.Entries, now); err != nil {
					return err
				}
			case Forget:
				if err := db.Exec(ctx, tx, `DELETE FROM routing_router_tags WHERE router_id = ? AND tag = ?`, rt.ID, tp.Tag); err != nil {
					return err
				}
			}
		}
		return nil
	}); err != nil {
		return err
	}
	files := routeros.Files(names, job, fmt.Sprintf("proxier sync · router %s · job #%s", rt.Name, job), Blocks(plan))
	if err := s.push(ctx, r, cl, rt, plan, files, st.DNSTook); err != nil {
		return s.fail(ctx, r, rt, syncID, p, err)
	}
	if len(files) > 0 {
		if err := s.verify(ctx, cl, names, plan); err != nil {
			return s.fail(ctx, r, rt, syncID, p, err)
		}
	}
	return s.d.DB.Write(ctx, func(tx *sqlx.Tx) error {
		now := s.now()
		cur, err := getRouterRow(ctx, tx, rt.ID, access.All)
		if err != nil {
			return err
		}
		if err := db.Exec(ctx, tx, `UPDATE routing_syncs SET state = 'done', script = '', finished_at = ? WHERE id = ?`, now, syncID); err != nil {
			return err
		}
		for _, tp := range plan {
			if tp.Action == Remove && tp.Why == WhyAsked {
				if err := db.Exec(ctx, tx, `DELETE FROM routing_router_unmanaged WHERE router_id = ? AND tag = ?`, rt.ID, tp.Tag); err != nil {
					return err
				}
			}
		}
		if kind == "removal" {
			return nil
		}
		if err := db.Exec(ctx, tx, `UPDATE routing_routers SET failures = 0, failure_notified = 0, last_sync_at = ?, last_sync_result = 'synced', last_sync_error = '', drift = '' WHERE id = ?`, now, rt.ID); err != nil {
			return err
		}
		actor := r.Info().Actor()
		if added+updated+removed+recorded > 0 {
			if err := s.record(ctx, tx, "routing.router_synced", rt.ID, actor, map[string]any{
				"added": added, "updated": updated, "removed": removed, "recorded": recorded, "trigger": p.Trigger,
			}); err != nil {
				return err
			}
		}
		if cur.Failures > 0 {
			return s.record(ctx, tx, "routing.router_recovered", rt.ID, actor, map[string]any{"failures": cur.Failures, "notified": cur.FailureNotified})
		}
		return nil
	})
}

func (s *Service) readRouter(ctx context.Context, r *jobs.Run, rt routerRow, syncID int64) (State, error) {
	cl, err := s.connect(ctx, r, rt)
	if err != nil {
		return State{}, s.readFailed(ctx, rt, syncID, StepConnect, err)
	}
	defer func() { _ = cl.Close() }()
	st, err := s.read(ctx, cl, connOf(rt).Names)
	if err != nil {
		return State{}, s.readFailed(ctx, rt, syncID, StepRead, err)
	}
	return st, nil
}

func (s *Service) stepPreview(ctx context.Context, r *jobs.Run) error {
	p, err := decodePayload[previewPayload](r)
	if err != nil {
		return err
	}
	rt, ok, err := s.loadJobRouter(ctx, r, p.RouterID, "")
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
	plan, view, err := s.plan(ctx, rt, st, Extra{})
	if err != nil {
		return err
	}
	logSkips(r.Log(), view)
	var b strings.Builder
	for i, f := range routeros.Files(connOf(rt).Names, "preview", fmt.Sprintf("proxier sync · router %s · preview", rt.Name), Blocks(plan)) {
		if i > 0 {
			b.WriteByte('\n')
		}
		b.Write(f.Body)
	}
	script := b.String()
	if len(script) > MaxScript {
		script = script[:MaxScript] + CutHere
	}
	return s.d.DB.Write(ctx, func(tx *sqlx.Tx) error {
		if err := s.recordUnmanaged(ctx, tx, rt, st, unmanagedIn(plan), r.Info().Actor()); err != nil {
			return err
		}
		if err := saveSyncPlan(ctx, tx, p.SyncID, plan, db.At(st.ReadAt), true); err != nil {
			return err
		}
		return db.Exec(ctx, tx, `UPDATE routing_syncs SET state = 'done', script = ?, finished_at = ? WHERE id = ?`, script, s.now(), p.SyncID)
	})
}

func unmanagedIn(plan []TagPlan) []string {
	var out []string
	for _, p := range plan {
		if p.Action == Unmanaged || p.Why == WhyAsked {
			out = append(out, p.Tag)
		}
	}
	return out
}

func (s *Service) syncRow(ctx context.Context, r *jobs.Run, rt routerRow, p syncPayload, kind string) (int64, error) {
	if id, ok, err := db.GetOpt[int64](ctx, s.d.DB.R, `SELECT id FROM routing_syncs WHERE job_id = ? AND kind = ? AND state = 'running' ORDER BY id DESC LIMIT 1`, r.Info().ID, kind); err != nil || ok {
		return id, err
	}
	var id int64
	return id, s.d.DB.Write(ctx, func(tx *sqlx.Tx) error {
		var err error
		id, err = db.Insert(ctx, tx, `INSERT INTO routing_syncs (router_id, job_id, kind, "trigger", state, started_at) VALUES (?, ?, ?, ?, 'running', ?)`,
			rt.ID, db.Nullable(r.Info().ID), kind, p.Trigger, s.now())
		return err
	})
}

func (s *Service) connect(ctx context.Context, r *jobs.Run, rt routerRow) (*sshx.Client, error) {
	return s.d.SSH.Connect(ctx, connOf(rt).Target(rt.ID), r.Log())
}

func (s *Service) read(ctx context.Context, cl *sshx.Client, n routeros.Names) (State, error) {
	run := func(cmd string) ([]byte, error) {
		res, err := cl.Run(ctx, cmd, sshx.RunOptions{Timeout: readTimeout})
		if err != nil {
			return nil, err
		}
		if res.ExitCode != 0 {
			return nil, fmt.Errorf("exit code %d: %s", res.ExitCode, strings.TrimSpace(string(res.Stderr)))
		}
		return res.Stdout, nil
	}
	at, start := s.d.Now(), time.Now()
	out, err := run(routeros.CmdReadDNS(n))
	if err != nil {
		return State{}, err
	}
	took := time.Since(start)
	dns, err := routeros.ParseDNS(out)
	if err != nil {
		return State{}, err
	}
	if out, err = run(routeros.CmdReadList(n)); err != nil {
		return State{}, err
	}
	list, err := routeros.ParseList(out)
	if err != nil {
		return State{}, err
	}
	st := Interpret(dns, list, n, at)
	st.DNSTook = took
	return st, nil
}

func (s *Service) plan(ctx context.Context, rt routerRow, st State, x Extra) ([]TagPlan, lists.View, error) {
	exclude := make(map[string]string, len(st.Pins))
	for name, comment := range st.Pins {
		exclude[name] = fmt.Sprintf("it is an infra pin (%s) on %s", comment, rt.Name)
	}
	view, err := s.d.Lists.View(ctx, rt.ListID, exclude)
	if err != nil {
		return nil, view, err
	}
	applied, err := s.Applied(ctx, rt.ID)
	if err != nil {
		return nil, view, err
	}
	return MakePlan(Desired(view), st, applied, x), view, nil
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

func setApplied(ctx context.Context, tx *sqlx.Tx, id int64, tag string, e []routeros.Entry, at db.Time) error {
	suffix, exact := routeros.Counts(e)
	return db.Exec(ctx, tx, `INSERT INTO routing_router_tags (router_id, tag, hash, suffix, exact, applied_at) VALUES (?, ?, ?, ?, ?, ?) ON CONFLICT (router_id, tag) DO UPDATE SET hash = excluded.hash, suffix = excluded.suffix, exact = excluded.exact, applied_at = excluded.applied_at`,
		id, tag, routeros.EntriesHash(e), suffix, exact, at)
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
		pr := ProblemOf(connOf(rt), err)
		f = &failure{step: StepConnect, hop: pr.Hop, text: pr.Text + Untouched, err: err}
	}
	info := r.Info()
	final := jobs.IsPermanent(err) || info.Attempt >= info.MaxAttempts
	r.Log().Error("%s failed: %s", f.step, f.text)
	werr := s.d.DB.Write(ctx, func(tx *sqlx.Tx) error {
		now := s.now()
		cur, err := getRouterRow(ctx, tx, rt.ID, access.All)
		if err != nil {
			return err
		}
		if err := db.Exec(ctx, tx, `UPDATE routing_routers SET failures = failures + 1, last_sync_result = 'failed', last_sync_error = ?, last_sync_at = ?, failure_notified = max(failure_notified, ?) WHERE id = ?`, f.text, now, final, rt.ID); err != nil {
			return err
		}
		if err := db.Exec(ctx, tx, `UPDATE routing_syncs SET state = 'failed', step = ?, hop = ?, error = ?, finished_at = ? WHERE id = ? AND state = 'running'`, f.step, f.hop, f.text, now, syncID); err != nil {
			return err
		}
		return s.record(ctx, tx, "routing.router_sync_failed", rt.ID, info.Actor(), map[string]any{
			"step": f.step, "error": f.text, "consecutive": cur.Failures + 1, "manual": p.Manual, "attempt": info.Attempt, "final": final,
		})
	})
	if werr != nil {
		return errors.Join(werr, err)
	}
	if jobs.IsPermanent(err) {
		return jobs.Permanent(f)
	}
	return f
}

func (s *Service) readFailed(ctx context.Context, rt routerRow, syncID int64, step string, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	pr := ProblemOf(connOf(rt), err)
	f := &failure{step: step, hop: pr.Hop, text: pr.Text + Untouched, err: err}
	if step != StepConnect {
		f.hop, f.text = "", "Reading the router failed: "+err.Error()+"."+Untouched
	}
	werr := store.WriteExec(ctx, s.d.DB, `UPDATE routing_syncs SET state = 'failed', step = ?, hop = ?, error = ?, finished_at = ? WHERE id = ? AND state = 'running'`, f.step, f.hop, f.text, s.now(), syncID)
	return errors.Join(werr, jobs.Permanent(f))
}

func (s *Service) endJobSyncs(ctx context.Context, tx *sqlx.Tx, jobID int64, state, text string) error {
	return db.Exec(ctx, tx, `UPDATE routing_syncs SET state = ?, error = CASE WHEN ? <> '' THEN ? ELSE error END, finished_at = ? WHERE job_id = ? AND state = 'running'`, state, text, text, s.now(), jobID)
}
func (s *Service) syncJobFailed(ctx context.Context, tx *sqlx.Tx, j jobs.Info, err error) error {
	return s.endJobSyncs(ctx, tx, j.ID, "failed", err.Error())
}
func (s *Service) syncJobCancelled(ctx context.Context, tx *sqlx.Tx, j jobs.Info, _ string) error {
	return s.endJobSyncs(ctx, tx, j.ID, "cancelled", "")
}

// ---- Push & verify ----------------------------------------------------------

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
			switch {
			case errors.Is(err, sshx.ErrTimeout):
				return &failure{step: StepPush, text: fmt.Sprintf("Uploading %s did not end within %s.", f.Name, timeout), err: err}
			case cl.Closed():
				return &failure{step: StepPush, text: fmt.Sprintf("Uploading %s failed: the connection to the router was lost (%v).", f.Name, err), err: err}
			}
			return &failure{step: StepPush, text: fmt.Sprintf("Uploading %s failed (%v): does Proxier's group have the ftp policy?", f.Name, err), err: err}
		}
		bound := s.ImportTimeout(f.Domains) + 2*dnsTook.Round(100*time.Millisecond)
		res, err := cl.Run(ctx, routeros.CmdImport(f.Name), sshx.RunOptions{Timeout: bound, Log: log})
		if err == nil {
			err = routeros.ScanImport(res.ExitCode, append(append([]byte{}, res.Stdout...), res.Stderr...))
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil && cl.Closed() {
			log.Warn("The import of %s ended without an answer from the router; connecting again.", f.Name)
			again, cerr := s.connect(ctx, r, rt)
			if cerr != nil {
				log.Warn("Connecting again: %v", cerr)
				return importFailure(f, bound, err)
			}
			defer func() { _ = again.Close() }()
			cl = again
		}
		if err != nil {
			endLeftovers(ctx, cl, rt, log)
		}
		if _, rerr := cl.Run(ctx, routeros.CmdRemoveFile(f.Name), sshx.RunOptions{Timeout: time.Minute}); rerr != nil {
			log.Warn("Removing %s: %v", f.Name, rerr)
		}
		if err != nil {
			if st, rerr := s.read(ctx, cl, connOf(rt).Names); rerr != nil {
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
	return s.d.DB.Write(ctx, func(tx *sqlx.Tx) error {
		now := s.now()
		for _, p := range parts {
			switch {
			case p.Remove:
				if st != nil {
					if !st.Tags[p.Tag].empty() {
						continue
					}
					log.Info("%s: removed before the failure.", p.Tag)
				}
				if err := db.Exec(ctx, tx, `DELETE FROM routing_router_tags WHERE router_id = ? AND tag = ?`, routerID, p.Tag); err != nil {
					return err
				}
			case p.Last():
				if st != nil {
					if !Matches(st.Tags[p.Tag], want[p.Tag], st.Names) {
						continue
					}
					log.Info("%s: installed before the failure.", p.Tag)
				}
				if err := setApplied(ctx, tx, routerID, p.Tag, want[p.Tag], now); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

func endLeftovers(ctx context.Context, cl *sshx.Client, rt routerRow, log *jobs.Logger) {
	res, err := cl.Run(ctx, routeros.CmdEndJobs(connOf(rt).User), sshx.RunOptions{Timeout: time.Minute})
	if err == nil {
		err = routeros.ScanImport(res.ExitCode, append(append([]byte{}, res.Stdout...), res.Stderr...))
	}
	if err != nil && ctx.Err() == nil {
		log.Warn("Ending leftover commands failed: %s.", strings.TrimPrefix(err.Error(), "import: "))
	}
}

func importFailure(f routeros.File, bound time.Duration, err error) *failure {
	text := strings.TrimPrefix(err.Error(), "import: ")
	if errors.Is(err, sshx.ErrTimeout) {
		text = fmt.Sprintf("the import did not end within %s", bound)
	}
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
		switch p.Action {
		case Update:
			if Matches(t, p.Entries, st.Names) {
				continue
			}
			have := t.Entries()
			if have == len(p.Entries) && t != nil {
				have = len(t.List)
			}
			if have != len(p.Entries) {
				bad = append(bad, fmt.Sprintf("%s: %d names on the router, %d expected", p.Tag, have, len(p.Entries)))
			} else {
				bad = append(bad, fmt.Sprintf("%s: the entries on the router differ from what was pushed", p.Tag))
			}
		case Remove:
			if !t.empty() {
				bad = append(bad, fmt.Sprintf("%s: %d names still on the router, 0 expected", p.Tag, t.Entries()))
			}
		}
	}
	if len(bad) > 0 {
		text := strings.Join(bad, "; ") + "."
		return &failure{step: StepVerify, text: text, err: fmt.Errorf("verify: %s", text)}
	}
	return nil
}
