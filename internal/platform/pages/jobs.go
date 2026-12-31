package pages

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/a-h/templ"
	"github.com/labstack/echo/v5"
	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/i18n"
	"github.com/tikhonp/proxier/internal/platform/jobs"
	"github.com/tikhonp/proxier/internal/platform/ui"
	"github.com/tikhonp/proxier/internal/platform/web"
)

const (
	jobsPageSize = 50
	logPageSize  = 500
)

func jobHref(id int64) string { return "/jobs/" + i64(id) }
func stateKind(st jobs.State) string {
	return pick(st == jobs.Interrupted, "look", ui.JobStepKind(string(st)))
}
func isTerminal(st jobs.State) bool {
	return st == jobs.Succeeded || st == jobs.Failed || st == jobs.Cancelled
}
func jobArea(typ string) access.Area {
	mod, _, _ := strings.Cut(typ, ".")
	return access.AreaOfModule(mod)
}
func firstLine(s string) string { l, _, _ := strings.Cut(s, "\n"); return i18n.Truncate(l, 140, "…") }

func byLabel(ctx context.Context, by string) string {
	if _, ok := events.ActorMember(by); ok {
		return web.ActorName(ctx, by)
	}
	kind, rest, _ := strings.Cut(by, ":")
	lbl := tr(ctx, "jobs.by."+kind, kind)
	return pick(rest != "" && kind != "event", lbl+" · "+rest, lbl)
}

func (h *handler) jobsCell(c *echo.Context) error {
	return web.Render(c, http.StatusOK, h.jobsCellView(c))
}

func (h *handler) jobsCellView(c *echo.Context) templ.Component {
	ctx := c.Request().Context()
	var seen db.Time
	if m := web.FromContext(ctx).Member; m != nil {
		seen, _ = h.Jobs.SeenAt(ctx, m.ID)
	}
	own, err := h.own(ctx)
	if err != nil {
		h.Log.Error("pages: jobs cell", "error", err)
		return ui.JobsCell(ui.JobsCellView{})
	}
	running, failed, err := h.Jobs.HeaderCounts(ctx, seen, own)
	if err != nil {
		h.Log.Error("pages: jobs cell", "error", err)
	}
	return ui.JobsCell(ui.JobsCellView{Running: running, Failed: failed})
}

type (
	jobRowView struct {
		ID                                                       int64
		Href, Type, By, Kind, State, Detail, Started, Took, Hint string
		Subject                                                  ui.SubjectRef
	}
	jobsView struct {
		Rows               []jobRowView
		Chips              []ui.Chip
		Form               *ui.FilterForm
		Clear, Info, Older string
	}
	kv      struct{ Key, Value string }
	jobView struct {
		ID, RetryOf, LastID                  int64
		Title, Type, Kind, State, Note, Meta string
		StepsHdr, Earlier, Error, LogInfo    string
		Live, CanStop, CanRetry, Retried     bool
		Subject                              ui.SubjectRef
		Steps                                []ui.JobStep
		Attempt                              []string
		Payload                              []kv
		Lines                                []ui.LogLine
	}
)

var validJobStates = []string{"queued", "running", "failed", "succeeded", "cancelled", "interrupted"}

