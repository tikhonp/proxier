package pages

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"

	"github.com/labstack/echo/v5"
	"github.com/tikhonp/proxier/internal/modules/servers/country"
	"github.com/tikhonp/proxier/internal/modules/servers/deploy"
	"github.com/tikhonp/proxier/internal/modules/servers/manifest"
	"github.com/tikhonp/proxier/internal/modules/servers/provision"
	"github.com/tikhonp/proxier/internal/modules/servers/sealed"
	"github.com/tikhonp/proxier/internal/modules/servers/store"
	"github.com/tikhonp/proxier/internal/platform/i18n"
	"github.com/tikhonp/proxier/internal/platform/jobs"
	"github.com/tikhonp/proxier/internal/platform/ui"
	"github.com/tikhonp/proxier/internal/platform/web"
)

const jobPrefix = "servers" + "."

// ---- server page changes & actions ------------------------------------------

func (h *handler) changeView(ctx context.Context, s store.Server, jobParam int64, v *serverView) error {
	if h.Deploy == nil || s.Retiring() || s.State == "retired" {
		return nil
	}
	if s.State == "failed" {
		if ok, err := store.HasUploadedDeployment(ctx, h.Store.DB.R, s.ID); err != nil {
			return err
		} else if ok {
			v.Actions = []ui.Action{{ID: "server.logs", Label: "servers.act.logs", Method: "POST", Href: serverHref(s.ID) + "/logs"}}
		}
		return nil
	}
	if s.State != "active" {
		return nil
	}
	info, err := h.Templates.Get(ctx, s.TemplateID)
	if err != nil {
		return err
	}
	if info.DefaultVersion > s.TemplateVersion {
		v.UpdateTo = info.DefaultVersion
	}
	canRoll := h.Deploy.CanRollBack(ctx, s.ID)
	v.Actions = h.serverActions(ctx, s, canRoll, info.Latest > 1, v.UpdateTo)
	if canRoll {
		if d, ok, err := store.LatestDeployment(ctx, h.Store.DB.R, s.ID); err != nil {
			return err
		} else if ok {
			v.Rollback = &rollbackBand{d.Kind, d.Error, pick(d.JobID.Valid, "/jobs/"+i64(d.JobID.Int64), "")}
		}
	}
	id := jobParam
	if id == 0 {
		list, err := h.Jobs.List(ctx, jobs.Filter{Subject: store.ServerSubject(s.ID), States: []jobs.State{jobs.Queued, jobs.Running, jobs.Interrupted}, Limit: 5})
		if err != nil {
			return err
		}
		for _, j := range list {
			if j.Type != provision.JobType && strings.HasPrefix(j.Type, jobPrefix) {
				id = j.ID
				break
			}
		}
	}
	if id == 0 {
		return nil
	}
	if j, err := h.Jobs.Job(ctx, id); err != nil || j.Subject != store.ServerSubject(s.ID) || j.Type == provision.JobType || !strings.HasPrefix(j.Type, jobPrefix) {
		return nil
	}
	v.Change, _, err = h.jobSide(ctx, id)
	return err
}

func (h *handler) serverActions(ctx context.Context, s store.Server, canRoll, otherVersions bool, updateTo int) []ui.Action {
	href := serverHref(s.ID)
	var acts []ui.Action
	if canRoll {
		acts = append(acts, ui.Action{ID: "server.rollback", Label: "servers.act.rollback", Method: "GET", Href: href + "/rollback", Kind: ui.Primary})
	}
	if otherVersions {
		acts = append(acts, ui.Action{ID: "server.upgrade", Label: pick(updateTo > 0, "servers.act.upgrade_available", "servers.act.upgrade"), Method: "GET", Href: href + "/upgrade"})
	}
	for _, a := range [][2]string{{"params", "servers.act.params"}, {"rotate", "servers.act.rotate"}, {"ip", "servers.act.ip"}, {"addresses", "servers.act.addresses"}} {
		acts = append(acts, ui.Action{ID: "server." + a[0], Label: a[1], Method: "GET", Href: href + "/" + a[0]})
	}
	c1 := func(tk, bk string) *ui.Confirm {
		return &ui.Confirm{Strength: 1, Title: i18n.T(ctx, tk), Body: i18n.T(ctx, bk, i18n.Args{"name": s.Name})}
	}
	return append(acts,
		ui.Action{ID: "server.restart", Label: "servers.act.restart", Method: "POST", Href: href + "/restart", Confirm: c1("servers.act.restart", "servers.restart.body")},
		ui.Action{ID: "server.images", Label: "servers.act.images", Method: "POST", Href: href + "/images", Confirm: c1("servers.act.images", "servers.images.body")},
		ui.Action{ID: "server.reboot", Label: "servers.act.reboot", Method: "POST", Href: href + "/reboot", Confirm: &ui.Confirm{
			Strength: 2, Title: i18n.T(ctx, "servers.reboot.title", i18n.Args{"name": s.Name}), Body: i18n.T(ctx, "servers.reboot.body"),
			Consequences: []string{i18n.T(ctx, "servers.reboot.c1"), i18n.T(ctx, "servers.reboot.c2")},
		}},
		ui.Action{ID: "server.logs", Label: "servers.act.logs", Method: "POST", Href: href + "/logs"},
	)
}

