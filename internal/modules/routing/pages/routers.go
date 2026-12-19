package pages

import (
	"cmp"
	"context"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/labstack/echo/v5"
	"github.com/tikhonp/proxier/internal/modules/routing/conf"
	"github.com/tikhonp/proxier/internal/modules/routing/lists"
	"github.com/tikhonp/proxier/internal/modules/routing/routeros"
	"github.com/tikhonp/proxier/internal/modules/routing/routers"
	"github.com/tikhonp/proxier/internal/modules/routing/services"
	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/i18n"
	"github.com/tikhonp/proxier/internal/platform/jobs"
	"github.com/tikhonp/proxier/internal/platform/ui"
	"github.com/tikhonp/proxier/internal/platform/web"
)

const (
	routersPath = "/routing/routers"
	historyPage = 20
)

func routerHref(id int64) string { return routersPath + "/" + i64(id) }
func unmanagedHref(id int64, tag string) string {
	return routerHref(id) + "/unmanaged/" + url.PathEscape(tag)
}

func tagParam(c *echo.Context) string {
	if u, err := url.PathUnescape(c.Param("tag")); err == nil {
		return u
	}
	return c.Param("tag")
}

type routerSyncPair struct {
	R routers.Router
	S routers.Sync
}
type unmanagedPair struct {
	R routers.Router
	U routers.UnmanagedTag
}

func (h *handler) registerRouters(r web.Routes) {
	rt := r.Area(access.Routing)
	routerAct := func(fn func(context.Context, int64, access.Scope, string) error, suffix string, conflict ...error) echo.HandlerFunc {
		return postAct(h.loadRouterToChange, func(c *echo.Context, r routers.Router) (string, error) {
			ctx := c.Request().Context()
			return routerHref(r.ID) + suffix, web.StatusError(fn(ctx, r.ID, scope(ctx), web.ActorOf(c)), http.StatusConflict, conflict...)
		})
	}
	routerJob := func(fn func(context.Context, int64, access.Scope, string) (int64, error), suffix string, conflict ...error) echo.HandlerFunc {
		return routerAct(func(ctx context.Context, id int64, sc access.Scope, actor string) error {
			_, err := fn(ctx, id, sc, actor)
			return err
		}, suffix, conflict...)
	}
	ignoreAct := func(ignore bool) echo.HandlerFunc {
		return postAct(h.loadUnmanaged, func(c *echo.Context, p unmanagedPair) (string, error) {
			ctx := c.Request().Context()
			return routerHref(p.R.ID) + "#unmanaged", h.Routers.Ignore(ctx, p.R.ID, scope(ctx), p.U.Tag, ignore, web.ActorOf(c))
		})
	}
	removePost := func(forceKeep bool) echo.HandlerFunc {
		return postAct(h.loadRouterToChange, func(c *echo.Context, r routers.Router) (string, error) {
			clean, ctx := !forceKeep && c.FormValue("clean") == "1", c.Request().Context()
			if _, err := h.Routers.Remove(ctx, r.ID, scope(ctx), clean, web.ActorOf(c)); err != nil {
				return "", web.StatusError(err, http.StatusConflict, routers.ErrState)
			}
			if clean {
				return routerHref(r.ID), nil
			}
			return routersPath + "?removed=" + url.QueryEscape(r.Name), nil
		})
	}
	rt.View.GET(routersPath, h.routersList)
	rt.Manage.GET(routersPath+"/new", h.routerAddPage)
	rt.Manage.POST(routersPath+"/test", h.routerTest)
	rt.Manage.GET(routersPath+"/tests/:test", with(h.loadTest, func(c *echo.Context, t routers.Test) error {
		name, list := c.QueryParam("name"), web.QueryID(c, "list")
		if !web.HTMX(c) {
			return web.Redirect(c, testRedirect(t.RouterID, t.ID, name, list))
		}
		return web.Render(c, http.StatusOK, testArea(t, name, list))
	}))
	rt.Manage.POST(routersPath+"/tests/:test/confirm", postAct(h.loadTest, func(c *echo.Context, t routers.Test) (string, error) {
		ctx := c.Request().Context()
		next, err := h.Routers.Confirm(ctx, t.ID, web.Who(ctx), c.FormValue("decision") == "trust", web.ActorOf(c))
		if errors.Is(err, routers.ErrNotConfirming) {
			next, err = 0, nil
		}
		return testRedirect(t.RouterID, cmp.Or(next, t.ID), c.FormValue("name"), web.FormID(c, "list")), err
	}))
	rt.Manage.POST(routersPath, h.routerCreate)
	rt.View.GET(routersPath+"/:id", with(h.loadRouter, h.routerPage))
	rt.Manage.POST(routersPath+"/:id/sync", routerJob(h.Routers.SyncNow, "?synced=1", routers.ErrNotActive))
	rt.Manage.POST(routersPath+"/:id/preview", routerJob(h.Routers.Preview, "#preview"))
	rt.View.GET(routersPath+"/:id/preview", with(h.loadRouter, h.routerPreviewArea))
	rt.View.GET(routersPath+"/:id/syncs/:sync", with(h.loadRouterSync, h.routerSyncPage))
	rt.View.GET(routersPath+"/:id/syncs/:sync/script.rsc", with(h.loadRouterSync, func(c *echo.Context, p routerSyncPair) error {
		if p.S.Script == "" {
			return echo.ErrNotFound
		}
		return web.Download(c, "proxier-sync-"+strings.ToLower(safeFile(p.R.Name))+"-preview.rsc", "text/plain; charset=utf-8", []byte(p.S.Script))
	}))
	rt.Manage.GET(routersPath+"/:id/edit", with(h.loadRouterToChange, func(c *echo.Context, r routers.Router) error {
		return h.renderRouterEdit(c, http.StatusOK, r, routerForm{Name: r.Name, ListID: r.ListID, Conn: r.Conn}, nil)
	}))
	rt.Manage.POST(routersPath+"/:id/edit", with(h.loadRouterToChange, h.routerEdit))
	rt.Manage.GET(routersPath+"/:id/list", with(h.loadRouterToChange, func(c *echo.Context, r routers.Router) error { return h.renderListPick(c, http.StatusOK, r, "") }))
	rt.Manage.POST(routersPath+"/:id/list", with(h.loadRouterToChange, h.routerSetList))
	rt.Manage.POST(routersPath+"/:id/repair", routerJob(h.Routers.Repair, "?repairing=1", routers.ErrNotActive))
	rt.Manage.GET(routersPath+"/:id/unmanaged/:tag/adopt", with(h.loadUnmanaged, func(c *echo.Context, p unmanagedPair) error {
		ctx := c.Request().Context()
		return renderPage(h, c, http.StatusOK, i18n.T(ctx, "routers.adopt.title", i18n.Args{"tag": p.U.Tag}), routersPath, adoptPage, adoptViewOf(ctx, p.R, p.U))
	}))
	rt.Manage.POST(routersPath+"/:id/unmanaged/:tag/adopt", with(h.loadUnmanaged, h.adoptPost))
	rt.Manage.POST(routersPath+"/:id/unmanaged/:tag/remove", postAct(h.loadUnmanaged, func(c *echo.Context, p unmanagedPair) (string, error) {
		ctx := c.Request().Context()
		_, err := h.Routers.RemoveUnmanaged(ctx, p.R.ID, scope(ctx), p.U.Tag, web.ActorOf(c))
		return routerHref(p.R.ID) + "?synced=1", web.StatusError(err, http.StatusConflict, routers.ErrNotActive)
	}))
	rt.Manage.POST(routersPath+"/:id/unmanaged/:tag/ignore", ignoreAct(true))
	rt.Manage.POST(routersPath+"/:id/unmanaged/:tag/unignore", ignoreAct(false))
	rt.Manage.POST(routersPath+"/:id/pause", routerAct(h.Routers.Pause, "", routers.ErrState))
	rt.Manage.POST(routersPath+"/:id/resume", routerAct(h.Routers.Resume, "?synced=1", routers.ErrState))
	rt.Manage.GET(routersPath+"/:id/remove", with(h.loadRouterToChange, func(c *echo.Context, r routers.Router) error {
		a, err := h.Routers.Applied(c.Request().Context(), r.ID)
		if err != nil {
			return err
		}
		return web.Render(c, http.StatusOK, routerRemovePage(h.shell(c, i18n.T(c.Request().Context(), "routers.remove.title", i18n.Args{"name": r.Name}), routersPath), r, len(a)))
	}))
	rt.Manage.POST(routersPath+"/:id/remove", removePost(false))
	rt.Manage.POST(routersPath+"/:id/remove/keep", removePost(true))
	rt.Manage.POST(routersPath+"/:id/remove/retry", postAct(h.loadRouterToChange, func(c *echo.Context, r routers.Router) (string, error) {
		if r.State != routers.StateRemoving {
			return "", echo.NewHTTPError(http.StatusConflict, "the router is not being removed")
		}
		ctx := c.Request().Context()
		id, err := h.Routers.RemovalJob(ctx, r.ID)
		if err != nil || id == 0 {
			return "", cmp.Or[error](err, echo.NewHTTPError(http.StatusConflict, "no removal to retry"))
		}
		_, err = h.Jobs.Retry(ctx, id, web.ActorOf(c))
		return routerHref(r.ID), err
	}))
}