func (h *handler) jobsPage(c *echo.Context) error {
	ctx, loc := c.Request().Context(), i18n.From(c.Request().Context())
	state, typ, subj := c.QueryParam("state"), c.QueryParam("type"), c.QueryParam("subject")
	hideChecks, before := c.QueryParam("hide_checks") == "1", web.QueryID(c, "before")
	state = pick(slices.Contains(validJobStates, state), state, "")
	fq := web.NewQuery("state", state, "type", typ, "subject", subj, "hide_checks", pick(hideChecks, "1", ""))
	own, err := h.own(ctx)
	if err != nil {
		return err
	}
	filter := jobs.Filter{Type: typ, HideChecks: hideChecks, Before: before, Limit: jobsPageSize + 1, Subject: parseSubject(subj), Own: own}
	if state != "" {
		filter.States = []jobs.State{jobs.State(state)}
	}
	list, err := h.Jobs.List(ctx, filter)
	if err != nil {
		return err
	}
	var v jobsView
	if len(list) > jobsPageSize {
		list, v.Older = list[:jobsPageSize], fq.With("before", i64(list[jobsPageSize-1].ID)).Href("/jobs")
	}
	me := web.FromContext(ctx).Member.ID
	seen, _ := h.Jobs.SeenAt(ctx, me)
	running, failedSince, _ := h.Jobs.HeaderCounts(ctx, seen, own)
	if before == 0 {
		if err := h.Jobs.MarkSeen(ctx, me); err != nil {
			h.Log.Error("pages: mark jobs seen", "error", err)
		}
	}
	named := resolveFor(h, ctx, list, func(j jobs.Job) events.Subject { return j.Subject })
	for _, j := range list {
		started, took := "—", "—"
		if !j.StartedAt.IsZero() {
			started = pick(time.Since(j.StartedAt.Time) > 20*time.Hour, loc.Day(j.StartedAt.Time), loc.Clock(j.StartedAt.Time)[:5])
			if !j.FinishedAt.IsZero() {
				took = loc.Duration(j.FinishedAt.Sub(j.StartedAt.Time))
			}
		}
		v.Rows = append(v.Rows, jobRowView{
			ID: j.ID, Href: jobHref(j.ID), Type: tr(ctx, "job."+j.Type, j.Type), By: byLabel(ctx, j.CreatedBy),
			Subject: named[j.Subject], Kind: stateKind(j.State), State: loc.T("jobs.state." + string(j.State)),
			Detail: h.jobDetail(ctx, j), Started: started, Took: took, Hint: loc.T("jobs.hint", i18n.Args{"id": j.ID}),
		})
	}
	v.Chips = []ui.Chip{
		{Label: loc.T("jobs.filter.any"), Href: fq.With("state", "").Href("/jobs"), On: state == ""},
		{Label: loc.T("jobs.filter.running", i18n.Args{"n": int64(running)}), Href: fq.With("state", "running").Href("/jobs"), On: state == "running"},
		{Label: loc.T("jobs.filter.failed", i18n.Args{"n": int64(failedSince)}), Href: fq.With("state", "failed").Href("/jobs"), On: state == "failed"},
		{Label: loc.T("jobs.filter.hide_checks"), Href: fq.Toggle("hide_checks", "1").Href("/jobs"), On: hideChecks},
	}
	types, counts, typeOpts := h.Jobs.Types(), map[string]int{}, []ui.FilterOption{{Label: loc.T("jobs.filter.type_any")}}
	for _, t := range types {
		counts[tr(ctx, "job."+t, t)]++
	}
	for _, t := range types {
		lbl := tr(ctx, "job."+t, t)
		if mod, _, ok := strings.Cut(t, "."); ok && counts[lbl] > 1 {
			lbl = tr(ctx, "nav.group."+mod, mod) + " · " + lbl
		}
		typeOpts = append(typeOpts, ui.FilterOption{Value: t, Label: lbl})
	}
	v.Form = &ui.FilterForm{Action: "/jobs", Hidden: queryHidden(fq, "type"), Apply: loc.T("jobs.filter.apply"),
		Selects: []ui.FilterSelect{{Name: "type", Label: loc.T("jobs.filter.type"), Value: typ, Options: typeOpts}}}
	v.Clear, v.Info = pick(len(fq) > 0, "/jobs", ""), loc.N("jobs.shown", int64(len(v.Rows)))
	return web.Render(c, http.StatusOK, jobsPage(h.shell(c, loc.T("nav.jobs"), "/jobs"), v))
}

func (h *handler) jobDetail(ctx context.Context, j jobs.Job) string {
	loc := i18n.From(ctx)
	switch j.State {
	case jobs.Running:
		if steps, err := h.Jobs.Steps(ctx, j.ID); err == nil {
			for i, s := range steps {
				if s.State == "running" {
					return loc.T("jobs.detail.step", i18n.Args{"i": i + 1, "n": len(steps), "name": tr(ctx, "job."+j.Type+".step."+s.Name, s.Name)})
				}
			}
		}
	case jobs.Failed:
		return pick(j.ErrorStep != "", loc.T("jobs.detail.failed_at", i18n.Args{"step": tr(ctx, "job."+j.Type+".step."+j.ErrorStep, j.ErrorStep), "error": firstLine(j.Error)}), firstLine(j.Error))
	case jobs.Queued:
		if j.Attempt > 0 {
			return loc.T("jobs.detail.retry_at", i18n.Args{"time": loc.Clock(j.RunAfter.Time)[:5], "n": j.Attempt, "max": j.MaxAttempts})
		}
		if j.RunAfter.After(time.Now().Add(5 * time.Second)) {
			return loc.T("jobs.detail.waits", i18n.Args{"time": loc.Clock(j.RunAfter.Time)[:5]})
		}
	case jobs.Cancelled:
		if j.CancelRequestedBy != "" {
			return loc.T("jobs.detail.cancelled_by", i18n.Args{"by": byLabel(ctx, j.CancelRequestedBy)})
		}
	}
	return ""
}

