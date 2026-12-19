package pages

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/labstack/echo/v5"
	"github.com/tikhonp/proxier/internal/modules/routing/lists"
	"github.com/tikhonp/proxier/internal/modules/routing/mtvpn"
	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/i18n"
	"github.com/tikhonp/proxier/internal/platform/jobs"
	"github.com/tikhonp/proxier/internal/platform/ui"
	"github.com/tikhonp/proxier/internal/platform/web"
)

const importPath = "/routing/import"

func importHref(id int64) string { return importPath + "/" + i64(id) }

func (h *handler) registerImport(r web.Routes) {
	rtAll, loadImport := r.Area(access.Routing).At(access.LevelManageAll), entity("id", h.Import.Get, mtvpn.ErrNotFound)
	rtAll.GET(importPath, func(c *echo.Context) error {
		return web.Render(c, http.StatusOK, importPastePage(h.shell(c, i18n.T(c.Request().Context(), "mtvpn.title"), listsPath), "", ""))
	})
	rtAll.POST(importPath, h.importPreview)
	rtAll.GET(importPath+"/:id", with(loadImport, func(c *echo.Context, im mtvpn.Import) error {
		return h.renderImport(c, http.StatusOK, im, nil)
	}))
	rtAll.POST(importPath+"/:id", with(loadImport, h.importRun))
	rtAll.GET(importPath+"/:id/status", with(loadImport, func(c *echo.Context, im mtvpn.Import) error {
		if im.State != "running" {
			c.Response().Header().Set("HX-Refresh", "true")
		}
		v, err := h.importView(c.Request().Context(), im)
		if err != nil {
			return err
		}
		return web.Render(c, http.StatusOK, importProgress(v))
	}))
}

func srText(ctx context.Context, s string) string {
	if key, arg, ok := strings.Cut(s, ":"); ok && strings.HasPrefix(key, "mtvpn.") && i18n.From(ctx).Has(key) {
		return i18n.T(ctx, key, i18n.Args{"line": arg})
	}
	if i18n.From(ctx).Has(s) {
		return i18n.T(ctx, s)
	}
	return s
}

func (h *handler) importPreview(c *echo.Context) error {
	ctx := c.Request().Context()
	text, _, err := web.FormFileOrText(c, "file", "text", mtvpn.MaxFile)
	if err != nil {
		return err
	}
	id, err := h.Import.Preview(ctx, web.Who(ctx).Member, text, web.ActorOf(c))
	title := i18n.T(ctx, "mtvpn.title")
	if errs, ok := fieldErrs(ctx, err); ok {
		return web.Render(c, http.StatusUnprocessableEntity, importPastePage(h.shell(c, title, listsPath), text, errs["file"]))
	}
	var pe *mtvpn.ParseError
	if errors.As(err, &pe) {
		key := pick(pe.NoKey, "mtvpn.err.no_key", "mtvpn.err.not_kv")
		return web.Render(c, http.StatusUnprocessableEntity, importPastePage(h.shell(c, title, listsPath), text, i18n.T(ctx, key, i18n.Args{"line": pe.Line})))
	}
	if err != nil {
		return err
	}
	return web.Redirect(c, importHref(id))
}

type importView struct {
	Im                                                      mtvpn.Import
	Counts, Ignored, ListName, Button, Base, Totals, Config string
	Lists                                                   []lists.List
	Errs                                                    map[string]string
	Steps                                                   []ui.JobStep
}

func importRowStatus(ctx context.Context, r mtvpn.Row) (kind, text, problem string) {
	switch r.Status {
	case mtvpn.StatusNew:
		return "ok", i18n.T(ctx, "mtvpn.status.new"), ""
	case mtvpn.StatusExists:
		return "off", i18n.T(ctx, "mtvpn.status.exists"), ""
	default:
		return "broken", i18n.T(ctx, "mtvpn.status.invalid"), srText(ctx, r.Problem)
	}
}

func importRowOutcome(ctx context.Context, r mtvpn.Row) (kind, text, errText string) {
	switch r.Outcome {
	case mtvpn.Created, mtvpn.Reused, mtvpn.Converted:
		return "ok", i18n.T(ctx, "mtvpn.outcome."+r.Outcome), ""
	case mtvpn.Skipped:
		if r.Guard != nil {
			errText = i18n.T(ctx, "lists.err.guard", i18n.Args{"domain": r.Guard.Domain, "hostname": r.Guard.Hostname, "server": r.Guard.Server})
		}
		return "look", i18n.T(ctx, "mtvpn.outcome.skipped"), errText
	case mtvpn.Failed:
		return "broken", i18n.T(ctx, "mtvpn.outcome.failed"), srText(ctx, r.Error)
	}
	return "", "", ""
}

