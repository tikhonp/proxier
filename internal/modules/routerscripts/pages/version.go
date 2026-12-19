package pages

import (
	"errors"
	"net/http"

	"github.com/labstack/echo/v5"
	"github.com/tikhonp/proxier/internal/modules/routerscripts/params"
	"github.com/tikhonp/proxier/internal/modules/routerscripts/scripts"
	"github.com/tikhonp/proxier/internal/platform/i18n"
	"github.com/tikhonp/proxier/internal/platform/ui"
	"github.com/tikhonp/proxier/internal/platform/web"
)

type versionView struct {
	S        scripts.Script
	V        scripts.Version
	Info     string
	Lines    []ui.CodeLine
	Panel    panelView
	Others   []int
	DiffFrom int
}

func (h *handler) version(c *echo.Context, s scripts.Script, ver scripts.Version) error {
	ctx := c.Request().Context()
	lines := ui.Highlight(s.Slug+".rsc", []byte(ver.Body))
	var unlined []params.Finding
	for _, f := range ver.Warnings.V {
		if f.Line >= 1 && f.Line <= len(lines) {
			lines[f.Line-1].Marks = append(lines[f.Line-1].Marks, ui.CodeMark{Severity: f.Severity, Text: findingText(ctx, f)})
		} else {
			unlined = append(unlined, f)
		}
	}
	v := versionView{
		S: s, V: ver, Lines: lines, Panel: makePanel(ctx, params.Parse([]byte(ver.Body)), unlined, s.ID, false), DiffFrom: ver.Number - 1,
		Info: i18n.T(ctx, "scripts.version.published", i18n.Args{"day": i18n.From(ctx).Date(ver.PublishedAt.Time), "by": web.ActorName(ctx, ver.PublishedBy)}),
	}
	if ver.Current {
		v.Info += " · " + i18n.T(ctx, "scripts.version.current")
	}
	vs, err := h.Scripts.Versions(ctx, s.ID)
	if err != nil {
		return err
	}
	for _, o := range vs {
		if o.Number != ver.Number {
			v.Others = append(v.Others, o.Number)
		}
	}
	if v.DiffFrom == 0 && len(v.Others) > 0 {
		v.DiffFrom = v.Others[0]
	}
	title := s.Name + " v" + itoa(ver.Number)
	return web.Render(c, http.StatusOK, versionPage(h.shell(c, title, ListPath), v, title))
}

func (h *handler) makeCurrent(c *echo.Context, s scripts.Script, ver scripts.Version) error {
	if err := h.Scripts.MakeCurrent(c.Request().Context(), s.ID, ver.Number, web.ActorOf(c)); err != nil {
		return web.NotFound(err, scripts.ErrNotFound, scripts.ErrNoVersion)
	}
	return web.Redirect(c, ScriptHref(s.ID)+"?current="+itoa(ver.Number))
}

type diffOption struct{ Value, Label string }

type diffView struct {
	S               scripts.Script
	From, To, Title string
	Split, Same     bool
	Options         []diffOption
	Diff            ui.DiffView
}

func (h *handler) diff(c *echo.Context, s scripts.Script) error {
	ctx, from, to := c.Request().Context(), c.QueryParam("from"), c.QueryParam("to")
	d, derr := h.Scripts.Draft(ctx, s.ID)
	if derr != nil && !errors.Is(derr, scripts.ErrNoDraft) {
		return derr
	}
	if from == "" && to == "" {
		switch {
		case derr == nil && d.BasedOn > 0:
			from, to = itoa(d.BasedOn), scripts.DraftRef
		case s.Current > 1:
			from, to = itoa(s.Current-1), itoa(s.Current)
		case s.Current == 1:
			from, to = "1", "1"
		default:
			from, to = scripts.DraftRef, scripts.DraftRef
		}
	}
	unified, err := h.Scripts.Diff(ctx, s.ID, from, to)
	if err != nil {
		return web.NotFound(err, scripts.ErrNotFound, scripts.ErrNoVersion, scripts.ErrNoDraft)
	}
	name := func(ref string) string {
		if ref == scripts.DraftRef {
			return i18n.T(ctx, "scripts.diff.draft")
		}
		return "v" + ref
	}
	split := c.QueryParam("view") == "split"
	v := diffView{
		S: s, From: from, To: to, Split: split, Same: unified == "",
		Title: i18n.T(ctx, "scripts.diff.title", i18n.Args{"name": s.Name, "from": name(from), "to": name(to)}),
		Diff:  ui.SingleFileDiff(s.Slug+".rsc", unified, split),
	}
	if derr == nil {
		v.Options = append(v.Options, diffOption{scripts.DraftRef, name(scripts.DraftRef)})
	}
	vs, err := h.Scripts.Versions(ctx, s.ID)
	if err != nil {
		return err
	}
	for _, o := range vs {
		v.Options = append(v.Options, diffOption{itoa(o.Number), "v" + itoa(o.Number)})
	}
	return web.Render(c, http.StatusOK, diffPage(h.shell(c, v.Title, ListPath), v))
}