// ---- plans ------------------------------------------------------------------

type endpointChangeView struct {
	Key, Text string
	Warn      bool
}

type planView struct {
	S                        store.Server
	Kind, Title, Note, Err   string
	Plan                     *deploy.Plan
	Summary, Warnings, Steps []string
	Diff                     ui.DiffView
	Form, Missing            bool
	Versions                 []ui.FilterOption
	Fields                   []paramField
	Version                  int
	Endpoints                []endpointChangeView
	Apply, Force             *ui.Action
}

func parseTarget(c *echo.Context, kind string) deploy.Target {
	return deploy.Target{Kind: pick(kind == "rollback", deploy.KindRedeploy, kind), Version: int(web.FormID(c, "version")), Force: c.FormValue("force") == "1", Params: web.FormPrefixed(c, "param.")}
}

func (h *handler) upgradePlan(c *echo.Context, s store.Server) error {
	t := deploy.Target{Kind: deploy.KindUpgrade, Version: web.QueryInt(c, "version")}
	if t.Version == 0 {
		info, err := h.Templates.Get(c.Request().Context(), s.TemplateID)
		if err != nil {
			return err
		}
		t.Version = info.DefaultVersion
	}
	return h.renderPlan(c, http.StatusOK, s, "upgrade", t, nil)
}

func (h *handler) rollbackPlan(c *echo.Context, s store.Server) error {
	t, err := h.Deploy.RollBack(c.Request().Context(), s.ID)
	if errors.Is(err, deploy.ErrNoRollBack) {
		return web.Redirect(c, serverHref(s.ID))
	}
	if err != nil {
		return err
	}
	return h.renderPlan(c, http.StatusOK, s, "rollback", t, nil)
}

func (h *handler) planPost(c *echo.Context, s store.Server) error {
	kind := c.FormValue("kind")
	if kind != "upgrade" && kind != "params" && kind != "redeploy" && kind != "rollback" {
		kind = "redeploy"
	}
	return h.renderPlan(c, http.StatusOK, s, kind, parseTarget(c, kind), nil)
}

func (h *handler) applyPost(c *echo.Context, s store.Server) error {
	kind := c.FormValue("kind")
	t := parseTarget(c, kind)
	job, err := h.Deploy.Apply(c.Request().Context(), s.ID, t, c.FormValue("hash"), web.ActorOf(c))
	var fe deploy.FieldErrors
	var re *deploy.RenderError
	switch {
	case errors.As(err, &fe):
		return h.renderPlan(c, http.StatusUnprocessableEntity, s, kind, t, fe)
	case errors.Is(err, deploy.ErrNothingToChange):
		return h.renderPlan(c, http.StatusOK, s, kind, t, nil)
	case errors.Is(err, deploy.ErrNotActive):
		return web.Redirect(c, serverHref(s.ID))
	case errors.As(err, &re):
		return h.renderPlan(c, http.StatusUnprocessableEntity, s, kind, t, nil)
	case err != nil:
		return err
	}
	return web.Redirect(c, serverHref(s.ID)+"?job="+i64(job))
}