func (h *handler) loadRouter(c *echo.Context) (routers.Router, error) {
	return loadEntity(c, "id", h.Routers.Get, routers.ErrNotFound)
}

func (h *handler) loadRouterToChange(c *echo.Context) (routers.Router, error) {
	return loadWritable(c, h.Routers.Get, func(x routers.Router) int64 { return x.OwnerID }, routers.ErrNotFound)
}

func (h *handler) loadUnmanaged(c *echo.Context) (unmanagedPair, error) {
	r, err := h.loadRouterToChange(c)
	if err != nil {
		return unmanagedPair{}, err
	}
	ctx := c.Request().Context()
	u, err := h.Routers.UnmanagedOne(ctx, r.ID, scope(ctx), tagParam(c))
	return unmanagedPair{r, u}, web.NotFound(err, routers.ErrNoSuchTag)
}

func (h *handler) loadRouterSync(c *echo.Context) (routerSyncPair, error) {
	r, err := h.loadRouter(c)
	if err != nil {
		return routerSyncPair{}, err
	}
	id, err := web.ParamID(c, "sync")
	if err != nil {
		return routerSyncPair{}, err
	}
	s, err := h.Routers.SyncRecord(c.Request().Context(), r.ID, id)
	return routerSyncPair{r, s}, web.NotFound(err, routers.ErrNotFound)
}

func (h *handler) loadTest(c *echo.Context) (routers.Test, error) {
	t, err := loadEntity(c, "test", h.Routers.Test, routers.ErrTestNotFound)
	if err != nil || t.RouterID == 0 {
		return t, err
	}
	ctx := c.Request().Context()
	_, err = h.Routers.Get(ctx, t.RouterID, scope(ctx))
	return t, web.NotFound(err, routers.ErrNotFound)
}

var (
	statusKinds = map[string]string{routers.StatusSynced: "ok", routers.StatusSyncing: "running", routers.StatusFailed: "broken", routers.StatusUntested: "look"}
	planKinds   = map[string]string{routers.Update: "running", routers.Remove: "broken", routers.Unmanaged: "look", routers.Forget: "off"}
)

