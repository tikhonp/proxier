// Package pages holds the routing module's handlers and templ files.
package pages

import (
	"cmp"
	"context"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/a-h/templ"
	"github.com/labstack/echo/v5"
	"github.com/tikhonp/proxier/internal/modules/routing/catalog"
	"github.com/tikhonp/proxier/internal/modules/routing/conf"
	"github.com/tikhonp/proxier/internal/modules/routing/discovery"
	"github.com/tikhonp/proxier/internal/modules/routing/lists"
	"github.com/tikhonp/proxier/internal/modules/routing/mtvpn"
	"github.com/tikhonp/proxier/internal/modules/routing/refresh"
	"github.com/tikhonp/proxier/internal/modules/routing/routers"
	"github.com/tikhonp/proxier/internal/modules/routing/selector"
	"github.com/tikhonp/proxier/internal/modules/routing/services"
	"github.com/tikhonp/proxier/internal/modules/routing/shadowrocket"
	sragent "github.com/tikhonp/proxier/internal/modules/routing/shadowrocket/agent"
	"github.com/tikhonp/proxier/internal/modules/routing/sources"
	"github.com/tikhonp/proxier/internal/modules/routing/store"
	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/agentapi"
	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/i18n"
	"github.com/tikhonp/proxier/internal/platform/jobs"
	"github.com/tikhonp/proxier/internal/platform/settings"
	"github.com/tikhonp/proxier/internal/platform/sshx"
	"github.com/tikhonp/proxier/internal/platform/ui"
	"github.com/tikhonp/proxier/internal/platform/web"
)

// Deps are what the pages use.
type Deps struct {
	Services          *services.Service
	Lists             *lists.Service
	Refresh           *refresh.Service
	Catalog           *catalog.Service
	Shadowrocket      *shadowrocket.Service
	ShadowrocketAgent *sragent.Service
	Import            *mtvpn.Service
	Routers           *routers.Service
	SSH               *sshx.SSH
	Discovery         *discovery.Service
	Jobs              *jobs.System
	Settings          *settings.Store
	DB                *db.DB
	Now               func() time.Time
}

type handler struct {
	Deps
	shell func(c *echo.Context, title, path string) ui.Shell
	forms agentapi.Forms // hand-off forms already posted
}

// Register adds the module's routes.
func Register(r web.Routes, d Deps) {
	rt := r.Area(access.Routing)
	rtAll := rt.At(access.LevelManageAll)
	h := &handler{Deps: d, shell: r.Shell}
	rt.View.GET(listPath, h.list)
	rtAll.GET(listPath+"/add", h.addPage)
	rtAll.POST(listPath, h.add)
	rt.Manage.GET(listPath+"/new", func(c *echo.Context) error {
		return web.Render(c, http.StatusOK, newPage(h.shell(c, i18n.T(c.Request().Context(), "services.new.title"), listPath), "", "", "", nil))
	})
	rt.Manage.POST(listPath+"/custom", h.create)
	rt.View.GET(listPath+"/:id", with(h.load, h.page))
	rt.View.GET(listPath+"/:id/domains", with(h.load, h.domains))
	rt.Manage.GET(listPath+"/:id/edit", with(h.loadCustom, h.editPage))
	rt.Manage.POST(listPath+"/:id/edit", with(h.loadCustom, h.edit))
	rtAll.GET(listPath+"/:id/switch", with(h.load, h.switchPage))
	rtAll.POST(listPath+"/:id/switch", with(h.load, h.switchPost))
	rt.View.GET(listPath+"/:id/snapshots/:snap", with(h.load, h.diff))
	rt.Manage.GET(listPath+"/:id/remove", with(h.loadToChange, func(c *echo.Context, it services.Item) error { return h.renderRemove(c, http.StatusOK, it, "") }))
	rt.Manage.POST(listPath+"/:id/remove", with(h.loadToChange, h.removePost))
	rtAll.POST(listPath+"/:id/refresh", postAct(h.load, func(c *echo.Context, it services.Item) (string, error) {
		id, err := h.Refresh.RefreshNow(c.Request().Context(), it.ID, web.ActorOf(c))
		if err = web.NotFound(err, services.ErrCustom); err != nil {
			return "", err
		}
		if c.FormValue("from") == "list" {
			return listPath + "?refreshed=" + url.QueryEscape(it.Tag), nil
		}
		return svcHref(it.ID) + "?refresh=" + i64(id), nil
	}))
	rt.View.GET(listPath+"/:id/source", with(h.load, h.sourceArea))
	rtAll.POST(listPath+"/:id/snapshots/:snap/accept", h.decide(h.Refresh.Accept, "accepted"))
	rtAll.POST(listPath+"/:id/snapshots/:snap/dismiss", h.decide(h.Refresh.Dismiss, "dismissed"))
	rtAll.POST(listsPath+"/:id/refresh", postAct(h.loadList, func(c *echo.Context, l lists.List) (string, error) {
		n, err := h.Refresh.RefreshList(c.Request().Context(), l.ID, web.ActorOf(c))
		return listHref(l.ID) + "?refreshing=" + strconv.Itoa(n), web.NotFound(err, lists.ErrNotFound)
	}))
	rt.View.GET(searchPath, h.search)
	rt.View.GET(searchPath+"/preview", h.preview)
	rtAll.POST("/routing/catalog/refresh", h.catalogRefresh)
	web.RegisterSettingsSection(r.Area(access.Settings).Manage, web.SettingsSectionConfig{
		Store: d.Settings, Routes: r, Section: conf.Section.Name, Slug: "routing",
		TitleKey: "settings.routing", NoteKey: "routing.settings.note",
		Groups: func(ctx context.Context) []ui.SettingsGroup {
			return []ui.SettingsGroup{
				{Title: i18n.T(ctx, "routing.settings.refresh"), Keys: []string{conf.RefreshAt, conf.ShrinkMin, conf.ShrinkPct}},
				{Title: i18n.T(ctx, "routing.settings.catalog"), Keys: []string{conf.CatalogAt, conf.GitHubToken}},
				{Title: i18n.T(ctx, "routing.settings.routers"), Note: i18n.T(ctx, "routing.settings.routers.note"),
					Keys: []string{conf.SyncDelay, conf.DriftEvery, conf.DriftRepair}},
			}
		},
	})
	h.registerLists(r)
	h.registerShadowrocket(r)
	h.registerImport(r)
	h.registerRouters(r)
	h.registerDiscover(r)
}