func (h *handler) renderPlan(c *echo.Context, status int, s store.Server, kind string, t deploy.Target, refused deploy.FieldErrors) error {
	ctx := c.Request().Context()
	web.NoStore(c)
	v := planView{S: s, Kind: kind, Form: kind == "upgrade" || kind == "params", Version: cmp.Or(t.Version, s.TemplateVersion)}
	plan, err := h.Deploy.Plan(ctx, s.ID, t)
	var re *deploy.RenderError
	switch {
	case errors.Is(err, deploy.ErrNotActive):
		return web.Redirect(c, serverHref(s.ID))
	case errors.As(err, &re):
		v.Err, status = i18n.T(ctx, "servers.plan.render_error", i18n.Args{"error": re.Message}), http.StatusUnprocessableEntity
	case err != nil:
		return notFound(err)
	default:
		v.Plan, v.Version = &plan, plan.ToVersion
	}
	tk := cmp.Or(map[string]string{"upgrade": "servers.plan.upgrade.title", "params": "servers.plan.params.title", "rollback": "servers.plan.rollback.title"}[kind], "servers.plan.redeploy.title")
	v.Title = i18n.T(ctx, tk, i18n.Args{"name": s.Name, "from": vlabel(s.TemplateVersion), "to": vlabel(v.Version)})
	v.Note = i18n.T(ctx, "servers.plan.note", i18n.Args{"name": s.Name, "time": i18n.From(ctx).Clock(h.Deploy.Now())})
	if v.Form {
		errs := refused
		if errs == nil && v.Plan != nil {
			errs = v.Plan.Problems
		}
		if err := h.planForm(ctx, &v, t, errs); err != nil {
			return err
		}
	}
	if v.Plan != nil {
		h.fillPlan(ctx, &v, t)
	}
	return web.Render(c, status, planPage(h.shell(c, v.Title, "/servers"), v))
}

func (h *handler) planForm(ctx context.Context, v *planView, t deploy.Target, errs map[string]deploy.Msg) error {
	s := v.S
	if v.Kind == "upgrade" {
		vers, err := h.Templates.Versions(ctx, s.TemplateID)
		if err != nil {
			return err
		}
		v.Versions = versionOptions(ctx, vers, s.TemplateVersion)
	}
	m, err := h.loadManifest(ctx, s.TemplateID, v.Version)
	if err != nil || m == nil {
		return err
	}
	stored, secret, err := store.ParseParams(s.Params), map[string]string(nil), error(nil)
	if secret, err = sealed.OpenParams(h.Vault, s.ID, s.ParamsSecret); err != nil {
		return err
	}
	for _, p := range m.Parameters {
		pf := paramFieldFrom("param."+p.Key, p)
		given, wasGiven := t.Params[p.Key]
		switch {
		case p.Secret:
			if _, has := secret[p.Key]; has {
				pf.Help = i18n.T(ctx, "servers.plan.secret_kept")
			}
		case wasGiven:
			pf.Value = given
		case stored[p.Key] != "":
			pf.Value = stored[p.Key]
		case p.Default != nil:
			pf.Value = *p.Default
		}
		if msg, ok := errs["param."+p.Key]; ok {
			pf.Err = i18n.T(ctx, msg.Key, msg.Args)
		}
		v.Fields = append(v.Fields, pf)
	}
	return nil
}

