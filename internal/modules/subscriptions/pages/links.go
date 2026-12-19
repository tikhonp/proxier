package pages

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/a-h/templ"
	"github.com/labstack/echo/v5"
	"github.com/tikhonp/proxier/internal/modules/subscriptions/alerts"
	"github.com/tikhonp/proxier/internal/modules/subscriptions/conf"
	"github.com/tikhonp/proxier/internal/modules/subscriptions/links"
	"github.com/tikhonp/proxier/internal/modules/subscriptions/output"
	"github.com/tikhonp/proxier/internal/modules/subscriptions/store"
	"github.com/tikhonp/proxier/internal/modules/subscriptions/subs"
	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/i18n"
	"github.com/tikhonp/proxier/internal/platform/ui"
	"github.com/tikhonp/proxier/internal/platform/web"
)

const (
	dashWithin = 7 * 24 * time.Hour
	fetchPage  = 50
)

func lastDay(loc *i18n.Localizer, expires time.Time, year bool) string {
	date := loc.ShortDate
	if year {
		date = loc.Date
	}
	if links.DateOnly(expires, loc.TZ) {
		return date(expires.Add(-time.Second))
	}
	return date(expires) + ", " + expires.In(loc.TZ).Format("15:04")
}

func expiryShort(loc *i18n.Localizer, l links.Link, now time.Time) string {
	if l.Expires.IsZero() {
		return loc.T("links.expiry.never")
	}
	day := lastDay(loc, l.Expires, false)
	if l.Expired(now) {
		return loc.T("links.expiry.expired", i18n.Args{"date": day})
	}
	if left := l.Expires.Sub(now); left < 24*time.Hour {
		return day + " · " + loc.N("links.in_hours", int64(left/time.Hour))
	} else {
		return day + " · " + loc.N("links.in_days", int64(left/(24*time.Hour)))
	}
}

func expiryLong(loc *i18n.Localizer, l links.Link) string {
	if l.Expires.IsZero() {
		return loc.T("links.expiry.none")
	}
	return loc.T("links.expiry.until", i18n.Args{"date": lastDay(loc, l.Expires, true)})
}

func appName(loc *i18n.Localizer, app, ua string) string {
	if app != "" {
		return app
	}
	if ua == "" {
		return loc.T("links.app.other")
	}
	return loc.T("links.app.other_ua", i18n.Args{"ua": ua})
}

func lastFetch(loc *i18n.Localizer, l links.Link) string {
	if l.LastFetchAt.IsZero() {
		return loc.T("links.fetch.never")
	}
	return loc.Ago(l.LastFetchAt) + " · " + appName(loc, l.LastFetchApp, "")
}

type linkRow struct {
	ID                                            int64
	Name, Subscription, Kind, Word, Expires, Last string
	Fetches                                       int
	Alert                                         bool
}
type linksView struct {
	Line, ClearHref, TombsHref string
	Rows                       []linkRow
	Chips                      []ui.Chip
	Filter                     *ui.FilterForm
	Tombs                      int
	Empty                      bool
}