func statusKind(st string) string   { return cmp.Or(statusKinds[st], "unknown") }
func planKind(action string) string { return cmp.Or(planKinds[action], "ok") }

func testPollHref(id int64, name string, list int64) string {
	return routersPath + "/tests/" + i64(id) + cond(name != "" || list != 0, "?name="+url.QueryEscape(name)+"&list="+i64(list))
}

func (h *handler) optTest(ctx context.Context, id, routerID int64, checkRouter bool) *routers.Test {
	if id == 0 {
		return nil
	}
	if t, err := h.Routers.Test(ctx, id, scope(ctx)); err == nil && (!checkRouter || t.RouterID == routerID) {
		return &t
	}
	return nil
}

func (h *handler) failureStep(ctx context.Context, id int64) (string, error) {
	f, ok, err := h.Routers.LastFailure(ctx, id)
	if err != nil || !ok {
		return "", err
	}
	return f.Step, nil
}

func (h *handler) routerWord(ctx context.Context, r routers.Router) (kind, word string, busy routers.Now, err error) {
	loc := i18n.From(ctx)
	if r.State != "active" {
		return "off", i18n.T(ctx, "routers.state."+r.State), busy, nil
	}
	if busy, err = h.Routers.Busy(ctx, r.ID); err != nil {
		return "", "", busy, err
	}
	st := routers.StatusOf(r, busy.Syncing)
	kind = statusKind(st)
	switch {
	case busy.Syncing:
		return kind, i18n.T(ctx, "routers.word.syncing"), busy, nil
	case busy.Queued && !busy.Retry && busy.StartAt.After(h.Now()):
		return "running", i18n.T(ctx, "routers.word.waits", i18n.Args{"in": loc.Duration(busy.StartAt.Sub(h.Now()).Round(time.Second))}), busy, nil
	case st == routers.StatusSynced:
		return kind, i18n.T(ctx, "routers.word.synced", i18n.Args{"ago": loc.Ago(r.LastSyncAt)}), busy, nil
	case st == routers.StatusFailed:
		step, err := h.failureStep(ctx, r.ID)
		if err != nil {
			return "", "", busy, err
		}
		return kind, pick(step != "", i18n.T(ctx, "routers.word.failed", i18n.Args{"step": step}), i18n.T(ctx, "routers.status.failed")), busy, nil
	case st == routers.StatusUntested:
		return kind, i18n.T(ctx, "routers.word.untested"), busy, nil
	}
	return kind, i18n.T(ctx, "routers.word.never"), busy, nil
}

func addrLine(ctx context.Context, r routers.Router) string {
	via := ""
	if r.Conn.JumpHost != "" {
		via = i18n.T(ctx, pick(r.Conn.Tailnet, "routers.via_tailnet_jump", "routers.via_jump"), i18n.Args{"jump": r.Conn.JumpHost})
	} else if r.Conn.Tailnet {
		via = i18n.T(ctx, "routers.via_tailnet")
	}
	return joinDot(r.Conn.Host, via, r.Board, strings.TrimSuffix(r.Version, " (stable)"))
}

func syncSummary(ctx context.Context, s routers.Sync) string {
	loc := i18n.From(ctx)
	return cmp.Or(joinDot(
		cond(s.Added > 0, loc.N("routers.sum.added", int64(s.Added))),
		cond(s.Updated > 0, loc.N("routers.sum.updated", int64(s.Updated))),
		cond(s.Removed > 0, loc.N("routers.sum.removed", int64(s.Removed))),
		cond(s.Recorded > 0, loc.N("routers.sum.recorded", int64(s.Recorded))),
	), i18n.T(ctx, "routers.sum.nothing"))
}

func syncStatus(ctx context.Context, s routers.Sync) (marker, word, detail string) {
	loc := i18n.From(ctx)
	switch s.State {
	case "done":
		return "ok", i18n.T(ctx, "routers.result.done"), joinDot(
			pick(s.Kind == "preview", i18n.T(ctx, "routers.result.previewed"), syncSummary(ctx, s)),
			cond(!s.FinishedAt.IsZero(), loc.Duration(s.FinishedAt.Sub(s.StartedAt).Round(time.Second))),
			cond(s.Trigger != "", i18n.T(ctx, "routers.trigger."+s.Trigger)),
		)
	case "failed":
		return "broken", i18n.T(ctx, "routers.result.failed", i18n.Args{"step": s.Step}), s.Error
	case "cancelled":
		return "off", i18n.T(ctx, "routers.result.cancelled"), ""
	}
	return "running", i18n.T(ctx, "routers.result.running"), ""
}

func hopStatus(ctx context.Context, hp routers.Hop) (kind, result string) {
	switch hp.Result {
	case routers.HopUp:
		return "ok", i18n.T(ctx, pick(hp.Kind == "tailnet", "routers.hop.up_tailnet", "routers.hop.up"))
	case routers.HopNotTried:
		return "off", pick(hp.Via != "", i18n.T(ctx, "routers.hop.via", i18n.Args{"via": hp.Via}), i18n.T(ctx, "routers.hop.not-tried"))
	}
	return "broken", i18n.T(ctx, "routers.hop."+hp.Result)
}

func unmanagedHint(ctx context.Context, u routers.UnmanagedTag) string {
	switch {
	case !routers.Adoptable(u.Tag):
		return i18n.T(ctx, "routers.unmanaged.invalid")
	case len(u.Catalog) > 0:
		return i18n.T(ctx, "routers.unmanaged.catalog", i18n.Args{"selector": u.Catalog[0]})
	case u.Existing != nil:
		return i18n.T(ctx, "routers.unmanaged.existing", i18n.Args{"tag": u.Tag})
	}
	return ""
}