func (h *handler) runDemo(c *echo.Context) error {
	e, err := h.Jobs.EnqueueNow(c.Request().Context(), jobs.Request{Type: "platform.demo", Payload: jobs.DemoPayload{Seconds: 30, Fail: c.FormValue("fail") == "1"}, CreatedBy: web.ActorOf(c)})
	return redirectErr(c, jobHref(e.ID), err)
}

func (v jobView) stream() string {
	return pick(v.Live, jobHref(v.ID)+"/stream?after="+i64(v.LastID), "")
}

func (h *handler) buildJob(ctx context.Context, j jobs.Job) (jobView, error) {
	loc := i18n.From(ctx)
	steps, err := h.Jobs.Steps(ctx, j.ID)
	if err != nil {
		return jobView{}, err
	}
	subj := h.resolveSubjects(ctx, []events.Subject{j.Subject})[j.Subject]
	v := jobView{
		ID: j.ID, Type: j.Type, Kind: stateKind(j.State), State: loc.T("jobs.state." + string(j.State)),
		Subject: subj, RetryOf: j.RetryOf, Error: j.Error, Live: !isTerminal(j.State),
		Title:   tr(ctx, "job."+j.Type, j.Type) + pick(j.Subject.Type != "", " · "+subj.Label, ""),
		LogInfo: loc.N("job.log_info", int64(j.LogLines)), StepsHdr: loc.T("job.steps_attempt", i18n.Args{"n": max(j.Attempt, 1)}),
		CanStop: j.State == jobs.Queued || j.State == jobs.Running || j.State == jobs.Interrupted, CanRetry: j.State == jobs.Failed || j.State == jobs.Cancelled,
		Meta: "#" + i64(j.ID) + " · " + loc.T("job.queue", i18n.Args{"queue": string(j.Queue)}) + " · " + loc.T("job.started_by", i18n.Args{"by": byLabel(ctx, j.CreatedBy)}) +
			pick(j.ResourceKey != "", " · "+loc.T("job.resource", i18n.Args{"key": j.ResourceKey}), ""),
	}
	if j.State == jobs.Queued && j.Attempt > 0 {
		v.Retried, v.Kind, v.Note, v.State = true, "broken", loc.T("job.next_attempt", i18n.Args{"time": loc.Clock(j.RunAfter.Time)[:5]}), loc.T("jobs.state.failed_attempt", i18n.Args{"n": j.Attempt, "max": j.MaxAttempts})
	}
	for _, s := range steps {
		sv := ui.JobStep{Name: tr(ctx, "job."+j.Type+".step."+s.Name, s.Name), Kind: ui.JobStepKind(s.State), State: s.State, Error: s.Error}
		if s.CarriedFrom != 0 {
			sv.Time = loc.T("job.carried", i18n.Args{"id": s.CarriedFrom})
		} else if !s.StartedAt.IsZero() && !s.FinishedAt.IsZero() {
			sv.Time = loc.Duration(s.FinishedAt.Sub(s.StartedAt.Time))
		}
		v.Steps = append(v.Steps, sv)
	}
	if j.Attempt > 0 || j.State == jobs.Failed {
		v.Attempt = append(v.Attempt, loc.T("job.attempt_line", i18n.Args{"n": max(j.Attempt, 1), "max": j.MaxAttempts})+pick(j.Error != "", " · "+firstLine(j.Error), ""))
	}
	if t, ok := h.Jobs.TypeInfo(j.Type); ok && len(t.Backoff) > 0 && j.MaxAttempts > 1 {
		parts := make([]string, len(t.Backoff))
		for i, d := range t.Backoff {
			parts[i] = loc.Duration(d)
		}
		v.Attempt = append(v.Attempt, loc.T("job.backoff", i18n.Args{"list": strings.Join(parts, ", ")}))
	}
	if j.State == jobs.Queued && !j.RunAfter.IsZero() && j.Attempt == 0 && j.RunAfter.After(time.Now().Add(5*time.Second)) {
		v.Attempt = append(v.Attempt, loc.T("jobs.detail.waits", i18n.Args{"time": loc.Clock(j.RunAfter.Time)[:5]}))
	}
	var pm map[string]json.RawMessage
	_ = json.Unmarshal(j.Payload, &pm)
	for _, k := range slices.Sorted(maps.Keys(pm)) {
		var s string
		if json.Unmarshal(pm[k], &s) != nil {
			s = string(pm[k])
		}
		v.Payload = append(v.Payload, kv{k, i18n.Truncate(s, 160, "…")})
	}
	if j.State == jobs.Running && j.CancelRequestedBy != "" {
		v.Note, v.CanStop = loc.T("job.cancelling", i18n.Args{"by": byLabel(ctx, j.CancelRequestedBy)}), false
	}
	if a := jobArea(j.Type); !web.Can(ctx, a, a.ManageLevel()) {
		v.CanStop, v.CanRetry, v.Retried = false, false, false
	} else if v.CanRetry && j.Queue == jobs.Notify {
		v.CanRetry, err = h.Notify.CanRetry(ctx, j.Info)
		if err != nil {
			return jobView{}, err
		}
	}
	return v, nil
}