const (
	listPath = "/routing/services"
	perPage  = 50
)

func svcHref(id int64) string                { return listPath + "/" + i64(id) }
func i64(n int64) string                     { return strconv.FormatInt(n, 10) }
func scope(ctx context.Context) access.Scope { return web.Scope(ctx, access.Routing) }
func writesAll(ctx context.Context) bool     { return lists.WritesAll(scope(ctx)) }

func renderPage[V any](h *handler, c *echo.Context, status int, title, nav string, page func(ui.Shell, V) templ.Component, v V) error {
	return web.Render(c, status, page(h.shell(c, title, nav), v))
}

func with[T any](load func(*echo.Context) (T, error), fn func(*echo.Context, T) error) echo.HandlerFunc {
	return func(c *echo.Context) error {
		v, err := load(c)
		if err != nil {
			return err
		}
		return fn(c, v)
	}
}

func postAct[T any](load func(*echo.Context) (T, error), run func(*echo.Context, T) (string, error)) echo.HandlerFunc {
	return with(load, func(c *echo.Context, v T) error {
		to, err := run(c, v)
		if err != nil {
			return err
		}
		return web.Redirect(c, to)
	})
}

func entity[T any](param string, get func(context.Context, int64, access.Scope) (T, error), notFound error) func(*echo.Context) (T, error) {
	return func(c *echo.Context) (T, error) { return loadEntity(c, param, get, notFound) }
}

func writable[T any](get func(context.Context, int64, access.Scope) (T, error), owner func(T) int64, notFound error) func(*echo.Context) (T, error) {
	return func(c *echo.Context) (T, error) { return loadWritable(c, get, owner, notFound) }
}

func loadEntity[T any](c *echo.Context, param string, get func(context.Context, int64, access.Scope) (T, error), notFound error) (T, error) {
	var zero T
	id, err := web.ParamID(c, param)
	if err != nil {
		return zero, err
	}
	ctx := c.Request().Context()
	v, err := get(ctx, id, scope(ctx))
	return v, web.NotFound(err, notFound)
}

func loadWritable[T any](c *echo.Context, get func(context.Context, int64, access.Scope) (T, error), owner func(T) int64, notFound error) (T, error) {
	v, err := loadEntity(c, "id", get, notFound)
	if err != nil {
		return v, err
	}
	return v, web.MustWrite(c.Request().Context(), access.Routing, owner(v))
}

func fieldErrs(ctx context.Context, err error) (map[string]string, bool) {
	var fe store.FieldErrors
	if errors.As(err, &fe) {
		return web.TranslateErrors(ctx, fe), true
	}
	return nil, false
}