func (h *handler) linkList(c *echo.Context) error {
	ctx := c.Request().Context()
	loc, now := h.loc(ctx), h.Now()
	name, subParam, state := c.QueryParam("name"), c.QueryParam("subscription"), c.QueryParam("state")
	expiringOn, alertsOn, subID := c.QueryParam("expiring") == "1", c.QueryParam("alerts") == "1", web.QueryID(c, "subscription")
	if !slices.Contains(linkStates, state) {
		state = "live"
	}
	f := links.Filter{Name: name, SubscriptionID: subID, State: state}
	if expiringOn {
		f.ExpiringWithin = dashWithin
	}
	all, err := h.Links.List(ctx, scope(ctx), links.Filter{State: "all"})
	if err != nil {
		return err
	}
	period, err := h.Links.Tombstone(ctx)
	if err != nil {
		return err
	}
	v := linksView{Empty: len(all) == 0, TombsHref: "/links?state=deleted"}
	active, expiring, alerted := 0, 0, 0
	for _, r := range all {
		alert := r.State != "deleted" && h.Alerts.HasAlert(r.Link, now)
		if alert {
			alerted++
		}
		st := r.Status(now)
		if st == "active" {
			active++
			if !r.Expires.IsZero() && r.Expires.Sub(now) <= dashWithin {
				expiring++
			}
		} else if st == "deleted" && state != "deleted" && now.Before(r.TombstoneEnds(period)) {
			v.Tombs++
		}
		if f.Matches(r.Link, now) && (!alertsOn || alert) {
			v.Rows = append(v.Rows, linkRow{r.ID, r.Name, r.Subscription, statusKinds[st], loc.T("links.status." + st), expiryShort(loc, r.Link, now), lastFetch(loc, r.Link), r.Fetches24h, alert})
		}
	}
	v.Line = loc.N("links.line.active", int64(active)) + " · " + loc.N("links.line.expiring", int64(expiring))
	if alerted > 0 {
		v.Line += " · " + loc.N("links.line.alerts", int64(alerted))
	}
	subList, err := h.Subs.List(ctx, scope(ctx))
	if err != nil {
		return err
	}
	subOpts := []ui.FilterOption{{Label: loc.T("links.filter.sub_all")}}
	for _, s := range subList {
		subOpts = append(subOpts, ui.FilterOption{Value: i64(s.ID), Label: s.Name})
	}
	stateOpts := make([]ui.FilterOption, len(linkStates))
	for i, st := range linkStates {
		stateOpts[i] = ui.FilterOption{Value: st, Label: loc.T("links.filter.state." + st)}
	}
	q, hidden := web.NewQuery("name", name), map[string]string{}
	if subParam != "" && subParam != "0" {
		q = q.With("subscription", subParam)
	}
	if state != "live" {
		q = q.With("state", state)
	}
	if expiringOn {
		q, hidden["expiring"] = q.With("expiring", "1"), "1"
	}
	if alertsOn {
		q, hidden["alerts"] = q.With("alerts", "1"), "1"
	}
	v.Chips = []ui.Chip{
		{Label: loc.T("links.filter.expiring"), Href: q.Toggle("expiring", "1").Href("/links"), On: expiringOn},
		{Label: loc.T("links.filter.alerts"), Href: q.Toggle("alerts", "1").Href("/links"), On: alertsOn},
	}
	v.Filter = &ui.FilterForm{
		Action: "/links", Hidden: hidden, Apply: loc.T("links.filter.apply"),
		Search:  &ui.FilterInput{Name: "name", Value: name, Placeholder: loc.T("links.filter.name"), Class: "name"},
		Selects: []ui.FilterSelect{{Name: "subscription", Label: loc.T("links.filter.sub"), Value: subParam, Options: subOpts}, {Name: "state", Label: loc.T("links.filter.state"), Value: state, Options: stateOpts}},
	}
	if name != "" || subID != 0 || state != "live" || expiringOn || alertsOn {
		v.ClearHref = "/links"
	}
	return h.render(c, http.StatusOK, loc.T("links.title"), "/links", func(s ui.Shell) templ.Component { return linksPage(s, v) })
}

type expiryForm struct{ Mode, Date, Clock, Zone string }
type newLinkView struct {
	Name, Note, Lang string
	SubID            int64
	Subs             []subs.Row
	Expiry           expiryForm
	Errs             map[string]string
}

func (h *handler) renderNewLink(c *echo.Context, status int, v newLinkView) error {
	ctx := c.Request().Context()
	list, err := h.Subs.List(ctx, scope(ctx).Writable())
	if err != nil {
		return err
	}
	if v.Subs = list; len(list) == 1 {
		v.SubID = list[0].ID
	}
	return h.render(c, status, i18n.T(ctx, "links.new"), "/links", func(s ui.Shell) templ.Component { return newLinkPage(s, v) })
}

func (h *handler) newLinkPage(c *echo.Context) error {
	ctx := c.Request().Context()
	return h.renderNewLink(c, http.StatusOK, newLinkView{SubID: web.QueryID(c, "subscription"), Lang: string(h.Links.DefaultLang(ctx)), Expiry: expiryForm{Mode: "never", Zone: h.zoneName(ctx)}})
}

func (h *handler) createLink(c *echo.Context) error {
	ctx := c.Request().Context()
	v := newLinkView{
		Name: c.FormValue("name"), Note: c.FormValue("note"), Lang: c.FormValue("language"), SubID: web.FormID(c, "subscription"),
		Expiry: expiryForm{c.FormValue("expiry"), c.FormValue("expiry_date"), c.FormValue("expiry_time"), h.zoneName(ctx)},
	}
	expires, err := links.ParseExpiry(v.Expiry.Mode, v.Expiry.Date, v.Expiry.Clock, h.Links.Zone(ctx), h.Now())
	var id int64
	if err == nil {
		id, err = h.Links.Create(ctx, web.Who(ctx), links.New{Name: v.Name, Note: v.Note, SubscriptionID: v.SubID, Expires: expires, Lang: i18n.Lang(v.Lang)}, web.ActorOf(c))
	}
	if errs, ok := fieldErrs(ctx, err); ok {
		v.Errs = errs
		return h.renderNewLink(c, http.StatusUnprocessableEntity, v)
	}
	if err != nil {
		return err
	}
	return web.Redirect(c, linkHref(id)+"?created=1")
}

