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

	"github.com/a-h/templ"
	"github.com/aymanbagabas/go-udiff"
	"github.com/labstack/echo/v5"
	"github.com/tikhonp/proxier/internal/modules/routing/conf"
	"github.com/tikhonp/proxier/internal/modules/routing/lists"
	"github.com/tikhonp/proxier/internal/modules/routing/routeros"
	"github.com/tikhonp/proxier/internal/modules/routing/routers"
	"github.com/tikhonp/proxier/internal/modules/routing/services"
	"github.com/tikhonp/proxier/internal/modules/routing/shadowrocket"
	sragent "github.com/tikhonp/proxier/internal/modules/routing/shadowrocket/agent"
	"github.com/tikhonp/proxier/internal/modules/routing/sources"
	"github.com/tikhonp/proxier/internal/modules/routing/store"
	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/agentapi"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/i18n"
	"github.com/tikhonp/proxier/internal/platform/jobs"
	"github.com/tikhonp/proxier/internal/platform/ui"
	"github.com/tikhonp/proxier/internal/platform/web"
)

const (
	routersPath = "/routing/routers"
	srPath      = "/routing/shadowrocket"
	historyPage = 20
	srFetchPage = 50
)

var (
	statusKinds = map[string]string{routers.StatusSynced: "ok", routers.StatusSyncing: "running", routers.StatusFailed: "broken", routers.StatusUntested: "look"}
	planKinds   = map[string]string{routers.Update: "running", routers.Remove: "broken", routers.Unmanaged: "look", routers.Forget: "off"}
)

func routerHref(id int64) string { return routersPath + "/" + i64(id) }
func unmanagedHref(id int64, tag string) string {
	return routerHref(id) + "/unmanaged/" + url.PathEscape(tag)
}
func srHref(id int64) string        { return srPath + "/" + i64(id) }
func srAgentHref(id int64) string   { return srHref(id) + "/agent" }
func fileStem(name string) string   { return cmp.Or(shadowrocket.CleanName(name), "iphone") }
func statusKind(st string) string   { return cmp.Or(statusKinds[st], "unknown") }
func planKind(action string) string { return cmp.Or(planKinds[action], "ok") }
func testPollHref(id int64, name string, list int64) string {
	return routersPath + "/tests/" + i64(id) + cond(name != "" || list != 0, "?name="+url.QueryEscape(name)+"&list="+i64(list))
}
func lastFetch(ctx context.Context, c shadowrocket.Config) string {
	return pick(c.LastFetchAt.IsZero(), tr(ctx, "shadowrocket.never_fetched"), joinDot(i18n.From(ctx).Ago(c.LastFetchAt), c.LastFetchUA))
}
func srStaleBand(ctx context.Context, id int64) templ.Component {
	return ui.DraftStaleBand(tr(ctx, "shadowrocket.stale.title"), tr(ctx, "routing.stale.body"), srHref(id)+"/base", "sr.reload", tr(ctx, "routing.stale.reload"), "", false)
}
func srURLView(ctx context.Context, id int64, full, masked string, revealed bool) ui.SecretURLView {
	return ui.SecretURLView{ID: "sr-url", Full: full, Masked: masked, Revealed: revealed, RevealHref: srHref(id) + "/url", HideHref: srHref(id) + "/url?hide=1", RevealAction: "shadowrocket.reveal", RevealLabel: tr(ctx, "shadowrocket.url.reveal"), HideLabel: tr(ctx, "shadowrocket.url.hide"), CopyLabel: tr(ctx, "shadowrocket.url.copy")}
}
func srQRView(ctx context.Context, cfg shadowrocket.Config, full string, shown bool) ui.QRSlotView {
	return ui.QRSlotView{ID: "sr-qr", URL: full, Shown: shown, ShowHref: srHref(cfg.ID) + "/qr", HideHref: srHref(cfg.ID) + "/qr?hide=1", ShowAction: "shadowrocket.qr", ShowLabel: tr(ctx, "shadowrocket.qr.show"), HideLabel: tr(ctx, "shadowrocket.qr.hide"), Label: tr(ctx, "shadowrocket.qr.label", A{"name": cfg.Name})}
}