func lineViews(ctx context.Context, lines []jobs.LogLine) []ui.LogLine {
	loc, out := i18n.From(ctx), make([]ui.LogLine, len(lines))
	for i, l := range lines {
		out[i] = ui.LogLine{ID: l.ID, Time: loc.Clock(l.Time.Time), Level: l.Level, Text: l.Text}
	}
	return out
}

func (h *handler) loadJob(ctx context.Context, id int64) (jobs.Job, error) {
	j, err := h.Jobs.Job(ctx, id)
	if err != nil {
		return jobs.Job{}, web.NotFound(err, jobs.ErrNotFound)
	}
	if own, err := h.own(ctx); err != nil || !own.Keeps(j.CreatedBy, j.Subject) {
		return jobs.Job{}, pick[error](err != nil, err, echo.ErrNotFound)
	}
	return j, nil
}

func (h *handler) loadMutableJob(ctx context.Context, id int64) (jobs.Job, error) {
	j, err := h.loadJob(ctx, id)
	if err == nil {
		if a := jobArea(j.Type); !web.Can(ctx, a, a.ManageLevel()) {
			return jobs.Job{}, access.Forbidden(a)
		}
	}
	return j, err
}

func (h *handler) jobPage(c *echo.Context, j jobs.Job) error {
	ctx := c.Request().Context()
	v, err := h.buildJob(ctx, j)
	if err != nil {
		return err
	}
	var lines []jobs.LogLine
	if c.QueryParam("all") == "1" {
		lines, err = h.Jobs.LogAfter(ctx, j.ID, 0, 20000)
	} else if lines, err = h.Jobs.LogTail(ctx, j.ID, logPageSize); err == nil && j.LogLines-j.LogDropped > len(lines) {
		v.Earlier = jobHref(j.ID) + "?all=1"
	}
	if err != nil {
		return err
	}
	if v.Lines = lineViews(ctx, lines); len(lines) > 0 {
		v.LastID = lines[len(lines)-1].ID
	}
	return web.Render(c, http.StatusOK, jobPage(h.shell(c, "#"+i64(j.ID), "/jobs"), v))
}

func (h *handler) jobLogText(c *echo.Context, j jobs.Job) error {
	ctx, loc := c.Request().Context(), i18n.From(c.Request().Context())
	var b bytes.Buffer
	for after := int64(0); ; {
		lines, err := h.Jobs.LogAfter(ctx, j.ID, after, 1000)
		if err != nil {
			return err
		}
		for _, l := range lines {
			fmt.Fprintf(&b, "%s %s\n", loc.Clock(l.Time.Time), l.Text)
			after = l.ID
		}
		if len(lines) < 1000 {
			return web.Download(c, fmt.Sprintf("job-%d.log", j.ID), "text/plain; charset=utf-8", b.Bytes())
		}
	}
}

func (h *handler) cancelJob(ctx context.Context, j jobs.Job, actor string) error {
	return web.NotFound(ignore(h.Jobs.Cancel(ctx, j.ID, actor), jobs.ErrNotActive), jobs.ErrNotFound)
}

func (h *handler) jobRetry(c *echo.Context, j jobs.Job) error {
	ctx := c.Request().Context()
	if j.State == jobs.Queued {
		return redirectErr(c, jobHref(j.ID), ignore(h.Jobs.RunNow(ctx, j.ID), jobs.ErrNotActive))
	}
	nid, err := h.Jobs.Retry(ctx, j.ID, web.ActorOf(c))
	return redirectErr(c, jobHref(pick(nid != 0, nid, j.ID)), ignore(err, jobs.ErrNotRetryable))
}