type fetchRow struct {
	Time, IP, Country, App, Format, Outcome string
	OK                                      bool
}
type linkView struct {
	L                                                                                links.Link
	Kind, Word, Line, Band, BandText, URL, SubName, SubServers, Expiry, Lang, Format string
	LastFetch, Created, Retention, OlderHref, CutOffBand                             string
	SecretURL                                                                        ui.SecretURLView
	QRSlot                                                                           ui.QRSlotView
	Preview                                                                          previewView
	Fetches                                                                          []fetchRow
	Activity                                                                         []ui.EventLine
	Who                                                                              whoView
	CutOff                                                                           cutoffView
	HasPreview, Deleted, CanChange, CanCutOff, CutOffOff, HasCutOff                  bool
}

func (h *handler) secretURLView(ctx context.Context, id int64, full string, revealed bool) ui.SecretURLView {
	return ui.SecretURLView{
		ID: "link-url", Full: full, Masked: h.maskedURL(), Revealed: revealed, RevealHref: linkHref(id) + "/url", HideHref: linkHref(id) + "/url?hide=1",
		RevealAction: "links.reveal", RevealLabel: i18n.T(ctx, "links.url.reveal"), HideLabel: i18n.T(ctx, "links.url.hide"), CopyLabel: i18n.T(ctx, "links.url.copy"),
	}
}
func (h *handler) qrSlotView(ctx context.Context, id int64, name, full string, shown bool) ui.QRSlotView {
	return ui.QRSlotView{
		ID: "link-qr", ShowHref: linkHref(id) + "/qr", HideHref: linkHref(id) + "/qr?hide=1", ShowAction: "links.qr",
		ShowLabel: i18n.T(ctx, "links.qr.show"), HideLabel: i18n.T(ctx, "links.qr.hide"),
		Label: i18n.T(ctx, "links.qr.label", i18n.Args{"name": name}), URL: full, Shown: shown,
	}
}

