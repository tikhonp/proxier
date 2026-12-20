// Package pages holds the subscriptions module's handlers and templates.
package pages

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/a-h/templ"
	"github.com/labstack/echo/v5"
	"github.com/tikhonp/proxier/internal/modules/servers"
	"github.com/tikhonp/proxier/internal/modules/subscriptions/conf"
	"github.com/tikhonp/proxier/internal/modules/subscriptions/links"
	"github.com/tikhonp/proxier/internal/modules/subscriptions/output"
	"github.com/tikhonp/proxier/internal/modules/subscriptions/subs"
	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/i18n"
	"github.com/tikhonp/proxier/internal/platform/settings"
	"github.com/tikhonp/proxier/internal/platform/ui"
	"github.com/tikhonp/proxier/internal/platform/web"
)

const dashWithin, fetchPage = 7 * 24 * time.Hour, 50

type (
	Deps struct {
		Subs     *subs.Service
		Links    *links.Service
		DB       *db.DB
		Settings *settings.Store
		Now      func() time.Time
	}
	handler struct {
		Deps
		shell func(*echo.Context, string, string) ui.Shell
	}
	serversView struct {
		SubID, Cursor                     int64
		Name, OrderCSV                    string
		Rows                              []subs.Member
		Hidden                            map[int64]time.Time
		CanAdd, ShowAdd, Stale, CanChange bool
	}
	formView struct {
		Name, Title, Description, Default, ScoreNames, UpdateHours, Grace string
		Formats, States                                                   []string
		HideOn, AutoAdd                                                   bool
	}
	previewView struct {
		Formats, Notes                         []string
		Format, Text                           string
		Revealed, Base64, AllHidden, BadFormat bool
	}
	pageView struct {
		S             subs.Subscription
		Status, Saved string
		Servers       serversView
		Form          formView
		Errs          map[string]string
		Preview       previewView
		Links         []links.Link
		Now           time.Time
		Activity      []ui.EventLine
	}
	expiryForm struct{ Mode, Date, Clock, Zone string }
	linksView  struct {
		Line, ClearHref string
		Rows            []links.Row
		Alerted         map[int64]bool
		Chips           []ui.Chip
		Filter          *ui.FilterForm
		Tombs           int
		Empty           bool
		Now             time.Time
	}
	whoView struct {
		Week, Alert, Muted         bool
		Networks, Apps             []links.AlertCount
		AlertAt, AlertText, Limits string
	}
	linkView struct {
		L                                                                                               links.Link
		BaseURL, URL, SubName, SubServers, Format, BandKind, BandText, Retention, OlderHref, CutOffBand string
		Now                                                                                             time.Time
		Preview                                                                                         previewView
		Fetches                                                                                         []links.Fetch
		Activity                                                                                        []ui.EventLine
		Who                                                                                             whoView
		CutOff                                                                                          links.CutOff
		HasPreview, CanChange, CanCutOff, CutOffOff, HasCutOff                                          bool
	}
	linkFormView struct {
		L                                             links.Link
		SubID                                         int64
		Kind, Hint, Name, Note, Lang, Format, Default string
		Subs                                          []subs.Row
		Expiry                                        expiryForm
		Formats                                       []string
		Errs                                          map[string]string
	}
	dashRow struct {
		ID                     int64
		Name, Kind, Word, Note string
	}
)

var (
	healthKinds   = map[string]string{"healthy": "ok", "degraded": "look", "blocked": "blocked", "down": "broken", "unknown": "unknown", "paused": "paused"}
	healthClasses = map[string]string{"blocked": "iris", "down": "love", "degraded": "gold"}
	statusKinds   = map[string]string{"active": "ok", "disabled": "off", "expired": "off", "deleted": "gone"}
	cutoffStates  = map[string]string{"waiting": "unknown", "running": "running", "done": "ok", "failed": "broken", "skipped": "off"}
	cutoffReasons = map[string]string{links.ReasonNotInService: "cutoff.reason.not_in_service", links.ReasonNothing: "cutoff.reason.nothing", links.ReasonRotationOff: "cutoff.reason.rotation_off"}
	linkStates    = []string{"live", "active", "disabled", "expired", "deleted", "all"}
)

func pick[T any](ok bool, a, b T) T {
	if ok {
		return a
	}
	return b
}
func grab[T any](ep *error, fn func() (T, error)) (v T) {
	if *ep == nil {
		v, *ep = fn()
	}
	return v
}
func renderOr(c *echo.Context, err error, code int, comp templ.Component) error {
	if err != nil {
		return err
	}
	return web.Render(c, code, comp)
}
func redirOr(c *echo.Context, err error, href string) error {
	if err != nil {
		return err
	}
	return web.Redirect(c, href)
}
func mapSlice[T, U any](xs []T, fn func(T) U) []U {
	out := make([]U, len(xs))
	for i, x := range xs {
		out[i] = fn(x)
	}
	return out
}