// sseBreaks ends lines in an event stream (bare "\r" too, so log output can't start a field).
var sseBreaks = strings.NewReplacer("\r\n", "\n", "\r", "\n")

func (h *handler) jobStream(c *echo.Context, j jobs.Job) error {
	ctx := c.Request().Context()
	if q := web.FromContext(ctx); q.Session != nil {
		ctx = ui.WithCSRF(ctx, q.Session.CSRF)
	}
	after := web.QueryID(c, "after")
	if last, err := strconv.ParseInt(c.Request().Header.Get("Last-Event-ID"), 10, 64); err == nil && last > after {
		after = last
	}
	w, hd := c.Response(), c.Response().Header()
	hd.Set("Content-Type", "text/event-stream")
	hd.Set("Cache-Control", "no-cache")
	hd.Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	flush := http.NewResponseController(w).Flush
	if flush() != nil {
		return nil
	}
	send := func(id, ev, data string) bool {
		_, err := w.Write([]byte(pick(id != "", "id: "+id+"\n", "") + "event: " + ev + "\ndata: " + strings.ReplaceAll(sseBreaks.Replace(data), "\n", "\ndata: ") + "\n\n"))
		return err == nil
	}
	render := func(comp templ.Component) (string, bool) {
		var b bytes.Buffer
		err := comp.Render(ctx, &b)
		return strings.TrimSpace(b.String()), err == nil
	}
	sendDiff := func(ev, val string, prev *string) bool {
		if val == *prev {
			return true
		}
		*prev = val
		return send("", ev, val)
	}
	watch, stop := h.Jobs.Watch(j.ID)
	defer stop()
	keepAlive := time.NewTicker(15 * time.Second)
	defer keepAlive.Stop()
	var lastState jobs.State
	var lastSteps, lastInfo string
	for {
		var err error
		if j, err = h.Jobs.Job(ctx, j.ID); err != nil {
			// A withdrawn timer has no final row to render.
			if errors.Is(err, jobs.ErrNotFound) {
				send("", "done", "removed")
				_ = flush()
			}
			return nil
		}
		for {
			lines, err := h.Jobs.LogAfter(ctx, j.ID, after, logPageSize)
			if err != nil {
				return nil
			}
			for _, l := range lineViews(ctx, lines) {
				if html, ok := render(ui.JobLogLine(l)); !ok || !send(i64(l.ID), "line", html) {
					return nil
				}
				after = l.ID
			}
			if len(lines) < logPageSize {
				break
			}
		}
		v, err := h.buildJob(ctx, j)
		if err != nil {
			return nil
		}
		if html, ok := render(ui.JobSteps(v.Steps)); ok && !sendDiff("steps", html, &lastSteps) {
			return nil
		}
		if !sendDiff("info", v.LogInfo, &lastInfo) {
			return nil
		}
		if j.State != lastState {
			lastState = j.State
			if html, ok := render(jobHead(v)); ok && !send("", "state", html) {
				return nil
			}
		}
		if isTerminal(j.State) {
			_ = send("", "done", string(j.State))
			_ = flush()
			return nil
		}
		if flush() != nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return nil
		case <-h.Closing:
			return nil
		case <-watch:
		case <-keepAlive.C:
			if _, err := w.Write([]byte(": keep-alive\n\n")); err != nil {
				return nil
			}
			_ = flush()
		}
	}
}

// ---- Activity --------------------------------------------------------------

const (
	activityPageSize = 50
	sentinel         = "\x00"
)

type (
	actRow struct {
		Time, Actor, Pre, Post, Plain string
		Subject                       ui.SubjectRef
	}
	actDay struct {
		Day  string
		Rows []actRow
	}
	activityView struct {
		Days               []actDay
		Chips              []ui.Chip
		Form               *ui.FilterForm
		Clear, Info, Older string
	}
)

var activityRanges = map[string]time.Duration{"24h": 24 * time.Hour, "7d": 7 * 24 * time.Hour, "30d": 30 * 24 * time.Hour}

