package pages

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/labstack/echo/v5"
	"github.com/tikhonp/proxier/internal/modules/routing/catalog"
	"github.com/tikhonp/proxier/internal/modules/routing/services"
	"github.com/tikhonp/proxier/internal/modules/routing/snapshot"
	"github.com/tikhonp/proxier/internal/platform/i18n"
	"github.com/tikhonp/proxier/internal/platform/ui"
	"github.com/tikhonp/proxier/internal/platform/web"
)

const (
	searchPath   = "/routing/search"
	previewNames = 200
)

type resultRow struct {
	Selector, Line, Kind, Lists, PreviewHref, AddHref, AddLabel string
}

type searchView struct {
	Q, Source, Kind, Portal string
	Status, Empty, Band     string
	Failing                 []string
	Chips                   []ui.Chip
	Kinds, Portals          []ui.FilterOption
	Rows                    []resultRow
	More, NoMatch           string
	Discover, DiscoverHref  string
	Preview                 *previewView
}

type previewView struct {
	Selector, Line, Err string
	Counts              []string
	Names               []domEntry
	More                string
	Skipped             []snapshot.Skipped
	AddHref, AddNote    string
	OpenHref, CloseHref string
}

func (h *handler) search(c *echo.Context) error {
	ctx := c.Request().Context()
	v, q, err := h.searchView(c)
	if err != nil {
		return err
	}
	if sel := c.QueryParam("selector"); sel != "" {
		p := h.previewOf(ctx, sel, q.Href(searchPath))
		v.Preview = &p
	}
	return renderPage(h, c, http.StatusOK, i18n.T(ctx, "catalog.title"), searchPath, searchPage, v)
}

func (h *handler) searchView(c *echo.Context) (searchView, web.Query, error) {
	ctx, loc := c.Request().Context(), i18n.From(c.Request().Context())
	v := searchView{
		Q:      strings.TrimSpace(c.QueryParam("q")),
		Source: oneOf(c.QueryParam("source"), "v2fly", "iplist"),
		Kind:   oneOf(c.QueryParam("kind"), "list", "site", "group"),
		Portal: oneOf(c.QueryParam("portal"), "main", "beta", "russia"),
	}
	q := web.NewQuery("q", v.Q, "source", v.Source, "kind", v.Kind, "portal", v.Portal)
	if err := h.catalogStatus(ctx, &v); err != nil {
		return v, q, err
	}
	if id := web.QueryID(c, "queued"); id > 0 {
		v.Band = i18n.T(ctx, "catalog.queued_band", i18n.Args{"job": id})
	}
	v2, ip, err := h.Catalog.Matches(ctx, catalog.Query{Q: v.Q})
	if err != nil {
		return v, q, err
	}
	chip := func(label, source string) ui.Chip {
		return ui.Chip{Label: label, Href: q.With("source", source).Href(searchPath), On: v.Source == source}
	}
	v.Chips = []ui.Chip{
		chip(i18n.T(ctx, "catalog.chip.all"), ""),
		chip(i18n.T(ctx, "catalog.chip.v2fly", i18n.Args{"n": v2}), "v2fly"),
		chip(i18n.T(ctx, "catalog.chip.iplist", i18n.Args{"n": ip}), "iplist"),
	}
	v.Kinds = []ui.FilterOption{
		{Value: "", Label: i18n.T(ctx, "catalog.kind.any")},
		{Value: "list", Label: i18n.T(ctx, "catalog.kind.list")},
		{Value: "group", Label: i18n.T(ctx, "catalog.kind.group")},
		{Value: "site", Label: i18n.T(ctx, "catalog.kind.site")},
	}
	v.Portals = []ui.FilterOption{
		{Value: "", Label: i18n.T(ctx, "catalog.portal.any")},
		{Value: "main", Label: "main"}, {Value: "beta", Label: "beta"}, {Value: "russia", Label: "russia"},
	}
	if v.Q == "" {
		return v, q, nil
	}
	results, more, err := h.Catalog.Search(ctx, catalog.Query{Q: v.Q, Source: v.Source, Kind: v.Kind, Portal: v.Portal, Scope: scope(ctx).Writable()})
	if err != nil {
		return v, q, err
	}
	allLists, err := h.writableLists(ctx)
	if err != nil {
		return v, q, err
	}
	v.Rows = mapSlice(results, func(r catalog.Result) resultRow { return resultRowOf(ctx, q, r, len(allLists)) })
	v.More = cond(more > 0, loc.N("catalog.more", int64(more)))
	if len(results) == 0 {
		v.NoMatch = i18n.T(ctx, "catalog.no_match", i18n.Args{"q": v.Q})
		v.Discover = discoverGuess(v.Q)
		v.DiscoverHref = discoverPath + "?website=" + url.QueryEscape(v.Discover)
	}
	return v, q, nil
}