func (h *handler) fillPlan(ctx context.Context, v *planView, t deploy.Target) {
	p, loc := v.Plan, i18n.From(ctx)
	var added, removed int
	for _, f := range p.Files {
		added, removed = added+pick(f.Change == "added", 1, 0), removed+pick(f.Change == "removed", 1, 0)
		df := ui.DiffFile{Path: f.Path, Change: f.Change, Hunks: ui.ParseUnified(f.Diff)}
		if f.SecretOnly {
			df.Note = i18n.T(ctx, "servers.plan.secret_only")
		} else if f.Change == "changed" && f.ModeFrom != f.ModeTo {
			df.Note = i18n.T(ctx, "servers.plan.mode", i18n.Args{"from": fmt.Sprintf("%04o", f.ModeFrom), "to": fmt.Sprintf("%04o", f.ModeTo)})
		}
		v.Diff.Files = append(v.Diff.Files, df)
	}
	for _, s := range []struct {
		k string
		n int
	}{{"servers.plan.sum.files", len(p.Files)}, {"servers.plan.sum.added", added}, {"servers.plan.sum.removed", removed}, {"servers.plan.sum.generated", len(p.NewGenerated)}} {
		if s.n > 0 {
			v.Summary = append(v.Summary, loc.N(s.k, int64(s.n)))
		}
	}
	uriChanged := false
	for _, e := range p.Endpoints {
		key, warn := "servers.plan.ep.changed", false
		switch {
		case e.Change == "removed":
			key, warn = "servers.plan.ep.removed", true
		case e.Change == "added":
			key = "servers.plan.ep.added"
		case e.URIChanged:
			key, warn = "servers.plan.ep.uri", true
		}
		uriChanged = uriChanged || e.URIChanged
		v.Endpoints = append(v.Endpoints, endpointChangeView{e.Key, i18n.T(ctx, key, i18n.Args{"key": e.Key}), warn})
	}
	if uriChanged {
		v.Summary = append(v.Summary, i18n.T(ctx, "servers.plan.sum.uri"))
	}
	if p.Force && p.UploadCount > 0 {
		v.Summary = append(v.Summary, loc.N("servers.plan.sum.forced", int64(p.UploadCount)))
	}
	for _, w := range p.Warnings {
		v.Warnings = append(v.Warnings, i18n.T(ctx, w.Key, w.Args))
	}
	for _, st := range p.Steps {
		v.Steps = append(v.Steps, pick(st == "upload-files", loc.N("servers.plan.step.upload", int64(p.UploadCount)), i18n.T(ctx, "job.servers.deploy.step."+st)))
	}
	if v.Missing = len(p.MissingParams) > 0 || len(p.Problems) > 0; v.Missing {
		return
	}
	fields, href := map[string]string{"kind": v.Kind, "version": itoa(p.ToVersion), "hash": p.Hash}, serverHref(v.S.ID)+"/apply"
	for k, val := range t.Params {
		fields["param."+k] = val
	}
	if p.Empty {
		fields["force"], fields["hash"] = "1", ""
		v.Force = &ui.Action{
			ID: "server.force", Label: "servers.plan.force", Method: "POST", Href: href, Fields: fields,
			Confirm: &ui.Confirm{Strength: 1, Title: i18n.T(ctx, "servers.plan.force"), Body: i18n.T(ctx, "servers.plan.force.body", i18n.Args{"name": v.S.Name})},
		}
		return
	}
	if p.Force {
		fields["force"] = "1"
	}
	v.Apply = &ui.Action{ID: "server.apply", Label: "servers.plan.apply." + v.Kind, Method: "POST", Href: href, Fields: fields, Kind: ui.Primary, Key: "a"}
}

// ---- operations & rotation --------------------------------------------------

func (h *handler) opHandler(run func(context.Context, int64, string) (int64, error)) func(*echo.Context, store.Server) error {
	return func(c *echo.Context, s store.Server) error {
		job, err := run(c.Request().Context(), s.ID, web.ActorOf(c))
		if err != nil {
			return notFound(web.StatusError(err, http.StatusConflict, deploy.ErrNotActive, deploy.ErrNotAllowed))
		}
		return web.Redirect(c, serverHref(s.ID)+"?job="+i64(job))
	}
}

func (h *handler) opLogs(c *echo.Context, s store.Server) error {
	job, err := h.Deploy.ContainerLogs(c.Request().Context(), s.ID, web.ActorOf(c))
	if err != nil {
		return notFound(web.StatusError(err, http.StatusConflict, deploy.ErrNotAllowed))
	}
	return web.Redirect(c, "/jobs/"+i64(job))
}

type rotateView struct {
	S              store.Server
	Keys           []string
	Usage, Warning string
	Rotate         ui.Action
	Disabled       bool
}

func (h *handler) rotatePage(c *echo.Context, s store.Server) error {
	ctx := c.Request().Context()
	keys, err := h.Deploy.RotatableKeys(ctx, s.ID)
	if err != nil {
		return err
	}
	v := rotateView{
		S: s, Keys: keys, Disabled: len(keys) == 0,
		Usage: i18n.T(ctx, "servers.rotate.usage_none"), Warning: i18n.T(ctx, "servers.rotate.warning"),
		Rotate: ui.Action{ID: "server.rotate.start", Label: "servers.rotate.start", Method: "POST", Href: serverHref(s.ID) + "/rotate", Kind: ui.Primary},
	}
	if subs, links, ok, err := h.usage(ctx, s.ID); err != nil {
		return err
	} else if ok && (links > 0 || len(subs) > 0) {
		v.Usage = i18n.T(ctx, "servers.rotate.usage", i18n.Args{"links": links, "subs": len(subs)})
	}
	return web.Render(c, http.StatusOK, rotatePageView(h.shell(c, i18n.T(ctx, "servers.rotate.title", i18n.Args{"name": s.Name}), "/servers"), v))
}