func Register(r web.Routes, d Deps) {
	sub, rotates, h := r.Area(access.Subscriptions), web.Require(access.Servers, access.LevelManage), &handler{d, r.Shell}
	withNow := func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c *echo.Context) error {
			req := c.Request()
			c.SetRequest(req.WithContext(i18n.WithLocalizer(req.Context(), i18n.From(req.Context()).WithNow(h.Now))))
			return next(c)
		}
	}
	sub.View.Use(withNow)
	sub.Manage.Use(withNow)
	wSub := func(write bool, fn func(*echo.Context, subs.Subscription) error) echo.HandlerFunc {
		return web.WithID("id", func(ctx context.Context, id int64) (subs.Subscription, error) {
			s, err := h.Subs.Get(ctx, id, scope(ctx))
			if err = web.NotFound(err, subs.ErrNotFound); err == nil && write {
				err = web.MustWrite(ctx, access.Subscriptions, s.OwnerID)
			}
			return s, err
		}, fn)
	}
	wLink := func(write bool, fn func(*echo.Context, links.Link) error) echo.HandlerFunc {
		return web.WithID("id", func(ctx context.Context, id int64) (links.Link, error) { return h.loadLink(ctx, id, write) }, fn)
	}

	sub.View.GET("/subscriptions", func(c *echo.Context) error {
		ctx := c.Request().Context()
		rows, err := h.Subs.List(ctx, scope(ctx))
		return renderOr(c, err, 200, listPage(h.shell(c, i18n.T(ctx, "subs.title"), "/subscriptions"), rows, h.Now()))
	})
	sub.Manage.GET("/subscriptions/new", func(c *echo.Context) error {
		return web.Render(c, 200, newPage(h.shell(c, i18n.T(c.Request().Context(), "subs.new"), "/subscriptions"), formView{}, nil))
	})
	sub.Manage.POST("/subscriptions", h.create)
	sub.View.GET("/subscriptions/:id", wSub(false, func(c *echo.Context, s subs.Subscription) error {
		v, err := h.pageView(c, s)
		return renderOr(c, err, 200, subscriptionPage(h.shell(c, s.Name, "/subscriptions"), v))
	}))
	sub.Manage.POST("/subscriptions/:id", wSub(true, h.save))
	sub.Manage.GET("/subscriptions/:id/servers/add", wSub(true, h.addServers(false)))
	sub.Manage.POST("/subscriptions/:id/servers", wSub(true, h.addServers(true)))
	sub.Manage.POST("/subscriptions/:id/servers/order", wSub(true, h.order))
	sub.Manage.POST("/subscriptions/:id/servers/:server/remove", wSub(true, h.memberOp(false)))
	sub.Manage.POST("/subscriptions/:id/servers/:server/move", wSub(true, h.memberOp(true)))
	sub.View.GET("/subscriptions/:id/preview", wSub(false, h.preview))
	sub.Manage.GET("/subscriptions/:id/delete", wSub(true, h.deleteSub(0)))
	sub.Manage.POST("/subscriptions/:id/delete", wSub(true, h.deleteSub(1)))
	sub.Manage.POST("/subscriptions/:id/move-links", wSub(true, h.deleteSub(2)))

	sub.View.GET("/links", h.linkList)
	sub.Manage.GET("/links/new", func(c *echo.Context) error { return h.linkForm("new", false)(c, links.Link{}) })
	sub.Manage.POST("/links", func(c *echo.Context) error { return h.linkForm("new", true)(c, links.Link{}) })
	sub.View.GET("/links/:id", wLink(false, h.linkPage))
	sub.Manage.GET("/links/:id/url", wLink(false, h.tokenFragment(false)))
	sub.Manage.GET("/links/:id/qr", wLink(false, h.tokenFragment(true)))
	sub.Manage.POST("/links/:id/disable", h.linkAct(h.Links.Disable, ""))
	sub.Manage.POST("/links/:id/enable", h.linkAct(h.Links.Enable, ""))
	sub.Manage.POST("/links/:id/regenerate", h.linkAct(h.Links.RegenerateToken, "?regenerated=1"))
	sub.Manage.POST("/links/:id/delete", h.linkAct(h.Links.Delete, "/links"))
	for _, kind := range []string{"subscription", "expiry", "edit"} {
		sub.Manage.GET("/links/:id/"+kind, wLink(true, h.linkForm(kind, false)))
		sub.Manage.POST("/links/:id/"+kind, wLink(true, h.linkForm(kind, true)))
	}
	sub.Manage.GET("/links/:id/cutoff", wLink(false, func(c *echo.Context, l links.Link) error {
		ctx := c.Request().Context()
		p, err := h.Links.PlanCutOff(ctx, l.ID, scope(ctx))
		return renderOr(c, actionErr(err), 200, cutoffPlanPage(h.shell(c, i18n.T(ctx, "cutoff.title", i18n.Args{"name": l.Name}), "/links"), p))
	}), rotates)
	sub.Manage.POST("/links/:id/cutoff", h.linkAct(func(ctx context.Context, id int64, sc access.Scope, actor string) error {
		_, err := h.Links.CutOff(ctx, id, sc, actor)
		return err
	}, ""), rotates)
	sub.View.GET("/links/:id/cutoff/status", wLink(false, func(c *echo.Context, l links.Link) error {
		co, ok, err := h.Links.LatestCutOff(c.Request().Context(), l.ID)
		if err != nil || !ok {
			return cmp.Or[error](err, echo.ErrNotFound)
		}
		web.NoStore(c)
		return web.Render(c, 200, cutoffArea(l.ID, co))
	}))
	sub.Manage.POST("/links/:id/cutoff/:position/retry", wLink(false, func(c *echo.Context, l links.Link) error {
		pos, err := web.ParamInt(c, "position")
		if err != nil {
			return err
		}
		ctx := c.Request().Context()
		return redirOr(c, actionErr(h.Links.RetryCutOff(ctx, l.ID, scope(ctx), pos, web.ActorOf(c))), linkHref(l.ID))
	}), rotates)
	sub.View.GET("/links/:id/alerts", wLink(true, h.alertsHandler(false)))
	sub.Manage.POST("/links/:id/alerts", wLink(true, h.alertsHandler(true)))
	web.RegisterSettingsSection(r.Area(access.Settings).Manage, web.SettingsSectionConfig{Store: d.Settings, Routes: r, Section: conf.Section.Name, Slug: "subscriptions", TitleKey: "settings.subscriptions", NoteKey: "subs.settings.note"})
}