func (h *handler) linkView(c *echo.Context, l links.Link) (linkView, error) {
	ctx := c.Request().Context()
	loc, st := h.loc(ctx), l.Status(h.Now())
	v := linkView{
		L: l, Kind: statusKinds[st], Word: loc.T("links.status." + st), Deleted: l.State == "deleted",
		Expiry: expiryLong(loc, l), Lang: loc.T("links.lang." + string(l.Lang)), Created: loc.ShortDate(l.CreatedAt), LastFetch: loc.T("links.fetch.never"),
	}
	if !l.LastFetchAt.IsZero() {
		v.LastFetch = loc.Ago(l.LastFetchAt) + " · " + appName(loc, l.LastFetchApp, "") + " · " + l.LastFetchNetwork
	}
	if l.SubscriptionID != 0 {
		sub, err := h.Subs.Get(ctx, l.SubscriptionID, access.All)
		if err != nil {
			return v, err
		}
		members, err := h.Subs.Members(ctx, sub.ID, access.All)
		if err != nil {
			return v, err
		}
		names := make([]string, len(members))
		for i, m := range members {
			names[i] = m.Name
		}
		v.SubName, v.SubServers, v.Format = sub.Name, strings.Join(names, ", "), sub.DefaultFormat+" "+loc.T("links.format.default_mark")
		if l.Format != "" {
			v.Format = l.Format
		}
	}
	v.Line = v.Expiry + " · " + v.Lang + " · " + loc.T("links.created_on", i18n.Args{"date": v.Created}) + web.OwnerNote(ctx, l.OwnerID)
	if v.SubName != "" {
		v.Line = v.SubName + " · " + v.Line
	}
	v.CanChange = !v.Deleted && scope(ctx).Writes(l.OwnerID)
	period, err := h.Links.Tombstone(ctx)
	if err != nil {
		return v, err
	}
	ended, err := h.Links.Ended(ctx, l)
	if err != nil {
		return v, err
	}
	switch {
	case v.Deleted && ended:
		v.Band, v.BandText = "ended", loc.T("links.band.ended", i18n.Args{"date": loc.Date(l.DeletedAt), "end": loc.Date(l.TombstoneEnds(period))})
	case v.Deleted:
		v.Band, v.BandText = "deleted", loc.T("links.band.deleted", i18n.Args{"date": loc.Date(l.DeletedAt), "end": loc.Date(l.TombstoneEnds(period))})
	case c.QueryParam("created") == "1":
		v.Band, v.BandText = "created", loc.T("links.band.created")
	case c.QueryParam("regenerated") == "1":
		v.Band, v.BandText = "regenerated", loc.T("links.band.regenerated")
	case st == "disabled":
		v.Band, v.BandText = "disabled", loc.T("links.band.disabled")
	case st == "expired":
		v.Band, v.BandText = "expired", loc.T("links.band.expired", i18n.Args{"date": lastDay(loc, l.Expires, true)})
	}
	if !v.Deleted {
		token, err := h.Links.Token(ctx, l.ID, scope(ctx))
		if err != nil {
			return v, err
		}
		v.URL = h.Links.URL(token)
		v.SecretURL, v.QRSlot = h.secretURLView(ctx, l.ID, v.URL, false), h.qrSlotView(ctx, l.ID, l.Name, "", false)
	}
	if !ended {
		sv, err := h.Links.Serve(ctx, l, "", true)
		if err != nil {
			return v, err
		}
		v.Preview, v.HasPreview = buildPreview(sv.Response, sv.Format, false), true
		for _, hd := range sv.Response.Hidden {
			v.Preview.Notes = append(v.Preview.Notes, loc.T("links.preview.hidden", i18n.Args{"name": hd.Server.Name, "state": loc.T("subs.state." + hd.Server.Health)}))
		}
		if l.SubscriptionID == 0 {
			v.Format = sv.Format
		}
	}
	if v.Who, err = h.whoView(ctx, l, c.QueryParam("window") == "7d"); err != nil {
		return v, err
	}
	if v.Deleted {
		v.Who.Alert = false
	}
	if v.CanCutOff = h.Links.CanCutOff() && v.CanChange && web.Can(ctx, access.Servers, access.LevelManage); v.CanCutOff {
		on, err := h.Links.Rotates(ctx)
		if err != nil {
			return v, err
		}
		if v.CutOffOff = !on; v.Who.Alert {
			if v.CutOffBand, err = h.cutoffBand(ctx, l); err != nil {
				return v, err
			}
		}
	}
	if h.Links.CanCutOff() {
		if v.CutOff, v.HasCutOff, err = h.cutoffView(ctx, l.ID); err != nil {
			return v, err
		}
	}
	retention, err := h.Settings.GetDuration(ctx, conf.FetchRetention)
	if err != nil {
		return v, err
	}
	v.Retention = loc.N("links.fetchlog.kept", int64(retention/(24*time.Hour)))
	fetches, err := h.Links.Fetches(ctx, l.ID, web.QueryID(c, "before"), fetchPage+1)
	if err != nil {
		return v, err
	}
	if len(fetches) > fetchPage {
		fetches = fetches[:fetchPage]
		v.OlderHref = linkHref(l.ID) + "?before=" + i64(fetches[len(fetches)-1].ID)
	}
	for _, f := range fetches {
		v.Fetches = append(v.Fetches, fetchRow{loc.Time(f.At.Time), f.IP, countryText(f.Country), appName(loc, f.App, f.UserAgent), f.Format, loc.T("links.outcome." + f.Outcome), f.Outcome == output.OK})
	}
	v.Activity, err = web.RecentActivity(i18n.WithLocalizer(ctx, loc), h.DB.R, links.Subject(l.ID), l.Name, 10, nil)
	return v, err
}

func (h *handler) linkPage(c *echo.Context) error {
	l, err := h.loadLink(c)
	if err != nil {
		return err
	}
	v, err := h.linkView(c, l)
	if err != nil {
		return err
	}
	return h.render(c, http.StatusOK, l.Name, "/links", func(s ui.Shell) templ.Component { return linkPage(s, v) })
}

func (h *handler) tokenFragment(qr bool) echo.HandlerFunc {
	return func(c *echo.Context) error {
		l, err := h.loadLink(c)
		if err != nil {
			return err
		}
		ctx := c.Request().Context()
		token, err := h.Links.Token(ctx, l.ID, scope(ctx))
		if err != nil {
			return actionErr(err)
		}
		web.NoStore(c)
		show, full := c.QueryParam("hide") != "1", h.Links.URL(token)
		if qr {
			return web.Render(c, http.StatusOK, ui.QRSlot(h.qrSlotView(ctx, l.ID, l.Name, full, show)))
		}
		return web.Render(c, http.StatusOK, ui.SecretURL(h.secretURLView(ctx, l.ID, full, show)))
	}
}