func (h *handler) rotatePost(c *echo.Context, s store.Server) error {
	job, err := h.Deploy.Rotate(c.Request().Context(), s.ID, web.ActorOf(c))
	if err != nil {
		return notFound(web.StatusError(err, http.StatusConflict, deploy.ErrNothingToRotate, deploy.ErrNotActive))
	}
	return web.Redirect(c, serverHref(s.ID)+"?job="+i64(job))
}

// ---- rollout ----------------------------------------------------------------

type rolloutPlanItem struct {
	ID                                         int64
	Name, Flag, From, To, Files, Skip, Problem string
	Fields                                     []paramField
}

type rolloutPlanView struct {
	Items     []rolloutPlanItem
	ServerIDs []int64
	To        int
	CanStart  bool
	Err       string
}

func rolloutParams(c *echo.Context) map[int64]map[string]string {
	out := map[int64]map[string]string{}
	for rest, val := range web.FormPrefixed(c, "param.") {
		idStr, key, ok := strings.Cut(rest, ".")
		if id, err := strconv.ParseInt(idStr, 10, 64); ok && err == nil {
			if out[id] == nil {
				out[id] = map[string]string{}
			}
			out[id][key] = val
		}
	}
	return out
}

func (h *handler) renderRolloutPlan(c *echo.Context, status int, refused deploy.FieldErrors) error {
	ctx := c.Request().Context()
	web.NoStore(c)
	ids, params := web.FormIDs(c, "server"), rolloutParams(c)
	items, err := h.Deploy.PlanRolloutWith(ctx, ids, params)
	v := rolloutPlanView{ServerIDs: ids}
	switch {
	case errors.Is(err, deploy.ErrMixedTemplates):
		v.Err = i18n.T(ctx, "servers.rollout.err.mixed")
	case errors.Is(err, deploy.ErrNothingToRoll):
		v.Err = i18n.T(ctx, "servers.rollout.err.none")
	case err != nil:
		return notFound(err)
	}
	byID, err := h.serverMap(ctx)
	if err != nil {
		return err
	}
	pDefs := map[string]manifest.Parameter{}
	if len(items) > 0 {
		v.To = items[0].To
		if man, _ := h.loadManifest(ctx, byID[items[0].ServerID].TemplateID, items[0].To); man != nil {
			for _, p := range man.Parameters {
				pDefs[p.Key] = p
			}
		}
	}
	v.CanStart = len(items) > 0
	runnable := 0
	for _, it := range items {
		row := rolloutPlanItem{ID: it.ServerID, Name: it.Name, Flag: country.Flag(byID[it.ServerID].Country), From: vlabel(it.From), To: vlabel(it.To), Problem: it.Problem}
		switch {
		case it.Skip != "":
			row.Skip = i18n.T(ctx, it.Skip)
		case it.Problem != "":
			v.CanStart = false
		default:
			runnable++
			row.Files = i18n.From(ctx).N("servers.plan.sum.files", int64(it.FilesChanged))
			for _, key := range it.MissingParams {
				name := "param." + i64(it.ServerID) + "." + key
				pf := paramField{Name: name, Label: key}
				if p, ok := pDefs[key]; ok {
					pf = paramFieldFrom(name, p)
				}
				if !pf.Secret {
					pf.Value = params[it.ServerID][key]
				}
				if msg, ok := refused["server."+i64(it.ServerID)+".param."+key]; ok {
					pf.Err = i18n.T(ctx, msg.Key, msg.Args)
				}
				row.Fields = append(row.Fields, pf)
			}
			v.CanStart = v.CanStart && len(it.MissingParams) == 0
		}
		v.Items = append(v.Items, row)
	}
	v.CanStart = v.CanStart && runnable > 0
	return web.Render(c, status, rolloutPlanPage(h.shell(c, i18n.T(ctx, "servers.rollout.plan.title", i18n.Args{"n": len(items), "to": vlabel(v.To)}), "/servers"), v))
}