func scope(ctx context.Context) access.Scope { return web.Scope(ctx, access.Subscriptions) }
func subHref(id int64) string                { return "/subscriptions/" + i64(id) }
func linkHref(id int64) string               { return "/links/" + i64(id) }
func i64(n int64) string                     { return strconv.FormatInt(n, 10) }
func actionErr(err error) error {
	return web.StatusError(web.NotFound(err, links.ErrNotFound, links.ErrNoRotator), 409, links.ErrDeleted, links.ErrNotRetryable)
}
func crumbs(ctx context.Context, rootKey, rootHref, mid, midHref, tail string) []ui.Crumb {
	return []ui.Crumb{{Label: i18n.T(ctx, rootKey), Href: rootHref}, {Label: mid, Href: midHref}, {Label: tail}}
}
func (h *handler) loadLink(ctx context.Context, id int64, write bool) (links.Link, error) {
	l, err := h.Links.Get(ctx, id, scope(ctx))
	if err = web.NotFound(err, links.ErrNotFound); err == nil && write {
		if err = web.MustWrite(ctx, access.Subscriptions, l.OwnerID); err == nil && l.State == "deleted" {
			err = actionErr(links.ErrDeleted)
		}
	}
	return l, err
}
func (h *handler) linkAct(fn func(context.Context, int64, access.Scope, string) error, redir string) echo.HandlerFunc {
	return web.PostAct("id", func(ctx context.Context, id int64) (links.Link, error) { return h.loadLink(ctx, id, false) },
		func(ctx context.Context, l links.Link, actor string) error {
			return actionErr(fn(ctx, l.ID, scope(ctx), actor))
		},
		func(l links.Link) string { return pick(strings.HasPrefix(redir, "/"), redir, linkHref(l.ID)+redir) })
}
func formErr(ctx context.Context, err error) (map[string]string, error) {
	var fe db.FieldErrors
	if errors.As(err, &fe) {
		return web.TranslateErrors(ctx, fe), nil
	}
	return nil, err
}
func formatsText(ctx context.Context, s subs.Subscription) string {
	return strings.Join(mapSlice(s.Formats, func(f string) string {
		return pick(f == s.DefaultFormat, f+" "+i18n.T(ctx, "subs.formats.default_mark"), f)
	}), ", ")
}
func hideText(ctx context.Context, h output.Hide) string {
	return pick(!h.On, i18n.T(ctx, "subs.hide.off"), pick(h.Grace == 0, i18n.T(ctx, "subs.hide.on_now"), i18n.T(ctx, "subs.hide.on", i18n.Args{"grace": i18n.From(ctx).Duration(h.Grace)})))
}
func hiddenNow(members []subs.Member, hide output.Hide, now time.Time) []string {
	_, hidden, _ := output.Select(subs.InService(members), hide, now)
	return mapSlice(hidden, func(hd output.Hidden) string { return hd.Server.Name })
}
func memberHealth(ctx context.Context, m subs.Member, emptyWord string) (string, string) {
	return pick(!m.InService, "gone", healthKinds[m.Server.Health]), pick(!m.InService, emptyWord, i18n.T(ctx, "subs.health."+m.Server.Health))
}
func memberOut(ctx context.Context, m subs.Member, hidden map[int64]time.Time) (string, string) {
	if !m.InService {
		return i18n.T(ctx, "subs.member.out"), "muted"
	}
	if t, ok := hidden[m.ServerID]; ok {
		return i18n.T(ctx, "subs.member.hidden_since", i18n.Args{"time": i18n.From(ctx).Time(t)}), healthClasses[m.Server.Health]
	}
	return i18n.T(ctx, "subs.member.served"), "subtle"
}
func lastDay(loc *i18n.Localizer, expires time.Time, year bool) string {
	date := pick(year, loc.Date, loc.ShortDate)
	return pick(links.DateOnly(expires, loc.TZ), date(expires.Add(-time.Second)), date(expires)+", "+expires.In(loc.TZ).Format("15:04"))
}
func expiryLong(loc *i18n.Localizer, l links.Link) string {
	return pick(l.Expires.IsZero(), loc.T("links.expiry.none"), loc.T("links.expiry.until", i18n.Args{"date": lastDay(loc, l.Expires.Time, true)}))
}
func expiryShort(loc *i18n.Localizer, l links.Link, now time.Time) string {
	if l.Expires.IsZero() {
		return loc.T("links.expiry.never")
	}
	day, left := lastDay(loc, l.Expires.Time, false), l.Expires.Sub(now)
	return pick(l.Expired(now), loc.T("links.expiry.expired", i18n.Args{"date": day}), day+" · "+pick(left < 24*time.Hour, loc.N("links.in_hours", int64(left/time.Hour)), loc.N("links.in_days", int64(left/(24*time.Hour)))))
}
func appName(loc *i18n.Localizer, app, ua string) string {
	return cmp.Or(app, pick(ua == "", loc.T("links.app.other"), loc.T("links.app.other_ua", i18n.Args{"ua": ua})))
}
func lastFetch(loc *i18n.Localizer, l links.Link, withNet bool) string {
	return pick(l.LastFetchAt.IsZero(), loc.T("links.fetch.never"), loc.Ago(l.LastFetchAt.Time)+" · "+appName(loc, l.LastFetchApp, "")+pick(withNet, " · "+l.LastFetchNetwork, ""))
}
func subOpts(ctx context.Context, list []subs.Row, pickPrompt bool, selected int64) []ui.FilterOption {
	out := mapSlice(list, func(s subs.Row) ui.FilterOption {
		return ui.FilterOption{Value: i64(s.ID), Label: s.Name + " · " + i18n.N(ctx, "subs.n_servers", int64(len(s.Members)))}
	})
	return pick(pickPrompt && selected == 0, append([]ui.FilterOption{{Label: i18n.T(ctx, "links.field.subscription.pick")}}, out...), out)
}
func confirmAct(ctx context.Context, id int64, name, path, actionID, label, keyPrefix string, small bool) ui.Action {
	args := i18n.Args{"name": name}
	return ui.Action{ID: actionID, Label: label, Method: "POST", Href: linkHref(id) + path, Small: small, Confirm: &ui.Confirm{Strength: 2, Title: i18n.T(ctx, keyPrefix+".title", args), Body: i18n.T(ctx, keyPrefix+".body", args)}}
}
func countryText(code string) string {
	if len(code) == 2 && code[0] >= 'A' && code[0] <= 'Z' && code[1] >= 'A' && code[1] <= 'Z' {
		return string([]rune{0x1F1E6 - 'A' + rune(code[0]), 0x1F1E6 - 'A' + rune(code[1])}) + " " + code
	}
	return cmp.Or(code, "—")
}
func parseIDs(ss []string, skipEmpty bool) ([]int64, bool) {
	var out []int64
	for _, p := range ss {
		if p = strings.TrimSpace(p); p == "" && skipEmpty {
			continue
		}
		n, err := strconv.ParseInt(p, 10, 64)
		if err != nil {
			return nil, false
		}
		out = append(out, n)
	}
	return out, true
}
func limitValue(s string) int {
	if s = strings.TrimSpace(s); s == "" {
		return 0
	}
	n, err := strconv.Atoi(s)
	return pick(err == nil && n >= 1, n, -1)
}
func (h *handler) otherSubs(ctx context.Context, except int64) ([]subs.Row, error) {
	all, err := h.Subs.List(ctx, scope(ctx).Writable())
	return slices.DeleteFunc(all, func(s subs.Row) bool { return s.ID == except }), err
}
func secretURLView(ctx context.Context, id int64, base, full string, revealed bool) ui.SecretURLView {
	return ui.SecretURLView{ID: "link-url", Full: full, Masked: base + strings.Repeat("•", 22), Revealed: revealed, RevealHref: linkHref(id) + "/url", HideHref: linkHref(id) + "/url?hide=1", RevealAction: "links.reveal", RevealLabel: i18n.T(ctx, "links.url.reveal"), HideLabel: i18n.T(ctx, "links.url.hide"), CopyLabel: i18n.T(ctx, "links.url.copy")}
}
func qrSlotView(ctx context.Context, id int64, name, full string, shown bool) ui.QRSlotView {
	return ui.QRSlotView{ID: "link-qr", ShowHref: linkHref(id) + "/qr", HideHref: linkHref(id) + "/qr?hide=1", ShowAction: "links.qr", ShowLabel: i18n.T(ctx, "links.qr.show"), HideLabel: i18n.T(ctx, "links.qr.hide"), Label: i18n.T(ctx, "links.qr.label", i18n.Args{"name": name}), URL: full, Shown: shown}
}