func (h *handler) act(fn func(context.Context, int64, access.Scope, string) error, redirectTo string) echo.HandlerFunc {
	return func(c *echo.Context) error {
		l, err := h.loadLink(c)
		if err != nil {
			return err
		}
		if err := fn(c.Request().Context(), l.ID, scope(c.Request().Context()), web.ActorOf(c)); err != nil {
			return actionErr(err)
		}
		if strings.HasPrefix(redirectTo, "/") {
			return web.Redirect(c, redirectTo)
		}
		return web.Redirect(c, linkHref(l.ID)+redirectTo)
	}
}

type linkFormView struct {
	L                                             links.Link
	Kind, Hint, Name, Note, Lang, Format, Default string
	Subs                                          []subs.Row
	SubID                                         int64
	Expiry                                        expiryForm
	Formats                                       []string
	Errs                                          map[string]string
}

func (h *handler) linkForm(c *echo.Context, kind string) (linkFormView, error) {
	ctx := c.Request().Context()
	l, err := h.loadLinkToChange(c)
	if err != nil {
		return linkFormView{}, err
	}
	loc := h.loc(ctx)
	v := linkFormView{L: l, Kind: kind, SubID: l.SubscriptionID, Name: l.Name, Note: l.Note, Lang: string(l.Lang), Format: l.Format}
	switch kind {
	case "expiry":
		v.Expiry = expiryForm{Mode: "never", Zone: h.zoneName(ctx)}
		if !l.Expires.IsZero() {
			v.Expiry.Mode = "on"
			zone := h.Links.Zone(ctx)
			if links.DateOnly(l.Expires, zone) {
				v.Expiry.Date = l.Expires.Add(-time.Second).In(zone).Format("2006-01-02")
			} else {
				v.Expiry.Date, v.Expiry.Clock = l.Expires.In(zone).Format("2006-01-02"), l.Expires.In(zone).Format("15:04")
			}
			v.Hint = loc.T("links.expiry.works_until", i18n.Args{"date": lastDay(loc, l.Expires, true), "zone": v.Expiry.Zone})
		}
	case "edit":
		cur, err := h.Subs.Get(ctx, l.SubscriptionID, access.All)
		v.Formats, v.Default = cur.Formats, cur.DefaultFormat
		return v, err
	case "subscription":
		list, err := h.Subs.List(ctx, scope(ctx).Writable())
		for _, s := range list {
			if s.ID != l.SubscriptionID {
				v.Subs = append(v.Subs, s)
			}
		}
		return v, err
	}
	return v, nil
}

func (h *handler) renderLinkForm(c *echo.Context, status int, v linkFormView) error {
	return h.render(c, status, i18n.T(c.Request().Context(), "links.form."+v.Kind+".title", i18n.Args{"name": v.L.Name}), "/links", func(s ui.Shell) templ.Component { return linkFormPage(s, v) })
}

func (h *handler) formPage(kind string) echo.HandlerFunc {
	return func(c *echo.Context) error {
		v, err := h.linkForm(c, kind)
		if err != nil {
			return err
		}
		return h.renderLinkForm(c, http.StatusOK, v)
	}
}

func (h *handler) postLinkForm(kind string) echo.HandlerFunc {
	return func(c *echo.Context) error {
		v, err := h.linkForm(c, kind)
		if err != nil {
			return err
		}
		ctx, actor := c.Request().Context(), web.ActorOf(c)
		switch kind {
		case "subscription":
			if err = h.Links.ChangeSubscription(ctx, v.L.ID, scope(ctx), web.FormID(c, "subscription"), actor); errors.Is(err, subs.ErrNotFound) {
				err = store.FieldErrors{"subscription": "links.err.subscription"}
			}
		case "expiry":
			v.Expiry = expiryForm{c.FormValue("expiry"), c.FormValue("expiry_date"), c.FormValue("expiry_time"), v.Expiry.Zone}
			var expires time.Time
			if expires, err = links.ParseExpiry(v.Expiry.Mode, v.Expiry.Date, v.Expiry.Clock, h.Links.Zone(ctx), h.Now()); err == nil {
				err = h.Links.SetExpiry(ctx, v.L.ID, scope(ctx), expires, actor)
			}
		case "edit":
			v.Name, v.Note, v.Lang, v.Format = c.FormValue("name"), c.FormValue("note"), c.FormValue("language"), c.FormValue("format")
			err = h.Links.Edit(ctx, v.L.ID, scope(ctx), links.Edit{Name: v.Name, Note: v.Note, Lang: i18n.Lang(v.Lang), Format: v.Format}, actor)
		}
		if err != nil {
			if errs, ok := fieldErrs(ctx, err); ok {
				v.Errs = errs
				return h.renderLinkForm(c, http.StatusUnprocessableEntity, v)
			}
			return actionErr(err)
		}
		return web.Redirect(c, linkHref(v.L.ID))
	}
}