func unmanagedRemoveAction(ctx context.Context, r routers.Router, u routers.UnmanagedTag, id string, small bool) ui.Action {
	return ui.Action{
		ID: id, Label: "routers.unmanaged.remove", Method: "POST", Href: unmanagedHref(r.ID, u.Tag) + "/remove", Small: small, Kind: ui.Danger,
		Confirm: &ui.Confirm{
			Strength: 2,
			Title:    i18n.From(ctx).N("routers.unmanaged.remove.title", int64(u.Entries), i18n.Args{"tag": u.Tag, "router": r.Name}),
			Body:     i18n.T(ctx, "routers.unmanaged.remove.body", i18n.Args{"router": r.Name}),
		},
	}
}

type routerRow struct {
	R                         routers.Router
	Kind, Word, Detail, Watch string
	Watched                   bool
}

func (r routerRow) rank() int {
	return pick(r.R.State == routers.StateActive && r.R.LastResult == "failed", 0, pick(r.Watched, 1, 2))
}

func (h *handler) routersList(c *echo.Context) error {
	ctx, loc := c.Request().Context(), i18n.From(c.Request().Context())
	rs, err := h.Routers.List(ctx, scope(ctx))
	if err != nil {
		return err
	}
	rows := make([]routerRow, len(rs))
	for i, r := range rs {
		row := routerRow{R: r}
		var busy routers.Now
		if row.Kind, row.Word, busy, err = h.routerWord(ctx, r); err != nil {
			return err
		}
		if row.Watch, row.Watched, err = h.watchOf(ctx, r); err != nil {
			return err
		}
		if r.Awaiting() {
			row.Kind, row.Word = "look", i18n.T(ctx, pick(r.AwaitingUntil.After(h.Now()), "routers.awaiting.trying", "routers.awaiting.never"), i18n.Args{"date": loc.ShortDate(r.AwaitingUntil)})
		}
		extra, retry := "", ""
		switch r.LastResult {
		case "failed":
			extra, retry = r.LastError, cond(busy.Retry, i18n.T(ctx, "routers.retry_at", i18n.Args{"time": loc.Clock(busy.StartAt)}))
		case "synced":
			if ss, err := h.Routers.Syncs(ctx, r.ID, 0, 1); err != nil {
				return err
			} else if len(ss) > 0 && ss[0].Kind == "sync" && ss[0].State == "done" {
				extra = syncSummary(ctx, ss[0])
			}
		}
		row.Detail = joinDot(cond(!r.LastSyncAt.IsZero(), loc.Ago(r.LastSyncAt)), extra, retry)
		rows[i] = row
	}
	slices.SortStableFunc(rows, func(a, b routerRow) int {
		return cmp.Or(cmp.Compare(a.rank(), b.rank()), cmp.Compare(strings.ToLower(a.R.Name), strings.ToLower(b.R.Name)))
	})
	notice := cond(c.QueryParam("removed") != "", i18n.T(ctx, "routers.band.removed", i18n.Args{"name": c.QueryParam("removed")}))
	return web.Render(c, http.StatusOK, routersPage(h.shell(c, i18n.T(ctx, "routers.title"), routersPath), rows, notice))
}

func (h *handler) watchOf(ctx context.Context, r routers.Router) (string, bool, error) {
	if len(r.Drift) > 0 {
		return i18n.T(ctx, "routers.watch.drift", i18n.Args{"tags": strings.Join(r.Drift, ", ")}), true, nil
	}
	us, err := h.Routers.Unmanaged(ctx, r.ID, scope(ctx))
	if err != nil {
		return "", false, err
	}
	var tags []string
	for _, u := range us {
		if !u.Ignored {
			tags = append(tags, u.Tag)
		}
	}
	if len(tags) > 0 {
		return i18n.From(ctx).N("routers.watch.unmanaged", int64(len(tags)), i18n.Args{"tags": strings.Join(tags, ", ")}), true, nil
	}
	return i18n.T(ctx, "routers.watch.none"), false, nil
}

// ------------------------------------------------------------------ add router & tests

type routerForm struct {
	Name   string
	ListID int64
	Conn   routers.Connection
}

func readRouterForm(c *echo.Context, listID int64) routerForm {
	port, _ := strconv.Atoi(strings.TrimSpace(c.FormValue("port")))
	jport, _ := strconv.Atoi(strings.TrimSpace(c.FormValue("jump_port")))
	return routerForm{
		Name: c.FormValue("name"), ListID: listID,
		Conn: routers.Connection{
			Host: c.FormValue("host"), Port: port, User: c.FormValue("user"),
			JumpHost: c.FormValue("jump_host"), JumpPort: jport, JumpUser: c.FormValue("jump_user"),
			Tailnet: c.FormValue("first_hop") == "tailnet",
			Names:   routeros.Names{List: c.FormValue("list_name"), Forwarder: c.FormValue("forwarder")},
		},
	}
}

func testRedirect(routerID, testID int64, name string, list int64) string {
	if routerID != 0 {
		return routerHref(routerID) + "?test=" + i64(testID) + "#connection"
	}
	return routersPath + "/new?test=" + i64(testID) + cond(name != "", "&name="+url.QueryEscape(name)) + cond(list != 0, "&list="+i64(list))
}

type rtAddView struct {
	F          routerForm
	Lists      []lists.List
	Key        string
	Errs       map[string]string
	Test       *routers.Test
	TestListID int64
	TestID     int64
	Tailnet    bool
}