func (h *handler) create(c *echo.Context) error {
	ctx, v := c.Request().Context(), formView{Name: c.FormValue("name"), Title: c.FormValue("title"), Description: c.FormValue("description")}
	id, err := h.Subs.Create(ctx, web.Who(ctx).Member, v.Name, v.Title, v.Description, web.ActorOf(c))
	if errs, err := formErr(ctx, err); errs != nil {
		return web.Render(c, 422, newPage(h.shell(c, i18n.T(ctx, "subs.new"), "/subscriptions"), v, errs))
	} else {
		return redirOr(c, err, subHref(id))
	}
}
func (h *handler) serversView(ctx context.Context, s subs.Subscription, cursor int64) (serversView, error) {
	members, err := h.Subs.Members(ctx, s.ID, scope(ctx))
	v := serversView{SubID: s.ID, Cursor: cursor, Name: s.Name, Rows: members, Hidden: map[int64]time.Time{}, CanChange: scope(ctx).Writes(s.OwnerID)}
	if v.ShowAdd = h.Subs.HasCatalog() && v.CanChange; v.ShowAdd {
		v.CanAdd = len(grab(&err, func() ([]servers.ServerEndpoints, error) { return h.Subs.Addable(ctx, s.ID, scope(ctx)) })) > 0
	}
	_, hidden, _ := output.Select(subs.InService(members), s.Hide, h.Now())
	for _, hd := range hidden {
		v.Hidden[hd.Server.ID] = hd.Server.HealthSince
	}
	v.OrderCSV = strings.Join(mapSlice(members, func(m subs.Member) string { return i64(m.ServerID) }), ",")
	return v, err
}
func (h *handler) pageView(c *echo.Context, s subs.Subscription) (pageView, error) {
	ctx, err := c.Request().Context(), error(nil)
	loc := i18n.From(ctx)
	v := pageView{
		S: s, Saved: c.QueryParam("saved"), Now: h.Now(),
		Form: formView{s.Name, s.Title, s.Description, s.DefaultFormat, s.ScoreNames, strconv.Itoa(s.UpdateHours), strconv.Itoa(int(s.Hide.Grace / time.Minute)), s.Formats, s.Hide.States, s.Hide.On, s.AutoAdd},
	}
	v.Servers = grab(&err, func() (serversView, error) { return h.serversView(ctx, s, 0) })
	v.Preview = grab(&err, func() (previewView, error) { return h.previewView(ctx, s, "", false) })
	v.Links = grab(&err, func() ([]links.Link, error) { return h.Links.OfSubscription(ctx, s.ID, scope(ctx)) })
	v.Status = loc.T("subs.status", i18n.Args{"title": s.Title}) + " · " + loc.N("subs.n_servers", int64(len(v.Servers.Rows))) + " · " + loc.N("subs.n_links", int64(len(v.Links))) + web.OwnerNote(ctx, s.OwnerID)
	v.Activity = grab(&err, func() ([]ui.EventLine, error) {
		return web.RecentActivity(ctx, h.DB.R, subs.Subject(s.ID), s.Name, 10, func(e events.Event, _ i18n.Args) (string, string) {
			if e.Type != "subscription.servers_changed" {
				return "", ""
			}
			var parts []string
			if a, _ := e.Payload["added"].(string); a != "" {
				parts = append(parts, loc.T(pick(events.Bool(e.Payload, "auto"), "subs.event.added_auto", "subs.event.added"), i18n.Args{"names": a}))
			}
			if r, _ := e.Payload["removed"].(string); r != "" {
				parts = append(parts, loc.T(pick(e.Payload["reason"] == "retired", "subs.event.retired", "subs.event.removed"), i18n.Args{"names": r}))
			}
			if events.Bool(e.Payload, "reordered") {
				parts = append(parts, loc.T("subs.event.reordered"))
			}
			return "", strings.Join(parts, "; ")
		})
	})
	return v, err
}
func (h *handler) save(c *echo.Context, s subs.Subscription) error {
	ctx := c.Request().Context()
	form, _ := c.FormValues()
	intOr := func(k string, fb int) int {
		n, err := strconv.Atoi(strings.TrimSpace(c.FormValue(k)))
		return pick(err == nil, n, fb)
	}
	st := subs.Settings{
		Name: c.FormValue("name"), Title: c.FormValue("title"), Description: c.FormValue("description"), DefaultFormat: c.FormValue("default_format"), ScoreNames: c.FormValue("score_names"),
		Formats: form["format"], HideStates: form["hide_state"], UpdateHours: intOr("update_hours", 0), GraceMinutes: intOr("grace", -1), HideOn: c.FormValue("hide") == "1", AutoAdd: c.FormValue("auto_add") == "1",
	}
	changed, err := h.Subs.Update(ctx, s.ID, scope(ctx), st, web.ActorOf(c))
	if errs, err := formErr(ctx, err); errs != nil {
		v, verr := h.pageView(c, s)
		v.Saved, v.Errs = "", errs
		v.Form = formView{st.Name, st.Title, st.Description, st.DefaultFormat, st.ScoreNames, c.FormValue("update_hours"), c.FormValue("grace"), st.Formats, st.HideStates, st.HideOn, st.AutoAdd}
		return renderOr(c, verr, 422, subscriptionPage(h.shell(c, s.Name, "/subscriptions"), v))
	} else {
		return redirOr(c, err, subHref(s.ID)+"?saved="+pick(changed, "1", "0"))
	}
}
func (h *handler) serverOp(c *echo.Context, s subs.Subscription, moved int64, err error) error {
	stale := errors.Is(err, subs.ErrStaleOrder)
	if err != nil && !stale {
		return web.NotFound(err, subs.ErrNotFound)
	}
	if !web.HTMX(c) {
		if stale {
			return echo.NewHTTPError(409, "the servers changed meanwhile; reload the page")
		}
		return web.Redirect(c, subHref(s.ID))
	}
	v, verr := h.serversView(c.Request().Context(), s, pick(stale, int64(0), moved))
	v.Stale = stale
	return renderOr(c, verr, 200, serversArea(v))
}
func (h *handler) memberOp(move bool) func(*echo.Context, subs.Subscription) error {
	return func(c *echo.Context, s subs.Subscription) error {
		sid, err := web.ParamID(c, "server")
		if err != nil {
			return err
		}
		ctx := c.Request().Context()
		if move {
			return h.serverOp(c, s, sid, h.Subs.Move(ctx, s.ID, scope(ctx), sid, c.FormValue("dir") == "down", web.ActorOf(c)))
		}
		return h.serverOp(c, s, 0, h.Subs.RemoveServer(ctx, s.ID, scope(ctx), sid, web.ActorOf(c)))
	}
}
func (h *handler) order(c *echo.Context, s subs.Subscription) error {
	ids, ok := parseIDs(strings.Split(c.FormValue("order"), ","), true)
	if !ok {
		return h.serverOp(c, s, 0, subs.ErrStaleOrder)
	}
	ctx := c.Request().Context()
	return h.serverOp(c, s, 0, h.Subs.SetOrder(ctx, s.ID, scope(ctx), ids, web.ActorOf(c)))
}
func (h *handler) addServers(post bool) func(*echo.Context, subs.Subscription) error {
	return func(c *echo.Context, s subs.Subscription) error {
		ctx, status, errMsg, checked := c.Request().Context(), 200, "", map[int64]bool{}
		if !post && !h.Subs.HasCatalog() {
			return echo.ErrNotFound
		}
		if post {
			form, _ := c.FormValues()
			ids, ok := parseIDs(form["server"], false)
			if !ok {
				return echo.NewHTTPError(400, "bad server id")
			}
			for _, n := range ids {
				checked[n] = true
			}
			if err := h.Subs.AddServers(ctx, s.ID, scope(ctx), ids, web.ActorOf(c)); !errors.Is(err, subs.ErrNotServed) {
				return redirOr(c, err, subHref(s.ID))
			}
			status, errMsg = 409, i18n.T(ctx, "subs.add.not_served")
		}
		rows, err := h.Subs.Addable(ctx, s.ID, scope(ctx))
		return renderOr(c, err, status, addPage(h.shell(c, i18n.T(ctx, "subs.add.title", i18n.Args{"name": s.Name}), "/subscriptions"), s, rows, errMsg, checked))
	}
}
func buildPreview(resp output.Response, format string, reveal bool) previewView {
	var b strings.Builder
	b.WriteString("200 OK\ncontent-type: " + cmp.Or(resp.ContentType, "text/plain; charset=utf-8") + "\ncache-control: no-store\n")
	for _, hd := range resp.Headers {
		b.WriteString(hd.Name + ": " + hd.Value + "\n")
	}
	body := string(resp.Body)
	if !reveal && format == "uri-base64" {
		body = pick(len(resp.Lines) > 0, strings.Join(resp.Lines, "\n")+"\n", "")
	}
	b.WriteString("\n" + body)
	return previewView{Format: format, Revealed: reveal, Base64: !reveal && format == "uri-base64", Text: b.String(), AllHidden: resp.AllHidden}
}
func (h *handler) previewView(ctx context.Context, s subs.Subscription, format string, reveal bool) (previewView, error) {
	loc := i18n.From(ctx)
	resp, members, err := h.Subs.Preview(ctx, s.ID, scope(ctx), format, !reveal)
	if errors.Is(err, output.ErrBadFormat) {
		return previewView{Formats: s.Formats, Revealed: reveal, BadFormat: true}, nil
	}
	if err != nil {
		return previewView{}, err
	}
	v := buildPreview(resp, cmp.Or(format, s.DefaultFormat), reveal)
	v.Formats = s.Formats
	for _, hd := range resp.Hidden {
		v.Notes = append(v.Notes, loc.T("subs.preview.hidden", i18n.Args{"name": hd.Server.Name, "state": loc.T("subs.state." + hd.Server.Health), "for": loc.Duration(hd.For), "grace": loc.Duration(s.Hide.Grace)}))
	}
	for _, m := range members {
		if !m.InService {
			v.Notes = append(v.Notes, loc.T("subs.preview.out", i18n.Args{"name": m.Name}))
		}
	}
	return v, nil
}
func (h *handler) preview(c *echo.Context, s subs.Subscription) error {
	reveal := c.QueryParam("reveal") == "1" && c.QueryParam("hide") != "1"
	v, err := h.previewView(c.Request().Context(), s, c.QueryParam("format"), reveal)
	if err == nil && v.BadFormat {
		return echo.NewHTTPError(400, "format not allowed")
	}
	if err == nil && reveal {
		web.NoStore(c)
	}
	return renderOr(c, err, 200, subPreview(s.ID, v))
}
func (h *handler) deleteSub(mode int) func(*echo.Context, subs.Subscription) error {
	return func(c *echo.Context, s subs.Subscription) error {
		ctx, status, errKey := c.Request().Context(), 200, ""
		switch mode {
		case 1:
			if err := h.Subs.Delete(ctx, s.ID, scope(ctx), web.ActorOf(c)); !errors.Is(err, subs.ErrHasLinks) {
				return redirOr(c, err, "/subscriptions")
			}
			status, errKey = 409, "subs.delete.refused"
		case 2:
			if _, err := h.Links.MoveAll(ctx, s.ID, web.FormID(c, "to"), scope(ctx), web.ActorOf(c)); !errors.Is(err, subs.ErrNotFound) {
				return redirOr(c, err, subHref(s.ID)+"/delete")
			}
			status, errKey = 422, "links.err.subscription"
		}
		members, err := h.Subs.Members(ctx, s.ID, scope(ctx))
		live := grab(&err, func() ([]subs.Holder, error) { return h.Subs.Holders(ctx, s.ID, scope(ctx)) })
		var others []subs.Row
		if len(live) > 0 {
			others = grab(&err, func() ([]subs.Row, error) { return h.otherSubs(ctx, s.ID) })
		}
		return renderOr(c, err, status, deletePage(h.shell(c, i18n.T(ctx, "subs.delete.title", i18n.Args{"name": s.Name}), "/subscriptions"), s, len(members), live, others, pick(errKey != "", i18n.T(ctx, errKey), "")))
	}
}
func (h *handler) linkList(c *echo.Context) error {
	ctx, err := c.Request().Context(), error(nil)
	loc, now := i18n.From(ctx), h.Now()
	name, subParam, state := c.QueryParam("name"), c.QueryParam("subscription"), c.QueryParam("state")
	expiringOn, alertsOn, subID := c.QueryParam("expiring") == "1", c.QueryParam("alerts") == "1", web.QueryID(c, "subscription")
	state = pick(slices.Contains(linkStates, state), state, "live")
	f := links.Filter{Name: name, SubscriptionID: subID, State: state, ExpiringWithin: pick(expiringOn, dashWithin, 0)}
	all := grab(&err, func() ([]links.Row, error) { return h.Links.List(ctx, scope(ctx), links.Filter{State: "all"}) })
	period := grab(&err, func() (time.Duration, error) { return h.Links.Tombstone(ctx) })
	subList := grab(&err, func() ([]subs.Row, error) { return h.Subs.List(ctx, scope(ctx)) })
	if err != nil {
		return err
	}
	v, active, expiring, liveAlerts := linksView{Empty: len(all) == 0, Alerted: map[int64]bool{}, Now: now, ClearHref: pick(name != "" || subID != 0 || state != "live" || expiringOn || alertsOn, "/links", "")}, 0, 0, 0
	for _, r := range all {
		alert := h.Links.HasAlert(r.Link, now)
		if alert {
			v.Alerted[r.ID] = true
			if r.State != "deleted" {
				liveAlerts++
			}
		}
		if st := r.Status(now); st == "active" {
			active++
			if !r.Expires.IsZero() && r.Expires.Sub(now) <= dashWithin {
				expiring++
			}
		} else if st == "deleted" && state != "deleted" && now.Before(r.TombstoneEnds(period)) {
			v.Tombs++
		}
		if f.Matches(r.Link, now) && (!alertsOn || alert) {
			v.Rows = append(v.Rows, r)
		}
	}
	v.Line = loc.N("links.line.active", int64(active)) + " · " + loc.N("links.line.expiring", int64(expiring)) + pick(liveAlerts > 0, " · "+loc.N("links.line.alerts", int64(liveAlerts)), "")
	q, hidden := web.NewQuery("name", name, "subscription", pick(subParam != "0", subParam, ""), "state", pick(state != "live", state, ""), "expiring", pick(expiringOn, "1", ""), "alerts", pick(alertsOn, "1", "")), map[string]string{}
	if expiringOn {
		hidden["expiring"] = "1"
	}
	if alertsOn {
		hidden["alerts"] = "1"
	}
	v.Chips = []ui.Chip{{Label: loc.T("links.filter.expiring"), Href: q.Toggle("expiring", "1").Href("/links"), On: expiringOn}, {Label: loc.T("links.filter.alerts"), Href: q.Toggle("alerts", "1").Href("/links"), On: alertsOn}}
	v.Filter = &ui.FilterForm{
		Action: "/links", Hidden: hidden, Apply: loc.T("links.filter.apply"),
		Search: &ui.FilterInput{Name: "name", Value: name, Placeholder: loc.T("links.filter.name"), Class: "name"},
		Selects: []ui.FilterSelect{
			{Name: "subscription", Label: loc.T("links.filter.sub"), Value: subParam, Options: append([]ui.FilterOption{{Label: loc.T("links.filter.sub_all")}}, mapSlice(subList, func(s subs.Row) ui.FilterOption { return ui.FilterOption{Value: i64(s.ID), Label: s.Name} })...)},
			{Name: "state", Label: loc.T("links.filter.state"), Value: state, Options: mapSlice(linkStates, func(st string) ui.FilterOption {
				return ui.FilterOption{Value: st, Label: loc.T("links.filter.state." + st)}
			})},
		},
	}
	return web.Render(c, 200, linksPage(h.shell(c, loc.T("links.title"), "/links"), v))
}
func (h *handler) linkPage(c *echo.Context, l links.Link) error {
	ctx, err := c.Request().Context(), error(nil)
	loc, now, deleted := i18n.From(ctx), h.Now(), l.State == "deleted"
	st := l.Status(now)
	v := linkView{L: l, BaseURL: h.Links.URL(""), Now: now, CanChange: !deleted && scope(ctx).Writes(l.OwnerID)}
	if l.SubscriptionID != 0 {
		sub := grab(&err, func() (subs.Subscription, error) { return h.Subs.Get(ctx, l.SubscriptionID, access.All) })
		members := grab(&err, func() ([]subs.Member, error) { return h.Subs.Members(ctx, sub.ID, access.All) })
		v.SubName, v.SubServers = sub.Name, strings.Join(mapSlice(members, func(m subs.Member) string { return m.Name }), ", ")
		v.Format = cmp.Or(l.Format, sub.DefaultFormat+" "+loc.T("links.format.default_mark"))
	}
	period := grab(&err, func() (time.Duration, error) { return h.Links.Tombstone(ctx) })
	ended := deleted && !now.Before(l.TombstoneEnds(period))
	switch {
	case deleted:
		v.BandKind, v.BandText = "iris", loc.T(pick(ended, "links.band.ended", "links.band.deleted"), i18n.Args{"date": loc.Date(l.DeletedAt.Time), "end": loc.Date(l.TombstoneEnds(period))})
	case c.QueryParam("created") == "1", c.QueryParam("regenerated") == "1":
		v.BandKind, v.BandText = "pine", loc.T(pick(c.QueryParam("created") == "1", "links.band.created", "links.band.regenerated"))
	case st == "disabled", st == "expired":
		v.BandKind, v.BandText = "gold", loc.T("links.band."+st, i18n.Args{"date": lastDay(loc, l.Expires.Time, true)})
	}
	if !deleted {
		v.URL = h.Links.URL(grab(&err, func() (string, error) { return h.Links.Token(ctx, l.ID, scope(ctx)) }))
	}
	if !ended {
		sv := grab(&err, func() (links.Served, error) { return h.Links.Serve(ctx, l, "", true) })
		v.Preview, v.HasPreview = buildPreview(sv.Response, sv.Format, false), true
		for _, hd := range sv.Hidden {
			v.Preview.Notes = append(v.Preview.Notes, loc.T("links.preview.hidden", i18n.Args{"name": hd.Server.Name, "state": loc.T("subs.state." + hd.Server.Health)}))
		}
		if l.SubscriptionID == 0 {
			v.Format = sv.Format
		}
	}
	v.Who = grab(&err, func() (whoView, error) { return h.whoView(ctx, l, c.QueryParam("window") == "7d") })
	v.Who.Alert = v.Who.Alert && !deleted
	if v.CanCutOff = h.Links.CanCutOff() && v.CanChange && web.Can(ctx, access.Servers, access.LevelManage); v.CanCutOff {
		v.CutOffOff = !grab(&err, func() (bool, error) { return h.Links.Rotates(ctx) })
		if v.Who.Alert {
			p := grab(&err, func() (links.CutOffPlan, error) { return h.Links.PlanCutOff(ctx, l.ID, scope(ctx)) })
			v.CutOffBand = pick(p.RotationOff, loc.T("cutoff.band.off"), pick(len(p.Rotate) == 0, loc.T("cutoff.band.nothing"), loc.T("cutoff.band.text", i18n.Args{"servers": strings.Join(mapSlice(p.Rotate, func(s links.PlanServer) string { return s.Name }), ", ")})))
		}
	}
	if err == nil && h.Links.CanCutOff() {
		v.CutOff, v.HasCutOff, err = h.Links.LatestCutOff(ctx, l.ID)
	}
	v.Retention = loc.N("links.fetchlog.kept", int64(grab(&err, func() (time.Duration, error) { return h.Settings.GetDuration(ctx, conf.FetchRetention) })/(24*time.Hour)))
	before := web.QueryID(c, "before")
	v.Fetches = grab(&err, func() ([]links.Fetch, error) { return h.Links.Fetches(ctx, l.ID, before, fetchPage+1) })
	if len(v.Fetches) > fetchPage {
		v.Fetches, v.OlderHref = v.Fetches[:fetchPage], linkHref(l.ID)+"?before="+i64(v.Fetches[fetchPage-1].ID)
	}
	v.Activity = grab(&err, func() ([]ui.EventLine, error) {
		return web.RecentActivity(ctx, h.DB.R, links.Subject(l.ID), l.Name, 10, nil)
	})
	return renderOr(c, err, 200, linkPage(h.shell(c, l.Name, "/links"), v))
}
func (h *handler) tokenFragment(qr bool) func(*echo.Context, links.Link) error {
	return func(c *echo.Context, l links.Link) error {
		ctx := c.Request().Context()
		token, err := h.Links.Token(ctx, l.ID, scope(ctx))
		if err != nil {
			return actionErr(err)
		}
		web.NoStore(c)
		show, full := c.QueryParam("hide") != "1", h.Links.URL(token)
		return web.Render(c, 200, pick(qr, ui.QRSlot(qrSlotView(ctx, l.ID, l.Name, full, show)), ui.SecretURL(secretURLView(ctx, l.ID, h.Links.URL(""), full, show))))
	}
}
func (h *handler) linkForm(kind string, post bool) func(*echo.Context, links.Link) error {
	return func(c *echo.Context, l links.Link) error {
		ctx, err := c.Request().Context(), error(nil)
		loc, zone, status := i18n.From(ctx), h.Links.Zone(ctx), 200
		v := linkFormView{L: l, Kind: kind, Name: l.Name, Note: l.Note, Lang: string(l.Lang), Format: l.Format, Expiry: expiryForm{Mode: "never", Zone: zone.String()}}
		if kind == "new" {
			v.SubID, v.Lang = web.QueryID(c, "subscription"), string(h.Links.DefaultLang(ctx))
		} else if kind == "expiry" && !l.Expires.IsZero() {
			v.Expiry.Mode, v.Hint = "on", loc.T("links.expiry.works_until", i18n.Args{"date": lastDay(loc, l.Expires.Time, true), "zone": v.Expiry.Zone})
			if links.DateOnly(l.Expires.Time, zone) {
				v.Expiry.Date = l.Expires.Add(-time.Second).In(zone).Format("2006-01-02")
			} else {
				v.Expiry.Date, v.Expiry.Clock = l.Expires.In(zone).Format("2006-01-02"), l.Expires.In(zone).Format("15:04")
			}
		} else if kind == "edit" {
			cur := grab(&err, func() (subs.Subscription, error) { return h.Subs.Get(ctx, l.SubscriptionID, access.All) })
			v.Formats, v.Default = cur.Formats, cur.DefaultFormat
		}
		if err == nil && post {
			actor, subID := web.ActorOf(c), web.FormID(c, "subscription")
			var expires time.Time
			if kind == "new" || kind == "expiry" {
				v.Expiry = expiryForm{c.FormValue("expiry"), c.FormValue("expiry_date"), c.FormValue("expiry_time"), zone.String()}
				expires, err = links.ParseExpiry(v.Expiry.Mode, v.Expiry.Date, v.Expiry.Clock, zone, h.Now())
			}
			if kind == "new" || kind == "edit" {
				v.Name, v.Note, v.Lang = c.FormValue("name"), c.FormValue("note"), c.FormValue("language")
			}
			if kind == "new" {
				v.SubID = subID
			}
			switch {
			case err != nil:
			case kind == "new":
				l.ID, err = h.Links.Create(ctx, web.Who(ctx), links.New{Name: v.Name, Note: v.Note, SubscriptionID: subID, Expires: expires, Lang: i18n.Lang(v.Lang)}, actor)
			case kind == "subscription":
				if err = h.Links.ChangeSubscription(ctx, l.ID, scope(ctx), subID, actor); errors.Is(err, subs.ErrNotFound) {
					err = db.FieldErrors{"subscription": "links.err.subscription"}
				}
			case kind == "expiry":
				err = h.Links.SetExpiry(ctx, l.ID, scope(ctx), expires, actor)
			case kind == "edit":
				v.Format = c.FormValue("format")
				err = h.Links.Edit(ctx, l.ID, scope(ctx), links.Edit{Name: v.Name, Note: v.Note, Lang: i18n.Lang(v.Lang), Format: v.Format}, actor)
			}
			if err == nil {
				return web.Redirect(c, linkHref(l.ID)+pick(kind == "new", "?created=1", ""))
			}
			if v.Errs, err = formErr(ctx, err); err != nil {
				return actionErr(err)
			}
			status = 422
		}
		if kind == "new" || kind == "subscription" {
			v.Subs = grab(&err, func() ([]subs.Row, error) { return h.otherSubs(ctx, pick(kind == "new", int64(0), l.SubscriptionID)) })
			if kind == "new" && len(v.Subs) == 1 {
				v.SubID = v.Subs[0].ID
			}
		}
		return renderOr(c, err, status, linkFormPage(h.shell(c, pick(kind == "new", loc.T("links.new"), loc.T("links.form."+kind+".title", i18n.Args{"name": l.Name})), "/links"), v))
	}
}
func (h *handler) whoView(ctx context.Context, l links.Link, week bool) (whoView, error) {
	loc, now, err := i18n.From(ctx), h.Now(), error(nil)
	since := now.Add(-pick(week, 7*24*time.Hour, links.AlertWindow))
	counts := grab(&err, func() (links.AlertCounts, error) { return h.Links.AlertCounts(ctx, l.ID, since) })
	lim := grab(&err, func() (links.AlertLimits, error) { return h.Links.AlertLimits(ctx, l) })
	v := whoView{Week: week, Muted: l.AlertsMuted}
	if err != nil {
		return v, err
	}
	for i := range counts.Networks {
		counts.Networks[i].Country = countryText(counts.Networks[i].Country)
	}
	for i := range counts.Apps {
		if ua, ok := strings.CutPrefix(counts.Apps[i].Key, "ua:"); ok {
			counts.Apps[i].Key = appName(loc, "", ua)
		}
	}
	v.Networks, v.Apps = counts.Networks, counts.Apps
	v.Limits = loc.T(pick(lim.Muted, "alerts.limits.muted", pick(lim.Default, "alerts.limits.default", "alerts.limits.own")), i18n.Args{"networks": lim.Networks, "apps": lim.Apps})
	if !h.Links.HasAlert(l, now) {
		return v, nil
	}
	day := counts
	if week {
		day = grab(&err, func() (links.AlertCounts, error) { return h.Links.AlertCounts(ctx, l.ID, now.Add(-links.AlertWindow)) })
	}
	v.Alert, v.AlertAt = true, loc.Ago(l.AlertedAt.Time)+" · "+loc.Clock(l.AlertedAt.Time)[:5]
	v.AlertText = loc.T("alerts.band.text", i18n.Args{"networks": loc.N("alerts.n_networks", int64(len(day.Networks))), "apps": loc.N("alerts.n_apps", int64(len(day.Apps))), "max_networks": lim.Networks, "max_apps": lim.Apps})
	return v, err
}
func (h *handler) alertsHandler(post bool) func(*echo.Context, links.Link) error {
	return func(c *echo.Context, l links.Link) error {
		ctx := c.Request().Context()
		def, err := h.Links.AlertLimits(ctx, links.Link{})
		nets, apps, muted, status := pick(l.AlertNetworks != 0, strconv.Itoa(l.AlertNetworks), ""), pick(l.AlertApps != 0, strconv.Itoa(l.AlertApps), ""), l.AlertsMuted, 200
		var errs map[string]string
		if err == nil && post {
			n, a, m := l.AlertNetworks, l.AlertApps, c.FormValue("action") == "mute"
			if act := c.FormValue("action"); act != "mute" && act != "unmute" {
				nets, apps, muted = c.FormValue("networks"), c.FormValue("apps"), c.FormValue("muted") == "1"
				n, a, m = limitValue(nets), limitValue(apps), muted
			}
			if err = h.Links.SetAlertLimits(ctx, l.ID, scope(ctx), n, a, m, web.ActorOf(c)); err == nil {
				return web.Redirect(c, linkHref(l.ID))
			}
			if errs, err = formErr(ctx, err); err != nil {
				return actionErr(err)
			}
			status = 422
		}
		return renderOr(c, err, status, alertsFormPage(h.shell(c, i18n.T(ctx, "alerts.form.title", i18n.Args{"name": l.Name}), "/links"), l, nets, apps, def, muted, errs))
	}
}
func Dashboard(ctx context.Context, d Deps, w access.Who) (*ui.DashboardArea, error) {
	loc, now, err := i18n.From(ctx).WithNow(d.Now), d.Now(), error(nil)
	list := grab(&err, func() ([]links.Row, error) { return d.Links.List(ctx, w.Scope(access.Subscriptions), links.Filter{}) })
	counts := grab(&err, func() ([]links.WindowCount, error) { return d.Links.WindowCounts(ctx, now) })
	if err != nil {
		return nil, err
	}
	byLink, rows, soon := make(map[int64]links.WindowCount, len(counts)), []dashRow{}, []links.Row{}
	for _, c := range counts {
		byLink[c.LinkID] = c
	}
	for _, r := range list {
		if d.Links.HasAlert(r.Link, now) {
			c := byLink[r.ID]
			rows = append(rows, dashRow{r.ID, r.Name, "look", loc.T("alerts.word"), loc.T("alerts.dash.counts", i18n.Args{"networks": loc.N("alerts.dash.networks", int64(c.Networks)), "apps": loc.N("alerts.dash.apps", int64(c.Apps))})})
		}
		if r.Status(now) == "active" && !r.Expires.IsZero() && r.Expires.Sub(now) <= dashWithin {
			soon = append(soon, r)
		}
	}
	slices.SortStableFunc(soon, func(a, b links.Row) int { return a.Expires.Compare(b.Expires.Time) })
	for _, r := range soon {
		rows = append(rows, dashRow{r.ID, r.Name, "off", loc.T("links.dash.expiring"), expiryShort(loc, r.Link, now)})
	}
	if len(rows) == 0 {
		return nil, nil
	}
	return &ui.DashboardArea{Area: access.Subscriptions, Order: 30, Title: loc.T("links.title"), Body: dashboardLinks(rows)}, nil
}