type linkSummaryRow struct {
	ID                     int64
	Name, Kind, Word, Note string
}

func (h *handler) subLinks(ctx context.Context, subID int64) ([]linkSummaryRow, error) {
	list, err := h.Links.OfSubscription(ctx, subID, scope(ctx))
	loc, now := h.loc(ctx), h.Now()
	out := make([]linkSummaryRow, len(list))
	for i, l := range list {
		st := l.Status(now)
		out[i] = linkSummaryRow{l.ID, l.Name, statusKinds[st], loc.T("links.status." + st), lastFetch(loc, l)}
	}
	return out, err
}

func disableAction(ctx context.Context, id int64, name, actionID, label string) ui.Action {
	return ui.Action{
		ID: actionID, Label: label, Method: "POST", Href: linkHref(id) + "/disable",
		Confirm: &ui.Confirm{Strength: 2, Title: i18n.T(ctx, "links.disable.title", i18n.Args{"name": name}), Body: i18n.T(ctx, "links.disable.body")},
	}
}
func regenerateAction(ctx context.Context, id int64, name, actionID, label string, small bool) ui.Action {
	args := i18n.Args{"name": name}
	return ui.Action{
		ID: actionID, Label: label, Method: "POST", Href: linkHref(id) + "/regenerate", Small: small,
		Confirm: &ui.Confirm{Strength: 2, Title: i18n.T(ctx, "links.regenerate.title", args), Body: i18n.T(ctx, "links.regenerate.body", args)},
	}
}

func countryText(code string) string {
	if code == "" {
		return "—"
	}
	if len(code) == 2 && code[0] >= 'A' && code[0] <= 'Z' && code[1] >= 'A' && code[1] <= 'Z' {
		const base = 0x1F1E6 - 'A'
		return string([]rune{base + rune(code[0]), base + rune(code[1])}) + " " + code
	}
	return code
}

type countRow struct {
	Key, Country string
	Fetches      int
}
type whoView struct {
	Week, Alert, Muted         bool
	Networks, Apps             []countRow
	AlertAt, AlertText, Limits string
}

func (h *handler) whoView(ctx context.Context, l links.Link, week bool) (whoView, error) {
	loc, now := h.loc(ctx), h.Now()
	v, since := whoView{Week: week, Muted: l.AlertsMuted}, now.Add(-alerts.Window)
	if week {
		since = now.Add(-7 * 24 * time.Hour)
	}
	counts, err := h.Alerts.Counts(ctx, l.ID, since)
	if err != nil {
		return v, err
	}
	for _, c := range counts.Networks {
		v.Networks = append(v.Networks, countRow{c.Key, countryText(c.Country), c.Fetches})
	}
	for _, c := range counts.Apps {
		key := c.Key
		if ua, ok := strings.CutPrefix(key, "ua:"); ok {
			key = appName(loc, "", ua)
		}
		v.Apps = append(v.Apps, countRow{Key: key, Fetches: c.Fetches})
	}
	lim, err := h.Alerts.Limits(ctx, l)
	if err != nil {
		return v, err
	}
	args := i18n.Args{"networks": lim.Networks, "apps": lim.Apps}
	if lim.Muted {
		v.Limits = loc.T("alerts.limits.muted")
	} else if lim.Default {
		v.Limits = loc.T("alerts.limits.default", args)
	} else {
		v.Limits = loc.T("alerts.limits.own", args)
	}
	if !h.Alerts.HasAlert(l, now) {
		return v, nil
	}
	day := counts
	if week {
		if day, err = h.Alerts.Counts(ctx, l.ID, now.Add(-alerts.Window)); err != nil {
			return v, err
		}
	}
	v.Alert, v.AlertAt = true, loc.Ago(l.AlertedAt)+" · "+loc.Clock(l.AlertedAt)[:5]
	v.AlertText = loc.T("alerts.band.text", i18n.Args{
		"networks": loc.N("alerts.n_networks", int64(len(day.Networks))), "apps": loc.N("alerts.n_apps", int64(len(day.Apps))),
		"max_networks": lim.Networks, "max_apps": lim.Apps,
	})
	return v, nil
}

type alertsFormView struct {
	L                    links.Link
	Networks, Apps       string
	DefNetworks, DefApps int
	Muted                bool
	Errs                 map[string]string
}

func (h *handler) alertsForm(c *echo.Context) (alertsFormView, error) {
	l, err := h.loadLinkToChange(c)
	if err != nil {
		return alertsFormView{}, err
	}
	v := alertsFormView{L: l, Muted: l.AlertsMuted}
	if l.AlertNetworks != 0 {
		v.Networks = strconv.Itoa(l.AlertNetworks)
	}
	if l.AlertApps != 0 {
		v.Apps = strconv.Itoa(l.AlertApps)
	}
	def, err := h.Alerts.Limits(c.Request().Context(), links.Link{})
	v.DefNetworks, v.DefApps = def.Networks, def.Apps
	return v, err
}