func (h *handler) rolloutStart(c *echo.Context) error {
	id, err := h.Deploy.StartRollout(c.Request().Context(), web.FormIDs(c, "server"), rolloutParams(c), web.ActorOf(c))
	var fe deploy.FieldErrors
	switch {
	case errors.As(err, &fe):
		return h.renderRolloutPlan(c, http.StatusUnprocessableEntity, fe)
	case errors.Is(err, deploy.ErrMixedTemplates), errors.Is(err, deploy.ErrNothingToRoll), errors.Is(err, deploy.ErrRolloutProblem):
		return h.renderRolloutPlan(c, http.StatusUnprocessableEntity, nil)
	case err != nil:
		return notFound(err)
	}
	return web.Redirect(c, "/servers/rollouts/"+i64(id))
}

type rolloutRow struct {
	Position                                             int
	Name, Flag, Href, JobHref, Kind, Word, Version, Step string
	Current, Error                                       bool
}

type rolloutView struct {
	ID                                               int64
	Title, Note, Kind, Word, PollHref, Summary, Done string
	Rows                                             []rolloutRow
	Stop                                             *ui.Action
}

var (
	rolloutKinds     = map[string]string{"running": "running", "done": "ok", "stopped": "broken", "cancelled": "off"}
	rolloutItemKinds = map[string]string{"waiting": "unknown", "running": "running", "done": "ok", "failed": "broken", "skipped": "off"}
)

func (h *handler) rolloutPage(c *echo.Context) error {
	id, err := web.ParamID(c, "id")
	if err != nil {
		return err
	}
	ctx := c.Request().Context()
	ro, err := store.GetRollout(ctx, h.Store.DB.R, id)
	if err != nil {
		return notFound(err)
	}
	items, err := store.RolloutItems(ctx, h.Store.DB.R, id)
	if err != nil {
		return err
	}
	byID, err := h.serverMap(ctx)
	if err != nil {
		return err
	}
	v := rolloutView{
		ID: id, Title: i18n.T(ctx, "servers.rollout.title", i18n.Args{"to": vlabel(ro.ToVersion)}),
		Word: i18n.T(ctx, "servers.rollout.state."+ro.State), Kind: rolloutKinds[ro.State], Note: i18n.T(ctx, "servers.rollout.note"),
		PollHref: pick(ro.State == "running" || ro.FinishedAt.IsZero(), "/servers/rollouts/"+i64(id), ""),
	}
	counts, prevName := map[string]int{}, ""
	for _, it := range items {
		counts[it.State]++
		srv, ok := byID[it.ServerID]
		if !ok {
			return echo.ErrNotFound
		}
		row := rolloutRow{
			Position: it.Position, Name: srv.Name, Flag: country.Flag(srv.Country), Href: serverHref(srv.ID),
			JobHref: pick(it.JobID.Valid, "/jobs/"+i64(it.JobID.Int64), ""),
			Kind:    rolloutItemKinds[it.State], Word: i18n.T(ctx, "servers.rollout.item."+it.State),
			Version: vlabel(it.FromVersion) + " → " + vlabel(ro.ToVersion), Current: it.State == "running", Error: it.State == "failed",
		}
		switch it.State {
		case "waiting":
			row.Step = pick(ro.State == "running" && prevName != "", i18n.T(ctx, "servers.rollout.waits", i18n.Args{"name": prevName}), i18n.T(ctx, "servers.rollout.not_started"))
		case "skipped":
			row.Step = i18n.T(ctx, it.Error)
		case "failed":
			row.Step = it.Error
		case "done":
			row.Step = i18n.T(ctx, "servers.rollout.done_step")
		case "running":
			if it.JobID.Valid {
				if steps, err := h.Jobs.Steps(ctx, it.JobID.Int64); err == nil {
					for _, st := range steps {
						if st.State == string(jobs.Running) {
							row.Step = i18n.T(ctx, "job.servers.deploy.step."+st.Name)
						}
					}
				}
			}
		}
		prevName, v.Rows = srv.Name, append(v.Rows, row)
	}
	sort.SliceStable(v.Rows, func(i, j int) bool { return v.Rows[i].Position < v.Rows[j].Position })
	v.Summary = i18n.T(ctx, "servers.rollout.summary", i18n.Args{"done": counts["done"], "failed": counts["failed"], "waiting": counts["waiting"], "skipped": counts["skipped"]})
	if !ro.FinishedAt.IsZero() {
		v.Done = i18n.T(ctx, "servers.rollout.finished_at", i18n.Args{"time": i18n.From(ctx).Time(ro.FinishedAt.Time)})
	}
	if ro.State == "running" {
		v.Stop = &ui.Action{
			ID: "rollout.stop", Label: "servers.rollout.stop", Method: "POST", Href: "/servers/rollouts/" + i64(id) + "/stop",
			Confirm: &ui.Confirm{Strength: 1, Title: i18n.T(ctx, "servers.rollout.stop"), Body: i18n.T(ctx, "servers.rollout.stop.body")},
		}
	}
	return web.Render(c, http.StatusOK, rolloutProgressPage(h.shell(c, v.Title, "/servers"), v))
}