func (h *handler) registerTargets(rt web.AreaRoutes) {
	loadR, loadRW := scoped(h.Routers.Get, routers.ErrNotFound), scopedW(h.Routers.Get, func(x routers.Router) int64 { return x.OwnerID }, routers.ErrNotFound)
	loadSR, loadSRW := scoped(h.Shadowrocket.Get, shadowrocket.ErrNotFound), scopedW(h.Shadowrocket.Get, func(x shadowrocket.Config) int64 { return x.OwnerID }, shadowrocket.ErrNotFound)
	rtID, srID := func(r routers.Router) int64 { return r.ID }, func(c shadowrocket.Config) int64 { return c.ID }
	rtTo := func(s string) func(routers.Router) string {
		return func(r routers.Router) string { return routerHref(r.ID) + s }
	}
	srTo := func(s string) func(shadowrocket.Config) string {
		return func(c shadowrocket.Config) string { return srHref(c.ID) + s }
	}
	loadTest := func(ctx context.Context, id int64) (routers.Test, error) {
		t, err := scoped(h.Routers.Test, routers.ErrTestNotFound)(ctx, id)
		if err == nil && t.RouterID != 0 {
			_, err = loadR(ctx, t.RouterID)
		}
		return t, err
	}
	loadUnm := func(c *echo.Context, r routers.Router) (routers.UnmanagedTag, error) {
		tag := c.Param("tag")
		if u, err := url.PathUnescape(tag); err == nil {
			tag = u
		}
		u, err := h.Routers.UnmanagedOne(c.Request().Context(), r.ID, scope(c.Request().Context()), tag)
		return u, web.NotFound(err, routers.ErrNoSuchTag)
	}
	getSync := func(ctx context.Context, r routers.Router, id int64) (routers.Sync, error) {
		return h.Routers.SyncRecord(ctx, r.ID, id)
	}
	getVer := func(ctx context.Context, c shadowrocket.Config, n int64) (shadowrocket.Version, error) {
		return h.Shadowrocket.Version(ctx, c.ID, int(n))
	}
	routerJob := func(fn func(context.Context, int64, access.Scope, string) (int64, error), suffix string, conflict ...error) echo.HandlerFunc {
		return postScope(loadRW, rtID, func(ctx context.Context, id int64, sc access.Scope, actor string) error {
			_, err := fn(ctx, id, sc, actor)
			return err
		}, rtTo(suffix), conflict...)
	}
	ignoreAct := func(ignore bool) echo.HandlerFunc {
		return withSub(loadRW, loadUnm, func(c *echo.Context, r routers.Router, u routers.UnmanagedTag) error {
			ctx := c.Request().Context()
			return redirIf(c, h.Routers.Ignore(ctx, r.ID, scope(ctx), u.Tag, ignore, web.ActorOf(c)), routerHref(r.ID)+"#unmanaged")
		})
	}
	removePost := func(forceKeep bool) echo.HandlerFunc {
		return postRedir(loadRW, func(c *echo.Context, r routers.Router) (string, error) {
			clean, ctx := !forceKeep && c.FormValue("clean") == "1", c.Request().Context()
			_, err := h.Routers.Remove(ctx, r.ID, scope(ctx), clean, web.ActorOf(c))
			return pick(clean, routerHref(r.ID), routersPath+"?removed="+url.QueryEscape(r.Name)), web.StatusError(err, http.StatusConflict, routers.ErrState)
		})
	}
	setEnabled := func(on bool) echo.HandlerFunc {
		return postScope(loadSRW, srID, func(ctx context.Context, id int64, sc access.Scope, actor string) error {
			return h.Shadowrocket.SetEnabled(ctx, id, sc, on, actor)
		}, srTo(""))
	}
	renderListPick := func(c *echo.Context, status int, r routers.Router, errMsg string) error {
		all, err := h.writableLists(c.Request().Context())
		return pick(err != nil, func() error { return err }, func() error {
			return web.Render(c, status, routerListPage(h.sh(c, routersPath, "routers.list.title", A{"name": r.Name}), r, all, errMsg))
		})()
	}
	renderSREdit := func(c *echo.Context, status int, cfg shadowrocket.Config, listID int64, policy string, errs map[string]string) error {
		all, err := h.writableLists(c.Request().Context())
		return pick(err != nil, func() error { return err }, func() error {
			return web.Render(c, status, srEditPage(h.sh(c, srPath, "shadowrocket.edit.title", A{"name": cfg.Name}), cfg, listID, policy, all, errs))
		})()
	}

	rt.View.GET(routersPath, h.routersList)
	rt.Manage.GET(routersPath+"/new", h.routerAddPage)
	rt.Manage.POST(routersPath+"/test", h.routerTest)
	rt.Manage.GET(routersPath+"/tests/:test", web.WithID("test", loadTest, func(c *echo.Context, t routers.Test) error {
		name, list := c.QueryParam("name"), web.QueryID(c, "list")
		return pick(!web.HTMX(c), func() error { return web.Redirect(c, testRedirect(t.RouterID, t.ID, name, list)) }, func() error { return web.Render(c, http.StatusOK, testArea(t, name, list)) })()
	}))
	rt.Manage.POST(routersPath+"/tests/:test/confirm", web.WithID("test", loadTest, func(c *echo.Context, t routers.Test) error {
		ctx := c.Request().Context()
		next, err := h.Routers.Confirm(ctx, t.ID, web.Who(ctx), c.FormValue("decision") == "trust", web.ActorOf(c))
		if errors.Is(err, routers.ErrNotConfirming) {
			next, err = 0, nil
		}
		return redirIf(c, err, testRedirect(t.RouterID, cmp.Or(next, t.ID), c.FormValue("name"), web.FormID(c, "list")))
	}))
	rt.Manage.POST(routersPath, h.routerCreate)
	rt.View.GET(routersPath+"/:id", withID(loadR, h.routerPage))
	rt.Manage.POST(routersPath+"/:id/sync", routerJob(h.Routers.SyncNow, "?synced=1", routers.ErrNotActive))
	rt.Manage.POST(routersPath+"/:id/preview", routerJob(h.Routers.Preview, "#preview", routers.ErrNotActive))
	rt.View.GET(routersPath+"/:id/preview", withID(loadR, h.routerPreviewArea))
	rt.View.GET(routersPath+"/:id/syncs/:sync", withSubID("sync", loadR, getSync, routers.ErrNotFound, func(c *echo.Context, r routers.Router, sy routers.Sync) error {
		ctx := c.Request().Context()
		return web.Render(c, http.StatusOK, routerSyncPage(h.sh(c, routersPath, "routers.sync.title", A{"kind": tr(ctx, "routers.kind."+sy.Kind), "id": sy.ID}), r, sy, cond(!sy.ReadAt.IsZero(), i18n.From(ctx).Time(sy.ReadAt))))
	}))
	rt.View.GET(routersPath+"/:id/syncs/:sync/script.rsc", withSubID("sync", loadR, getSync, routers.ErrNotFound, func(c *echo.Context, r routers.Router, sy routers.Sync) error {
		if sy.Script == "" {
			return echo.ErrNotFound
		}
		safe := strings.Map(func(r rune) rune {
			return pick(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_' || r == '.', r, '-')
		}, r.Name)
		return web.Download(c, "proxier-sync-"+strings.ToLower(safe)+"-preview.rsc", "text/plain; charset=utf-8", []byte(sy.Script))
	}))
	rt.Manage.GET(routersPath+"/:id/edit", withID(loadRW, func(c *echo.Context, r routers.Router) error {
		return web.Render(c, http.StatusOK, routerEditPage(h.sh(c, routersPath, "routers.edit.title", A{"name": r.Name}), r, routerForm{Name: r.Name, ListID: r.ListID, Conn: r.Conn}, nil))
	}))
	rt.Manage.POST(routersPath+"/:id/edit", withID(loadRW, func(c *echo.Context, r routers.Router) error {
		ctx, f := c.Request().Context(), readRouterForm(c, r.ListID)
		_, err := h.Routers.Edit(ctx, r.ID, scope(ctx), f.Name, f.Conn, web.ActorOf(c))
		return saveResult(c, err, routerHref(r.ID)+"?saved=1", func(errs map[string]string) error {
			return web.Render(c, http.StatusUnprocessableEntity, routerEditPage(h.sh(c, routersPath, "routers.edit.title", A{"name": r.Name}), r, f, errs))
		})
	}))
	rt.Manage.GET(routersPath+"/:id/list", withID(loadRW, func(c *echo.Context, r routers.Router) error { return renderListPick(c, http.StatusOK, r, "") }))
	rt.Manage.POST(routersPath+"/:id/list", withID(loadRW, func(c *echo.Context, r routers.Router) error {
		ctx := c.Request().Context()
		return saveResult(c, h.Routers.SetList(ctx, r.ID, scope(ctx), web.FormID(c, "list"), web.ActorOf(c)), routerHref(r.ID)+"?saved=1", func(errs map[string]string) error {
			return renderListPick(c, http.StatusUnprocessableEntity, r, errs["list"])
		})
	}))
	rt.Manage.POST(routersPath+"/:id/repair", routerJob(h.Routers.Repair, "?repairing=1", routers.ErrNotActive))
	rt.Manage.GET(routersPath+"/:id/unmanaged/:tag/adopt", withSub(loadRW, loadUnm, func(c *echo.Context, r routers.Router, u routers.UnmanagedTag) error {
		intro, offers := adoptOffers(c.Request().Context(), r, u)
		return web.Render(c, http.StatusOK, adoptPage(h.sh(c, routersPath, "routers.adopt.title", A{"tag": u.Tag}), r, u, intro, "", offers))
	}))
	rt.Manage.POST(routersPath+"/:id/unmanaged/:tag/adopt", withSub(loadRW, loadUnm, h.adoptPost))
	rt.Manage.POST(routersPath+"/:id/unmanaged/:tag/remove", withSub(loadRW, loadUnm, func(c *echo.Context, r routers.Router, u routers.UnmanagedTag) error {
		ctx := c.Request().Context()
		_, err := h.Routers.RemoveUnmanaged(ctx, r.ID, scope(ctx), u.Tag, web.ActorOf(c))
		return redirIf(c, web.StatusError(err, http.StatusConflict, routers.ErrNotActive), routerHref(r.ID)+"?synced=1")
	}))
	rt.Manage.POST(routersPath+"/:id/unmanaged/:tag/ignore", ignoreAct(true))
	rt.Manage.POST(routersPath+"/:id/unmanaged/:tag/unignore", ignoreAct(false))
	rt.Manage.POST(routersPath+"/:id/pause", postScope(loadRW, rtID, h.Routers.Pause, rtTo(""), routers.ErrState))
	rt.Manage.POST(routersPath+"/:id/resume", postScope(loadRW, rtID, h.Routers.Resume, rtTo("?synced=1"), routers.ErrState))
	rt.Manage.GET(routersPath+"/:id/remove", withID(loadRW, func(c *echo.Context, r routers.Router) error {
		a, err := h.Routers.Applied(c.Request().Context(), r.ID)
		return renderIf(c, err, routerRemovePage(h.sh(c, routersPath, "routers.remove.title", A{"name": r.Name}), r, len(a)))
	}))
	rt.Manage.POST(routersPath+"/:id/remove", removePost(false))
	rt.Manage.POST(routersPath+"/:id/remove/keep", removePost(true))
	rt.Manage.POST(routersPath+"/:id/remove/retry", postRedir(loadRW, func(c *echo.Context, r routers.Router) (string, error) {
		if r.State != routers.StateRemoving {
			return "", echo.NewHTTPError(http.StatusConflict, "the router is not being removed")
		}
		ctx := c.Request().Context()
		if id, err := h.Routers.RemovalJob(ctx, r.ID); err != nil || id == 0 {
			return "", cmp.Or[error](err, echo.NewHTTPError(http.StatusConflict, "no removal to retry"))
		} else {
			_, err = h.Jobs.Retry(ctx, id, web.ActorOf(c))
			return routerHref(r.ID), err
		}
	}))

	rt.View.GET(srPath, func(c *echo.Context) error {
		ctx := c.Request().Context()
		cs, err := h.Shadowrocket.List(ctx, scope(ctx))
		return renderIf(c, err, srListPage(h.sh(c, srPath, "shadowrocket.title"), cs))
	})
	rt.Manage.GET(srPath+"/new", func(c *echo.Context) error {
		listID, err := h.defaultListID(c.Request().Context())
		return pick(err != nil, func() error { return err }, func() error {
			return h.renderSRForm(c, http.StatusOK, srFormView{ListID: listID, Policy: shadowrocket.DefaultPolicy})
		})()
	})
	rt.Manage.POST(srPath, h.srCreate)
	rt.Manage.POST(srPath+"/import-base", h.srImportBase)
	rt.View.GET(srPath+"/:id", withID(loadSR, h.srPage))
	rt.Manage.GET(srPath+"/:id/url", withID(loadSR, h.srFrag(true)))
	rt.Manage.GET(srPath+"/:id/qr", withID(loadSR, h.srFrag(false)))
	rt.View.GET(srPath+"/:id/output", withID(loadSR, func(c *echo.Context, cfg shadowrocket.Config) error {
		ctx := c.Request().Context()
		out, err := h.Shadowrocket.Output(ctx, cfg.ID, scope(ctx))
		if err != nil {
			return err
		}
		web.NoStore(c)
		return web.Download(c, cfg.File(), "text/plain; charset=utf-8", out)
	}))
	rt.Manage.GET(srPath+"/:id/base", withID(loadSRW, func(c *echo.Context, cfg shadowrocket.Config) error {
		cur, err := h.Shadowrocket.Version(c.Request().Context(), cfg.ID, 0)
		return pick(err != nil, func() error { return err }, func() error {
			return h.renderSRForm(c, http.StatusOK, srFormView{C: cfg, Base: cur.Content, Version: cur.Number})
		})()
	}))
	rt.Manage.POST(srPath+"/:id/base", withID(loadSRW, h.srSaveBase))
	rt.View.GET(srPath+"/:id/versions/:n", withSubID("n", loadSR, getVer, shadowrocket.ErrNoVersion, func(c *echo.Context, cfg shadowrocket.Config, ver shadowrocket.Version) error {
		return web.Render(c, http.StatusOK, srVersionPage(h.sh(c, srPath, "shadowrocket.version.title", A{"name": cfg.Name, "version": ver.Number}), cfg, ver, ui.Highlight("base.conf", []byte(ver.Content))))
	}))
	rt.View.GET(srPath+"/:id/versions/:n/diff", withSubID("n", loadSR, getVer, shadowrocket.ErrNoVersion, h.srDiff))
	rt.Manage.POST(srPath+"/:id/versions/:n/restore", withSubID("n", loadSRW, getVer, shadowrocket.ErrNoVersion, func(c *echo.Context, cfg shadowrocket.Config, ver shadowrocket.Version) error {
		ctx := c.Request().Context()
		n, err := h.Shadowrocket.Restore(ctx, cfg.ID, scope(ctx), ver.Number, web.ActorOf(c))
		return redirIf(c, err, srHref(cfg.ID)+pick(n == cfg.Version, "?unchanged=1", "?saved="+strconv.Itoa(n)))
	}))
	rt.Manage.GET(srPath+"/:id/edit", withID(loadSRW, func(c *echo.Context, cfg shadowrocket.Config) error {
		return renderSREdit(c, http.StatusOK, cfg, cfg.ListID, cfg.Policy, nil)
	}))
	rt.Manage.POST(srPath+"/:id/edit", withID(loadSRW, func(c *echo.Context, cfg shadowrocket.Config) error {
		ctx, listID, policy := c.Request().Context(), web.FormID(c, "list"), c.FormValue("policy")
		_, err := h.Shadowrocket.Edit(ctx, cfg.ID, scope(ctx), listID, policy, web.ActorOf(c))
		return saveResult(c, err, srHref(cfg.ID), func(errs map[string]string) error {
			return renderSREdit(c, http.StatusUnprocessableEntity, cfg, listID, policy, errs)
		})
	}))
	rt.Manage.POST(srPath+"/:id/token", postScope(loadSRW, srID, h.Shadowrocket.RegenerateToken, srTo("?regenerated=1")))
	rt.Manage.POST(srPath+"/:id/disable", setEnabled(false))
	rt.Manage.POST(srPath+"/:id/enable", setEnabled(true))
	rt.Manage.GET(srPath+"/:id/delete", withID(loadSRW, func(c *echo.Context, cfg shadowrocket.Config) error {
		ctx := c.Request().Context()
		title := tr(ctx, "shadowrocket.delete.title", A{"name": cfg.Name})
		return web.Render(c, http.StatusOK, ui.DeletePage(h.shell(c, title, srPath), ui.DeletePageView{
			Crumbs: srCrumbs(ctx, cfg.ID, cfg.Name, tr(ctx, "shadowrocket.delete")), Title: title, Body: tr(ctx, "shadowrocket.delete.body", A{"name": cfg.Name}),
			Action: srHref(cfg.ID) + "/delete", SubmitLabel: tr(ctx, "shadowrocket.delete"), SubmitAction: "shadowrocket.delete_confirm", CancelHref: srHref(cfg.ID),
		}))
	}))
	rt.Manage.POST(srPath+"/:id/delete", postScope(loadSRW, srID, h.Shadowrocket.Delete, func(shadowrocket.Config) string { return srPath }))
	rt.Manage.GET(srPath+"/:id/base/version", withID(loadSRW, func(c *echo.Context, cfg shadowrocket.Config) error {
		ctx := c.Request().Context()
		_, err := h.ShadowrocketAgent.Current(ctx, cfg.ID)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
		return web.Render(c, http.StatusOK, agentapi.PollResponse(cfg.Version, web.QueryInt(c, "version"), err == nil, ui.DraftPoller(srHref(cfg.ID)+"/base/version"), srStaleBand(ctx, cfg.ID)))
	}))
	rt.Manage.GET(srPath+"/:id/agent", withID(loadSRW, func(c *echo.Context, cfg shadowrocket.Config) error {
		return h.renderSRAgentForm(c, http.StatusOK, cfg, "", "claude-code", "120", "")
	}))
	rt.Manage.POST(srPath+"/:id/agent", withID(loadSRW, h.srAgentOpen))
	rt.Manage.POST(srPath+"/:id/agent/:sid/revoke", postRedir(loadSRW, func(c *echo.Context, cfg shadowrocket.Config) (string, error) {
		sid, err := web.ParamID(c, "sid")
		if err == nil {
			err = h.ShadowrocketAgent.Revoke(c.Request().Context(), cfg.ID, sid, web.ActorOf(c))
		}
		return srHref(cfg.ID) + "?revoked=1", pick(errors.Is(err, sragent.ErrNotOpen), error(nil), web.NotFound(err, sragent.ErrNotFound))
	}))
}

type (
	routerRow struct {
		R                         routers.Router
		Kind, Word, Detail, Watch string
		Watched                   bool
	}
	routerForm struct {
		Name   string
		ListID int64
		Conn   routers.Connection
	}
	rtAddView struct {
		F                  routerForm
		Lists              []lists.List
		Key                string
		Errs               map[string]string
		Test               *routers.Test
		TestListID, TestID int64
		Tailnet            bool
	}
	routerView struct {
		DriftRepair, RemovingFailed                                                bool
		R                                                                          routers.Router
		Kind, Word, Line, Notice, TagsNote, OlderHref, FailRetry, RouterFP, JumpFP string
		AwaitingText, AwaitingErr, AwaitingKey, DriftText, DriftCheck              string
		RemovingJob, PreviewWait                                                   int64
		FailHops                                                                   []routers.Hop
		Preview                                                                    *routers.Sync
		Tags                                                                       []routers.TagPlan
		Test                                                                       *routers.Test
		History                                                                    []routers.Sync
		Activity                                                                   []ui.EventLine
		Unmanaged, Ignored                                                         []routers.UnmanagedTag
	}
	dashRouter struct {
		ID               int64
		Name, Kind, Word string
	}
	dashSnap struct {
		ID  int64
		Tag string
		Pct int
	}
	// DashView is the dashboard's Routing area.
	DashView struct {
		InSync, Digest string
		Routers        []dashRouter
		Snapshots      []dashSnap
	}
	srFormView struct {
		C                                   shadowrocket.Config
		Name, Policy, Base, Note, ImportURL string
		ListID                              int64
		Lists                               []lists.List
		Errs                                map[string]string
		Version                             int
		Stale                               bool
		Agent                               *ui.AgentBandView
	}
	srLine struct {
		N, Text string
		Ours    bool
	}
	srView struct {
		C                                        shadowrocket.Config
		Agent                                    *ui.AgentBandView
		Line, Band, Kind, Masked, URL, OlderHref string
		Preview                                  []srLine
		Versions                                 []shadowrocket.Version
		Fetches                                  []shadowrocket.Fetch
		Activity                                 []ui.EventLine
	}
)

func (h *handler) optTest(ctx context.Context, id, routerID int64, checkRouter bool) *routers.Test {
	if id != 0 {
		if t, err := h.Routers.Test(ctx, id, scope(ctx)); err == nil && (!checkRouter || t.RouterID == routerID) {
			return &t
		}
	}
	return nil
}
func (h *handler) failureStep(ctx context.Context, id int64) (string, error) {
	f, ok, err := h.Routers.LastFailure(ctx, id)
	return cond(ok, f.Step), err
}
func (h *handler) routerWord(ctx context.Context, r routers.Router) (kind, word string, busy routers.Now, err error) {
	loc := i18n.From(ctx)
	if r.State != "active" {
		return "off", tr(ctx, "routers.state."+r.State), busy, nil
	}
	if busy, err = h.Routers.Busy(ctx, r.ID); err != nil {
		return "", "", busy, err
	}
	st := routers.StatusOf(r, busy.Syncing)
	kind = statusKind(st)
	switch {
	case busy.Syncing:
		return kind, tr(ctx, "routers.word.syncing"), busy, nil
	case busy.Queued && !busy.Retry && busy.StartAt.After(h.Now()):
		return "running", tr(ctx, "routers.word.waits", A{"in": loc.Duration(busy.StartAt.Sub(h.Now()).Round(time.Second))}), busy, nil
	case st == routers.StatusSynced:
		return kind, tr(ctx, "routers.word.synced", A{"ago": loc.Ago(r.LastSyncAt)}), busy, nil
	case st == routers.StatusFailed:
		step, err := h.failureStep(ctx, r.ID)
		return kind, pick(step != "", tr(ctx, "routers.word.failed", A{"step": step}), tr(ctx, "routers.status.failed")), busy, err
	case st == routers.StatusUntested:
		return kind, tr(ctx, "routers.word.untested"), busy, nil
	}
	return kind, tr(ctx, "routers.word.never"), busy, nil
}
func addrLine(ctx context.Context, r routers.Router) string {
	via := pick(r.Conn.JumpHost != "", tr(ctx, pick(r.Conn.Tailnet, "routers.via_tailnet_jump", "routers.via_jump"), A{"jump": r.Conn.JumpHost}), cond(r.Conn.Tailnet, tr(ctx, "routers.via_tailnet")))
	return joinDot(r.Conn.Host, via, r.Board, strings.TrimSuffix(r.Version, " (stable)"))
}
func syncSummary(ctx context.Context, s routers.Sync) string {
	return cmp.Or(joinDot(cond(s.Added > 0, trN(ctx, "routers.sum.added", s.Added)), cond(s.Updated > 0, trN(ctx, "routers.sum.updated", s.Updated)), cond(s.Removed > 0, trN(ctx, "routers.sum.removed", s.Removed)), cond(s.Recorded > 0, trN(ctx, "routers.sum.recorded", s.Recorded))), tr(ctx, "routers.sum.nothing"))
}
func syncStatus(ctx context.Context, s routers.Sync) (string, string, string) {
	loc := i18n.From(ctx)
	switch s.State {
	case "done":
		return "ok", tr(ctx, "routers.result.done"), joinDot(pick(s.Kind == "preview", tr(ctx, "routers.result.previewed"), syncSummary(ctx, s)), cond(!s.FinishedAt.IsZero(), loc.Duration(s.FinishedAt.Sub(s.StartedAt).Round(time.Second))), trIf(ctx, s.Trigger != "", "routers.trigger."+s.Trigger))
	case "failed":
		return "broken", tr(ctx, "routers.result.failed", A{"step": s.Step}), s.Error
	case "cancelled":
		return "off", tr(ctx, "routers.result.cancelled"), ""
	}
	return "running", tr(ctx, "routers.result.running"), ""
}
func hopStatus(ctx context.Context, hp routers.Hop) (string, string) {
	if hp.Result == routers.HopUp {
		return "ok", tr(ctx, pick(hp.Kind == "tailnet", "routers.hop.up_tailnet", "routers.hop.up"))
	}
	if hp.Result == routers.HopNotTried {
		return "off", pick(hp.Via != "", tr(ctx, "routers.hop.via", A{"via": hp.Via}), tr(ctx, "routers.hop.not-tried"))
	}
	return "broken", tr(ctx, "routers.hop."+hp.Result)
}
func unmanagedHint(ctx context.Context, u routers.UnmanagedTag) string {
	switch {
	case !routers.Adoptable(u.Tag):
		return tr(ctx, "routers.unmanaged.invalid")
	case len(u.Catalog) > 0:
		return tr(ctx, "routers.unmanaged.catalog", A{"selector": u.Catalog[0]})
	case u.Existing != nil:
		return tr(ctx, "routers.unmanaged.existing", A{"tag": u.Tag})
	}
	return ""
}
func unmanagedRemoveAction(ctx context.Context, r routers.Router, u routers.UnmanagedTag, id string, small bool) ui.Action {
	return confirmAct(id, "routers.unmanaged.remove", unmanagedHref(r.ID, u.Tag)+"/remove", ui.Danger, small, "", 2, trN(ctx, "routers.unmanaged.remove.title", u.Entries, A{"tag": u.Tag, "router": r.Name}), tr(ctx, "routers.unmanaged.remove.body", A{"router": r.Name}))
}
func (h *handler) routersList(c *echo.Context) error {
	ctx, loc := c.Request().Context(), i18n.From(c.Request().Context())
	rs, err := h.Routers.List(ctx, scope(ctx))
	rows := mapSlice(rs, func(r routers.Router) routerRow {
		row, busy := routerRow{R: r}, routers.Now{}
		if err == nil {
			row.Kind, row.Word, busy, err = h.routerWord(ctx, r)
		}
		if err == nil {
			row.Watch, row.Watched, err = h.watchOf(ctx, r)
		}
		if r.Awaiting() {
			row.Kind, row.Word = "look", tr(ctx, pick(r.AwaitingUntil.After(h.Now()), "routers.awaiting.trying", "routers.awaiting.never"), A{"date": loc.ShortDate(r.AwaitingUntil)})
		}
		extra, retry := "", ""
		switch r.LastResult {
		case "failed":
			extra, retry = r.LastError, cond(busy.Retry, tr(ctx, "routers.retry_at", A{"time": loc.Clock(busy.StartAt)}))
		case "synced":
			if ss := ok3(&err, h.Routers.Syncs, ctx, r.ID, int64(0), 1); len(ss) > 0 && ss[0].Kind == "sync" && ss[0].State == "done" {
				extra = syncSummary(ctx, ss[0])
			}
		}
		row.Detail = joinDot(cond(!r.LastSyncAt.IsZero(), loc.Ago(r.LastSyncAt)), extra, retry)
		return row
	})
	rank := func(r routerRow) int {
		return pick(r.R.State == routers.StateActive && r.R.LastResult == "failed", 0, pick(r.Watched, 1, 2))
	}
	slices.SortStableFunc(rows, func(a, b routerRow) int {
		return cmp.Or(cmp.Compare(rank(a), rank(b)), cmp.Compare(strings.ToLower(a.R.Name), strings.ToLower(b.R.Name)))
	})
	return renderIf(c, err, routersPage(h.sh(c, routersPath, "routers.title"), rows, cond(c.QueryParam("removed") != "", tr(ctx, "routers.band.removed", A{"name": c.QueryParam("removed")}))))
}
func (h *handler) watchOf(ctx context.Context, r routers.Router) (string, bool, error) {
	if len(r.Drift) > 0 {
		return tr(ctx, "routers.watch.drift", A{"tags": strings.Join(r.Drift, ", ")}), true, nil
	}
	us, err := h.Routers.Unmanaged(ctx, r.ID, scope(ctx))
	var tags []string
	for _, u := range us {
		if !u.Ignored {
			tags = append(tags, u.Tag)
		}
	}
	return pick(len(tags) > 0, trN(ctx, "routers.watch.unmanaged", len(tags), A{"tags": strings.Join(tags, ", ")}), tr(ctx, "routers.watch.none")), len(tags) > 0, err
}
func readRouterForm(c *echo.Context, listID int64) routerForm {
	port, _ := strconv.Atoi(strings.TrimSpace(c.FormValue("port")))
	jport, _ := strconv.Atoi(strings.TrimSpace(c.FormValue("jump_port")))
	return routerForm{Name: c.FormValue("name"), ListID: listID, Conn: routers.Connection{Host: c.FormValue("host"), Port: port, User: c.FormValue("user"), JumpHost: c.FormValue("jump_host"), JumpPort: jport, JumpUser: c.FormValue("jump_user"), Tailnet: c.FormValue("first_hop") == "tailnet", Names: routeros.Names{List: c.FormValue("list_name"), Forwarder: c.FormValue("forwarder")}}}
}
func testRedirect(routerID, testID int64, name string, list int64) string {
	return pick(routerID != 0, routerHref(routerID)+"?test="+i64(testID)+"#connection", routersPath+"/new?test="+i64(testID)+cond(name != "", "&name="+url.QueryEscape(name))+cond(list != 0, "&list="+i64(list)))
}
func (h *handler) rtRenderAdd(c *echo.Context, status int, v rtAddView) error {
	ctx := c.Request().Context()
	all, err := h.writableLists(ctx)
	if err != nil {
		return err
	}
	v.Lists, v.Tailnet = all, h.Routers.TailnetRunning(ctx)
	if v.F.ListID == 0 && len(all) > 0 {
		v.F.ListID = all[0].ID
	}
	if key, _, err := h.SSH.PublicKey(ctx); err == nil {
		v.Key = strings.TrimSpace(key)
	}
	return web.Render(c, status, routerAddPage(h.sh(c, routersPath, "routers.add.title"), v))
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
func (h *handler) hostFP(ctx context.Context, addr string) string {
	if k, err := h.SSH.KnownHost(ctx, addr); err == nil {
		return k.Fingerprint
	}
	return tr(ctx, "routers.not_pinned")
}
func (h *handler) routerPage(c *echo.Context, r routers.Router) error {
	ctx, loc, err := c.Request().Context(), i18n.From(c.Request().Context()), error(nil)
	busy, view, ss := ok1(&err, h.Routers.Busy, ctx, r.ID), ok2(&err, h.Lists.View, ctx, r.ListID, nil), ok3(&err, h.Routers.Syncs, ctx, r.ID, web.QueryID(c, "before"), historyPage+1)
	if err != nil {
		return err
	}
	st := routers.StatusOf(r, busy.Syncing)
	v := routerView{
		R: r, Kind: statusKind(st), RouterFP: h.hostFP(ctx, r.Conn.Address()),
		Word:      joinDot(tr(ctx, "routers.status."+st), cond(!r.LastSyncAt.IsZero() && !busy.Syncing, loc.Ago(r.LastSyncAt))),
		Line:      joinDot(tr(ctx, "routers.state."+r.State), tr(ctx, "routers.follows", A{"list": r.List, "services": trN(ctx, "routers.services", len(view.Members)), "domains": loc.Number(int64(view.Result.Count()))}), cond(r.Version != "", "RouterOS "+strings.TrimSuffix(r.Version, " (stable)")), r.Board) + web.OwnerNote(ctx, r.OwnerID),
		FailRetry: cond(r.LastResult == "failed" && r.State != routers.StateAwaiting && busy.Retry, tr(ctx, "routers.band.retry", A{"time": loc.Clock(busy.StartAt)})),
	}
	if r.Conn.JumpHost != "" {
		v.JumpFP = h.hostFP(ctx, r.Conn.JumpAddress())
	}
	if tag := c.QueryParam("adopted"); tag != "" {
		v.Notice = tr(ctx, "routers.band.adopted", A{"tag": tag})
	} else if c.QueryParam("added") != "1" || r.Connected() || r.State != "active" {
		v.Notice = queryBand(c, [2]string{"added", "routers.band.added"}, [2]string{"synced", "routers.band.sync_queued"}, [2]string{"saved", "routers.band.saved"}, [2]string{"repairing", "routers.band.repairing"})
	}
	last, planned := ok1b(&err, h.Routers.LatestPlan, ctx, r.ID)
	if planned {
		v.Tags, v.TagsNote = last.Plan, tr(ctx, "routers.tags.note", A{"time": loc.Time(last.ReadAt), "kind": tr(ctx, "routers.kind."+last.Kind)})
	}
	if p, ok := ok1b(&err, h.Routers.LatestPreview, ctx, r.ID); ok && c.QueryParam("closed") != i64(p.ID) && (!planned || last.Kind != "sync" || last.ID <= p.ID) {
		v.Preview, v.PreviewWait = &p, busy.PreviewWaits
	}
	if err == nil {
		err = h.lifeOf(ctx, &v)
	}
	testID := web.QueryID(c, "test")
	if testID == 0 {
		if t, ok := ok1b(&err, h.Routers.LatestTest, ctx, r.ID); ok && (t.State == routers.TestRunning || t.State == routers.TestConfirm) {
			testID = t.ID
		}
	}
	v.Test = h.optTest(ctx, testID, r.ID, true)
	if len(ss) > historyPage {
		ss, v.OlderHref = ss[:historyPage], routerHref(r.ID)+"?before="+i64(ss[historyPage-1].ID)+"#history"
	}
	v.History, v.Activity = ss, ok0(&err, func() ([]ui.EventLine, error) {
		return h.recentActivity(ctx, routers.Subject(r.ID), r.Name, "routing.router_updated", firstCommaKey("routers.event."))
	})
	return renderIf(c, err, routerPage(h.shell(c, r.Name, routersPath), v))
}
func (h *handler) lifeOf(ctx context.Context, v *routerView) error {
	r, loc, err := v.R, i18n.From(ctx), error(nil)
	switch r.State {
	case routers.StateAwaiting:
		v.AwaitingText = tr(ctx, pick(r.AwaitingUntil.After(h.Now()), "routers.band.awaiting", "routers.band.awaiting_over"), A{"date": loc.ShortDate(r.AwaitingUntil)})
		if pk, _, pkErr := h.SSH.PublicKey(ctx); pkErr == nil {
			v.AwaitingKey = pk
		}
		if probes := ok1(&err, h.Jobs.List, ctx, jobs.Filter{Type: routers.JobProbe, Subject: routers.Subject(r.ID), Limit: 1}); len(probes) > 0 && probes[0].State == jobs.Failed {
			v.AwaitingErr = tr(ctx, "routers.band.probe_error", A{"time": loc.Time(probes[0].CreatedAt.Time), "error": probes[0].Error})
		}
	case routers.StateRemoving:
		v.RemovingJob = ok1(&err, h.Routers.RemovalJob, ctx, r.ID)
		if err != nil {
			return err
		}
		if v.RemovingJob == 0 {
			v.RemovingFailed = true
		} else if j, jerr := h.Jobs.Job(ctx, v.RemovingJob); jerr == nil {
			v.RemovingFailed = j.State == jobs.Failed || j.State == jobs.Cancelled
		} else if !errors.Is(jerr, jobs.ErrNotFound) {
			return jerr
		}
	}
	var repair bool
	if len(r.Drift) > 0 || !r.ReadAt.IsZero() {
		repair = ok1(&err, h.Settings.GetBool, ctx, conf.DriftRepair)
	}
	if len(r.Drift) > 0 {
		d, _ := ok1b(&err, h.Routers.LatestDrift, ctx, r.ID)
		what := mapSlice(d.Plan, func(p routers.TagPlan) string {
			n := p.Want - p.Have
			return pick(n > 0, trN(ctx, "routers.drift.fewer", n, A{"tag": p.Tag}), pick(n < 0, trN(ctx, "routers.drift.more", -n, A{"tag": p.Tag}), tr(ctx, "routers.drift.differs", A{"tag": p.Tag})))
		})
		joined := strings.Join(pick(len(what) > 0, what, r.Drift), "; ")
		v.DriftRepair, v.DriftText = !repair, pick(!r.DriftCheckedAt.IsZero(), tr(ctx, "routers.band.drift", A{"time": loc.Time(r.DriftCheckedAt), "what": joined}), tr(ctx, "routers.drift")+": "+joined)
	}
	if r.LastResult == "failed" && r.State != routers.StateAwaiting {
		if f, ok := ok1b(&err, h.Routers.LastFailure, ctx, r.ID); ok && f.Step == routers.StepConnect {
			v.FailHops = routers.Hops(r, f, h.Routers.TailnetStatus(ctx))
		}
	}
	for _, u := range ok2(&err, h.Routers.Unmanaged, ctx, r.ID, scope(ctx)) {
		if u.Ignored {
			v.Ignored = append(v.Ignored, u)
		} else {
			v.Unmanaged = append(v.Unmanaged, u)
		}
	}
	if !r.ReadAt.IsZero() {
		v.DriftCheck = tr(ctx, pick(repair, "routers.conn.drift.on", "routers.conn.drift.off"), A{"every": loc.Duration(ok1(&err, h.Settings.GetDuration, ctx, conf.DriftEvery))})
	}
	return err
}
func previewRead(ctx context.Context, s routers.Sync) string {
	loc := i18n.From(ctx)
	return cond(s.State == "done", tr(ctx, "routers.preview.read", A{"time": loc.Time(s.ReadAt) + s.ReadAt.In(loc.TZ).Format(":05")}))
}
func previewCounts(ctx context.Context, s routers.Sync) string {
	unmanaged := 0
	for _, p := range s.Plan {
		if p.Action == routers.Unmanaged {
			unmanaged++
		}
	}
	return joinDot(cond(s.Added+s.Updated > 0, trN(ctx, "routers.preview.updates", s.Added+s.Updated)), cond(s.Removed > 0, trN(ctx, "routers.preview.removals", s.Removed)), cond(s.Recorded > 0, trN(ctx, "routers.preview.recorded", s.Recorded)), trN(ctx, "routers.preview.unchanged", s.Unchanged), cond(unmanaged > 0, trN(ctx, "routers.preview.unmanaged", unmanaged)))
}
func (h *handler) routerPreviewArea(c *echo.Context, r routers.Router) error {
	if !web.HTMX(c) {
		return web.Redirect(c, routerHref(r.ID)+"#preview")
	}
	ctx := c.Request().Context()
	p, ok, err := h.Routers.LatestPreview(ctx, r.ID)
	if err != nil || !ok {
		return cmp.Or[error](err, c.NoContent(http.StatusOK))
	}
	busy, err := h.Routers.Busy(ctx, r.ID)
	return renderIf(c, err, previewArea(p, scope(ctx).Writes(r.OwnerID), busy.PreviewWaits))
}
func adoptOffers(ctx context.Context, r routers.Router, u routers.UnmanagedTag) (string, [][3]string) {
	if !routers.Adoptable(u.Tag) {
		return tr(ctx, "routers.adopt.invalid", A{"tag": u.Tag}), nil
	}
	var offers [][3]string
	for _, sel := range u.Catalog {
		if u.Existing == nil && !writesAll(ctx) {
			break
		}
		how, _, _ := strings.Cut(sel, ":")
		offers = append(offers, [3]string{how, tr(ctx, "routers.adopt.as", A{"selector": sel}), tr(ctx, "routers.adopt.as.what", A{"list": r.List})})
	}
	if u.Existing != nil {
		offers = append(offers, [3]string{routers.AdoptExisting, tr(ctx, "routers.adopt.existing", A{"tag": u.Tag, "list": r.List}), tr(ctx, "routers.adopt.existing.what")})
	} else {
		offers = append(offers, [3]string{routers.AdoptCustom, trN(ctx, "routers.adopt.custom", u.Entries), tr(ctx, "routers.adopt.custom.what", A{"tag": u.Tag})})
	}
	return trN(ctx, "routers.adopt.intro", u.Entries, A{"tag": u.Tag, "router": r.Name, "list": r.List}), offers
}
func (h *handler) adoptPost(c *echo.Context, r routers.Router, u routers.UnmanagedTag) error {
	ctx := c.Request().Context()
	_, err := h.Routers.Adopt(ctx, r.ID, scope(ctx), u.Tag, c.FormValue("how"), web.ActorOf(c))
	var ge *lists.GuardError
	var taken *services.TagTakenError
	var errMsg string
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
	intro, offers := adoptOffers(ctx, r, u)
	return web.Render(c, http.StatusConflict, adoptPage(h.sh(c, routersPath, "routers.adopt.title", A{"tag": u.Tag}), r, u, intro, errMsg, offers))
}

// Dashboard builds the dashboard's Routing area (nil when nothing is configured).
func Dashboard(ctx context.Context, d Deps, w access.Who) (*DashView, error) {
	h, loc, sc, err := &handler{Deps: d}, i18n.From(ctx), w.Scope(access.Routing), error(nil)
	rs := ok1(&err, d.Routers.List, ctx, sc)
	var rows []services.Row
	if lists.WritesAll(sc) {
		rows = ok2(&err, d.Services.List, ctx, sc, services.Filter{State: "waiting"})
	}
	if err != nil {
		return nil, err
	}
	ev, digested, err := d.Refresh.LastDigest(ctx)
	if err != nil || (len(rs) == 0 && len(rows) == 0 && !digested) {
		return nil, err
	}
	v, inSync := &DashView{Digest: tr(ctx, "routers.dash.refresh.none")}, 0
	var attention, rest []dashRouter
	for _, r := range rs {
		row := dashRouter{ID: r.ID, Name: r.Name}
		var watch string
		var watched bool
		if err == nil {
			watch, watched, err = h.watchOf(ctx, r)
		}
		if err != nil {
			return nil, err
		}
		switch {
		case r.State == routers.StateActive && r.LastResult == "failed":
			step := ok1(&err, h.failureStep, ctx, r.ID)
			row.Kind, row.Word = "broken", pick(step != "", tr(ctx, "routers.dash.failed", A{"step": step, "ago": loc.Ago(r.LastSyncAt)}), tr(ctx, "routers.status.failed")+" · "+loc.Ago(r.LastSyncAt))
			attention = append(attention, row)
			continue
		case watched:
			row.Kind, row.Word = "look", strings.TrimPrefix(watch, "▲ ")
			attention = append(attention, row)
			continue
		case r.State == routers.StateAwaiting:
			row.Kind, row.Word = "look", tr(ctx, "routers.state.awaiting")
		case r.State != routers.StateActive:
			row.Kind, row.Word = "off", tr(ctx, "routers.state."+r.State)
		case r.LastResult == "synced":
			inSync++
			row.Kind, row.Word = "ok", tr(ctx, "routers.word.synced", A{"ago": loc.Ago(r.LastSyncAt)})
		default:
			row.Kind, row.Word = "unknown", tr(ctx, "routers.word.never")
		}
		rest = append(rest, row)
	}
	for _, s := range rows {
		if sn, ok := ok1b(&err, d.Refresh.Waiting, ctx, s.ID); ok {
			v.Snapshots = append(v.Snapshots, dashSnap{ID: s.ID, Tag: s.Tag, Pct: sn.LostPct})
		}
	}
	if err != nil {
		return nil, err
	}
	v.Routers, v.InSync = rest, cond(len(rs) > 0, trN(ctx, "routers.dash.in_sync", inSync))
	if len(attention) > 0 {
		v.Routers = append(attention, slices.DeleteFunc(rest, func(r dashRouter) bool { return r.Kind != "look" })...)
	}
	if digested {
		v.Digest = trN(ctx, "routers.dash.digest", events.Int(ev.Payload, "changed"), A{"time": loc.Time(ev.Time.Time), "added": loc.Number(int64(events.Int(ev.Payload, "added"))), "removed": loc.Number(int64(events.Int(ev.Payload, "removed"))), "rejected": loc.Number(int64(events.Int(ev.Payload, "rejected")))})
	}
	return v, nil
}

// ------------------------------------------------------------------ Shadowrocket & coding agent hand-off

func readSRForm(c *echo.Context, withFile bool) (srFormView, error) {
	ver, _ := strconv.Atoi(c.FormValue("version"))
	v := srFormView{Name: c.FormValue("name"), ListID: web.FormID(c, "list"), Policy: c.FormValue("policy"), Base: c.FormValue("base"), Note: c.FormValue("note"), ImportURL: strings.TrimSpace(c.FormValue("import_url")), Version: ver}
	if !withFile {
		return v, nil
	}
	var err error
	v.Base, _, err = web.FormFileOrText(c, "base_file", "base", shadowrocket.MaxBase)
	return v, err
}
func (h *handler) renderSRForm(c *echo.Context, status int, v srFormView) error {
	ctx, err := c.Request().Context(), error(nil)
	v.Lists = okC(&err, h.writableLists, ctx)
	if v.C.ID != 0 {
		v.Agent = ok1(&err, h.srAgentBand, ctx, v.C)
	}
	if err != nil {
		return err
	}
	if v.ListID == 0 && len(v.Lists) > 0 {
		v.ListID = v.Lists[0].ID
	}
	s := h.sh(c, srPath, pick(v.C.ID != 0, "shadowrocket.base.title", "shadowrocket.new.title"), A{"name": v.C.Name})
	s.Scripts, s.PageKeys, s.Keys = []string{"js/editor.bundle.js"}, "ui.hints.code", append(s.Keys, ui.CodeKeys)
	return web.Render(c, status, srFormPage(s, v))
}
func (h *handler) srCreate(c *echo.Context) error {
	ctx := c.Request().Context()
	v, err := readSRForm(c, true)
	if err != nil {
		return err
	}
	id, err := h.Shadowrocket.Create(ctx, web.Who(ctx), shadowrocket.New{Name: v.Name, ListID: v.ListID, Policy: v.Policy, Base: v.Base, Note: v.Note}, web.ActorOf(c))
	return saveResult(c, err, srHref(id)+"?created=1", func(errs map[string]string) error {
		v.Errs = errs
		return h.renderSRForm(c, http.StatusUnprocessableEntity, v)
	})
}
func (h *handler) srImportBase(c *echo.Context) error {
	ctx, err := c.Request().Context(), error(nil)
	v, _ := readSRForm(c, false)
	if id := web.FormID(c, "config"); id != 0 {
		if v.C, err = scoped(h.Shadowrocket.Get, shadowrocket.ErrNotFound)(ctx, id); err != nil {
			return err
		}
	}
	imported, err := h.Shadowrocket.ImportBase(ctx, v.ImportURL)
	if err == nil {
		v.Base = imported
		return h.renderSRForm(c, http.StatusOK, v)
	}
	if ctx.Err() != nil {
		return err
	}
	var he *shadowrocket.HTTPError
	msg := tr(ctx, "shadowrocket.err.import", A{"error": sources.ErrorText(err)})
	if k := matchErrKey(err, errKey{shadowrocket.ErrBadURL, "shadowrocket.err.import_url"}, errKey{shadowrocket.ErrTooBig, "shadowrocket.err.too_big"}, errKey{shadowrocket.ErrNotUTF8, "shadowrocket.err.utf8"}); k != "" {
		msg = tr(ctx, k)
	} else if errors.As(err, &he) {
		msg = tr(ctx, "shadowrocket.err.import", A{"error": "HTTP " + strconv.Itoa(he.Status)})
	}
	v.Errs = map[string]string{"import_url": msg}
	return h.renderSRForm(c, http.StatusUnprocessableEntity, v)
}
func (h *handler) srSaveBase(c *echo.Context, cfg shadowrocket.Config) error {
	ctx := c.Request().Context()
	v, err := readSRForm(c, true)
	if err != nil {
		return err
	}
	v.C = cfg
	n, changed, err := h.Shadowrocket.SaveBase(ctx, cfg.ID, scope(ctx), v.Version, v.Base, v.Note, web.ActorOf(c))
	if errs, ok := fieldErrs(ctx, err); ok {
		v.Errs = errs
		return h.renderSRForm(c, http.StatusUnprocessableEntity, v)
	}
	if errors.Is(err, shadowrocket.ErrBaseChanged) {
		v.Stale = true
		return h.renderSRForm(c, http.StatusConflict, v)
	}
	return redirIf(c, err, srHref(cfg.ID)+pick(changed, "?saved="+strconv.Itoa(n), "?unchanged=1"))
}
func previewLines(base, out string) []srLine {
	split := func(s string) []string {
		ls := strings.SplitAfter(s, "\n")
		return pick(len(ls) > 0 && ls[len(ls)-1] == "", ls[:len(ls)-1], ls)
	}
	b, o, p, q := split(base), split(out), 0, 0
	for p < len(b) && p < len(o) && b[p] == o[p] {
		p++
	}
	for q < len(b)-p && q < len(o)-p && b[len(b)-1-q] == o[len(o)-1-q] {
		q++
	}
	lines := make([]srLine, len(o))
	for i, l := range o {
		lines[i] = srLine{N: strconv.Itoa(i + 1), Text: strings.TrimRight(l, "\r\n"), Ours: i >= p && i < len(o)-q}
	}
	return lines
}
func (h *handler) srPage(c *echo.Context, cfg shadowrocket.Config) error {
	ctx, err := c.Request().Context(), error(nil)
	v := srView{
		C: cfg, Masked: h.Shadowrocket.MaskedURL(cfg.Name), URL: ok2(&err, h.Shadowrocket.URL, ctx, cfg.ID, scope(ctx)), Versions: ok1(&err, h.Shadowrocket.Versions, ctx, cfg.ID),
		Activity: ok0(&err, func() ([]ui.EventLine, error) {
			return h.recentActivity(ctx, shadowrocket.Subject(cfg.ID), cfg.Name, "routing.shadowrocket_updated", firstCommaKey("shadowrocket.event."))
		}),
		Agent: ok1(&err, h.srAgentBand, ctx, cfg),
	}
	cur, out, fs := ok2(&err, h.Shadowrocket.Version, ctx, cfg.ID, 0), ok2(&err, h.Shadowrocket.Output, ctx, cfg.ID, scope(ctx)), ok3(&err, h.Shadowrocket.Fetches, ctx, cfg.ID, web.QueryID(c, "before"), srFetchPage+1)
	if err != nil {
		return err
	}
	fetched := pick(!cfg.Enabled, tr(ctx, "shadowrocket.disabled"), pick(cfg.LastFetchAt.IsZero(), tr(ctx, "shadowrocket.never_fetched"), tr(ctx, "shadowrocket.fetched", A{"ago": i18n.From(ctx).Ago(cfg.LastFetchAt)})))
	v.Line, v.Preview = tr(ctx, "shadowrocket.line", A{"list": cfg.List, "policy": cfg.Policy, "version": cfg.Version, "fetched": fetched})+web.OwnerNote(ctx, cfg.OwnerID), previewLines(cur.Content, string(out))
	if sv := c.QueryParam("saved"); sv != "" {
		v.Band, v.Kind = tr(ctx, "shadowrocket.band.saved", A{"version": sv}), "pine"
	} else if v.Band = queryBand(c, [2]string{"created", "shadowrocket.band.created"}, [2]string{"regenerated", "shadowrocket.band.regenerated"}, [2]string{"unchanged", "shadowrocket.band.unchanged"}, [2]string{"revoked", "routing.agent.band.revoked"}); v.Band != "" {
		v.Kind = "pine"
	} else if !cfg.Enabled {
		v.Band, v.Kind = tr(ctx, "shadowrocket.band.disabled"), "gold"
	}
	if len(fs) > srFetchPage {
		fs, v.OlderHref = fs[:srFetchPage], srHref(cfg.ID)+"?before="+i64(fs[srFetchPage-1].ID)
	}
	v.Fetches = fs
	return web.Render(c, http.StatusOK, srPage(h.shell(c, cfg.Name, srPath), v))
}
func (h *handler) srFrag(isURL bool) func(*echo.Context, shadowrocket.Config) error {
	return func(c *echo.Context, cfg shadowrocket.Config) error {
		ctx := c.Request().Context()
		u, err := h.Shadowrocket.URL(ctx, cfg.ID, scope(ctx))
		if err != nil {
			return err
		}
		web.NoStore(c)
		show := c.QueryParam("hide") != "1"
		return web.Render(c, http.StatusOK, pick(isURL, ui.SecretURL(srURLView(ctx, cfg.ID, u, h.Shadowrocket.MaskedURL(cfg.Name), show)), ui.QRSlot(srQRView(ctx, cfg, u, show))))
	}
}
func (h *handler) srDiff(c *echo.Context, cfg shadowrocket.Config, ver shadowrocket.Version) error {
	ctx, prev := c.Request().Context(), shadowrocket.Version{}
	if ver.Number > 1 {
		var err error
		if prev, err = h.Shadowrocket.Version(ctx, cfg.ID, ver.Number-1); err != nil && !errors.Is(err, shadowrocket.ErrNoVersion) {
			return err
		}
	}
	name := cfg.File()
	file := ui.DiffFile{Path: name, Change: "changed", Note: cond(prev.Content == ver.Content, tr(ctx, "shadowrocket.diff.same"))}
	if prev.Content != ver.Content {
		file.Hunks = ui.ParseUnified(udiff.Unified("a/"+name, "b/"+name, prev.Content, ver.Content))
	}
	return web.Render(c, http.StatusOK, srDiffPage(h.sh(c, srPath, "shadowrocket.diff.title", A{"name": cfg.Name, "from": ver.Number - 1, "to": ver.Number}), cfg, ui.DiffView{Files: []ui.DiffFile{file}}))
}
func (h *handler) srAgentBand(ctx context.Context, cfg shadowrocket.Config) (*ui.AgentBandView, error) {
	sess, err := h.ShadowrocketAgent.Current(ctx, cfg.ID)
	if err != nil {
		return nil, pick(errors.Is(err, store.ErrNotFound), error(nil), err)
	}
	return &ui.AgentBandView{ID: sess.ID, Agent: sess.Agent, Problem: agentapi.FirstLine(sess.Problem, 120), CountsText: tr(ctx, "routing.agent.band.counts", A{"saves": sess.Saves}), ActivityHref: "/activity?subject=shadowrocket:" + i64(cfg.ID) + "&actor=agent:" + i64(sess.ID), ChangesAction: "sr.agent_changes", RevokeAction: "sr.agent_revoke", RevokeHref: srAgentHref(cfg.ID) + "/" + i64(sess.ID) + "/revoke", RevokeBody: tr(ctx, "routing.agent.revoke.body"), ExpiresAt: sess.ExpiresAt.Time, CanRevoke: scope(ctx).Writes(cfg.OwnerID)}, nil
}
func (h *handler) renderSRAgentForm(c *echo.Context, status int, cfg shadowrocket.Config, problem, agent, dur, errMsg string) error {
	ctx := c.Request().Context()
	cur, err := h.Shadowrocket.Version(ctx, cfg.ID, 0)
	if err != nil {
		return err
	}
	hidden, title := mapSlice(sragent.Spots(cur.Content), func(sp sragent.Spot) string { return "[" + sp.Section + "] " + sp.Key }), tr(ctx, "shadowrocket.agent.title")
	return web.Render(c, status, srAgentFormPage(h.shell(c, title, srPath), ui.AgentFormView{
		Crumbs: srCrumbs(ctx, cfg.ID, cfg.Name, tr(ctx, "agent.handoff.short")), Title: title,
		Subtitle: cfg.File() + " · " + tr(ctx, "shadowrocket.agent.line", A{"version": cur.Number}) + " · " + tr(ctx, "agent.for_whom"),
		Action:   srAgentHref(cfg.ID), FormID: agentapi.NewFormID(), Problem: problem, ProblemHelp: tr(ctx, "shadowrocket.agent.problem.help"),
		Agent: agent, For: dur, Error: errMsg, LiveAlert: tr(ctx, "shadowrocket.agent.live"), SubmitAction: "sr.agent_create", CancelHref: srHref(cfg.ID),
		Can:  []string{tr(ctx, "shadowrocket.agent.can.1"), tr(ctx, "shadowrocket.agent.can.2"), tr(ctx, "shadowrocket.agent.can.3")},
		Cant: []string{tr(ctx, "shadowrocket.agent.cant.1"), tr(ctx, "shadowrocket.agent.cant.2"), tr(ctx, "shadowrocket.agent.cant.3")},
	}, strings.Join(hidden, ", ")))
}
func (h *handler) srAgentOpen(c *echo.Context, cfg shadowrocket.Config) error {
	ctx := c.Request().Context()
	title := tr(ctx, "shadowrocket.agent.title")
	res := ui.AgentResultView{Crumbs: srCrumbs(ctx, cfg.ID, cfg.Name, tr(ctx, "agent.handoff.short")), Title: title, AgainHref: srAgentHref(cfg.ID), AgainAction: "sr.agent_again"}
	if fid := c.FormValue("form_id"); fid != "" && !h.forms.Take(fid) {
		res.Repeated = true
		return web.Render(c, http.StatusOK, ui.AgentResultPage(h.shell(c, title, srPath), res))
	}
	problem, agent, dur := c.FormValue("problem"), c.FormValue("agent"), c.FormValue("for")
	opened, err := h.ShadowrocketAgent.OpenSession(ctx, sragent.Open{ConfigID: cfg.ID, Problem: problem, Agent: agent, For: agentapi.FormDuration(dur)}, web.ActorOf(c))
	if key := agentapi.FormErrorKey(err); key != "" {
		return h.renderSRAgentForm(c, http.StatusUnprocessableEntity, cfg, problem, agent, dur, tr(ctx, key))
	}
	if err = web.NotFound(err, sragent.ErrNotFound); err != nil {
		return err
	}
	web.NoStore(c)
	res.Masked, res.Prompt, res.Size = agentapi.Mask(opened.Prompt, opened.Token), opened.Prompt, agentapi.PromptSize(opened.Prompt)
	res.ExpiresAt, res.ExpiresKey, res.RevokeKey, res.CopyAction = opened.ExpiresAt, "shadowrocket.agent.secret.expires", "shadowrocket.agent.secret.revoke", "sr.agent_copy"
	res.Links = []ui.AgentResultLink{{Href: srHref(cfg.ID), Label: tr(ctx, "shadowrocket.agent.to_config"), Action: "sr.agent_to_config"}}
	return web.Render(c, http.StatusOK, ui.AgentResultPage(h.shell(c, title, srPath), res))
}
