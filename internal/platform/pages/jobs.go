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

func jobHref(id int64) string { return "/jobs/" + strconv.FormatInt(id, 10) }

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

func (h *handler) jobsCell(c *echo.Context) error {
	return web.Render(c, http.StatusOK, h.jobsCellView(c))
}

func stateKind(st jobs.State) string {
	if st == jobs.Interrupted {
		return "look"
	}
	return ui.JobStepKind(string(st))
}

func tr(ctx context.Context, key, fallback string) string {
	if i18n.From(ctx).Has(key) {
		return i18n.T(ctx, key)
	}
	return fallback
}

func typeLabel(ctx context.Context, typ string) string { return tr(ctx, "job."+typ, typ) }
func stepLabel(ctx context.Context, typ, step string) string {
	return tr(ctx, "job."+typ+".step."+step, step)
}
func stateWord(ctx context.Context, j jobs.Job) string {
	return i18n.T(ctx, "jobs.state."+string(j.State))
}

func byLabel(ctx context.Context, by string) string {
	if _, ok := events.ActorMember(by); ok {
		return web.ActorName(ctx, by)
	}
	kind, rest, _ := strings.Cut(by, ":")
	label := tr(ctx, "jobs.by."+kind, kind)
	if rest != "" && kind != "event" {
		return label + " · " + rest
	}
	return label
}

type jobRowView struct {
	ID                                                 int64
	Href, Type, By, Kind, State, Detail, Started, Took string
	Hint                                               string
	Subject                                            ui.SubjectRef
}

type jobsView struct {
	Rows               []jobRowView
	Chips              []ui.Chip
	Form               *ui.FilterForm
	Clear, Info, Older string
}

func (h *handler) jobsPage(c *echo.Context) error {
	ctx := c.Request().Context()
	state, typ, subj := c.QueryParam("state"), c.QueryParam("type"), c.QueryParam("subject")
	hideChecks, before := c.QueryParam("hide_checks") == "1", web.QueryID(c, "before")
	switch state {
	case "queued", "running", "failed", "succeeded", "cancelled", "interrupted":
	default:
		state = ""
	}
	fq := web.NewQuery("state", state, "type", typ, "subject", subj)
	if hideChecks {
		fq = fq.With("hide_checks", "1")
	}
	filter := jobs.Filter{Type: typ, HideChecks: hideChecks, Before: before, Limit: jobsPageSize + 1}
	if state != "" {
		filter.States = []jobs.State{jobs.State(state)}
	}
	if st, id, ok := strings.Cut(subj, ":"); ok {
		filter.Subject = events.Subject{Type: st, ID: id}
	}
	own, err := h.own(ctx)
	if err != nil {
		return err
	}
	filter.Own = own
	list, err := h.Jobs.List(ctx, filter)
	if err != nil {
		return err
	}
	var v jobsView
	if len(list) > jobsPageSize {
		list = list[:jobsPageSize]
		v.Older = fq.With("before", strconv.FormatInt(list[len(list)-1].ID, 10)).Href("/jobs")
	}

	// Looking at the list is "seeing" the failures; counts are taken first.
	me := web.FromContext(ctx).Member.ID
	seen, _ := h.Jobs.SeenAt(ctx, me)
	running, failedSince, _ := h.Jobs.HeaderCounts(ctx, seen, own)
	if before == 0 {
		if err := h.Jobs.MarkSeen(ctx, me); err != nil {
			h.Log.Error("pages: mark jobs seen", "error", err)
		}
	}

	subs := make([]events.Subject, len(list))
	for i, j := range list {
		subs[i] = j.Subject
	}
	named := h.names.resolve(ctx, subs)
	loc := i18n.From(ctx)
	for _, j := range list {
		row := jobRowView{
			ID: j.ID, Href: jobHref(j.ID), Type: typeLabel(ctx, j.Type), By: byLabel(ctx, j.CreatedBy),
			Subject: named[j.Subject], Kind: stateKind(j.State), State: stateWord(ctx, j),
			Detail: h.jobDetail(ctx, j), Started: "—", Took: "—",
			Hint: i18n.T(ctx, "jobs.hint", i18n.Args{"id": j.ID}),
		}
		if !j.StartedAt.IsZero() {
			row.Started = loc.Clock(j.StartedAt.Time)[:5]
			if time.Since(j.StartedAt.Time) > 20*time.Hour {
				row.Started = loc.Day(j.StartedAt.Time)
			}
		}
		if !j.StartedAt.IsZero() && !j.FinishedAt.IsZero() {
			row.Took = loc.Duration(j.FinishedAt.Sub(j.StartedAt.Time))
		}
		v.Rows = append(v.Rows, row)
	}

	v.Chips = []ui.Chip{
		{Label: i18n.T(ctx, "jobs.filter.any"), Href: fq.With("state", "").Href("/jobs"), On: state == ""},
		{Label: i18n.T(ctx, "jobs.filter.running", i18n.Args{"n": int64(running)}), Href: fq.With("state", "running").Href("/jobs"), On: state == "running"},
		{Label: i18n.T(ctx, "jobs.filter.failed", i18n.Args{"n": int64(failedSince)}), Href: fq.With("state", "failed").Href("/jobs"), On: state == "failed"},
		{Label: i18n.T(ctx, "jobs.filter.hide_checks"), Href: fq.Toggle("hide_checks", "1").Href("/jobs"), On: hideChecks},
	}
	typeOpts := []ui.FilterOption{{Value: "", Label: i18n.T(ctx, "jobs.filter.type_any")}}
	types := h.Jobs.Types()
	counts := map[string]int{}
	for _, t := range types {
		counts[typeLabel(ctx, t)]++
	}
	for _, t := range types {
		lbl := typeLabel(ctx, t)
		if counts[lbl] > 1 {
			if mod, _, ok := strings.Cut(t, "."); ok {
				lbl = tr(ctx, "nav.group."+mod, mod) + " · " + lbl
			}
		}
		typeOpts = append(typeOpts, ui.FilterOption{Value: t, Label: lbl})
	}
	hidden := map[string]string{}
	for k, vals := range fq {
		if k != "type" {
			hidden[k] = vals[0]
		}
	}
	v.Form = &ui.FilterForm{Action: "/jobs", Hidden: hidden, Apply: i18n.T(ctx, "jobs.filter.apply"),
		Selects: []ui.FilterSelect{{Name: "type", Label: i18n.T(ctx, "jobs.filter.type"), Value: typ, Options: typeOpts}}}
	if len(fq) > 0 {
		v.Clear = "/jobs"
	}
	v.Info = i18n.N(ctx, "jobs.shown", int64(len(v.Rows)))
	return web.Render(c, http.StatusOK, jobsPage(h.shell(c, i18n.T(ctx, "nav.jobs"), "/jobs"), v))
}