func (h *handler) renderAlerts(c *echo.Context, status int, v alertsFormView) error {
	return h.render(c, status, i18n.T(c.Request().Context(), "alerts.form.title", i18n.Args{"name": v.L.Name}), "/links", func(s ui.Shell) templ.Component { return alertsFormPage(s, v) })
}

func (h *handler) alertsPage(c *echo.Context) error {
	v, err := h.alertsForm(c)
	if err != nil {
		return err
	}
	return h.renderAlerts(c, http.StatusOK, v)
}

func limitValue(s string) int {
	if s = strings.TrimSpace(s); s == "" {
		return 0
	}
	if n, err := strconv.Atoi(s); err == nil && n >= 1 {
		return n
	}
	return -1
}

func (h *handler) saveAlerts(c *echo.Context) error {
	v, err := h.alertsForm(c)
	if err != nil {
		return err
	}
	ctx := c.Request().Context()
	networks, apps, muted := v.L.AlertNetworks, v.L.AlertApps, false
	switch c.FormValue("action") {
	case "mute":
		muted = true
	case "unmute":
	default:
		v.Networks, v.Apps, v.Muted = c.FormValue("networks"), c.FormValue("apps"), c.FormValue("muted") == "1"
		networks, apps, muted = limitValue(v.Networks), limitValue(v.Apps), v.Muted
	}
	if err = h.Alerts.SetLimits(ctx, v.L.ID, scope(ctx), networks, apps, muted, web.ActorOf(c)); err != nil {
		if errs, ok := fieldErrs(ctx, err); ok {
			v.Errs = errs
			return h.renderAlerts(c, http.StatusUnprocessableEntity, v)
		}
		return actionErr(err)
	}
	return web.Redirect(c, linkHref(v.L.ID))
}

type cutoffPlanView struct {
	L            links.Link
	Rotate, Skip []chip
	Others       string
	Off          bool
}
type cutoffItemView struct {
	Position                                     int
	Name, Kind, Word, Detail, JobHref, RetryHref string
}
type cutoffView struct {
	LinkID  int64
	Started string
	Items   []cutoffItemView
	Poll    bool
}

func (h *handler) cutoffPlan(c *echo.Context) error {
	l, err := h.loadLink(c)
	if err != nil {
		return err
	}
	ctx := c.Request().Context()
	p, err := h.Links.PlanCutOff(ctx, l.ID, scope(ctx))
	if err != nil {
		return cutoffErr(err)
	}
	loc, v := h.loc(ctx), cutoffPlanView{L: l, Off: p.RotationOff}
	for _, s := range p.Rotate {
		v.Rotate = append(v.Rotate, chip{healthKinds[s.Health], loc.T("subs.health." + s.Health), s.Name})
	}
	for _, s := range p.Skip {
		kind := "off"
		if s.Health != "" {
			kind = healthKinds[s.Health]
		}
		v.Skip = append(v.Skip, chip{kind, loc.T(cutoffReasons[s.Reason]), s.Name})
	}
	if len(p.Rotate) > 0 {
		if p.OtherLinks == 0 {
			v.Others = loc.T("cutoff.others.none")
		} else {
			v.Others = loc.T("cutoff.others", i18n.Args{"links": loc.N("cutoff.others.links", int64(p.OtherLinks)), "subs": loc.N("cutoff.others.subs", int64(p.OtherSubs))})
		}
	}
	return h.render(c, http.StatusOK, loc.T("cutoff.title", i18n.Args{"name": l.Name}), "/links", func(s ui.Shell) templ.Component { return cutoffPlanPage(s, v) })
}

func (h *handler) cutoffAct(retry bool) echo.HandlerFunc {
	return func(c *echo.Context) error {
		l, err := h.loadLink(c)
		if err != nil {
			return err
		}
		ctx := c.Request().Context()
		if retry {
			var pos int
			if pos, err = web.ParamInt(c, "position"); err != nil {
				return err
			}
			err = h.Links.RetryCutOff(ctx, l.ID, scope(ctx), pos, web.ActorOf(c))
		} else {
			_, err = h.Links.CutOff(ctx, l.ID, scope(ctx), web.ActorOf(c))
		}
		if err != nil {
			return cutoffErr(err)
		}
		return web.Redirect(c, linkHref(l.ID))
	}
}

