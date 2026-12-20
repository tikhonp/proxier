// Package pages holds the routing module's handlers and templ files.
package pages

import (
	"cmp"
	"context"
	"errors"
	"maps"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/a-h/templ"
	"github.com/labstack/echo/v5"
	"github.com/tikhonp/proxier/internal/modules/routing/catalog"
	"github.com/tikhonp/proxier/internal/modules/routing/conf"
	"github.com/tikhonp/proxier/internal/modules/routing/discovery"
	"github.com/tikhonp/proxier/internal/modules/routing/domain"
	"github.com/tikhonp/proxier/internal/modules/routing/lists"
	"github.com/tikhonp/proxier/internal/modules/routing/mihomo"
	"github.com/tikhonp/proxier/internal/modules/routing/mtvpn"
	"github.com/tikhonp/proxier/internal/modules/routing/own"
	"github.com/tikhonp/proxier/internal/modules/routing/refresh"
	"github.com/tikhonp/proxier/internal/modules/routing/routers"
	"github.com/tikhonp/proxier/internal/modules/routing/selector"
	"github.com/tikhonp/proxier/internal/modules/routing/services"
	"github.com/tikhonp/proxier/internal/modules/routing/shadowrocket"
	sragent "github.com/tikhonp/proxier/internal/modules/routing/shadowrocket/agent"
	"github.com/tikhonp/proxier/internal/modules/routing/snapshot"
	"github.com/tikhonp/proxier/internal/modules/routing/sources"
	"github.com/tikhonp/proxier/internal/modules/routing/store"
	"github.com/tikhonp/proxier/internal/modules/subscriptions"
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
	Mihomo            *mihomo.Service
	Links             subscriptions.LinkIssuer
	Import            *mtvpn.Service
	Routers           *routers.Service
	SSH               *sshx.SSH
	Discovery         *discovery.Service
	Jobs              *jobs.System
	Settings          *settings.Store
	DB                *db.DB
	Now               func() time.Time
}

type (
	handler struct {
		Deps
		shell func(c *echo.Context, title, path string) ui.Shell
		forms agentapi.Forms
	}
	A        = i18n.Args
	domEntry struct {
		Name  string
		Exact bool
	}
	errKey struct {
		err error
		key string
	}
)

const (
	listPath     = "/routing/services"
	searchPath   = "/routing/search"
	discoverPath = "/routing/discover"
	perPage      = 50
	bandNames    = 20
	previewNames = 200
	diffMax      = 500
)

var (
	sourceFilters = []string{"", "v2fly", "iplist", "url", "custom"}
	stateFilters  = []string{store.StateOK, store.StateWaiting, store.StateFailing}
	stateKinds    = map[string]string{store.StateWaiting: "look", store.StateFailing: "broken"}
	snapKinds     = map[string]string{"accepted": "ok", "rejected": "look"}
	runStateKinds = map[string]string{discovery.Queued: "unknown", discovery.Running: "running", discovery.Failed: "broken"}
)

// Register adds the module's routes.
func Register(r web.Routes, d Deps) {
	h, rt, rtAll := &handler{Deps: d, shell: r.Shell}, r.Area(access.Routing), r.Area(access.Routing).At(access.LevelManageAll)
	h.registerServicesAndSearch(rt, rtAll)
	h.registerLists(rt, rtAll)
	h.registerTargets(rt)
	h.registerMihomo(rt)
	web.RegisterSettingsSection(r.Area(access.Settings).Manage, web.SettingsSectionConfig{
		Store: d.Settings, Routes: r, Section: conf.Section.Name, Slug: "routing", TitleKey: "settings.routing", NoteKey: "routing.settings.note",
		Groups: func(ctx context.Context) []ui.SettingsGroup {
			return []ui.SettingsGroup{
				{Title: tr(ctx, "routing.settings.refresh"), Keys: []string{conf.RefreshAt, conf.ShrinkMin, conf.ShrinkPct}},
				{Title: tr(ctx, "routing.settings.catalog"), Keys: []string{conf.CatalogAt, conf.GitHubToken}},
				{Title: tr(ctx, "routing.settings.routers"), Note: tr(ctx, "routing.settings.routers.note"), Keys: []string{conf.SyncDelay, conf.DriftEvery, conf.DriftRepair}},
			}
		},
	})
}