func (h *handler) jobDetail(ctx context.Context, j jobs.Job) string {
	switch j.State {
	case jobs.Running:
		if steps, err := h.Jobs.Steps(ctx, j.ID); err == nil {
			for i, s := range steps {
				if s.State == "running" {
					return i18n.T(ctx, "jobs.detail.step", i18n.Args{"i": i + 1, "n": len(steps), "name": stepLabel(ctx, j.Type, s.Name)})
				}
			}
		}
	case jobs.Failed:
		if j.ErrorStep != "" {
			return i18n.T(ctx, "jobs.detail.failed_at", i18n.Args{"step": stepLabel(ctx, j.Type, j.ErrorStep), "error": firstLine(j.Error)})
		}
		return firstLine(j.Error)
	case jobs.Queued:
		if j.Attempt > 0 {
			return i18n.T(ctx, "jobs.detail.retry_at", i18n.Args{"time": i18n.From(ctx).Clock(j.RunAfter.Time)[:5], "n": j.Attempt, "max": j.MaxAttempts})
		}
		if j.RunAfter.After(time.Now().Add(5 * time.Second)) {
			return i18n.T(ctx, "jobs.detail.waits", i18n.Args{"time": i18n.From(ctx).Clock(j.RunAfter.Time)[:5]})
		}
	case jobs.Cancelled:
		if j.CancelRequestedBy != "" {
			return i18n.T(ctx, "jobs.detail.cancelled_by", i18n.Args{"by": byLabel(ctx, j.CancelRequestedBy)})
		}
	}
	return ""
}

func firstLine(s string) string {
	line, _, _ := strings.Cut(s, "\n")
	return i18n.Truncate(line, 140, "…")
}

