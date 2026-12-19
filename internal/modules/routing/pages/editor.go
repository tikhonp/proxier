package pages

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/labstack/echo/v5"
	"github.com/tikhonp/proxier/internal/modules/routing/domain"
	"github.com/tikhonp/proxier/internal/modules/routing/lists"
	"github.com/tikhonp/proxier/internal/modules/routing/own"
	"github.com/tikhonp/proxier/internal/modules/routing/selector"
	"github.com/tikhonp/proxier/internal/modules/routing/services"
	"github.com/tikhonp/proxier/internal/platform/i18n"
	"github.com/tikhonp/proxier/internal/platform/web"
)

type edRow struct {
	N                       int
	Domain, Note, Err, Hint string
	Exact, New, Taken       bool
}

type reportView struct {
	Line    string
	Lines   []string
	Addable int
	Preview bool
}

type editorView struct {
	It                     services.Item
	Name, Tag, Description string
	Rows                   []edRow
	Paste                  string
	Report                 *reportView
	Errs                   map[string]string
	Status, Footer, Guard  string
}

func editorRows(rows []services.DomainRow, saved map[string]bool) []edRow {
	out := make([]edRow, len(rows))
	for i, r := range rows {
		d := strings.TrimSpace(r.Domain)
		out[i] = edRow{N: i + 1, Domain: d, Exact: r.Exact, Note: r.Note, New: !saved[d]}
	}
	return out
}

func (h *handler) savedSet(ctx context.Context, id int64) (map[string]bool, []services.DomainRow, error) {
	rows, err := h.Services.CustomRows(ctx, id)
	if err != nil {
		return nil, nil, err
	}
	m := make(map[string]bool, len(rows))
	for _, r := range rows {
		m[r.Domain] = true
	}
	return m, rows, nil
}

func (h *handler) loadCustom(c *echo.Context) (services.Item, error) {
	it, err := h.loadToChange(c)
	if err == nil && it.Source != selector.Custom {
		return it, echo.ErrNotFound
	}
	return it, err
}

func (h *handler) editPage(c *echo.Context, it services.Item) error {
	saved, rows, err := h.savedSet(c.Request().Context(), it.ID)
	if err != nil {
		return err
	}
	return h.renderEditor(c, http.StatusOK, editorView{It: it, Name: it.Name, Tag: it.Tag, Description: it.Description, Rows: editorRows(rows, saved)})
}

func (h *handler) renderEditor(c *echo.Context, status int, v editorView) error {
	ctx, unsaved := c.Request().Context(), 0
	for _, r := range v.Rows {
		if r.New {
			unsaved++
		}
	}
	if err := h.coverHints(ctx, &v); err != nil {
		return err
	}
	v.Status = joinDot(i18n.T(ctx, "services.custom"), i18n.N(ctx, "services.editor.rows", int64(len(v.Rows))),
		cond(unsaved > 0, i18n.N(ctx, "services.editor.unsaved", int64(unsaved))))
	if web.HTMX(c) {
		return web.Render(c, http.StatusOK, editorForm(v))
	}
	return renderPage(h, c, status, i18n.T(ctx, "services.editor.title", i18n.Args{"tag": v.It.Tag}), listPath, editorPage, v)
}

func (h *handler) coverHints(ctx context.Context, v *editorView) error {
	ms, err := h.Lists.Memberships(ctx, v.It.ID, scope(ctx))
	if err != nil || len(ms) == 0 {
		return err
	}
	var targets []string
	for _, m := range ms {
		ts, err := h.Lists.Targets(ctx, m.List.ID)
		if err != nil {
			return err
		}
		for _, t := range ts {
			if t.Kind == "router" && !slices.Contains(targets, t.Name) {
				targets = append(targets, t.Name)
			}
		}
		view, err := h.Lists.View(ctx, m.List.ID, nil)
		if err != nil {
			return err
		}
		members := mapSlice(view.Members, func(mem lists.Member) own.Member {
			return own.Member{ServiceID: mem.Service.ID, Tag: mem.Service.Tag, Set: mem.Snapshot.Set}
		})
		for i := range v.Rows {
			r := &v.Rows[i]
			if r.Taken || r.Err != "" || r.Domain == "" {
				continue
			}
			name := strings.ToLower(r.Domain)
			if c, ok := own.Holder(name, r.Exact, members, v.It.ID); ok {
				r.Hint, r.Taken = i18n.T(ctx, "lists.editor.taken", i18n.Args{"tag": c.Tag, "list": m.List.Name}), true
			} else if r.Hint == "" {
				for _, c := range own.CoveredBy(name, r.Exact, members, v.It.ID) {
					if c.Via != name {
						r.Hint = i18n.T(ctx, "lists.editor.covered", i18n.Args{"tag": c.Tag, "list": m.List.Name})
						break
					}
				}
			}
		}
	}
	names := membershipNames(ms)
	v.Footer = pick(len(targets) > 0,
		i18n.T(ctx, "lists.editor.footer_routers", i18n.Args{"routers": andList(ctx, targets), "lists": andList(ctx, names)}),
		i18n.T(ctx, "lists.editor.footer", i18n.Args{"lists": andList(ctx, names)}))
	return nil
}