func firstErr(errs map[string]string) string {
	for _, msg := range errs {
		return msg
	}
	return ""
}

func oneOf(v string, allowed ...string) string {
	if slices.Contains(allowed, v) {
		return v
	}
	return ""
}

func firstComma(p map[string]any) string {
	ch, _ := p["changes"].(string)
	first, _, _ := strings.Cut(ch, ", ")
	return first
}

func (h *handler) recentActivity(ctx context.Context, subj events.Subject, name, updatedType string, keyOf func(map[string]any) string) ([]ui.EventLine, error) {
	return web.RecentActivity(ctx, h.DB.R, subj, name, 10, func(e events.Event, _ i18n.Args) (string, string) {
		if e.Type == updatedType {
			return keyOf(e.Payload), ""
		}
		return "", ""
	})
}

func (h *handler) load(c *echo.Context) (services.Item, error) {
	return loadEntity(c, "id", h.Services.Get, services.ErrNotFound)
}

func (h *handler) loadToChange(c *echo.Context) (services.Item, error) {
	return loadWritable(c, h.Services.Get, func(x services.Item) int64 { return x.OwnerID }, services.ErrNotFound)
}

func (h *handler) writableLists(ctx context.Context) ([]lists.List, error) {
	return h.Lists.All(ctx, scope(ctx).Writable())
}

func (h *handler) defaultListID(ctx context.Context) (int64, error) {
	def, err := h.Lists.Default(ctx)
	if err != nil || !scope(ctx).Writable().Reads(def.OwnerID) {
		return 0, err
	}
	return def.ID, nil
}

func membershipNames(ms []lists.Membership) []string {
	return mapSlice(ms, func(m lists.Membership) string { return m.List.Name })
}

func queryBand(c *echo.Context, flags ...[2]string) string {
	ctx := c.Request().Context()
	for _, f := range flags {
		if c.QueryParam(f[0]) == "1" {
			return i18n.T(ctx, f[1])
		}
	}
	return ""
}

func crumbsOf(rootLabel, rootHref string, id int64, itemHref, name, last string) []ui.Crumb {
	out := []ui.Crumb{{Label: rootLabel, Href: rootHref}}
	if id != 0 {
		out = append(out, ui.Crumb{Label: name, Href: cond(last != "", itemHref)})
	}
	if last != "" {
		out = append(out, ui.Crumb{Label: last})
	}
	return out
}

func svcCrumbs(ctx context.Context, id int64, tag, last string) []ui.Crumb {
	return crumbsOf(i18n.T(ctx, "services.title"), listPath, id, svcHref(id), tag, last)
}
func listCrumbs(ctx context.Context, id int64, name, last string) []ui.Crumb {
	return crumbsOf(i18n.T(ctx, "lists.title"), listsPath, id, listHref(id), name, last)
}
func routerCrumbs(ctx context.Context, id int64, name, last string) []ui.Crumb {
	return crumbsOf(i18n.T(ctx, "routers.title"), routersPath, id, routerHref(id), name, last)
}
func srCrumbs(ctx context.Context, id int64, name, last string) []ui.Crumb {
	return crumbsOf(i18n.T(ctx, "shadowrocket.title"), srPath, id, srHref(id), name, last)
}

type domEntry struct {
	Name  string
	Exact bool
}