func (h *handler) rolloutStop(c *echo.Context) error {
	id, err := web.ParamID(c, "id")
	if err != nil {
		return err
	}
	if err := h.Deploy.StopRollout(c.Request().Context(), id, web.ActorOf(c)); err != nil && !errors.Is(err, deploy.ErrNotAllowed) {
		return notFound(err)
	}
	return web.Redirect(c, "/servers/rollouts/"+i64(id))
}

// ---- stack tab & diff -------------------------------------------------------

type stackDeployment struct {
	Time, Kind, Result, Version, State, JobHref, DiffHref, Error string
	Current                                                      bool
}

type stackView struct {
	serverView
	Dep                           *store.Deployment
	DepNote, Selected, RevealHref string
	Files                         []ui.TreeRow
	Secrets                       map[string]bool
	Code                          []ui.CodeLine
	Masked, CanRoll               bool
	History                       []stackDeployment
}

func (h *handler) openDeployedFiles(ctx context.Context, depID int64, mask *deploy.Masker) (map[string][]byte, error) {
	rows, err := store.DeployedFiles(ctx, h.Store.DB.R, depID)
	if err != nil {
		return nil, err
	}
	out := make(map[string][]byte, len(rows))
	for _, f := range rows {
		b, err := sealed.OpenFile(h.Vault, depID, f.Path, f.Content)
		if err != nil {
			return nil, err
		}
		if mask != nil {
			b = mask.Apply(b)
		}
		out[f.Path] = b
	}
	return out, nil
}

func (h *handler) loadDeployment(c *echo.Context, s store.Server) (store.Deployment, error) {
	depID, err := web.ParamID(c, "deployment")
	if err != nil {
		return store.Deployment{}, err
	}
	dep, err := store.GetDeployment(c.Request().Context(), h.Store.DB.R, depID)
	if err != nil || dep.ServerID != s.ID {
		return store.Deployment{}, echo.ErrNotFound
	}
	return dep, nil
}