func resultRowOf(ctx context.Context, q web.Query, r catalog.Result, listCount int) resultRow {
	loc := i18n.From(ctx)
	row := resultRow{Selector: r.Selector, Kind: i18n.T(ctx, "catalog.kind."+r.Kind), PreviewHref: q.With("selector", r.Selector).Href(searchPath)}
	var head string
	switch r.Kind {
	case "list":
		head = loc.N("catalog.line.list", int64(r.Domains))
	case "group":
		head = joinDot(loc.N("catalog.line.group", int64(r.Sites), i18n.Args{"domains": loc.Number(int64(r.Domains))}), r.Portal)
	case "site":
		head = joinDot(i18n.T(ctx, "catalog.line.site", i18n.Args{"group": r.Group}), r.Portal)
	}
	row.Line = joinDot(
		head,
		cond(r.Portal != "" && r.Portal != "main" && strings.Count(r.Selector, ":") == 2, i18n.T(ctx, "catalog.line.pinned", i18n.Args{"portal": r.Portal})),
		cond(!r.Selectable, i18n.T(ctx, "catalog.line.shadowed")),
		cond(r.Age > 36*time.Hour, i18n.N(ctx, "catalog.age", int64(r.Age/(24*time.Hour)))),
	)
	if r.Service != nil {
		row.Lists = strings.Join(r.Lists, ", ")
	}
	switch {
	case !r.Selectable, r.Service == nil && !writesAll(ctx):
	case r.Service == nil:
		row.AddHref, row.AddLabel = listPath+"/add?selector="+url.QueryEscape(r.Selector), "catalog.add"
	case len(r.Lists) < listCount:
		row.AddHref, row.AddLabel = svcHref(r.Service.ID)+"/lists", "catalog.add_more"
	default:
		row.AddHref, row.AddLabel = svcHref(r.Service.ID), "catalog.open"
	}
	return row
}

func (h *handler) catalogStatus(ctx context.Context, v *searchView) error {
	loc := i18n.From(ctx)
	st, err := h.Catalog.Status(ctx)
	if err != nil {
		return err
	}
	var newest time.Time
	for _, s := range st {
		if s.RefreshedAt.After(newest) {
			newest = s.RefreshedAt
		}
		if s.Failures > 0 {
			v.Failing = append(v.Failing, i18n.T(ctx, "catalog.status.failing", i18n.Args{
				"source": s.Source, "since": loc.ShortDate(s.FailingSince),
				"date": pick(!s.RefreshedAt.IsZero(), loc.ShortDate(s.RefreshedAt), "—"),
			}))
		}
	}
	at, _ := h.Settings.Get(ctx, "routing.catalog_at")
	v.Status = joinDot(i18n.T(ctx, "catalog.status"), cond(!newest.IsZero(), i18n.T(ctx, "catalog.status.refreshed", i18n.Args{"time": loc.Time(newest)})))
	v.Empty = cond(newest.IsZero(), i18n.T(ctx, "catalog.empty", i18n.Args{"at": at}))
	return nil
}

func (h *handler) preview(c *echo.Context) error {
	sel := strings.TrimSpace(c.QueryParam("selector"))
	if !web.HTMX(c) {
		return web.Redirect(c, searchPath+"?"+c.QueryParams().Encode())
	}
	if sel == "" {
		return c.HTML(http.StatusOK, "")
	}
	return web.Render(c, http.StatusOK, previewDrawer(h.previewOf(c.Request().Context(), sel, "")))
}

func (h *handler) previewOf(ctx context.Context, sel, closeHref string) previewView {
	loc := i18n.From(ctx)
	v := previewView{Selector: sel, CloseHref: closeHref}
	p, err := h.Services.Preview(ctx, sel)
	var ee *services.EmptyResolveError
	if err != nil && !errors.As(err, &ee) {
		msg, ok := selectorError(ctx, sel, err)
		if !ok {
			msg = i18n.T(ctx, "services.err.fetch", i18n.Args{"error": err.Error()})
		}
		v.Err = msg
		return v
	}
	if err == nil {
		v.Selector = p.Stored()
	}
	set := p.Resolved.Set
	if it, serr := h.Services.BySelector(ctx, v.Selector); serr == nil {
		names, _ := h.Services.ListsOf(ctx, it.ID, scope(ctx))
		v.Line = i18n.T(ctx, "catalog.preview.service", i18n.Args{"tag": it.Tag, "lists": inLists(ctx, names)})
		v.OpenHref = svcHref(it.ID)
	} else {
		v.Line = i18n.T(ctx, "catalog.preview.new")
		if err == nil && writesAll(ctx) {
			v.AddHref = listPath + "/add?selector=" + url.QueryEscape(v.Selector)
			v.AddNote = i18n.T(ctx, "catalog.preview.creates", i18n.Args{"tag": p.Tag})
		}
	}
	v.Counts = []string{
		i18n.T(ctx, "catalog.preview.suffix", i18n.Args{"n": loc.Number(int64(len(set.Suffix)))}),
		i18n.T(ctx, "catalog.preview.exact", i18n.Args{"n": loc.Number(int64(len(set.Exact)))}),
		loc.N("services.skipped_n", int64(len(set.Skipped))),
	}
	v.Names, v.More = capDomains(ctx, set.Suffix, set.Exact, previewNames)
	v.Skipped = set.Skipped
	if ee != nil {
		v.Err, _ = selectorError(ctx, sel, err)
	}
	return v
}

func (h *handler) catalogRefresh(c *echo.Context) error {
	id, err := h.Catalog.RefreshNow(c.Request().Context(), web.ActorOf(c))
	if err != nil {
		return err
	}
	return web.Redirect(c, web.NewQuery("queued", i64(id), "q", strings.TrimSpace(c.FormValue("q"))).Href(searchPath))
}

func previewURL(sel string) string { return searchPath + "/preview?selector=" + url.QueryEscape(sel) }

func discoverGuess(q string) string {
	q = strings.ToLower(strings.TrimSpace(q))
	return pick(strings.Contains(q, "."), q, q+".com")
}