func formRows(c *echo.Context) []services.DomainRow {
	n, _ := strconv.Atoi(c.FormValue("rows"))
	n = min(max(n, 0), services.MaxRows+1000)
	out := make([]services.DomainRow, n)
	for i := range n {
		k := strconv.Itoa(i + 1)
		out[i] = services.DomainRow{Domain: c.FormValue("domain." + k), Exact: c.FormValue("match."+k) == "exact", Note: c.FormValue("note." + k)}
	}
	return out
}

func (h *handler) edit(c *echo.Context, it services.Item) error {
	ctx := c.Request().Context()
	saved, _, err := h.savedSet(ctx, it.ID)
	if err != nil {
		return err
	}
	rows, op := formRows(c), c.FormValue("op")
	v := editorView{It: it, Name: c.FormValue("name"), Tag: c.FormValue("tag"), Description: c.FormValue("description"), Paste: c.FormValue("paste")}
	switch {
	case op == "preview" || op == "add":
		next, rep := h.Services.Paste(v.Paste, rows)
		v.Report = report(ctx, rep)
		if op == "add" {
			rows, v.Paste = next, ""
		} else {
			v.Report.Preview, v.Report.Addable = true, len(rep.Added)
		}
	case strings.HasPrefix(op, "remove-"):
		if n, err := strconv.Atoi(strings.TrimPrefix(op, "remove-")); err == nil && n >= 1 && n <= len(rows) {
			rows = append(rows[:n-1], rows[n:]...)
		}
	default:
		res, err := h.Services.SaveCustom(ctx, it.ID, scope(ctx), services.Edit{Name: v.Name, Tag: v.Tag, Description: v.Description, Rows: rows}, web.ActorOf(c))
		var ge *lists.GuardError
		if errors.As(err, &ge) {
			v.Rows, v.Guard = editorRows(rows, saved), guardText(ctx, ge)
			return h.renderEditor(c, http.StatusUnprocessableEntity, v)
		}
		if errs, ok := fieldErrs(ctx, err); ok {
			v.Rows, v.Errs = editorRows(rows, saved), errs
			for i := range v.Rows {
				v.Rows[i].Err = errs["row."+strconv.Itoa(v.Rows[i].N)]
			}
			return h.renderEditor(c, http.StatusUnprocessableEntity, v)
		}
		if err != nil {
			return err
		}
		q := cond(res.Changed, "?saved=1"+cond(len(res.Report.Merged) > 0, "&merged="+strconv.Itoa(len(res.Report.Merged))))
		return web.Redirect(c, svcHref(it.ID)+q)
	}
	v.Rows = editorRows(rows, saved)
	return h.renderEditor(c, http.StatusOK, v)
}

func report(ctx context.Context, r services.Report) *reportView {
	loc := i18n.From(ctx)
	v := &reportView{Line: "+" + loc.N("services.paste.added", int64(len(r.Added))) + " · " +
		loc.N("services.paste.merged", int64(len(r.Merged))) + " · " + loc.N("services.paste.refused", int64(len(r.Refused)))}
	for _, m := range r.Merged {
		v.Lines = append(v.Lines, i18n.T(ctx, "services.paste.duplicate", i18n.Args{"name": m}))
	}
	for _, p := range r.Punycode {
		v.Lines = append(v.Lines, i18n.T(ctx, "services.paste.punycode", i18n.Args{"unicode": p.Unicode, "name": p.Domain}))
	}
	for _, f := range r.Refused {
		v.Lines = append(v.Lines, i18n.T(ctx, "services.paste.refused_line", i18n.Args{"line": f.Line, "reason": i18n.T(ctx, f.Reason)}))
	}
	return v
}

func edUnicode(d string) string { return domain.Unicode(d) }