func (h *handler) rtRenderAdd(c *echo.Context, status int, v rtAddView) error {
	ctx := c.Request().Context()
	all, err := h.writableLists(ctx)
	if err != nil {
		return err
	}
	v.Lists = all
	if v.F.ListID == 0 && len(all) > 0 {
		v.F.ListID = all[0].ID
	}
	if key, _, err := h.SSH.PublicKey(ctx); err == nil {
		v.Key = strings.TrimSpace(key)
	}
	v.Tailnet = h.Routers.TailnetRunning(ctx)
	return renderPage(h, c, status, i18n.T(ctx, "routers.add.title"), routersPath, routerAddPage, v)
}

func (h *handler) routerAddPage(c *echo.Context) error {
	ctx := c.Request().Context()
	listID, err := h.defaultListID(ctx)
	if err != nil {
		return err
	}
	conn := routers.Connection{}.Normalize()
	conn.Host, conn.Tailnet = "", h.Routers.TailnetRunning(ctx)
	v := rtAddView{F: routerForm{Name: c.QueryParam("name"), ListID: cmp.Or(web.QueryID(c, "list"), listID), Conn: conn}}
	if t := h.optTest(ctx, web.QueryID(c, "test"), 0, true); t != nil {
		v.F.Conn, v.TestID, v.Test, v.TestListID = t.Conn, t.ID, t, web.QueryID(c, "list")
	}
	return h.rtRenderAdd(c, http.StatusOK, v)
}

func (h *handler) routerTest(c *echo.Context) error {
	ctx, rid, f := c.Request().Context(), web.FormID(c, "router"), readRouterForm(c, web.FormID(c, "list"))
	conn := f.Conn
	if rid != 0 {
		r, err := h.Routers.Get(ctx, rid, scope(ctx))
		if err = web.NotFound(err, routers.ErrNotFound); err != nil {
			return err
		}
		conn = r.Conn
	}
	id, err := h.Routers.StartTest(ctx, rid, web.Who(ctx), conn, web.ActorOf(c))
	return saveResult(c, err, testRedirect(rid, id, f.Name, f.ListID), func(errs map[string]string) error {
		return h.rtRenderAdd(c, http.StatusUnprocessableEntity, rtAddView{F: f, Errs: errs})
	})
}

func (h *handler) routerCreate(c *echo.Context) error {
	ctx, f, testID := c.Request().Context(), readRouterForm(c, web.FormID(c, "list")), web.FormID(c, "test")
	id, err := h.Routers.Create(ctx, web.Who(ctx), f.Name, f.ListID, f.Conn, testID, web.ActorOf(c))
	return saveResult(c, err, routerHref(id)+"?added=1", func(errs map[string]string) error {
		return h.rtRenderAdd(c, http.StatusUnprocessableEntity, rtAddView{F: f, Errs: errs, TestID: testID, TestListID: f.ListID, Test: h.optTest(ctx, testID, 0, false)})
	})
}

// ------------------------------------------------------------------ the router page & lifecycle

type routerView struct {
	DriftRepair, RemovingFailed            bool
	R                                      routers.Router
	Kind, Word, Line, Notice, TagsNote     string
	OlderHref, FailRetry, RouterFP, JumpFP string
	AwaitingText, AwaitingErr, AwaitingKey string
	DriftText, DriftCheck                  string
	RemovingJob, PreviewWait               int64
	FailHops                               []routers.Hop
	Preview                                *routers.Sync
	Tags                                   []routers.TagPlan
	Test                                   *routers.Test
	History                                []routers.Sync
	Activity                               []ui.EventLine
	Unmanaged, Ignored                     []routers.UnmanagedTag
}

func (h *handler) hostFP(ctx context.Context, addr string) string {
	if k, err := h.SSH.KnownHost(ctx, addr); err == nil {
		return k.Fingerprint
	}
	return i18n.T(ctx, "routers.not_pinned")
}