func (h *handler) cutoffStatus(c *echo.Context) error {
	l, err := h.loadLink(c)
	if err != nil {
		return err
	}
	v, ok, err := h.cutoffView(c.Request().Context(), l.ID)
	if err != nil {
		return err
	}
	if !ok {
		return echo.ErrNotFound
	}
	web.NoStore(c)
	return web.Render(c, http.StatusOK, cutoffArea(v))
}

func (h *handler) cutoffView(ctx context.Context, linkID int64) (cutoffView, bool, error) {
	co, ok, err := h.Links.LatestCutOff(ctx, linkID)
	if err != nil || !ok {
		return cutoffView{}, ok, err
	}
	loc := h.loc(ctx)
	v := cutoffView{LinkID: linkID, Poll: co.Busy(), Started: loc.T("cutoff.area.started", i18n.Args{
		"time": loc.Time(co.CreatedAt), "ago": loc.Ago(co.CreatedAt), "actor": web.ActorName(ctx, co.CreatedBy),
	})}
	for _, it := range co.Items {
		iv := cutoffItemView{Position: it.Position, Name: it.ServerName, Kind: cutoffStates[it.State], Word: loc.T("cutoff.state." + it.State)}
		if it.JobID != 0 {
			iv.JobHref = "/jobs/" + i64(it.JobID)
		}
		if it.State == "failed" {
			iv.Detail, iv.RetryHref = loc.T("cutoff.failed", i18n.Args{"error": it.Error}), linkHref(linkID)+"/cutoff/"+strconv.Itoa(it.Position)+"/retry"
		} else if it.State == "skipped" {
			iv.Detail = loc.T("cutoff.skipped", i18n.Args{"reason": loc.T(cutoffReasons[it.Error])})
		}
		v.Items = append(v.Items, iv)
	}
	return v, true, nil
}

func (h *handler) cutoffBand(ctx context.Context, l links.Link) (string, error) {
	p, err := h.Links.PlanCutOff(ctx, l.ID, scope(ctx))
	if err != nil {
		return "", err
	}
	loc := h.loc(ctx)
	if p.RotationOff {
		return loc.T("cutoff.band.off"), nil
	}
	if len(p.Rotate) == 0 {
		return loc.T("cutoff.band.nothing"), nil
	}
	names := make([]string, len(p.Rotate))
	for i, s := range p.Rotate {
		names[i] = s.Name
	}
	return loc.T("cutoff.band.text", i18n.Args{"servers": strings.Join(names, ", ")}), nil
}

func cutoffWhat(ctx context.Context, off bool) string {
	if off {
		return i18n.T(ctx, "cutoff.action.what.off")
	}
	return i18n.T(ctx, "cutoff.action.what")
}

func Dashboard(ctx context.Context, d Deps, w access.Who) (*ui.DashboardArea, error) {
	loc, now := i18n.From(ctx).WithNow(d.Now), d.Now()
	list, err := d.Links.List(ctx, w.Scope(access.Subscriptions), links.Filter{})
	if err != nil {
		return nil, err
	}
	counts, err := store.WindowCounts(ctx, d.DB.R, db.At(now.Add(-alerts.Window)), db.At(now), 0)
	if err != nil {
		return nil, err
	}
	byLink := make(map[int64]store.WindowCount, len(counts))
	for _, c := range counts {
		byLink[c.LinkID] = c
	}
	var alerted, expiring []linkSummaryRow
	var soon []links.Row
	for _, r := range list {
		if d.Alerts.HasAlert(r.Link, now) {
			c := byLink[r.ID]
			alerted = append(alerted, linkSummaryRow{r.ID, r.Name, "look", loc.T("alerts.word"), loc.T("alerts.dash.counts", i18n.Args{"networks": loc.N("alerts.dash.networks", int64(c.Networks)), "apps": loc.N("alerts.dash.apps", int64(c.Apps))})})
		}
		if r.Status(now) == "active" && !r.Expires.IsZero() && r.Expires.Sub(now) <= dashWithin {
			soon = append(soon, r)
		}
	}
	slices.SortStableFunc(soon, func(a, b links.Row) int { return a.Expires.Compare(b.Expires) })
	for _, r := range soon {
		expiring = append(expiring, linkSummaryRow{r.ID, r.Name, "off", loc.T("links.dash.expiring"), expiryShort(loc, r.Link, now)})
	}
	if len(alerted)+len(expiring) == 0 {
		return nil, nil
	}
	return &ui.DashboardArea{Area: access.Subscriptions, Order: 30, Title: loc.T("links.title"), Body: dashboardLinks(append(alerted, expiring...))}, nil
}