func (h *handler) stackTab(c *echo.Context, s store.Server) error {
	if s.State == "provisioning" {
		return web.Redirect(c, serverHref(s.ID))
	}
	ctx := c.Request().Context()
	loc := i18n.From(ctx)
	web.NoStore(c)
	v := stackView{serverView: h.headView(ctx, s), Secrets: map[string]bool{}}
	cur, ok, err := store.CurrentDeployment(ctx, h.Store.DB.R, s.ID)
	if err != nil {
		return err
	}
	if ok && s.State != "retired" {
		v.Dep = &cur
		v.DepNote = i18n.T(ctx, "servers.stack.deployed", i18n.Args{"time": loc.Time(cur.StartedAt.Time), "version": vlabel(cur.TemplateVersion), "kind": i18n.T(ctx, "servers.dep.kind."+cur.Kind)})
		secrets, err := h.Deploy.StoredSecrets(ctx, s, &cur)
		if err != nil {
			return err
		}
		mask := deploy.Mask(secrets)
		contents, err := h.openDeployedFiles(ctx, cur.ID, nil)
		if err != nil {
			return err
		}
		paths := make([]string, 0, len(contents))
		for p, b := range contents {
			v.Secrets[p], paths = string(mask.Apply(b)) != string(b), append(paths, p)
		}
		v.Files, v.Selected = ui.TreeRows(paths), c.QueryParam("file")
		if _, exists := contents[v.Selected]; !exists {
			v.Selected = firstFile(v.Files)
		}
		if v.Selected != "" {
			v.Code, v.Masked = ui.Highlight(v.Selected, mask.Apply(contents[v.Selected])), v.Secrets[v.Selected]
			v.RevealHref = pick(v.Masked, serverHref(s.ID)+"/stack/files/"+i64(cur.ID)+"/"+v.Selected, "")
		}
	}
	deps, err := store.Deployments(ctx, h.Store.DB.R, s.ID)
	if err != nil {
		return err
	}
	v.CanRoll = h.Deploy != nil && s.State == "active" && !s.Retiring() && h.Deploy.CanRollBack(ctx, s.ID)
	for _, d := range deps {
		stateKey := cmp.Or(map[string]string{"succeeded": "servers.dep.state.succeeded", "failed": "servers.dep.state.failed"}[d.State], "servers.dep.state.running")
		row := stackDeployment{
			Time: loc.Time(d.StartedAt.Time), Kind: i18n.T(ctx, "servers.dep.kind."+d.Kind),
			Result: i18n.T(ctx, stateKey), Version: vlabel(d.TemplateVersion), State: d.State,
			Current: ok && d.ID == cur.ID, Error: d.Error, JobHref: pick(d.JobID.Valid, "/jobs/"+i64(d.JobID.Int64), ""),
		}
		if d.Uploaded {
			row.Result += " · " + loc.N("servers.dep.files", int64(d.FilesChanged))
			if _, has, err := store.PreviousUploading(ctx, h.Store.DB.R, s.ID, d.ID); err != nil {
				return err
			} else if has && d.State == "succeeded" && s.State != "retired" {
				row.DiffHref = serverHref(s.ID) + "/stack/diff/" + i64(d.ID)
			}
		}
		v.History = append(v.History, row)
	}
	return web.Render(c, http.StatusOK, stackPage(h.shell(c, i18n.T(ctx, "servers.stack.title", i18n.Args{"name": s.Name}), "/servers"), v))
}

func (h *handler) stackFile(c *echo.Context, s store.Server) error {
	dep, err := h.loadDeployment(c, s)
	if err != nil {
		return err
	}
	p := strings.TrimPrefix(c.Param("*"), "/")
	files, err := h.openDeployedFiles(c.Request().Context(), dep.ID, nil)
	if err != nil {
		return err
	}
	b, ok := files[p]
	if !ok {
		return echo.ErrNotFound
	}
	web.NoStore(c)
	return web.Render(c, http.StatusOK, stackCode(p, ui.Highlight(p, b), false, ""))
}

type stackDiffView struct {
	serverView
	Dep, Prev store.Deployment
	From, To  string
	Diff      ui.DiffView
}

func (h *handler) stackDiff(c *echo.Context, s store.Server) error {
	dep, err := h.loadDeployment(c, s)
	if err != nil || !dep.Uploaded {
		return cmp.Or[error](err, echo.ErrNotFound)
	}
	ctx := c.Request().Context()
	prev, ok, err := store.PreviousUploading(ctx, h.Store.DB.R, s.ID, dep.ID)
	if err != nil || !ok {
		return cmp.Or[error](err, echo.ErrNotFound)
	}
	web.NoStore(c)
	oldMask, newMask, err := h.Deploy.DiffMaskers(ctx, s, prev, dep)
	if err != nil {
		return err
	}
	a, err := h.openDeployedFiles(ctx, prev.ID, &oldMask)
	if err != nil {
		return err
	}
	b, err := h.openDeployedFiles(ctx, dep.ID, &newMask)
	if err != nil {
		return err
	}
	dv, _ := buildDiffView(ctx, a, b, c.QueryParam("view") == "split")
	label := func(d store.Deployment) string {
		return i18n.T(ctx, "servers.dep.kind."+d.Kind) + " " + vlabel(d.TemplateVersion)
	}
	v := stackDiffView{h.headView(ctx, s), dep, prev, label(prev), label(dep), dv}
	return web.Render(c, http.StatusOK, stackDiffPage(h.shell(c, i18n.T(ctx, "servers.stack.diff.title", i18n.Args{"name": s.Name}), "/servers"), v))
}