func (h *handler) routerPage(c *echo.Context, r routers.Router) error {
	ctx, loc := c.Request().Context(), i18n.From(c.Request().Context())
	busy, err := h.Routers.Busy(ctx, r.ID)
	if err != nil {
		return err
	}
	view, err := h.Lists.View(ctx, r.ListID, nil)
	if err != nil {
		return err
	}
	st := routers.StatusOf(r, busy.Syncing)
	v := routerView{
		R: r, Kind: statusKind(st), RouterFP: h.hostFP(ctx, r.Conn.Address()),
		Word: joinDot(i18n.T(ctx, "routers.status."+st), cond(!r.LastSyncAt.IsZero() && !busy.Syncing, loc.Ago(r.LastSyncAt))),
		Line: joinDot(
			i18n.T(ctx, "routers.state."+r.State),
			i18n.T(ctx, "routers.follows", i18n.Args{"list": r.List, "services": loc.N("routers.services", int64(len(view.Members))), "domains": loc.Number(int64(view.Result.Count()))}),
			cond(r.Version != "", "RouterOS "+strings.TrimSuffix(r.Version, " (stable)")), r.Board,
		) + web.OwnerNote(ctx, r.OwnerID),
		FailRetry: cond(r.LastResult == "failed" && r.State != routers.StateAwaiting && busy.Retry, i18n.T(ctx, "routers.band.retry", i18n.Args{"time": loc.Clock(busy.StartAt)})),
	}
	if r.Conn.JumpHost != "" {
		v.JumpFP = h.hostFP(ctx, r.Conn.JumpAddress())
	}
	if tag := c.QueryParam("adopted"); tag != "" {
		v.Notice = i18n.T(ctx, "routers.band.adopted", i18n.Args{"tag": tag})
	} else if !(c.QueryParam("added") == "1" && !r.Connected() && r.State == "active") {
		v.Notice = queryBand(c,
			[2]string{"added", "routers.band.added"}, [2]string{"synced", "routers.band.sync_queued"},
			[2]string{"saved", "routers.band.saved"}, [2]string{"repairing", "routers.band.repairing"},
		)
	}
	last, planned, err := h.Routers.LatestPlan(ctx, r.ID)
	if err != nil {
		return err
	}
	if planned {
		v.Tags, v.TagsNote = last.Plan, i18n.T(ctx, "routers.tags.note", i18n.Args{"time": loc.Time(last.ReadAt), "kind": i18n.T(ctx, "routers.kind."+last.Kind)})
	}
	if p, ok, err := h.Routers.LatestPreview(ctx, r.ID); err != nil {
		return err
	} else if superseded := planned && last.Kind == "sync" && last.ID > p.ID; ok && c.QueryParam("closed") != i64(p.ID) && !superseded {
		v.Preview, v.PreviewWait = &p, busy.PreviewWaits
	}
	if err := h.lifeOf(ctx, &v); err != nil {
		return err
	}
	testID := web.QueryID(c, "test")
	if testID == 0 {
		if t, ok, err := h.Routers.LatestTest(ctx, r.ID); err != nil {
			return err
		} else if ok && (t.State == routers.TestRunning || t.State == routers.TestConfirm) {
			testID = t.ID
		}
	}
	v.Test = h.optTest(ctx, testID, r.ID, true)
	if ss, err := h.Routers.Syncs(ctx, r.ID, web.QueryID(c, "before"), historyPage+1); err != nil {
		return err
	} else {
		if len(ss) > historyPage {
			ss = ss[:historyPage]
			v.OlderHref = routerHref(r.ID) + "?before=" + i64(ss[len(ss)-1].ID) + "#history"
		}
		v.History = ss
	}
	if v.Activity, err = h.recentActivity(ctx, routers.Subject(r.ID), r.Name, "routing.router_updated", func(p map[string]any) string {
		return "routers.event." + firstComma(p)
	}); err != nil {
		return err
	}
	return renderPage(h, c, http.StatusOK, r.Name, routersPath, routerPage, v)
}

func (h *handler) lifeOf(ctx context.Context, v *routerView) error {
	r, loc := v.R, i18n.From(ctx)
	switch r.State {
	case routers.StateAwaiting:
		v.AwaitingText = i18n.T(ctx, pick(r.AwaitingUntil.After(h.Now()), "routers.band.awaiting", "routers.band.awaiting_over"), i18n.Args{"date": loc.ShortDate(r.AwaitingUntil)})
		if pk, _, err := h.SSH.PublicKey(ctx); err == nil {
			v.AwaitingKey = pk
		}
		if probes, err := h.Jobs.List(ctx, jobs.Filter{Type: routers.JobProbe, Subject: routers.Subject(r.ID), Limit: 1}); err != nil {
			return err
		} else if len(probes) > 0 && probes[0].State == jobs.Failed {
			v.AwaitingErr = i18n.T(ctx, "routers.band.probe_error", i18n.Args{"time": loc.Time(probes[0].CreatedAt.Time), "error": probes[0].Error})
		}
	case routers.StateRemoving:
		if id, err := h.Routers.RemovalJob(ctx, r.ID); err != nil {
			return err
		} else if v.RemovingJob = id; id == 0 {
			v.RemovingFailed = true
		} else if j, err := h.Jobs.Job(ctx, id); err == nil && (j.State == jobs.Failed || j.State == jobs.Cancelled) {
			v.RemovingFailed = true
		}
	}
	var repair bool
	if len(r.Drift) > 0 || !r.ReadAt.IsZero() {
		var err error
		if repair, err = h.Settings.GetBool(ctx, conf.DriftRepair); err != nil {
			return err
		}
	}
	if len(r.Drift) > 0 {
		d, _, err := h.Routers.LatestDrift(ctx, r.ID)
		if err != nil {
			return err
		}
		var what []string
		for _, p := range d.Plan {
			switch n := int64(p.Want - p.Have); {
			case n > 0:
				what = append(what, loc.N("routers.drift.fewer", n, i18n.Args{"tag": p.Tag}))
			case n < 0:
				what = append(what, loc.N("routers.drift.more", -n, i18n.Args{"tag": p.Tag}))
			default:
				what = append(what, i18n.T(ctx, "routers.drift.differs", i18n.Args{"tag": p.Tag}))
			}
		}
		joined := strings.Join(pick(len(what) > 0, what, r.Drift), "; ")
		v.DriftRepair = !repair
		v.DriftText = pick(!r.DriftCheckedAt.IsZero(), i18n.T(ctx, "routers.band.drift", i18n.Args{"time": loc.Time(r.DriftCheckedAt), "what": joined}), i18n.T(ctx, "routers.drift")+": "+joined)
	}
	if r.LastResult == "failed" && r.State != routers.StateAwaiting {
		if f, ok, err := h.Routers.LastFailure(ctx, r.ID); err != nil {
			return err
		} else if ok && f.Step == routers.StepConnect {
			v.FailHops = routers.Hops(r, f, h.Routers.TailnetStatus(ctx))
		}
	}
	us, err := h.Routers.Unmanaged(ctx, r.ID, scope(ctx))
	if err != nil {
		return err
	}
	for _, u := range us {
		if u.Ignored {
			v.Ignored = append(v.Ignored, u)
		} else {
			v.Unmanaged = append(v.Unmanaged, u)
		}
	}
	if r.ReadAt.IsZero() {
		return nil
	}
	every, err := h.Settings.GetDuration(ctx, conf.DriftEvery)
	if err != nil {
		return err
	}
	v.DriftCheck = i18n.T(ctx, pick(repair, "routers.conn.drift.on", "routers.conn.drift.off"), i18n.Args{"every": loc.Duration(every)})
	return nil
}