func sortedDomains(suffix, exact []string) []domEntry {
	out := make([]domEntry, 0, len(suffix)+len(exact))
	for _, n := range suffix {
		out = append(out, domEntry{Name: n})
	}
	for _, n := range exact {
		out = append(out, domEntry{Name: n, Exact: true})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

func kindWord(ctx context.Context, exact bool) string {
	return i18n.T(ctx, pick(exact, "services.kind.exact", "services.kind.suffix"))
}

func quoted(err error) string {
	s := err.Error()
	if i, j := strings.IndexByte(s, '\''), strings.LastIndexByte(s, '\''); i >= 0 && j > i {
		return s[i+1 : j]
	}
	return ""
}

var simpleSelErrs = []struct {
	target error
	key    string
}{
	{selector.ErrEmpty, "services.err.empty"}, {selector.ErrBadURL, "services.err.bad_url"},
	{selector.ErrBadName, "services.err.bad_name"}, {selector.ErrBadTag, "services.err.bad_tag"},
	{sources.ErrTooBig, "services.err.too_big"}, {context.DeadlineExceeded, "services.err.timeout"},
}

func selectorError(ctx context.Context, raw string, err error) (string, bool) {
	for _, e := range simpleSelErrs {
		if errors.Is(err, e.target) {
			return i18n.T(ctx, e.key), true
		}
	}
	var (
		tt *services.SwitchTagError
		ue *sources.UnreachableError
		he *sources.HTTPError
		ie *sources.IncludeError
		ee *services.EmptyResolveError
	)
	switch {
	case errors.Is(err, selector.ErrUnknownPortal):
		return i18n.T(ctx, "services.err.portal", i18n.Args{"portal": quoted(err)}), true
	case errors.Is(err, selector.ErrUnknownSource):
		return i18n.T(ctx, "services.err.source", i18n.Args{"source": quoted(err)}), true
	case errors.As(err, &tt):
		return i18n.T(ctx, "services.err.switch_tag", i18n.Args{"selector": strings.TrimSpace(raw), "got": tt.Got, "want": tt.Want}), true
	case errors.As(err, &ee):
		return i18n.N(ctx, "services.err.empty_resolve", int64(ee.Skipped), i18n.Args{"selector": ee.Selector}), true
	case errors.As(err, &ue):
		if len(ue.Missed) == 0 {
			return i18n.T(ctx, "services.err.unreachable", i18n.Args{"unreachable": strings.Join(ue.Unreachable, ", ")}), true
		}
		return i18n.T(ctx, "services.err.missed_unreachable", i18n.Args{"missed": strings.Join(ue.Missed, ", "), "unreachable": strings.Join(ue.Unreachable, ", ")}), true
	case errors.As(err, &ie):
		return i18n.T(ctx, "services.err.fetch", i18n.Args{"error": ie.Error()}), true
	case errors.Is(err, sources.ErrNotFound):
		sel, _ := selector.Parse(raw)
		if sel.Source == selector.V2fly {
			return i18n.T(ctx, "services.err.v2fly_missing", i18n.Args{"name": sel.Name}), true
		}
		return i18n.T(ctx, "services.err.iplist_missing", i18n.Args{"portals": cmp.Or(sel.Portal, strings.Join(selector.Portals, ", "))}), true
	case errors.As(err, &he):
		return i18n.T(ctx, "services.err.http", i18n.Args{"url": he.URL, "status": he.Status}), true
	case ctx.Err() != nil:
		return "", false
	}
	return i18n.T(ctx, "services.err.fetch", i18n.Args{"error": err.Error()}), true
}

func sourceWord(ctx context.Context, it services.Item) string {
	if it.Source != selector.Custom {
		return it.Selector
	}
	return i18n.T(ctx, pick(it.Origin != "", "services.custom_from."+it.Origin, "services.custom"))
}

func andList(ctx context.Context, names []string) string {
	if len(names) <= 1 {
		return strings.Join(names, "")
	}
	return strings.Join(names[:len(names)-1], ", ") + " " + i18n.T(ctx, "services.and") + " " + names[len(names)-1]
}

func inLists(ctx context.Context, names []string) string {
	if len(names) == 0 {
		return i18n.T(ctx, "services.in_no_list")
	}
	return i18n.T(ctx, "services.in_lists", i18n.Args{"lists": andList(ctx, names)})
}

func pageOf(c *echo.Context) int { return max(web.QueryInt(c, "page"), 1) }

func joinDot(parts ...string) string {
	var out []string
	for _, p := range parts {
		if p != "" {
			out = append(out, p)
		}
	}
	return strings.Join(out, " · ")
}

func saveResult(c *echo.Context, err error, to string, onErr func(map[string]string) error) error {
	if errs, ok := fieldErrs(c.Request().Context(), err); ok {
		return onErr(errs)
	}
	if err != nil {
		return err
	}
	return web.Redirect(c, to)
}

func mapSlice[T, U any](xs []T, fn func(T) U) []U {
	out := make([]U, len(xs))
	for i, x := range xs {
		out[i] = fn(x)
	}
	return out
}

func pick[T any](ok bool, a, b T) T {
	if ok {
		return a
	}
	return b
}

func cond(ok bool, s string) string { return pick(ok, s, "") }

func pagerOf(ctx context.Context, total, p int, base string, q web.Query) (from, to int, info, prev, next string) {
	from = min((p-1)*perPage, total)
	to = min(from+perPage, total)
	if total > 0 {
		info = i18n.T(ctx, "services.pager", i18n.Args{"from": from + 1, "to": to, "n": total})
	}
	if to < total {
		next = q.With("page", strconv.Itoa(p+1)).Href(base)
	}
	if p > 1 && from > 0 {
		prev = q.With("page", strconv.Itoa(p-1)).Href(base)
	}
	return from, to, info, prev, next
}