func tr(ctx context.Context, k string, a ...A) string         { return i18n.T(ctx, k, a...) }
func trN(ctx context.Context, k string, n int, a ...A) string { return i18n.N(ctx, k, int64(n), a...) }
func trIf(ctx context.Context, ok bool, k string, a ...A) string {
	if !ok {
		return ""
	}
	return tr(ctx, k, a...)
}
func svcHref(id int64) string                  { return listPath + "/" + i64(id) }
func runHref(id int64) string                  { return discoverPath + "/" + i64(id) }
func previewURL(sel string) string             { return searchPath + "/preview?selector=" + url.QueryEscape(sel) }
func i64(n int64) string                       { return strconv.FormatInt(n, 10) }
func scope(ctx context.Context) access.Scope   { return web.Scope(ctx, access.Routing) }
func writesAll(ctx context.Context) bool       { return lists.WritesAll(scope(ctx)) }
func pageOf(c *echo.Context) int               { return max(web.QueryInt(c, "page"), 1) }
func oneOf(v string, allowed ...string) string { return cond(slices.Contains(allowed, v), v) }
func cond(ok bool, s string) string            { return pick(ok, s, "") }
func attrIf(ok bool, k, v string) templ.Attributes {
	return pick(ok, templ.Attributes{k: v}, templ.Attributes{})
}
func kindWord(ctx context.Context, exact bool) string {
	return tr(ctx, pick(exact, "services.kind.exact", "services.kind.suffix"))
}
func membershipNames(ms []lists.Membership) []string {
	return mapSlice(ms, func(m lists.Membership) string { return m.List.Name })
}
func listOpts(all []lists.List) []ui.FilterOption {
	return mapSlice(all, func(l lists.List) ui.FilterOption { return ui.FilterOption{Value: i64(l.ID), Label: l.Name} })
}
func (h *handler) sh(c *echo.Context, nav, key string, a ...A) ui.Shell {
	return h.shell(c, tr(c.Request().Context(), key, a...), nav)
}
func (h *handler) writableLists(ctx context.Context) ([]lists.List, error) {
	return h.Lists.All(ctx, scope(ctx).Writable())
}
func guardText(ctx context.Context, ge *lists.GuardError) string {
	return tr(ctx, "lists.err.guard", A{"domain": ge.Domain, "hostname": ge.Hostname, "server": ge.Server, "list": ge.List, "service": ge.Service})
}
func actL(id, label, method, href, key string, kind ui.ActionKind, small bool) ui.Action {
	return ui.Action{ID: id, Label: label, Method: method, Href: href, Key: key, Kind: kind, Small: small}
}
func actG(id, href, key string, kind ui.ActionKind, small bool) ui.Action {
	return actL(id, id, "GET", href, key, kind, small)
}
func actP(id, href, key string, kind ui.ActionKind, small bool) ui.Action {
	return actL(id, id, "POST", href, key, kind, small)
}
func confirmAct(id, label, href string, kind ui.ActionKind, small bool, key string, strength int, title, body string) ui.Action {
	a := actL(id, label, "POST", href, key, kind, small)
	a.Confirm = &ui.Confirm{Strength: strength, Title: title, Body: body}
	return a
}
func pick[T any](ok bool, a, b T) T {
	if ok {
		return a
	}
	return b
}
func mapSlice[T, U any](xs []T, fn func(T) U) []U {
	out := make([]U, len(xs))
	for i, x := range xs {
		out[i] = fn(x)
	}
	return out
}
func matchErrKey(err error, table ...errKey) string {
	for _, e := range table {
		if errors.Is(err, e.err) {
			return e.key
		}
	}
	return ""
}
func hxGet(on bool, href, target, swap, every string) templ.Attributes {
	if !on {
		return nil
	}
	a := templ.Attributes{"hx-get": href, "hx-swap": swap}
	if target != "" {
		a["hx-target"] = target
	}
	if every != "" {
		a["hx-trigger"] = "every " + every
	}
	return a
}
func pollAttrs(on bool, href, every, target string) templ.Attributes {
	return hxGet(on, href, target, "outerHTML", every)
}
func ok0[T any](ep *error, fn func() (T, error)) (z T) {
	if *ep == nil {
		z, *ep = fn()
	}
	return z
}
func okC[T any](ep *error, fn func(context.Context) (T, error), ctx context.Context) (z T) {
	if *ep == nil {
		z, *ep = fn(ctx)
	}
	return z
}
func ok1[A1, T any](ep *error, fn func(context.Context, A1) (T, error), ctx context.Context, a1 A1) (z T) {
	if *ep == nil {
		z, *ep = fn(ctx, a1)
	}
	return z
}
func ok1b[A1, T any](ep *error, fn func(context.Context, A1) (T, bool, error), ctx context.Context, a1 A1) (z T, ok bool) {
	if *ep == nil {
		z, ok, *ep = fn(ctx, a1)
	}
	return z, ok
}
func ok2[A1, A2, T any](ep *error, fn func(context.Context, A1, A2) (T, error), ctx context.Context, a1 A1, a2 A2) (z T) {
	if *ep == nil {
		z, *ep = fn(ctx, a1, a2)
	}
	return z
}
func ok3[A1, A2, A3, T any](ep *error, fn func(context.Context, A1, A2, A3) (T, error), ctx context.Context, a1 A1, a2 A2, a3 A3) (z T) {
	if *ep == nil {
		z, *ep = fn(ctx, a1, a2, a3)
	}
	return z
}
func redirIf(c *echo.Context, err error, to string) error {
	if err != nil {
		return err
	}
	return web.Redirect(c, to)
}
func renderIf(c *echo.Context, err error, comp templ.Component) error {
	if err != nil {
		return err
	}
	return web.Render(c, http.StatusOK, comp)
}
func scoped[T any](get func(context.Context, int64, access.Scope) (T, error), notFound error) func(context.Context, int64) (T, error) {
	return func(ctx context.Context, id int64) (T, error) {
		v, err := get(ctx, id, scope(ctx))
		return v, web.NotFound(err, notFound)
	}
}
func scopedW[T any](get func(context.Context, int64, access.Scope) (T, error), owner func(T) int64, notFound error) func(context.Context, int64) (T, error) {
	return func(ctx context.Context, id int64) (T, error) {
		v, err := get(ctx, id, scope(ctx))
		if err = web.NotFound(err, notFound); err != nil {
			return v, err
		}
		return v, web.MustWrite(ctx, access.Routing, owner(v))
	}
}
func withID[T any](load func(context.Context, int64) (T, error), fn func(*echo.Context, T) error) echo.HandlerFunc {
	return web.WithID("id", load, fn)
}
func withSub[P, C any](loadP func(context.Context, int64) (P, error), loadC func(*echo.Context, P) (C, error), fn func(*echo.Context, P, C) error) echo.HandlerFunc {
	return withID(loadP, func(c *echo.Context, p P) error {
		ch, err := loadC(c, p)
		if err != nil {
			return err
		}
		return fn(c, p, ch)
	})
}
func withSubID[P, C any](param string, loadP func(context.Context, int64) (P, error), loadC func(context.Context, P, int64) (C, error), notFound error, fn func(*echo.Context, P, C) error) echo.HandlerFunc {
	return withSub(loadP, func(c *echo.Context, p P) (z C, err error) {
		if id, err := web.ParamID(c, param); err != nil {
			return z, err
		} else {
			z, err = loadC(c.Request().Context(), p, id)
			return z, web.NotFound(err, notFound)
		}
	}, fn)
}
func postRedir[T any](load func(context.Context, int64) (T, error), run func(*echo.Context, T) (string, error)) echo.HandlerFunc {
	return withID(load, func(c *echo.Context, v T) error { to, err := run(c, v); return redirIf(c, err, to) })
}
func postScope[T any](load func(context.Context, int64) (T, error), idOf func(T) int64, fn func(context.Context, int64, access.Scope, string) error, redir func(T) string, conflict ...error) echo.HandlerFunc {
	return web.PostAct("id", load, func(ctx context.Context, v T, actor string) error {
		return web.StatusError(fn(ctx, idOf(v), scope(ctx), actor), http.StatusConflict, conflict...)
	}, redir)
}
func fieldErrs(ctx context.Context, err error) (map[string]string, bool) {
	var fe store.FieldErrors
	if errors.As(err, &fe) {
		return web.TranslateErrors(ctx, fe), true
	}
	return nil, false
}
func firstErr(errs map[string]string) string {
	for _, k := range slices.Sorted(maps.Keys(errs)) {
		return errs[k]
	}
	return ""
}
func firstCommaKey(pfx string) func(map[string]any) string {
	return func(p map[string]any) string {
		ch, _ := p["changes"].(string)
		first, _, _ := strings.Cut(ch, ", ")
		return pfx + first
	}
}
func (h *handler) recentActivity(ctx context.Context, subj events.Subject, name, updatedType string, keyOf func(map[string]any) string) ([]ui.EventLine, error) {
	return web.RecentActivity(ctx, h.DB.R, subj, name, 10, func(e events.Event, _ A) (string, string) { return cond(e.Type == updatedType, keyOf(e.Payload)), "" })
}
func (h *handler) defaultListID(ctx context.Context) (int64, error) {
	def, err := h.Lists.Default(ctx)
	return pick(err == nil && scope(ctx).Writable().Reads(def.OwnerID), def.ID, 0), err
}
func cols(ctx context.Context, pfx string, ks ...string) []string {
	return mapSlice(ks, func(k string) string {
		return pick(k == "", func() string { return "" }, func() string { return tr(ctx, pfx+k) })()
	})
}
func queryBand(c *echo.Context, flags ...[2]string) string {
	for _, f := range flags {
		if c.QueryParam(f[0]) == "1" {
			return tr(c.Request().Context(), f[1])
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
	return crumbsOf(tr(ctx, "services.title"), listPath, id, svcHref(id), tag, last)
}
func listCrumbs(ctx context.Context, id int64, name, last string) []ui.Crumb {
	return crumbsOf(tr(ctx, "lists.title"), listsPath, id, listHref(id), name, last)
}
func routerCrumbs(ctx context.Context, id int64, name, last string) []ui.Crumb {
	return crumbsOf(tr(ctx, "routers.title"), routersPath, id, routerHref(id), name, last)
}
func srCrumbs(ctx context.Context, id int64, name, last string) []ui.Crumb {
	return crumbsOf(tr(ctx, "shadowrocket.title"), srPath, id, srHref(id), name, last)
}
func sortedDomains(suffix, exact []string) []domEntry {
	out := make([]domEntry, 0, len(suffix)+len(exact))
	for _, n := range suffix {
		out = append(out, domEntry{Name: n})
	}
	for _, n := range exact {
		out = append(out, domEntry{Name: n, Exact: true})
	}
	slices.SortFunc(out, func(a, b domEntry) int { return cmp.Compare(a.Name, b.Name) })
	return out
}
func capDomains(ctx context.Context, suffix, exact []string, limit int) ([]domEntry, string) {
	all := sortedDomains(suffix, exact)
	if len(all) > limit {
		return all[:limit], tr(ctx, "services.diff.more", A{"n": len(all) - limit})
	}
	return all, ""
}
func selectorError(ctx context.Context, raw string, err error) (string, bool) {
	var ie *sources.IncludeError
	if errors.As(err, &ie) {
		return tr(ctx, "services.err.fetch", A{"error": ie.Error()}), true
	}
	if k := matchErrKey(err, errKey{selector.ErrEmpty, "services.err.empty"}, errKey{selector.ErrBadURL, "services.err.bad_url"}, errKey{selector.ErrBadName, "services.err.bad_name"}, errKey{selector.ErrBadTag, "services.err.bad_tag"}, errKey{sources.ErrTooBig, "services.err.too_big"}, errKey{context.DeadlineExceeded, "services.err.timeout"}); k != "" {
		return tr(ctx, k), true
	}
	quoted := func() string {
		s := err.Error()
		if i, j := strings.IndexByte(s, '\''), strings.LastIndexByte(s, '\''); i >= 0 && j > i {
			return s[i+1 : j]
		}
		return ""
	}
	var tt *services.SwitchTagError
	var ue *sources.UnreachableError
	var he *sources.HTTPError
	var ee *services.EmptyResolveError
	switch {
	case errors.Is(err, selector.ErrUnknownPortal):
		return tr(ctx, "services.err.portal", A{"portal": quoted()}), true
	case errors.Is(err, selector.ErrUnknownSource):
		return tr(ctx, "services.err.source", A{"source": quoted()}), true
	case errors.As(err, &tt):
		return tr(ctx, "services.err.switch_tag", A{"selector": strings.TrimSpace(raw), "got": tt.Got, "want": tt.Want}), true
	case errors.As(err, &ee):
		return trN(ctx, "services.err.empty_resolve", ee.Skipped, A{"selector": ee.Selector}), true
	case errors.As(err, &ue):
		return tr(ctx, pick(len(ue.Missed) == 0, "services.err.unreachable", "services.err.missed_unreachable"), A{"missed": strings.Join(ue.Missed, ", "), "unreachable": strings.Join(ue.Unreachable, ", ")}), true
	case errors.Is(err, sources.ErrNotFound):
		sel, _ := selector.Parse(raw)
		return pick(sel.Source == selector.V2fly, tr(ctx, "services.err.v2fly_missing", A{"name": sel.Name}), tr(ctx, "services.err.iplist_missing", A{"portals": cmp.Or(sel.Portal, strings.Join(selector.Portals, ", "))})), true
	case errors.As(err, &he):
		return tr(ctx, "services.err.http", A{"url": he.URL, "status": he.Status}), true
	case ctx.Err() != nil:
		return "", false
	}
	return tr(ctx, "services.err.fetch", A{"error": err.Error()}), true
}
func sourceWord(ctx context.Context, it services.Item) string {
	return pick(it.Source != selector.Custom, it.Selector, tr(ctx, pick(it.Origin != "", "services.custom_from."+it.Origin, "services.custom")))
}
func andList(ctx context.Context, names []string) string {
	if len(names) <= 1 {
		return strings.Join(names, "")
	}
	return strings.Join(names[:len(names)-1], ", ") + " " + tr(ctx, "services.and") + " " + names[len(names)-1]
}
func inLists(ctx context.Context, names []string) string {
	return pick(len(names) == 0, tr(ctx, "services.in_no_list"), tr(ctx, "services.in_lists", A{"lists": andList(ctx, names)}))
}
func joinDot(parts ...string) string {
	return strings.Join(slices.DeleteFunc(parts, func(s string) bool { return s == "" }), " · ")
}
func saveResult(c *echo.Context, err error, to string, onErr func(map[string]string) error) error {
	if errs, ok := fieldErrs(c.Request().Context(), err); ok {
		return onErr(errs)
	}
	return redirIf(c, err, to)
}
func pagerOf(ctx context.Context, total, p int, base string, q web.Query) (from, to int, info, prev, next string) {
	from, to = min((p-1)*perPage, total), min((p-1)*perPage+perPage, total)
	return from, to, cond(total > 0, tr(ctx, "services.pager", A{"from": from + 1, "to": to, "n": total})), cond(p > 1 && from > 0, q.With("page", strconv.Itoa(p-1)).Href(base)), cond(to < total, q.With("page", strconv.Itoa(p+1)).Href(base))
}

// ------------------------------------------------------------------ services, editor, search & discovery

func stateKind(state string) string { return cmp.Or(stateKinds[state], "ok") }
func snapKind(status string) string { return cmp.Or(snapKinds[status], "off") }
func stateWord(ctx context.Context, s string) string {
	return tr(ctx, "services.state."+cmp.Or(s, store.StateOK))
}
func svcSub(ctx context.Context, it services.Item) string {
	return cond(it.Source != selector.Custom || it.Origin != "", sourceWord(ctx, it))
}
func rowHint(ctx context.Context, r services.Row) string {
	return tr(ctx, pick(r.Source != selector.Custom, "refresh.hints.row", "services.hints.row"), A{"tag": r.Tag})
}
func dropReason(ctx context.Context, d own.Drop, list string) string {
	return tr(ctx, "lists.drop."+d.Reason, A{"by": d.By, "via": d.Via, "list": list})
}
func (h *handler) loadSvc(ctx context.Context, id int64) (services.Item, error) {
	return scoped(h.Services.Get, services.ErrNotFound)(ctx, id)
}
func svcDomains(ctx context.Context, r services.Row) string {
	loc := i18n.From(ctx)
	return pick(r.Exact > 0, tr(ctx, "services.col.domains_value", A{"suffix": loc.Number(int64(r.Suffix)), "exact": loc.Number(int64(r.Exact))}), loc.Number(int64(r.Suffix)))
}
func svcWhen(ctx context.Context, r services.Row) string {
	loc := i18n.From(ctx)
	return pick(r.Source == selector.Custom, tr(ctx, "services.saved_on", A{"date": loc.ShortDate(r.SavedAt)}), tr(ctx, "services.added_on", A{"date": loc.ShortDate(r.CreatedAt)}))
}

func (h *handler) registerServicesAndSearch(rt web.AreaRoutes, rtAll *echo.Group) {
	loadW, loadRun := scopedW(h.Services.Get, func(x services.Item) int64 { return x.OwnerID }, services.ErrNotFound), scoped(h.Discovery.Get, discovery.ErrNotFound)
	loadCustom := func(ctx context.Context, id int64) (services.Item, error) {
		it, err := loadW(ctx, id)
		return it, pick(err == nil && it.Source != selector.Custom, error(echo.ErrNotFound), err)
	}
	rt.View.GET(listPath, h.list)
	rtAll.GET(listPath+"/add", h.addPage)
	rtAll.POST(listPath, h.add)
	rt.Manage.GET(listPath+"/new", func(c *echo.Context) error {
		return web.Render(c, http.StatusOK, newPage(h.sh(c, listPath, "services.new.title"), "", "", "", nil))
	})
	rt.Manage.POST(listPath+"/custom", h.create)
	rt.View.GET(listPath+"/:id", withID(h.loadSvc, h.page))
	rt.View.GET(listPath+"/:id/domains", withID(h.loadSvc, h.domains))
	rt.Manage.GET(listPath+"/:id/edit", withID(loadCustom, func(c *echo.Context, it services.Item) error {
		saved, rows, err := h.savedSet(c.Request().Context(), it.ID)
		if err != nil {
			return err
		}
		return h.renderEditor(c, http.StatusOK, editorView{It: it, Name: it.Name, Tag: it.Tag, Description: it.Description, Rows: editorRows(rows, saved)})
	}))
	rt.Manage.POST(listPath+"/:id/edit", withID(loadCustom, h.edit))
	rtAll.GET(listPath+"/:id/switch", withID(h.loadSvc, func(c *echo.Context, it services.Item) error {
		if it.Source == selector.Custom {
			return echo.ErrNotFound
		}
		return web.Render(c, http.StatusOK, switchPage(h.sh(c, listPath, "services.switch.title", A{"tag": it.Tag}), it, cmp.Or(c.QueryParam("selector"), it.Selector), ""))
	}))
	rtAll.POST(listPath+"/:id/switch", withID(h.loadSvc, h.switchPost))
	rt.View.GET(listPath+"/:id/snapshots/:snap", withID(h.loadSvc, h.diff))
	rt.Manage.GET(listPath+"/:id/remove", withID(loadW, func(c *echo.Context, it services.Item) error { return h.renderRemove(c, http.StatusOK, it, "") }))
	rt.Manage.POST(listPath+"/:id/remove", withID(loadW, h.removePost))
	rtAll.POST(listPath+"/:id/refresh", postRedir(h.loadSvc, func(c *echo.Context, it services.Item) (string, error) {
		id, err := h.Refresh.RefreshNow(c.Request().Context(), it.ID, web.ActorOf(c))
		return pick(c.FormValue("from") == "list", listPath+"?refreshed="+url.QueryEscape(it.Tag), svcHref(it.ID)+"?refresh="+i64(id)), web.NotFound(err, services.ErrCustom)
	}))
	rt.View.GET(listPath+"/:id/source", withID(h.loadSvc, h.sourceArea))
	rtAll.POST(listPath+"/:id/snapshots/:snap/accept", h.decide(h.Refresh.Accept, "accepted"))
	rtAll.POST(listPath+"/:id/snapshots/:snap/dismiss", h.decide(h.Refresh.Dismiss, "dismissed"))
	rt.View.GET(searchPath, h.search)
	rt.View.GET(searchPath+"/preview", h.preview)
	rtAll.POST("/routing/catalog/refresh", func(c *echo.Context) error {
		id, err := h.Catalog.RefreshNow(c.Request().Context(), web.ActorOf(c))
		return redirIf(c, err, web.NewQuery("queued", i64(id), "q", strings.TrimSpace(c.FormValue("q"))).Href(searchPath))
	})
	rt.Manage.GET(discoverPath, func(c *echo.Context) error {
		return h.renderDiscoverForm(c, http.StatusOK, c.QueryParam("website"), discovery.ViaDirect, 0, nil)
	})
	rt.Manage.POST(discoverPath, h.discoverStart)
	rt.View.GET(discoverPath+"/:id", withID(loadRun, func(c *echo.Context, r discovery.Run) error { return h.renderRun(c, http.StatusOK, r, nil) }))
	rt.View.GET(discoverPath+"/:id/status", withID(loadRun, func(c *echo.Context, r discovery.Run) error {
		v, err := h.runView(c.Request().Context(), r)
		return renderIf(c, err, runPoll(v))
	}))
	rt.View.GET(discoverPath+"/:id/screenshots/:file", withID(loadRun, func(c *echo.Context, r discovery.Run) error {
		p, err := h.Discovery.Screenshot(r.ID, c.Param("file"))
		var b []byte
		if err == nil {
			b, err = os.ReadFile(p)
		}
		if err != nil {
			return echo.ErrNotFound
		}
		c.Response().Header().Set("Cache-Control", "private, max-age=86400")
		return c.Blob(http.StatusOK, "image/jpeg", b)
	}))
	rt.Manage.POST(discoverPath+"/:id/create", withID(loadRun, h.runCreate))
	rt.Manage.POST(discoverPath+"/:id/add", withID(loadRun, h.runAdd))
	rt.Manage.POST(discoverPath+"/:id/again", withID(loadRun, h.runAgain))
}

type (
	listView struct {
		Empty                                         bool
		Status, Band, Clear, Info, NextHref, PrevHref string
		Chips                                         []ui.Chip
		Form                                          *ui.FilterForm
		Rows                                          []services.Row
	}
	takenView struct {
		ID                                         int64
		Tag, Selector, Source, Lists, New, Suggest string
		Same                                       bool
	}
	listCheck struct {
		ID            int64
		Name, Targets string
		Checked       bool
	}
	domRow struct {
		Name, Note string
		Exact      bool
	}
	domainsView struct {
		ID                          int64
		Q, Info, NextHref, PrevHref string
		Rows                        []domRow
	}
	droppedView struct {
		List, Href string
		Drops      []own.Drop
	}
	sourceView struct {
		ID, Job int64
		Rows    [][2]string
		Check   string
		Bad     bool
	}
	rejectedView struct {
		SnapID                                              int64
		Title, Line, RemovedHead, AddedHead                 string
		Removed, Added                                      []domEntry
		MoreRemoved, MoreAdded, DiffHref, Keep, Footer      string
		AcceptTitle, AcceptBody, Cause, CauseSel, CauseHref string
	}
	pageView struct {
		It                        services.Item
		State, Line, Band, Counts string
		Rejected                  *rejectedView
		Src                       sourceView
		Domains                   domainsView
		Skipped                   []snapshot.Skipped
		Dropped                   []droppedView
		History                   []services.Snapshot
		Activity                  []ui.EventLine
	}
	edRow struct {
		N                       int
		Domain, Note, Err, Hint string
		Exact, New, Taken       bool
	}
	editorView struct {
		It                                                               services.Item
		Name, Tag, Description, Paste, Status, Footer, Guard, ReportLine string
		Rows                                                             []edRow
		ReportLines                                                      []string
		ReportAdd                                                        int
		ReportPreview                                                    bool
		Errs                                                             map[string]string
	}
	resultRow  struct{ Selector, Line, Kind, Lists, PreviewHref, AddHref, AddLabel string }
	searchView struct {
		Q, Source, Kind, Portal, Status, Empty, Band, More, NoMatch, Discover, DiscoverHref string
		Failing                                                                             []string
		Chips                                                                               []ui.Chip
		Kinds, Portals                                                                      []ui.FilterOption
		Rows                                                                                []resultRow
		Preview                                                                             *previewView
	}
	previewView struct {
		Selector, Line, Err, Counts, More, AddHref, AddNote, OpenHref, CloseHref string
		Names                                                                    []domEntry
		Skipped                                                                  []snapshot.Skipped
	}
	viaOption struct {
		Value, Label, Note string
		Disabled           bool
	}
	runView struct {
		KeepPicks, NoBrowser                       bool
		Run                                        discovery.Run
		Title, Line, IPs, Name, Tag, SaveNote, Err string
		Again                                      []viaOption
		Lists                                      []listCheck
		Customs                                    []services.Row
		Errs                                       map[string]string
		PickedHosts                                map[string]bool
	}
)

func (h *handler) list(c *echo.Context) error {
	ctx, src, state := c.Request().Context(), oneOf(c.QueryParam("source"), sourceFilters...), oneOf(c.QueryParam("state"), stateFilters...)
	all, custom, err := h.Services.Counts(ctx, scope(ctx))
	f, listParam := services.Filter{Source: src, State: state}, c.QueryParam("list")
	if listParam == "none" {
		f.NoList = true
	} else if f.List = web.QueryID(c, "list"); f.List <= 0 {
		listParam = ""
	}
	rows, states, rls, free := ok2(&err, h.Services.List, ctx, scope(ctx), f), okC(&err, h.Refresh.States, ctx), okC(&err, h.writableLists, ctx), ok2(&err, h.Services.List, ctx, scope(ctx), services.Filter{NoList: true})
	if err != nil {
		return err
	}
	byState := map[string]int{}
	for _, st := range states {
		byState[st]++
	}
	at, _ := h.Settings.Get(ctx, "routing.refresh_at")
	q := web.NewQuery("source", src, "list", listParam, "state", state)
	chips := append([]ui.Chip{{Label: tr(ctx, "services.filter.all"), Href: q.With("state", "").Href(listPath), On: state == ""}}, mapSlice(stateFilters, func(st string) ui.Chip {
		return ui.Chip{Label: tr(ctx, "refresh.filter.state", A{"state": stateWord(ctx, st), "n": byState[st]}), Href: q.Toggle("state", st).Href(listPath), On: st == state}
	})...)
	listSel := append(append([]ui.FilterOption{{Label: tr(ctx, "services.col.lists") + ": " + tr(ctx, "services.filter.all")}}, mapSlice(rls, func(l lists.List) ui.FilterOption {
		return ui.FilterOption{Value: i64(l.ID), Label: tr(ctx, "lists.filter.list", A{"name": l.Name})}
	})...), ui.FilterOption{Value: "none", Label: tr(ctx, "lists.filter.none", A{"n": len(free)})})
	from, to, info, prev, next := pagerOf(ctx, len(rows), pageOf(c), listPath, q)
	return web.Render(c, http.StatusOK, listPage(h.sh(c, listPath, "services.title"), listView{
		Empty: all == 0, Chips: chips, Rows: rows[from:to], Info: info, PrevHref: prev, NextHref: next,
		Band:  cond(c.QueryParam("refreshed") != "", tr(ctx, "refresh.queued_for", A{"tag": c.QueryParam("refreshed")})),
		Clear: cond(src != "" || listParam != "" || state != "", listPath),
		Status: joinDot(trN(ctx, "services.status.services", all), trN(ctx, "services.status.custom", custom), tr(ctx, "refresh.status.daily", A{"at": at}),
			cond(byState[store.StateWaiting] > 0, trN(ctx, "refresh.status.waiting", byState[store.StateWaiting])),
			cond(byState[store.StateFailing] > 0, trN(ctx, "refresh.status.failing", byState[store.StateFailing]))),
		Form: &ui.FilterForm{
			Action: listPath, Hidden: pick(state != "", map[string]string{"state": state}, nil), Apply: tr(ctx, "jobs.filter.apply"),
			Selects: []ui.FilterSelect{
				{Name: "source", Label: tr(ctx, "services.col.source"), Value: src, Options: mapSlice(sourceFilters, func(s string) ui.FilterOption {
					return ui.FilterOption{Value: s, Label: tr(ctx, "services.filter.source", A{"source": cmp.Or(s, tr(ctx, "services.filter.all"))})}
				})},
				{Name: "list", Label: tr(ctx, "services.col.lists"), Value: listParam, Options: listSel},
			},
		},
	}))
}
func (h *handler) listChecks(ctx context.Context, checked []int64, first bool) ([]listCheck, error) {
	all, err := h.writableLists(ctx)
	return mapSlice(all, func(l lists.List) listCheck {
		return listCheck{ID: l.ID, Name: l.Name, Checked: first && l.Default || slices.Contains(checked, l.ID)}
	}), err
}
func (h *handler) addPage(c *echo.Context) error {
	var checked []int64
	for _, s := range c.QueryParams()["lists"] {
		if n, err := strconv.ParseInt(s, 10, 64); err == nil && n > 0 {
			checked = append(checked, n)
		}
	}
	ls, err := h.listChecks(c.Request().Context(), checked, len(checked) == 0)
	return renderIf(c, err, addPage(h.sh(c, listPath, "services.add.title"), c.QueryParam("selector"), "", nil, ls, false))
}
func (h *handler) add(c *echo.Context) error {
	ctx, raw, listIDs, fromList := c.Request().Context(), strings.TrimSpace(c.FormValue("selector")), web.FormIDs(c, "lists"), c.FormValue("from_list") == "1"
	id, err := pick(len(listIDs) > 0, func() (int64, error) { return h.Lists.AddNew(ctx, raw, listIDs, scope(ctx), web.ActorOf(c)) }, func() (int64, error) { return h.Services.Add(ctx, raw, web.ActorOf(c)) })()
	if err == nil {
		return web.Redirect(c, pick(fromList && len(listIDs) == 1, func() string { return listHref(listIDs[0]) }, func() string { return svcHref(id) })()+"?added=1")
	}
	ls, lerr := h.listChecks(ctx, listIDs, false)
	if lerr != nil {
		return lerr
	}
	var taken *services.TagTakenError
	var ge *lists.GuardError
	var errMsg string
	switch {
	case errors.As(err, &taken):
		tv, err := h.takenView(ctx, raw, taken)
		return renderIf(c, err, addPage(h.sh(c, listPath, "services.add.title"), raw, "", tv, ls, fromList))
	case errors.As(err, &ge):
		errMsg = guardText(ctx, ge)
	case errors.Is(err, lists.ErrNotFound):
		errMsg = tr(ctx, "lists.err.gone")
	default:
		var ok bool
		if errMsg, ok = selectorError(ctx, raw, err); !ok {
			return err
		}
	}
	return web.Render(c, http.StatusUnprocessableEntity, addPage(h.sh(c, listPath, "services.add.title"), raw, errMsg, nil, ls, fromList))
}
func (h *handler) takenView(ctx context.Context, raw string, e *services.TagTakenError) (*takenView, error) {
	ex := e.Existing
	ls, err := h.Services.ListsOf(ctx, ex.ID, scope(ctx))
	if err != nil {
		return nil, err
	}
	sel, _ := selector.Parse(raw)
	tv := &takenView{ID: ex.ID, Tag: ex.Tag, Selector: sourceWord(ctx, ex), Source: string(ex.Source), Lists: inLists(ctx, ls), Same: sel.String() == ex.Selector || ex.Source == selector.Custom, New: sel.String()}
	for n := 2; sel.Source == selector.URL && n < 100; n++ {
		tag := e.Tag + "-" + strconv.Itoa(n)
		if _, err := h.Services.ByTag(ctx, tag, scope(ctx)); errors.Is(err, services.ErrNotFound) {
			tv.Suggest = cond(selector.ValidTag(tag) == nil, tag+"="+sel.URL)
			break
		} else if err != nil {
			return nil, err
		}
	}
	return tv, nil
}
func (h *handler) create(c *echo.Context) error {
	ctx, name, tag, desc := c.Request().Context(), c.FormValue("name"), c.FormValue("tag"), c.FormValue("description")
	id, err := h.Services.CreateCustom(ctx, services.Custom{Name: name, Tag: tag, Description: desc, Owner: web.Who(ctx).Member}, web.ActorOf(c))
	return saveResult(c, err, svcHref(id)+"/edit", func(errs map[string]string) error {
		return web.Render(c, http.StatusUnprocessableEntity, newPage(h.sh(c, listPath, "services.new.title"), name, tag, desc, errs))
	})
}
func (h *handler) page(c *echo.Context, it services.Item) error {
	ctx, loc, err := c.Request().Context(), i18n.From(c.Request().Context()), error(nil)
	acc, ms := ok1(&err, h.Services.Accepted, ctx, it.ID), ok2(&err, h.Lists.Memberships, ctx, it.ID, scope(ctx))
	if err != nil {
		return err
	}
	v := pageView{
		It: it, Skipped: acc.Set.Skipped, State: ok1(&err, h.Refresh.State, ctx, it.ID),
		Line:    joinDot(sourceWord(ctx, it), tr(ctx, "services.tag_is", A{"tag": it.Tag}), inLists(ctx, membershipNames(ms))) + web.OwnerNote(ctx, it.OwnerID),
		Counts:  joinDot(loc.Number(int64(acc.Count())), tr(ctx, "services.counts", A{"suffix": loc.Number(int64(acc.SuffixCount)), "exact": loc.Number(int64(acc.ExactCount))}), trN(ctx, "services.skipped_n", len(acc.Set.Skipped))),
		Src:     ok0(&err, func() (sourceView, error) { return h.sourceOf(ctx, it, acc, ms) }),
		Domains: ok0(&err, func() (domainsView, error) { return h.domainsView(ctx, it, acc, c.QueryParam("q"), pageOf(c)) }),
		Dropped: ok2(&err, h.droppedViews, ctx, it, ms), History: ok1(&err, h.Services.Snapshots, ctx, it.ID),
		Activity: ok0(&err, func() ([]ui.EventLine, error) {
			return h.recentActivity(ctx, services.Subject(it.ID), it.Tag, "routing.service_updated", func(p map[string]any) string {
				ch, _ := p["changes"].(string)
				return "services.event.updated." + pick(ch == "source", "source", pick(strings.Contains(ch, "tag"), "tag", pick(strings.Contains(ch, "domains"), "domains", "fields")))
			})
		}),
		Band: cmp.Or(
			cond(c.QueryParam("added") == "1", trN(ctx, "services.added_band", acc.Count(), A{"tag": it.Tag})),
			cond(c.QueryParam("saved") == "1", trN(ctx, "services.saved_band", acc.Count(), A{"tag": it.Tag})+cond(web.QueryInt(c, "merged") > 0, " "+trN(ctx, "services.saved_merged", web.QueryInt(c, "merged")))),
			cond(c.QueryParam("switched") == "1", tr(ctx, "services.switched_band", A{"tag": it.Tag, "selector": it.Selector})),
			cond(c.QueryParam("accepted") == "1", trN(ctx, "refresh.accepted_band", acc.Count(), A{"tag": it.Tag})),
			queryBand(c, [2]string{"dismissed", "refresh.dismissed_band"}, [2]string{"gone", "refresh.gone_band"}),
		),
	}
	if it.Source != selector.Custom {
		v.Rejected = ok0(&err, func() (*rejectedView, error) { return h.rejectedOf(ctx, it, acc, ms) })
	}
	return renderIf(c, err, servicePage(h.shell(c, it.Tag, listPath), v))
}
func (h *handler) sourceOf(ctx context.Context, it services.Item, acc services.Snapshot, ms []lists.Membership) (sourceView, error) {
	loc := i18n.From(ctx)
	rows := [][2]string{
		pick(it.Source == selector.Custom, [2]string{tr(ctx, "services.source.name"), it.Name}, [2]string{tr(ctx, "services.source.selector"), it.Selector}),
	}
	if it.Source == selector.Custom && it.Description != "" {
		rows = append(rows, [2]string{tr(ctx, "services.source.description"), it.Description})
	}
	rows = append(rows, [2]string{tr(ctx, "services.source.source"), string(it.Source)})
	if acc.Portal != "" {
		rows = append(rows, [2]string{tr(ctx, "services.source.portal"), acc.Portal + " · " + tr(ctx, "services.kind."+acc.Kind)})
	}
	rows = append(rows,
		[2]string{tr(ctx, "services.source.created"), loc.Time(it.CreatedAt)},
		[2]string{tr(ctx, "services.source.accepted"), loc.Time(acc.AcceptedAt) + " · " + loc.Number(int64(acc.Count()))},
		[2]string{tr(ctx, "services.source.lists"), cmp.Or(strings.Join(mapSlice(ms, func(m lists.Membership) string { return m.List.Name + " #" + strconv.Itoa(m.Position) }), " · "), tr(ctx, "services.none"))},
	)
	v := sourceView{ID: it.ID, Rows: rows, Bad: it.Failures > 0}
	if it.Source == selector.Custom {
		return v, nil
	}
	v.Check = pick(v.Bad, joinDot(trN(ctx, "refresh.check.failing", it.Failures, A{"error": it.LastError}), cond(!it.LastChecked.IsZero(), tr(ctx, "refresh.check.last_good", A{"time": loc.Time(it.LastChecked)}))),
		pick(it.LastChecked.IsZero(), tr(ctx, "refresh.check.never"), tr(ctx, "refresh.check.ok", A{"time": loc.Time(it.LastChecked)})))
	var err error
	v.Job, err = h.Refresh.ActiveJob(ctx, it.ID)
	return v, err
}
func (h *handler) rejectedOf(ctx context.Context, it services.Item, acc services.Snapshot, ms []lists.Membership) (*rejectedView, error) {
	w, ok, err := h.Refresh.Waiting(ctx, it.ID)
	if err != nil || !ok {
		return nil, err
	}
	loc, d, names := i18n.From(ctx), snapshot.Compare(acc.Set, w.Set), membershipNames(ms)
	rem, moreR := capDomains(ctx, d.RemovedSuffix, d.RemovedExact, bandNames)
	added, moreA := capDomains(ctx, d.AddedSuffix, d.AddedExact, bandNames)
	v := &rejectedView{
		SnapID: w.ID, DiffHref: svcHref(it.ID) + "/snapshots/" + i64(w.ID), Removed: rem, MoreRemoved: moreR, Added: added, MoreAdded: moreA,
		Keep: trN(ctx, "refresh.band.keep", acc.Count()), Footer: trN(ctx, "refresh.band.footer", acc.Count()), AcceptTitle: trN(ctx, "refresh.accept.title", w.Count(), A{"tag": it.Tag}),
		Title:       pick(loc.Day(w.FetchedAt) == loc.Day(h.Now()), tr(ctx, "refresh.band.title_today"), tr(ctx, "refresh.band.title_day", A{"date": loc.ShortDate(w.FetchedAt)})),
		RemovedHead: tr(ctx, "refresh.band.removed", A{"n": loc.Number(int64(d.Removed()))}), AddedHead: tr(ctx, "refresh.band.added", A{"n": loc.Number(int64(d.Added()))}),
		AcceptBody: pick(len(names) == 0, tr(ctx, "refresh.accept.no_lists"), trN(ctx, pick(d.Removed() > 0, "refresh.accept.lose", "refresh.accept.gain"), pick(d.Removed() > 0, d.Removed(), d.Added()), A{"lists": andList(ctx, names)})),
	}
	if w.Reason == refresh.ReasonEmpty {
		v.Line = tr(ctx, "refresh.band.empty")
	} else if pct := ok1(&err, h.Settings.GetInt, ctx, "routing.shrink_pct"); err == nil {
		v.Line = trN(ctx, "refresh.band.shrink", w.Count(), A{"old": loc.Number(int64(acc.Count())), "pct": w.LostPct, "limit": pct})
	}
	if err == nil {
		v.Cause, v.CauseSel, v.CauseHref, err = h.likelyCause(ctx, it, d.RemovedSuffix, d.RemovedExact, ms)
	}
	return v, err
}
func (h *handler) likelyCause(ctx context.Context, it services.Item, remSuffix, remExact []string, ms []lists.Membership) (string, string, string, error) {
	removed := append(append([]string(nil), remSuffix...), remExact...)
	if len(removed) == 0 || (it.Source != selector.V2fly && it.Source != selector.Iplist) {
		return "", "", "", nil
	}
	holders, at, err := h.Catalog.WhereAre(ctx, removed, it.Selector)
	if err != nil || len(holders) == 0 || holders[0].Names*2 < len(removed) {
		return "", "", "", err
	}
	if ms == nil {
		if ms, err = h.Lists.Memberships(ctx, it.ID, scope(ctx)); err != nil {
			return "", "", "", err
		}
	}
	loc, top, q := i18n.From(ctx), holders[0], url.Values{"selector": {holders[0].Selector}}
	for _, m := range ms {
		q.Add("lists", i64(m.List.ID))
	}
	return trN(ctx, "refresh.cause", len(removed), A{"held": loc.Number(int64(top.Names)), "selector": top.Selector, "date": loc.ShortDate(at)}), top.Selector, listPath + "/add?" + q.Encode(), nil
}
func (h *handler) droppedViews(ctx context.Context, it services.Item, ms []lists.Membership) ([]droppedView, error) {
	var out []droppedView
	for _, m := range ms {
		v, err := h.Lists.View(ctx, m.List.ID, nil)
		if err != nil {
			return nil, err
		}
		for _, mem := range v.Members {
			if mem.Service.ID == it.ID && len(mem.Owned.Dropped) > 0 {
				out = append(out, droppedView{List: m.List.Name, Href: listHref(m.List.ID), Drops: mem.Owned.Dropped[:min(len(mem.Owned.Dropped), diffMax)]})
			}
		}
	}
	return out, nil
}
func (h *handler) domainsView(ctx context.Context, it services.Item, acc services.Snapshot, q string, p int) (domainsView, error) {
	q, notes, err := strings.ToLower(strings.TrimSpace(q)), map[string]string{}, error(nil)
	if it.Source == selector.Custom {
		for _, r := range ok1(&err, h.Services.CustomRows, ctx, it.ID) {
			notes[r.Domain] = r.Note
		}
	}
	kept := slices.DeleteFunc(sortedDomains(acc.Set.Suffix, acc.Set.Exact), func(n domEntry) bool {
		return q != "" && !strings.Contains(n.Name, q) && !strings.Contains(domain.Unicode(n.Name), q)
	})
	from, to, info, prev, next := pagerOf(ctx, len(kept), p, svcHref(it.ID)+"/domains", web.NewQuery("q", q))
	v := domainsView{ID: it.ID, Q: q, Info: pick(len(kept) == 0 && q != "", tr(ctx, "services.domains.no_match"), info), PrevHref: prev, NextHref: next}
	for _, n := range kept[from:to] {
		under := cond(n.Exact && acc.Set.Has(n.Name, false), n.Name)
		for _, par := range domain.Parents(n.Name) {
			if under == "" && acc.Set.Has(par, false) {
				under = par
			}
		}
		v.Rows = append(v.Rows, domRow{Name: n.Name, Exact: n.Exact, Note: cmp.Or(notes[n.Name], cond(under != "", tr(ctx, "services.under", A{"name": under})))})
	}
	return v, err
}
func (h *handler) domains(c *echo.Context, it services.Item) error {
	ctx, err := c.Request().Context(), error(nil)
	acc := ok1(&err, h.Services.Accepted, ctx, it.ID)
	v := ok0(&err, func() (domainsView, error) { return h.domainsView(ctx, it, acc, c.QueryParam("q"), pageOf(c)) })
	if err == nil && !web.HTMX(c) {
		return web.Redirect(c, web.NewQuery("q", v.Q, "page", cond(pageOf(c) > 1, strconv.Itoa(pageOf(c)))).Href(svcHref(it.ID))+"#domains")
	}
	return renderIf(c, err, domainsList(v))
}
func (h *handler) sourceArea(c *echo.Context, it services.Item) error {
	if !web.HTMX(c) {
		return web.Redirect(c, svcHref(it.ID))
	}
	ctx, err := c.Request().Context(), error(nil)
	acc, ms := ok1(&err, h.Services.Accepted, ctx, it.ID), ok2(&err, h.Lists.Memberships, ctx, it.ID, scope(ctx))
	v := ok0(&err, func() (sourceView, error) { return h.sourceOf(ctx, it, acc, ms) })
	if err == nil && v.Job == 0 && c.QueryParam("polling") == "1" {
		c.Response().Header().Set("HX-Refresh", "true")
	}
	return renderIf(c, err, sourceAreaView(v))
}
func (h *handler) decide(act func(ctx context.Context, id, snap int64, actor string) error, band string) echo.HandlerFunc {
	return postRedir(h.loadSvc, func(c *echo.Context, it services.Item) (string, error) {
		snap, err := web.ParamID(c, "snap")
		if err == nil {
			err = act(c.Request().Context(), it.ID, snap, web.ActorOf(c))
		}
		if errors.Is(err, refresh.ErrNotWaiting) {
			return svcHref(it.ID) + "?gone=1", nil
		}
		return svcHref(it.ID) + "?" + band + "=1", err
	})
}
func (h *handler) switchPost(c *echo.Context, it services.Item) error {
	ctx, raw := c.Request().Context(), strings.TrimSpace(c.FormValue("selector"))
	err := h.Services.Switch(ctx, it.ID, scope(ctx), raw, web.ActorOf(c))
	if err == nil || errors.Is(err, services.ErrCustom) {
		return redirIf(c, web.NotFound(err, services.ErrCustom), svcHref(it.ID)+"?switched=1")
	}
	if msg, ok := selectorError(ctx, raw, err); ok {
		return web.Render(c, http.StatusUnprocessableEntity, switchPage(h.sh(c, listPath, "services.switch.title", A{"tag": it.Tag}), it, raw, msg))
	}
	return err
}
func (h *handler) diff(c *echo.Context, it services.Item) error {
	snap, err := web.ParamID(c, "snap")
	if err != nil {
		return err
	}
	ctx, loc := c.Request().Context(), i18n.From(c.Request().Context())
	s, prev, err := h.Services.Snapshot(ctx, it.ID, snap)
	if err = web.NotFound(err, services.ErrNotFound); err != nil {
		return err
	}
	d, cause, causeHref := snapshot.Compare(prev.Set, s.Set), "", ""
	if prev.ID != 0 {
		if cause, _, causeHref, err = h.likelyCause(ctx, it, d.RemovedSuffix, d.RemovedExact, nil); err != nil {
			return err
		}
	}
	added, moreA := capDomains(ctx, d.AddedSuffix, d.AddedExact, diffMax)
	rem, moreR := capDomains(ctx, d.RemovedSuffix, d.RemovedExact, diffMax)
	line := joinDot(tr(ctx, "services.snap."+s.Status), loc.Number(int64(s.Set.Count())), "+"+loc.Number(int64(d.Added()))+" −"+loc.Number(int64(d.Removed())),
		pick(prev.ID == 0, tr(ctx, "services.diff.first"), tr(ctx, "services.diff.against", A{"time": loc.Time(prev.FetchedAt)})))
	return web.Render(c, http.StatusOK, diffPage(h.shell(c, it.Tag, listPath), it, tr(ctx, "services.diff.title", A{"time": loc.Time(s.FetchedAt)}), line, cause, causeHref,
		tr(ctx, "services.diff.added", A{"n": d.Added()}), tr(ctx, "services.diff.removed", A{"n": d.Removed()}), moreA, moreR, added, rem))
}
func (h *handler) renderRemove(c *echo.Context, status int, it services.Item, errMsg string) error {
	ctx := c.Request().Context()
	ms, err := h.Lists.Memberships(ctx, it.ID, scope(ctx))
	return pick(err != nil, func() error { return err }, func() error {
		return web.Render(c, status, removePage(h.sh(c, listPath, "services.remove.title", A{"tag": it.Tag}), it, ms, errMsg))
	})()
}
func (h *handler) removePost(c *echo.Context, it services.Item) error {
	ctx := c.Request().Context()
	err := h.Services.Remove(ctx, it.ID, scope(ctx), web.ActorOf(c))
	var in *services.InListsError
	if errors.As(err, &in) {
		return h.renderRemove(c, http.StatusConflict, it, tr(ctx, "services.remove.in_lists"))
	}
	return redirIf(c, web.NotFound(err, services.ErrNotFound), listPath)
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
	m := make(map[string]bool, len(rows))
	for _, r := range rows {
		m[r.Domain] = true
	}
	return m, rows, err
}
func (h *handler) renderEditor(c *echo.Context, status int, v editorView) error {
	ctx, unsaved := c.Request().Context(), 0
	for _, r := range v.Rows {
		if r.New {
			unsaved++
		}
	}
	ms, err := h.Lists.Memberships(ctx, v.It.ID, scope(ctx))
	if err != nil {
		return err
	}
	if len(ms) > 0 {
		var targets []string
		for _, m := range ms {
			ts, view := ok1(&err, h.Lists.Targets, ctx, m.List.ID), ok2(&err, h.Lists.View, ctx, m.List.ID, nil)
			if err != nil {
				return err
			}
			for _, t := range ts {
				if t.Kind == "router" && !slices.Contains(targets, t.Name) {
					targets = append(targets, t.Name)
				}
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
					r.Hint, r.Taken = tr(ctx, "lists.editor.taken", A{"tag": c.Tag, "list": m.List.Name}), true
				} else if r.Hint == "" {
					for _, c := range own.CoveredBy(name, r.Exact, members, v.It.ID) {
						if c.Via != name {
							r.Hint = tr(ctx, "lists.editor.covered", A{"tag": c.Tag, "list": m.List.Name})
							break
						}
					}
				}
			}
		}
		names := membershipNames(ms)
		v.Footer = pick(len(targets) > 0, tr(ctx, "lists.editor.footer_routers", A{"routers": andList(ctx, targets), "lists": andList(ctx, names)}), tr(ctx, "lists.editor.footer", A{"lists": andList(ctx, names)}))
	}
	v.Status = joinDot(tr(ctx, "services.custom"), trN(ctx, "services.editor.rows", len(v.Rows)), cond(unsaved > 0, trN(ctx, "services.editor.unsaved", unsaved)))
	if web.HTMX(c) {
		return web.Render(c, http.StatusOK, editorForm(v))
	}
	return web.Render(c, status, editorPage(h.sh(c, listPath, "services.editor.title", A{"tag": v.It.Tag}), v))
}
func (h *handler) edit(c *echo.Context, it services.Item) error {
	ctx := c.Request().Context()
	saved, _, err := h.savedSet(ctx, it.ID)
	if err != nil {
		return err
	}
	n, _ := strconv.Atoi(c.FormValue("rows"))
	rows := make([]services.DomainRow, min(max(n, 0), services.MaxRows+1000))
	for i := range rows {
		k := strconv.Itoa(i + 1)
		rows[i] = services.DomainRow{Domain: c.FormValue("domain." + k), Exact: c.FormValue("match."+k) == "exact", Note: c.FormValue("note." + k)}
	}
	op, v := c.FormValue("op"), editorView{It: it, Name: c.FormValue("name"), Tag: c.FormValue("tag"), Description: c.FormValue("description"), Paste: c.FormValue("paste")}
	switch {
	case op == "preview" || op == "add":
		next, rep := h.Services.Paste(v.Paste, rows)
		v.ReportLine = "+" + trN(ctx, "services.paste.added", len(rep.Added)) + " · " + trN(ctx, "services.paste.merged", len(rep.Merged)) + " · " + trN(ctx, "services.paste.refused", len(rep.Refused))
		for _, m := range rep.Merged {
			v.ReportLines = append(v.ReportLines, tr(ctx, "services.paste.duplicate", A{"name": m}))
		}
		for _, p := range rep.Punycode {
			v.ReportLines = append(v.ReportLines, tr(ctx, "services.paste.punycode", A{"unicode": p.Unicode, "name": p.Domain}))
		}
		for _, f := range rep.Refused {
			v.ReportLines = append(v.ReportLines, tr(ctx, "services.paste.refused_line", A{"line": f.Line, "reason": tr(ctx, f.Reason)}))
		}
		if op == "add" {
			rows, v.Paste = next, ""
		} else {
			v.ReportPreview, v.ReportAdd = true, len(rep.Added)
		}
	case strings.HasPrefix(op, "remove-"):
		if idx, err := strconv.Atoi(strings.TrimPrefix(op, "remove-")); err == nil && idx >= 1 && idx <= len(rows) {
			rows = append(rows[:idx-1], rows[idx:]...)
		}
	default:
		res, err := h.Services.SaveCustom(ctx, it.ID, scope(ctx), services.Edit{Name: v.Name, Tag: v.Tag, Description: v.Description, Rows: rows}, web.ActorOf(c))
		v.Rows = editorRows(rows, saved)
		var ge *lists.GuardError
		if errors.As(err, &ge) {
			v.Guard = guardText(ctx, ge)
			return h.renderEditor(c, http.StatusUnprocessableEntity, v)
		}
		if errs, ok := fieldErrs(ctx, err); ok {
			v.Errs = errs
			for i := range v.Rows {
				v.Rows[i].Err = errs["row."+strconv.Itoa(v.Rows[i].N)]
			}
			return h.renderEditor(c, http.StatusUnprocessableEntity, v)
		}
		return redirIf(c, err, svcHref(it.ID)+cond(res.Changed, "?saved=1"+cond(len(res.Report.Merged) > 0, "&merged="+strconv.Itoa(len(res.Report.Merged)))))
	}
	v.Rows = editorRows(rows, saved)
	return h.renderEditor(c, http.StatusOK, v)
}

func (h *handler) search(c *echo.Context) error {
	ctx, loc := c.Request().Context(), i18n.From(c.Request().Context())
	v := searchView{
		Q: strings.TrimSpace(c.QueryParam("q")), Source: oneOf(c.QueryParam("source"), "v2fly", "iplist"),
		Kind: oneOf(c.QueryParam("kind"), "list", "site", "group"), Portal: oneOf(c.QueryParam("portal"), "main", "beta", "russia"),
	}
	q := web.NewQuery("q", v.Q, "source", v.Source, "kind", v.Kind, "portal", v.Portal)
	st, err := h.Catalog.Status(ctx)
	v2, ip, merr := h.Catalog.Matches(ctx, catalog.Query{Q: v.Q})
	if err = cmp.Or(err, merr); err != nil {
		return err
	}
	var newest time.Time
	for _, s := range st {
		if s.RefreshedAt.After(newest) {
			newest = s.RefreshedAt
		}
		if s.Failures > 0 {
			v.Failing = append(v.Failing, tr(ctx, "catalog.status.failing", A{"source": s.Source, "since": loc.ShortDate(s.FailingSince), "date": pick(!s.RefreshedAt.IsZero(), loc.ShortDate(s.RefreshedAt), "—")}))
		}
	}
	at, _ := h.Settings.Get(ctx, "routing.catalog_at")
	v.Status = joinDot(tr(ctx, "catalog.status"), cond(!newest.IsZero(), tr(ctx, "catalog.status.refreshed", A{"time": loc.Time(newest)})))
	v.Empty, v.Band = cond(newest.IsZero(), tr(ctx, "catalog.empty", A{"at": at})), cond(web.QueryID(c, "queued") > 0, tr(ctx, "catalog.queued_band", A{"job": web.QueryID(c, "queued")}))
	v.Chips = []ui.Chip{
		{Label: tr(ctx, "catalog.chip.all"), Href: q.With("source", "").Href(searchPath), On: v.Source == ""},
		{Label: tr(ctx, "catalog.chip.v2fly", A{"n": v2}), Href: q.With("source", "v2fly").Href(searchPath), On: v.Source == "v2fly"},
		{Label: tr(ctx, "catalog.chip.iplist", A{"n": ip}), Href: q.With("source", "iplist").Href(searchPath), On: v.Source == "iplist"},
	}
	v.Kinds = []ui.FilterOption{{Label: tr(ctx, "catalog.kind.any")}, {Value: "list", Label: tr(ctx, "catalog.kind.list")}, {Value: "group", Label: tr(ctx, "catalog.kind.group")}, {Value: "site", Label: tr(ctx, "catalog.kind.site")}}
	v.Portals = []ui.FilterOption{{Label: tr(ctx, "catalog.portal.any")}, {Value: "main", Label: "main"}, {Value: "beta", Label: "beta"}, {Value: "russia", Label: "russia"}}
	if v.Q != "" {
		results, more, err := h.Catalog.Search(ctx, catalog.Query{Q: v.Q, Source: v.Source, Kind: v.Kind, Portal: v.Portal, Scope: scope(ctx).Writable()})
		allLists := okC(&err, h.writableLists, ctx)
		if err != nil {
			return err
		}
		v.Rows, v.More = mapSlice(results, func(r catalog.Result) resultRow { return resultRowOf(ctx, q, r, len(allLists)) }), cond(more > 0, trN(ctx, "catalog.more", more))
		if len(results) == 0 {
			lq := strings.ToLower(v.Q)
			v.NoMatch, v.Discover = tr(ctx, "catalog.no_match", A{"q": v.Q}), pick(strings.Contains(lq, "."), lq, lq+".com")
			v.DiscoverHref = discoverPath + "?website=" + url.QueryEscape(v.Discover)
		}
	}
	if sel := c.QueryParam("selector"); sel != "" {
		p := h.previewOf(ctx, sel, q.Href(searchPath))
		v.Preview = &p
	}
	return web.Render(c, http.StatusOK, searchPage(h.sh(c, searchPath, "catalog.title"), v))
}
func resultRowOf(ctx context.Context, q web.Query, r catalog.Result, listCount int) resultRow {
	loc := i18n.From(ctx)
	head := pick(r.Kind == "list", trN(ctx, "catalog.line.list", r.Domains), pick(r.Kind == "group", joinDot(trN(ctx, "catalog.line.group", r.Sites, A{"domains": loc.Number(int64(r.Domains))}), r.Portal), joinDot(tr(ctx, "catalog.line.site", A{"group": r.Group}), r.Portal)))
	row := resultRow{
		Selector: r.Selector, Kind: tr(ctx, "catalog.kind."+r.Kind), PreviewHref: q.With("selector", r.Selector).Href(searchPath), Lists: cond(r.Service != nil, strings.Join(r.Lists, ", ")),
		Line: joinDot(head, cond(r.Portal != "" && r.Portal != "main" && strings.Count(r.Selector, ":") == 2, tr(ctx, "catalog.line.pinned", A{"portal": r.Portal})), cond(!r.Selectable, tr(ctx, "catalog.line.shadowed")), cond(r.Age > 36*time.Hour, trN(ctx, "catalog.age", int(r.Age/(24*time.Hour))))),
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
	loc, v := i18n.From(ctx), previewView{Selector: sel, CloseHref: closeHref}
	p, err := h.Services.Preview(ctx, sel)
	var ee *services.EmptyResolveError
	if err != nil && !errors.As(err, &ee) {
		msg, ok := selectorError(ctx, sel, err)
		v.Err = pick(ok, msg, tr(ctx, "services.err.fetch", A{"error": err.Error()}))
		return v
	}
	if err == nil {
		v.Selector = p.Stored()
	}
	set := p.Resolved.Set
	if it, serr := h.Services.BySelector(ctx, v.Selector); serr == nil {
		names, _ := h.Services.ListsOf(ctx, it.ID, scope(ctx))
		v.Line, v.OpenHref = tr(ctx, "catalog.preview.service", A{"tag": it.Tag, "lists": inLists(ctx, names)}), svcHref(it.ID)
	} else {
		v.Line = tr(ctx, "catalog.preview.new")
		if err == nil && writesAll(ctx) {
			v.AddHref, v.AddNote = listPath+"/add?selector="+url.QueryEscape(v.Selector), tr(ctx, "catalog.preview.creates", A{"tag": p.Tag})
		}
	}
	v.Counts = joinDot(tr(ctx, "catalog.preview.suffix", A{"n": loc.Number(int64(len(set.Suffix)))}), tr(ctx, "catalog.preview.exact", A{"n": loc.Number(int64(len(set.Exact)))}), trN(ctx, "services.skipped_n", len(set.Skipped)))
	v.Names, v.More = capDomains(ctx, set.Suffix, set.Exact, previewNames)
	v.Skipped = set.Skipped
	if ee != nil {
		v.Err, _ = selectorError(ctx, sel, err)
	}
	return v
}

func runState(ctx context.Context, state string) (string, string) {
	return cmp.Or(runStateKinds[state], "ok"), tr(ctx, "discovery.state."+cmp.Or(state, discovery.Done))
}
func viaWord(ctx context.Context, r discovery.Run) string {
	if r.Via == discovery.ViaServer {
		return r.ServerName
	}
	return tr(ctx, "discovery.via."+r.Via)
}
func recentRunLine(ctx context.Context, r discovery.Run) string {
	return tr(ctx, "discovery.recent.line", A{"id": r.ID, "via": viaWord(ctx, r), "when": i18n.From(ctx).Ago(r.CreatedAt)})
}
func (v runView) hostTicked(g discovery.Group, h discovery.Host) bool {
	return pick(v.KeepPicks, v.PickedHosts[h.Host], !g.Ticked && h.Ticked())
}
func (v runView) picked() int {
	n := 0
	for _, g := range v.Run.Groups {
		if g.Ticked {
			n++
		}
		for _, h := range g.Hosts {
			if v.hostTicked(g, h) {
				n++
			}
		}
	}
	return n
}
func (h *handler) viaOptions(ctx context.Context) ([]viaOption, error) {
	out := []viaOption{{Value: discovery.ViaDirect, Label: tr(ctx, "discovery.via.direct"), Note: tr(ctx, "discovery.via.direct.note")}}
	if !h.Discovery.ThroughServers() {
		return out, nil
	}
	out = append(out, viaOption{Value: discovery.ViaAuto, Label: tr(ctx, "discovery.via.auto"), Note: tr(ctx, "discovery.via.auto.note")})
	list, err := h.Discovery.Servers(ctx)
	for _, se := range list {
		out = append(out, viaOption{Value: "server:" + i64(se.ServerID), Label: tr(ctx, "discovery.via.server", A{"name": strings.TrimSpace(se.Flag + " " + se.Name)}), Disabled: se.Health != "healthy", Note: cond(se.Health != "healthy", tr(ctx, "discovery.via.unhealthy", A{"health": se.Health}))})
	}
	return out, err
}
func parseVia(v string) (string, int64) {
	if id, ok := strings.CutPrefix(v, "server:"); ok {
		n, _ := strconv.ParseInt(id, 10, 64)
		return discovery.ViaServer, n
	}
	return v, 0
}
func (h *handler) renderDiscoverForm(c *echo.Context, status int, website, via string, depth int, errs map[string]string) error {
	ctx, err := c.Request().Context(), error(nil)
	opts, recent := okC(&err, h.viaOptions, ctx), ok2(&err, h.Discovery.Recent, ctx, scope(ctx), 20)
	if err != nil {
		return err
	}
	state, detail := h.Discovery.Chromium(ctx)
	return web.Render(c, status, discoverPage(h.sh(c, discoverPath, "discovery.title"), website, via, tr(ctx, "discovery.chromium."+state, A{"detail": detail}), depth, state == discovery.ChromiumConnected, opts, errs, recent))
}
func (h *handler) discoverStart(c *echo.Context) error {
	ctx := c.Request().Context()
	via, sid := parseVia(c.FormValue("via"))
	depth, _ := strconv.Atoi(c.FormValue("depth"))
	id, err := h.Discovery.Start(ctx, discovery.Start{Owner: web.Who(ctx).Member, Website: c.FormValue("website"), Via: via, ServerID: sid, Depth: depth}, web.ActorOf(c))
	return saveResult(c, err, runHref(id), func(errs map[string]string) error {
		return h.renderDiscoverForm(c, http.StatusUnprocessableEntity, c.FormValue("website"), c.FormValue("via"), depth, errs)
	})
}
func (h *handler) runView(ctx context.Context, r discovery.Run) (runView, error) {
	loc, name, err := i18n.From(ctx), discovery.DefaultName(r), error(nil)
	v := runView{
		Run: r, NoBrowser: !h.Discovery.CanVisit(), Errs: map[string]string{}, Name: name, Tag: selector.Slug(name), SaveNote: tr(ctx, "discovery.save.note"),
		Title: pick(r.State == discovery.Done || r.State == discovery.Failed, tr(ctx, "discovery.finished", A{"at": loc.Time(r.FinishedAt), "took": loc.Duration(r.FinishedAt.Sub(r.CreatedAt).Round(time.Second))}), tr(ctx, "discovery.started", A{"at": loc.Time(r.CreatedAt)})),
		Line:  tr(ctx, "discovery.run.line", A{"url": r.URL, "via": viaWord(ctx, r), "registrable": r.Registrable, "depth": tr(ctx, pick(r.Depth > 0, "discovery.depth.links", "discovery.depth.home"))}) + web.OwnerNote(ctx, r.OwnerID),
		Again: okC(&err, h.viaOptions, ctx), Lists: ok0(&err, func() ([]listCheck, error) { return h.listChecks(ctx, nil, true) }),
		Customs: ok2(&err, h.Services.List, ctx, scope(ctx), services.Filter{Source: string(selector.Custom)}),
		IPs: cond(len(r.IPs) > 0, tr(ctx, "discovery.ips", A{"ips": strings.Join(mapSlice(r.IPs, func(ip discovery.Host) string {
			return ip.Host + " · " + trN(ctx, "discovery.n.requests", ip.Requests)
		}), ", ")})),
	}
	var names []string
	for i := range v.Lists {
		v.Lists[i].Targets = strings.Join(mapSlice(ok1(&err, h.Lists.Targets, ctx, v.Lists[i].ID), func(t lists.Target) string { return t.Name }), ", ")
		if v.Lists[i].Checked && v.Lists[i].Targets != "" {
			names = append(names, v.Lists[i].Targets)
		}
	}
	if len(names) > 0 {
		v.SaveNote = tr(ctx, "discovery.save.note_targets", A{"targets": strings.Join(names, ", ")})
	}
	return v, err
}
func suggestionParts(ctx context.Context, s catalog.Suggestion) (string, string, string) {
	line := joinDot(tr(ctx, "discovery.match."+s.Match, A{"name": s.Name}), trN(ctx, "catalog.line.list", s.Domains), s.Portal, cond(len(s.Via) > 0, tr(ctx, "discovery.also_in", A{"lists": strings.Join(s.Via, ", ")})))
	if s.Service == nil {
		return line, tr(ctx, "catalog.not_a_service"), listPath + "/add?selector=" + url.QueryEscape(s.Selector)
	}
	return line, pick(len(s.Lists) == 0, tr(ctx, "discovery.in_no_list", A{"tag": s.Service.Tag}), tr(ctx, "discovery.in_lists", A{"tag": s.Service.Tag, "lists": strings.Join(s.Lists, ", ")})), svcHref(s.Service.ID)
}
func visitText(ctx context.Context, visits []discovery.VisitRecord, i int) (string, string, string) {
	vr := visits[i]
	path := pick(vr.Path == discovery.ViaDirect, tr(ctx, "discovery.visit.direct"), tr(ctx, "discovery.visit.through", A{"name": vr.Path}))
	line := pick(vr.Loaded, tr(ctx, "discovery.visit.loaded", A{"pages": trN(ctx, "discovery.n.pages", vr.Pages), "requests": trN(ctx, "discovery.n.requests", vr.Requests), "hosts": trN(ctx, "discovery.n.hosts", vr.Hosts)}), tr(ctx, "discovery.visit.never", A{"error": vr.Error}))
	note := cond(vr.Failed > 0, tr(ctx, "discovery.visit.failed", A{"failed": vr.Failed, "hosts": vr.Hosts}))
	if i == 0 && len(visits) == 2 && (!vr.Loaded || vr.Failed > 0) {
		note = strings.TrimSpace(note + " " + tr(ctx, "discovery.visit.repeated", A{"name": visits[1].Path}))
	}
	return path, line, note
}
func (h *handler) renderRun(c *echo.Context, status int, r discovery.Run, edit func(*runView)) error {
	v, err := h.runView(c.Request().Context(), r)
	if err != nil {
		return err
	}
	if edit != nil {
		edit(&v)
	}
	s := h.sh(c, discoverPath, "discovery.run.title", A{"host": r.Host})
	s.PageKeys = "discovery.keys"
	return web.Render(c, status, runPage(s, v))
}
func (h *handler) runSave(c *echo.Context, r discovery.Run, p discovery.Pick, err error, to string, onErr func(*runView, string, map[string]string)) error {
	if err == nil {
		return web.Redirect(c, to)
	}
	ctx := c.Request().Context()
	var msg string
	var errs map[string]string
	var ge *lists.GuardError
	var tt *services.TagTakenError
	if fe, ok := fieldErrs(ctx, err); ok {
		errs = fe
	} else if errors.As(err, &ge) {
		msg = guardText(ctx, ge)
	} else if errors.As(err, &tt) {
		errs = map[string]string{"tag": tr(ctx, "services.err.tag_taken")}
	} else if k := matchErrKey(err, errKey{discovery.ErrNoPicks, "discovery.err.no_picks"}, errKey{discovery.ErrNotDone, "discovery.err.not_done"}, errKey{discovery.ErrNotCustom, "discovery.err.service"}, errKey{services.ErrNotFound, "discovery.err.service"}, errKey{lists.ErrNotFound, "lists.err.gone"}); k != "" {
		msg = tr(ctx, k)
	} else {
		return err
	}
	return h.renderRun(c, http.StatusUnprocessableEntity, r, func(v *runView) {
		v.KeepPicks, v.PickedHosts = true, make(map[string]bool, len(p.Exact))
		for _, host := range p.Exact {
			v.PickedHosts[host] = true
		}
		for i := range v.Run.Groups {
			v.Run.Groups[i].Ticked = slices.Contains(p.Suffix, v.Run.Groups[i].Registrable)
		}
		onErr(v, msg, errs)
	})
}
func formPick(c *echo.Context) discovery.Pick {
	f, _ := c.FormValues()
	return discovery.Pick{Suffix: f["group"], Exact: f["host"]}
}
func (h *handler) runCreate(c *echo.Context, r discovery.Run) error {
	ctx, listIDs, p, name, tag := c.Request().Context(), web.FormIDs(c, "list"), formPick(c), c.FormValue("name"), c.FormValue("tag")
	sid, err := h.Discovery.Create(ctx, r.ID, scope(ctx), services.Custom{Name: name, Tag: tag}, p, listIDs, web.ActorOf(c))
	return h.runSave(c, r, p, err, svcHref(sid)+"?added=1", func(v *runView, msg string, errs map[string]string) {
		v.Err, v.Name, v.Tag = msg, name, tag
		maps.Copy(v.Errs, errs)
		for i := range v.Lists {
			v.Lists[i].Checked = slices.Contains(listIDs, v.Lists[i].ID)
		}
	})
}
func (h *handler) runAdd(c *echo.Context, r discovery.Run) error {
	ctx, sid, p := c.Request().Context(), web.FormID(c, "service"), formPick(c)
	return h.runSave(c, r, p, h.Discovery.AddTo(ctx, r.ID, scope(ctx), sid, p, web.ActorOf(c)), svcHref(sid)+"?saved=1", func(v *runView, msg string, errs map[string]string) { v.Err = cmp.Or(msg, firstErr(errs)) })
}
func (h *handler) runAgain(c *echo.Context, r discovery.Run) error {
	ctx := c.Request().Context()
	via, sid := parseVia(c.FormValue("via"))
	id, err := h.Discovery.Again(ctx, r.ID, web.Who(ctx), via, sid, web.ActorOf(c))
	return saveResult(c, err, runHref(id), func(errs map[string]string) error {
		return h.renderRun(c, http.StatusUnprocessableEntity, r, func(v *runView) { v.Err = firstErr(errs) })
	})
}