func previewRead(ctx context.Context, s routers.Sync) string {
	if s.State != "done" {
		return ""
	}
	loc := i18n.From(ctx)
	return i18n.T(ctx, "routers.preview.read", i18n.Args{"time": loc.Time(s.ReadAt) + s.ReadAt.In(loc.TZ).Format(":05")})
}

func previewCounts(ctx context.Context, s routers.Sync) string {
	loc, unmanaged := i18n.From(ctx), 0
	for _, p := range s.Plan {
		if p.Action == routers.Unmanaged {
			unmanaged++
		}
	}
	return joinDot(
		cond(s.Added+s.Updated > 0, loc.N("routers.preview.updates", int64(s.Added+s.Updated))),
		cond(s.Removed > 0, loc.N("routers.preview.removals", int64(s.Removed))),
		cond(s.Recorded > 0, loc.N("routers.preview.recorded", int64(s.Recorded))),
		loc.N("routers.preview.unchanged", int64(s.Unchanged)),
		cond(unmanaged > 0, loc.N("routers.preview.unmanaged", int64(unmanaged))),
	)
}

func (h *handler) routerPreviewArea(c *echo.Context, r routers.Router) error {
	if !web.HTMX(c) {
		return web.Redirect(c, routerHref(r.ID)+"#preview")
	}
	ctx := c.Request().Context()
	p, ok, err := h.Routers.LatestPreview(ctx, r.ID)
	if err != nil || !ok {
		if err != nil {
			return err
		}
		return c.NoContent(http.StatusOK)
	}
	busy, err := h.Routers.Busy(ctx, r.ID)
	if err != nil {
		return err
	}
	return web.Render(c, http.StatusOK, previewArea(p, scope(ctx).Writes(r.OwnerID), busy.PreviewWaits))
}

func (h *handler) routerSyncPage(c *echo.Context, p routerSyncPair) error {
	ctx := c.Request().Context()
	title := i18n.T(ctx, "routers.sync.title", i18n.Args{"kind": i18n.T(ctx, "routers.kind."+p.S.Kind), "id": p.S.ID})
	return web.Render(c, http.StatusOK, routerSyncPage(h.shell(c, title, routersPath), p.R, p.S, cond(!p.S.ReadAt.IsZero(), i18n.From(ctx).Time(p.S.ReadAt))))
}

func safeFile(s string) string {
	return strings.Map(func(r rune) rune {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_' || r == '.' {
			return r
		}
		return '-'
	}, s)
}

// ------------------------------------------------------------------ edit, list, adopt

func (h *handler) renderRouterEdit(c *echo.Context, status int, r routers.Router, f routerForm, errs map[string]string) error {
	return web.Render(c, status, routerEditPage(h.shell(c, i18n.T(c.Request().Context(), "routers.edit.title", i18n.Args{"name": r.Name}), routersPath), r, f, errs))
}

func (h *handler) routerEdit(c *echo.Context, r routers.Router) error {
	ctx, f := c.Request().Context(), readRouterForm(c, r.ListID)
	_, err := h.Routers.Edit(ctx, r.ID, scope(ctx), f.Name, f.Conn, web.ActorOf(c))
	return saveResult(c, err, routerHref(r.ID)+"?saved=1", func(errs map[string]string) error {
		return h.renderRouterEdit(c, http.StatusUnprocessableEntity, r, f, errs)
	})
}

func (h *handler) renderListPick(c *echo.Context, status int, r routers.Router, errMsg string) error {
	ctx := c.Request().Context()
	all, err := h.writableLists(ctx)
	if err != nil {
		return err
	}
	return web.Render(c, status, routerListPage(h.shell(c, i18n.T(ctx, "routers.list.title", i18n.Args{"name": r.Name}), routersPath), r, all, errMsg))
}

func (h *handler) routerSetList(c *echo.Context, r routers.Router) error {
	ctx := c.Request().Context()
	err := h.Routers.SetList(ctx, r.ID, scope(ctx), web.FormID(c, "list"), web.ActorOf(c))
	return saveResult(c, err, routerHref(r.ID)+"?saved=1", func(errs map[string]string) error {
		return h.renderListPick(c, http.StatusUnprocessableEntity, r, errs["list"])
	})
}

type adoptOffer struct{ How, Label, What string }

type adoptView struct {
	R            routers.Router
	U            routers.UnmanagedTag
	Intro, Error string
	Offers       []adoptOffer
}

func adoptViewOf(ctx context.Context, r routers.Router, u routers.UnmanagedTag) adoptView {
	loc := i18n.From(ctx)
	v := adoptView{R: r, U: u, Intro: loc.N("routers.adopt.intro", int64(u.Entries), i18n.Args{"tag": u.Tag, "router": r.Name, "list": r.List})}
	if !routers.Adoptable(u.Tag) {
		v.Intro = i18n.T(ctx, "routers.adopt.invalid", i18n.Args{"tag": u.Tag})
		return v
	}
	for _, sel := range u.Catalog {
		if u.Existing == nil && !writesAll(ctx) {
			break
		}
		how, _, _ := strings.Cut(sel, ":")
		v.Offers = append(v.Offers, adoptOffer{how, i18n.T(ctx, "routers.adopt.as", i18n.Args{"selector": sel}), i18n.T(ctx, "routers.adopt.as.what", i18n.Args{"list": r.List})})
	}
	if u.Existing != nil {
		v.Offers = append(v.Offers, adoptOffer{routers.AdoptExisting, i18n.T(ctx, "routers.adopt.existing", i18n.Args{"tag": u.Tag, "list": r.List}), i18n.T(ctx, "routers.adopt.existing.what")})
	} else {
		v.Offers = append(v.Offers, adoptOffer{routers.AdoptCustom, loc.N("routers.adopt.custom", int64(u.Entries)), i18n.T(ctx, "routers.adopt.custom.what", i18n.Args{"tag": u.Tag})})
	}
	return v
}