func (h *handler) importView(ctx context.Context, im mtvpn.Import) (importView, error) {
	loc, v := i18n.From(ctx), importView{Im: im}
	all, err := h.writableLists(ctx)
	if err != nil {
		return v, err
	}
	v.Lists = all
	for _, l := range all {
		if l.ID == im.ListID {
			v.ListName = l.Name
		}
	}
	byStatus, counts, ticked := map[string]int{}, map[string]int{}, 0
	for _, r := range im.Rows {
		byStatus[r.Status]++
		if r.Include {
			ticked++
		}
		if r.Outcome != "" {
			counts[r.Outcome]++
		}
	}
	fresh, exists := byStatus[mtvpn.StatusNew], byStatus[mtvpn.StatusExists]
	v.Counts = loc.N("mtvpn.counts", int64(len(im.Rows)), i18n.Args{"new": fresh, "exists": exists, "invalid": len(im.Rows) - fresh - exists})
	v.Ignored = cond(len(im.Ignored) > 0, i18n.T(ctx, "mtvpn.ignored", i18n.Args{"keys": strings.Join(im.Ignored, ", ")}))
	sr := im.Shadowrocket
	if sr.Offered {
		v.Base = loc.N("mtvpn.base.found", int64(sr.Lines))
	} else if sr.Problem != "" {
		v.Base = i18n.T(ctx, "mtvpn.base.problem", i18n.Args{"reason": srText(ctx, sr.Problem)})
	}
	v.Button = loc.N("mtvpn.import_button", int64(ticked), i18n.Args{"configs": loc.N("mtvpn.configs", pick(sr.Offered && sr.Create, int64(1), 0))})
	if im.JobID != 0 {
		steps, err := h.Jobs.Steps(ctx, im.JobID)
		if err != nil {
			return v, err
		}
		v.Steps = mapSlice(steps, func(st jobs.StepState) ui.JobStep {
			return ui.JobStep{Name: i18n.T(ctx, "job."+mtvpn.JobImport+".step."+st.Name), State: string(st.State), Kind: ui.JobStepKind(string(st.State))}
		})
	}
	v.Totals = i18n.T(ctx, "mtvpn.totals", i18n.Args{
		"created": counts[mtvpn.Created], "reused": counts[mtvpn.Reused], "converted": counts[mtvpn.Converted],
		"skipped": counts[mtvpn.Skipped] + counts[mtvpn.Failed],
	})
	switch sr.Outcome {
	case mtvpn.Created:
		v.Config = i18n.T(ctx, "mtvpn.config.created", i18n.Args{"name": sr.Name})
	case mtvpn.Failed:
		v.Config = i18n.T(ctx, "mtvpn.config.failed", i18n.Args{"name": sr.Name, "error": srText(ctx, sr.Error)})
	}
	return v, nil
}

func (h *handler) renderImport(c *echo.Context, status int, im mtvpn.Import, errs map[string]string) error {
	ctx := c.Request().Context()
	v, err := h.importView(ctx, im)
	if err != nil {
		return err
	}
	v.Errs = errs
	return renderPage(h, c, status, i18n.T(ctx, "mtvpn.title"), listsPath, importStepPage, v)
}

func (h *handler) importRun(c *echo.Context, im mtvpn.Import) error {
	ctx := c.Request().Context()
	form, err := c.FormValues()
	if err != nil {
		return err
	}
	ch := mtvpn.Choices{
		Include: map[int]bool{}, Convert: map[int]bool{}, ListID: web.FormID(c, "list"),
		CreateConfig: c.FormValue("config_create") == "1", ConfigName: c.FormValue("config_name"), ConfigList: web.FormID(c, "config_list"),
	}
	for _, s := range form["include"] {
		if i, err := strconv.Atoi(s); err == nil {
			ch.Include[i] = true
		}
	}
	for i := range im.Rows {
		if c.FormValue("convert."+strconv.Itoa(i)) == "1" {
			ch.Convert[i] = true
		}
	}
	_, err = h.Import.Run(ctx, im.ID, scope(ctx), ch, web.ActorOf(c))
	if errs, ok := fieldErrs(ctx, err); ok {
		for i := range im.Rows {
			im.Rows[i].Include, im.Rows[i].Convert = ch.Include[i], ch.Convert[i]
		}
		im.Shadowrocket.Create, im.Shadowrocket.Name, im.Shadowrocket.ListID = ch.CreateConfig, ch.ConfigName, ch.ConfigList
		return h.renderImport(c, http.StatusUnprocessableEntity, im, errs)
	}
	if err != nil && !errors.Is(err, mtvpn.ErrNotPreview) {
		return err
	}
	return web.Redirect(c, importHref(im.ID))
}