func (h *handler) runDemo(c *echo.Context) error {
	p := jobs.DemoPayload{Seconds: 30, Fail: c.FormValue("fail") == "1"}
	e, err := h.Jobs.EnqueueNow(c.Request().Context(), jobs.Request{Type: "platform.demo", Payload: p, CreatedBy: web.ActorOf(c)})
	if err != nil {
		return err
	}
	return web.Redirect(c, jobHref(e.ID))
}

type kv struct{ Key, Value string }

type jobView struct {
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

func (v jobView) stream() string {
	if !v.Live {
		return ""
	}
	return jobHref(v.ID) + "/stream?after=" + strconv.FormatInt(v.LastID, 10)
}

func isTerminal(st jobs.State) bool {
	return st == jobs.Succeeded || st == jobs.Failed || st == jobs.Cancelled
}

func (h *handler) buildJob(ctx context.Context, j jobs.Job) (jobView, error) {
	loc := i18n.From(ctx)
	steps, err := h.Jobs.Steps(ctx, j.ID)
	if err != nil {
		return jobView{}, err
	}
	named := h.names.resolve(ctx, []events.Subject{j.Subject})
	v := jobView{
		ID: j.ID, Type: j.Type, Kind: stateKind(j.State), State: stateWord(ctx, j), Subject: named[j.Subject],
		RetryOf: j.RetryOf, Title: typeLabel(ctx, j.Type), Error: j.Error,
	}
	if j.Subject.Type != "" {
		v.Title += " · " + v.Subject.Label
	}
	if j.State == jobs.Queued && j.Attempt > 0 {
		v.Retried = true
		v.Note = i18n.T(ctx, "job.next_attempt", i18n.Args{"time": loc.Clock(j.RunAfter.Time)[:5]})
		v.State = i18n.T(ctx, "jobs.state.failed_attempt", i18n.Args{"n": j.Attempt, "max": j.MaxAttempts})
		v.Kind = "broken"
	}
	meta := []string{"#" + strconv.FormatInt(j.ID, 10), i18n.T(ctx, "job.queue", i18n.Args{"queue": string(j.Queue)}),
		i18n.T(ctx, "job.started_by", i18n.Args{"by": byLabel(ctx, j.CreatedBy)})}
	if j.ResourceKey != "" {
		meta = append(meta, i18n.T(ctx, "job.resource", i18n.Args{"key": j.ResourceKey}))
	}
	v.Meta = strings.Join(meta, " · ")
	for _, s := range steps {
		sv := ui.JobStep{Name: stepLabel(ctx, j.Type, s.Name), Kind: ui.JobStepKind(s.State), State: s.State, Error: s.Error}
		switch {
		case s.CarriedFrom != 0:
			sv.Time = i18n.T(ctx, "job.carried", i18n.Args{"id": s.CarriedFrom})
		case !s.StartedAt.IsZero() && !s.FinishedAt.IsZero():
			sv.Time = loc.Duration(s.FinishedAt.Sub(s.StartedAt.Time))
		}
		v.Steps = append(v.Steps, sv)
	}
	v.StepsHdr = i18n.T(ctx, "job.steps_attempt", i18n.Args{"n": max(j.Attempt, 1)})
	v.Attempt = h.attempts(ctx, j)
	v.Payload = payloadRows(j)
	v.CanStop = j.State == jobs.Queued || j.State == jobs.Running || j.State == jobs.Interrupted
	v.CanRetry = j.State == jobs.Failed || j.State == jobs.Cancelled
	if j.State == jobs.Running && j.CancelRequestedBy != "" {
		v.Note = i18n.T(ctx, "job.cancelling", i18n.Args{"by": byLabel(ctx, j.CancelRequestedBy)})
		v.CanStop = false
	}
	if a := jobArea(j.Type); !web.Can(ctx, a, a.ManageLevel()) {
		v.CanStop, v.CanRetry, v.Retried = false, false, false
	}
	v.Live = !isTerminal(j.State)
	v.LogInfo = i18n.N(ctx, "job.log_info", int64(j.LogLines))
	return v, nil
}

func (h *handler) attempts(ctx context.Context, j jobs.Job) []string {
	loc := i18n.From(ctx)
	var out []string
	if j.Attempt > 0 || j.State == jobs.Failed {
		line := i18n.T(ctx, "job.attempt_line", i18n.Args{"n": max(j.Attempt, 1), "max": j.MaxAttempts})
		if j.Error != "" {
			line += " · " + firstLine(j.Error)
		}
		out = append(out, line)
	}
	if t, ok := h.Jobs.TypeInfo(j.Type); ok && len(t.Backoff) > 0 && j.MaxAttempts > 1 {
		parts := make([]string, len(t.Backoff))
		for i, d := range t.Backoff {
			parts[i] = loc.Duration(d)
		}
		out = append(out, i18n.T(ctx, "job.backoff", i18n.Args{"list": strings.Join(parts, ", ")}))
	}
	if j.State == jobs.Queued && !j.RunAfter.IsZero() && j.Attempt == 0 && j.RunAfter.After(time.Now().Add(5*time.Second)) {
		out = append(out, i18n.T(ctx, "jobs.detail.waits", i18n.Args{"time": loc.Clock(j.RunAfter.Time)[:5]}))
	}
	return out
}

func payloadRows(j jobs.Job) []kv {
	var m map[string]json.RawMessage
	_ = json.Unmarshal(j.Payload, &m)
	out := make([]kv, 0, len(m))
	for _, k := range slices.Sorted(maps.Keys(m)) {
		var s string
		if err := json.Unmarshal(m[k], &s); err != nil {
			s = string(m[k])
		}
		out = append(out, kv{k, i18n.Truncate(s, 160, "…")})
	}
	return out
}

func lineViews(ctx context.Context, lines []jobs.LogLine) []ui.LogLine {
	loc := i18n.From(ctx)
	out := make([]ui.LogLine, len(lines))
	for i, l := range lines {
		out[i] = ui.LogLine{ID: l.ID, Time: loc.Clock(l.Time.Time), Level: l.Level, Text: l.Text}
	}
	return out
}

func (h *handler) loadJob(c *echo.Context) (jobs.Job, error) {
	id, err := web.ParamID(c, "id")
	if err != nil {
		return jobs.Job{}, err
	}
	ctx := c.Request().Context()
	j, err := h.Jobs.Job(ctx, id)
	if err != nil {
		return jobs.Job{}, web.NotFound(err, jobs.ErrNotFound)
	}
	own, err := h.own(ctx)
	if err != nil {
		return j, err
	}
	if !own.Keeps(j.CreatedBy, j.Subject) {
		return jobs.Job{}, echo.ErrNotFound
	}
	return j, nil
}

func (h *handler) jobPage(c *echo.Context) error {
	ctx := c.Request().Context()
	j, err := h.loadJob(c)
	if err != nil {
		return err
	}
	v, err := h.buildJob(ctx, j)
	if err != nil {
		return err
	}
	var lines []jobs.LogLine
	if c.QueryParam("all") == "1" {
		lines, err = h.Jobs.LogAfter(ctx, j.ID, 0, 20000)
	} else {
		lines, err = h.Jobs.LogTail(ctx, j.ID, logPageSize)
		if err == nil && j.LogLines-j.LogDropped > len(lines) {
			v.Earlier = jobHref(j.ID) + "?all=1"
		}
	}
	if err != nil {
		return err
	}
	v.Lines = lineViews(ctx, lines)
	if len(lines) > 0 {
		v.LastID = lines[len(lines)-1].ID
	}
	return web.Render(c, http.StatusOK, jobPage(h.shell(c, fmt.Sprintf("#%d", j.ID), "/jobs"), v))
}

func (h *handler) jobLogText(c *echo.Context) error {
	ctx := c.Request().Context()
	j, err := h.loadJob(c)
	if err != nil {
		return err
	}
	var b bytes.Buffer
	var after int64
	loc := i18n.From(ctx)
	for {
		lines, err := h.Jobs.LogAfter(ctx, j.ID, after, 1000)
		if err != nil {
			return err
		}
		for _, l := range lines {
			fmt.Fprintf(&b, "%s %s\n", loc.Clock(l.Time.Time), l.Text)
			after = l.ID
		}
		if len(lines) < 1000 {
			break
		}
	}
	return web.Download(c, fmt.Sprintf("job-%d.log", j.ID), "text/plain; charset=utf-8", b.Bytes())
}

func jobArea(typ string) access.Area {
	module, _, _ := strings.Cut(typ, ".")
	return access.AreaOfModule(module)
}

func (h *handler) mayChangeJob(c *echo.Context) (jobs.Job, error) {
	j, err := h.loadJob(c)
	if err != nil {
		return jobs.Job{}, err
	}
	if a := jobArea(j.Type); !web.Can(c.Request().Context(), a, a.ManageLevel()) {
		return jobs.Job{}, access.Forbidden(a)
	}
	return j, nil
}

func (h *handler) jobCancel(c *echo.Context) error {
	j, err := h.mayChangeJob(c)
	if err != nil {
		return err
	}
	if err := h.Jobs.Cancel(c.Request().Context(), j.ID, web.ActorOf(c)); err != nil && !errors.Is(err, jobs.ErrNotActive) {
		return web.NotFound(err, jobs.ErrNotFound)
	}
	return web.Redirect(c, jobHref(j.ID))
}

func (h *handler) jobRetry(c *echo.Context) error {
	ctx := c.Request().Context()
	j, err := h.mayChangeJob(c)
	if err != nil {
		return err
	}
	if j.State == jobs.Queued {
		if err := h.Jobs.RunNow(ctx, j.ID); err != nil && !errors.Is(err, jobs.ErrNotActive) {
			return err
		}
		return web.Redirect(c, jobHref(j.ID))
	}
	nid, err := h.Jobs.Retry(ctx, j.ID, web.ActorOf(c))
	if errors.Is(err, jobs.ErrNotRetryable) {
		return web.Redirect(c, jobHref(j.ID))
	}
	if err != nil {
		return err
	}
	return web.Redirect(c, jobHref(nid))
}

func (h *handler) jobStream(c *echo.Context) error {
	ctx := c.Request().Context()
	j, err := h.loadJob(c)
	if err != nil {
		return err
	}
	if q := web.FromContext(ctx); q.Session != nil {
		ctx = ui.WithCSRF(ctx, q.Session.CSRF)
	}
	after := web.QueryID(c, "after")
	if last, err := strconv.ParseInt(c.Request().Header.Get("Last-Event-ID"), 10, 64); err == nil && last > after {
		after = last
	}

	w := c.Response()
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	flush := http.NewResponseController(w).Flush
	if flush() != nil {
		return nil
	}

	watch, stop := h.Jobs.Watch(j.ID)
	defer stop()
	keepAlive := time.NewTicker(15 * time.Second)
	defer keepAlive.Stop()

	sendChanged := func(ev, val string, prev *string) bool {
		if val == *prev {
			return true
		}
		*prev = val
		return writeEvent(w, "", ev, val) == nil
	}
	var lastState jobs.State
	var lastSteps, lastInfo string
	for {
		if j, err = h.Jobs.Job(ctx, j.ID); err != nil {
			return nil
		}
		for {
			lines, err := h.Jobs.LogAfter(ctx, j.ID, after, logPageSize)
			if err != nil {
				return nil
			}
			for _, l := range lineViews(ctx, lines) {
				if html, err := render(ctx, ui.JobLogLine(l)); err != nil || writeEvent(w, strconv.FormatInt(l.ID, 10), "line", html) != nil {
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
		if frag, err := render(ctx, ui.JobSteps(v.Steps)); err == nil && !sendChanged("steps", frag, &lastSteps) {
			return nil
		}
		if !sendChanged("info", v.LogInfo, &lastInfo) {
			return nil
		}
		if j.State != lastState {
			lastState = j.State
			if frag, err := render(ctx, jobHead(v)); err == nil && writeEvent(w, "", "state", frag) != nil {
				return nil
			}
		}
		if isTerminal(j.State) {
			_ = writeEvent(w, "", "done", string(j.State))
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

func render(ctx context.Context, c templ.Component) (string, error) {
	var b bytes.Buffer
	if err := c.Render(ctx, &b); err != nil {
		return "", err
	}
	return strings.TrimSpace(b.String()), nil
}

// sseBreaks ends lines in an event stream (bare "\r" too, so log output can't start a field).
var sseBreaks = strings.NewReplacer("\r\n", "\n", "\r", "\n")

func writeEvent(w http.ResponseWriter, id, event, data string) error {
	var b strings.Builder
	if id != "" {
		b.WriteString("id: " + id + "\n")
	}
	b.WriteString("event: " + event + "\n")
	for _, line := range strings.Split(sseBreaks.Replace(data), "\n") {
		b.WriteString("data: " + line + "\n")
	}
	b.WriteString("\n")
	_, err := w.Write([]byte(b.String()))
	return err
}