func (h *handler) adoptPost(c *echo.Context, p unmanagedPair) error {
	ctx, r, u := c.Request().Context(), p.R, p.U
	_, err := h.Routers.Adopt(ctx, r.ID, scope(ctx), u.Tag, c.FormValue("how"), web.ActorOf(c))
	var ge *lists.GuardError
	var taken *services.TagTakenError
	errMsg := ""
	switch {
	case err == nil:
		return web.Redirect(c, routerHref(r.ID)+"?adopted="+url.QueryEscape(u.Tag))
	case errors.As(err, &ge):
		errMsg = ge.Error()
	case errors.Is(err, routers.ErrInvalidTag), errors.Is(err, routers.ErrNoOffer), errors.As(err, &taken):
		return echo.NewHTTPError(http.StatusConflict, "that way of adopting isn't offered")
	default:
		errs, ok := fieldErrs(ctx, err)
		if !ok {
			return err
		}
		errMsg = firstErr(errs)
	}
	v := adoptViewOf(ctx, r, u)
	v.Error = errMsg
	return renderPage(h, c, http.StatusConflict, i18n.T(ctx, "routers.adopt.title", i18n.Args{"tag": u.Tag}), routersPath, adoptPage, v)
}

// ------------------------------------------------------------------ dashboard

type dashRouter struct {
	ID               int64
	Name, Kind, Word string
}
type dashSnap struct {
	ID  int64
	Tag string
	Pct int
}

// DashView is the dashboard's Routing area.
type DashView struct {
	InSync, Digest string
	Routers        []dashRouter
	Snapshots      []dashSnap
}

// Dashboard builds the dashboard's Routing area (nil when nothing is configured).
func Dashboard(ctx context.Context, d Deps, w access.Who) (*DashView, error) {
	h, loc, sc := &handler{Deps: d}, i18n.From(ctx), w.Scope(access.Routing)
	rs, err := d.Routers.List(ctx, sc)
	if err != nil {
		return nil, err
	}
	var rows []services.Row
	if lists.WritesAll(sc) {
		if rows, err = d.Services.List(ctx, sc, services.Filter{State: "waiting"}); err != nil {
			return nil, err
		}
	}
	ev, digested, err := d.Refresh.LastDigest(ctx)
	if err != nil || (len(rs) == 0 && len(rows) == 0 && !digested) {
		return nil, err
	}
	v := &DashView{Digest: i18n.T(ctx, "routers.dash.refresh.none")}
	var attention, rest []dashRouter
	inSync := 0
	for _, r := range rs {
		row := dashRouter{ID: r.ID, Name: r.Name}
		watch, watched, err := h.watchOf(ctx, r)
		if err != nil {
			return nil, err
		}
		switch {
		case r.State == routers.StateActive && r.LastResult == "failed":
			step, err := h.failureStep(ctx, r.ID)
			if err != nil {
				return nil, err
			}
			row.Kind = "broken"
			row.Word = pick(step != "", i18n.T(ctx, "routers.dash.failed", i18n.Args{"step": step, "ago": loc.Ago(r.LastSyncAt)}), i18n.T(ctx, "routers.status.failed")+" · "+loc.Ago(r.LastSyncAt))
			attention = append(attention, row)
			continue
		case watched:
			row.Kind, row.Word = "look", strings.TrimPrefix(watch, "▲ ")
			attention = append(attention, row)
			continue
		case r.State == routers.StateAwaiting:
			row.Kind, row.Word = "look", i18n.T(ctx, "routers.state.awaiting")
		case r.State != routers.StateActive:
			row.Kind, row.Word = "off", i18n.T(ctx, "routers.state."+r.State)
		case r.LastResult == "synced":
			inSync++
			row.Kind, row.Word = "ok", i18n.T(ctx, "routers.word.synced", i18n.Args{"ago": loc.Ago(r.LastSyncAt)})
		default:
			row.Kind, row.Word = "unknown", i18n.T(ctx, "routers.word.never")
		}
		rest = append(rest, row)
	}
	v.Routers, v.InSync = rest, cond(len(rs) > 0, loc.N("routers.dash.in_sync", int64(inSync)))
	if len(attention) > 0 {
		v.Routers = attention
		for _, r := range rest {
			if r.Kind == "look" {
				v.Routers = append(v.Routers, r)
			}
		}
	}
	for _, s := range rows {
		if sn, ok, err := d.Refresh.Waiting(ctx, s.ID); err != nil {
			return nil, err
		} else if ok {
			v.Snapshots = append(v.Snapshots, dashSnap{ID: s.ID, Tag: s.Tag, Pct: sn.LostPct})
		}
	}
	if digested {
		v.Digest = loc.N("routers.dash.digest", payloadInt(ev.Payload["changed"]), i18n.Args{
			"time": loc.Time(ev.Time.Time), "added": loc.Number(payloadInt(ev.Payload["added"])),
			"removed": loc.Number(payloadInt(ev.Payload["removed"])), "rejected": loc.Number(payloadInt(ev.Payload["rejected"])),
		})
	}
	return v, nil
}

func payloadInt(v any) int64 {
	switch n := v.(type) {
	case float64:
		return int64(n)
	case int:
		return int64(n)
	case int64:
		return n
	}
	return 0
}