func (h *handler) activityPage(c *echo.Context) error {
	ctx, loc := c.Request().Context(), i18n.From(c.Request().Context())
	mod, typ, subj, actor, rng := c.QueryParam("module"), c.QueryParam("type"), c.QueryParam("subject"), c.QueryParam("actor"), c.QueryParam("range")
	var since time.Time
	if d, ok := activityRanges[rng]; ok {
		since = time.Now().Add(-d)
	} else {
		rng = ""
	}
	fq := web.NewQuery("module", mod, "type", typ, "subject", subj, "actor", actor, "range", rng)
	own, err := h.own(ctx)
	if err != nil {
		return err
	}
	list, err := events.List(ctx, h.Query, events.Filter{
		Module: mod, Type: typ, Actor: actor, Since: since, Before: web.QueryID(c, "before"),
		Limit: activityPageSize + 1, Subject: parseSubject(subj), Own: own,
	})
	if err != nil {
		return err
	}
	var v activityView
	if len(list) > activityPageSize {
		list, v.Older = list[:activityPageSize], fq.With("before", i64(list[activityPageSize-1].ID)).Href("/activity")
	}
	named := resolveFor(h, ctx, list, func(e events.Event) events.Subject { return e.Subject })
	var cur *actDay
	for _, e := range list {
		if day := loc.Day(e.Time.Time); cur == nil || cur.Day != day {
			v.Days = append(v.Days, actDay{Day: day})
			cur = &v.Days[len(v.Days)-1]
		}
		row, ref := actRow{Time: loc.Clock(e.Time.Time)[:5], Actor: actorLabel(ctx, e.Actor)}, named[e.Subject]
		args := i18n.PlainArgs(e.Payload)
		args["subject"], args["actor"] = sentinel, row.Actor
		key := "event." + e.Type
		if t, ok := h.Events.Lookup(e.Type); ok && t.Variant != nil {
			if v := t.Variant(e.Payload); v != "" && loc.Has(key+"."+v) {
				key += "." + v
			}
		}
		text := pick(loc.Has(key), loc.T(key, args), e.Type)
		switch pre, post, ok := strings.Cut(text, sentinel); {
		case ok && e.Subject.Type != "":
			row.Pre, row.Post, row.Subject = pre, post, ref
		case e.Subject.Type != "" && ref.Label != "" && strings.Contains(text, ref.Label):
			row.Pre, row.Post, _ = strings.Cut(text, ref.Label)
			row.Subject = ref
		case e.Subject.Type != "" && ref.Label != "":
			row.Pre, row.Subject = text+" ", ref
		default:
			row.Plain = strings.ReplaceAll(text, sentinel, ref.Label)
		}
		cur.Rows = append(cur.Rows, row)
	}
	for _, r := range [][2]string{{"all", ""}, {"24h", "24h"}, {"7d", "7d"}, {"30d", "30d"}} {
		v.Chips = append(v.Chips, ui.Chip{Label: loc.T("activity.range." + r[0]), Href: fq.With("range", r[1]).Href("/activity"), On: rng == r[1]})
	}
	modOpts, typeOpts, seen := []ui.FilterOption{{Label: loc.T("activity.module_all")}}, []ui.FilterOption{{Label: loc.T("activity.type_all")}}, map[string]bool{}
	for _, t := range h.Events.Types() {
		if !seen[t.Module] {
			seen[t.Module], modOpts = true, append(modOpts, ui.FilterOption{Value: t.Module, Label: t.Module})
		}
		typeOpts = append(typeOpts, ui.FilterOption{Value: t.Name, Label: t.Name})
	}
	v.Form = &ui.FilterForm{Action: "/activity", Hidden: queryHidden(fq, "module", "type"), Apply: loc.T("jobs.filter.apply"), Selects: []ui.FilterSelect{
		{Name: "module", Label: loc.T("activity.module"), Value: mod, Options: modOpts},
		{Name: "type", Label: loc.T("activity.type"), Value: typ, Options: typeOpts},
	}}
	v.Clear, v.Info = pick(len(fq) > 0, "/activity", ""), loc.N("activity.shown", int64(len(list)))
	return web.Render(c, http.StatusOK, activityPage(h.shell(c, loc.T("nav.activity"), "/activity"), v))
}

func actorLabel(ctx context.Context, actor string) string {
	for _, p := range [][2]string{{"job:", "activity.actor.job"}, {"agent:", "activity.actor.agent"}} {
		if id, ok := strings.CutPrefix(actor, p[0]); ok {
			return i18n.T(ctx, p[1], i18n.Args{"id": id})
		}
	}
	return web.ActorName(ctx, actor)
}
