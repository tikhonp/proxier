// Package pages holds the platform's own admin pages: sign-in, dashboard,
// settings, search. Other modules add theirs through module.RouteDeclarer.
package pages

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/labstack/echo/v5"
	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/auth"
	"github.com/tikhonp/proxier/internal/platform/backup"
	"github.com/tikhonp/proxier/internal/platform/bot"
	"github.com/tikhonp/proxier/internal/platform/config"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/i18n"
	"github.com/tikhonp/proxier/internal/platform/jobs"
	"github.com/tikhonp/proxier/internal/platform/notify"
	"github.com/tikhonp/proxier/internal/platform/notify/telegram"
	"github.com/tikhonp/proxier/internal/platform/settings"
	"github.com/tikhonp/proxier/internal/platform/sshx"
	"github.com/tikhonp/proxier/internal/platform/tailnet"
	"github.com/tikhonp/proxier/internal/platform/ui"
	"github.com/tikhonp/proxier/internal/platform/web"
)

// Module ports implemented by modules that extend platform pages.
type (
	Searcher interface {
		Search(ctx context.Context, w access.Who, q string, limit int) ([]ui.SearchHit, error)
	}
	Integrator interface {
		Integrations(ctx context.Context) []ui.IntegrationRow
	}
	SubjectOwner interface {
		OwnedSubjects(ctx context.Context, member int64) ([]events.Subject, error)
	}
	Dashboarder interface {
		Dashboard(ctx context.Context, w access.Who) ([]ui.DashboardArea, error)
	}
	Namer interface {
		SubjectTypes() []string
		NameSubjects(ctx context.Context, typ string, ids []string) (map[string]ui.SubjectRef, error)
	}
)

// Deps is what the handlers need. Nav, SettingsPages and Searchers are collected from every module.
type Deps struct {
	Log           *slog.Logger
	Cfg           *config.Config
	Auth          *auth.Service
	Settings      *settings.Store
	I18n          *i18n.Catalog
	Nav           []ui.NavItem
	SettingsPages []ui.SettingsPage
	Searchers     []Searcher
	Integrators   []Integrator
	Dashboards    []Dashboarder
	Jobs          *jobs.System
	Query         sqlx.QueryerContext
	Events        *events.Catalog
	Notify        *notify.Service
	Telegram      *telegram.Channel
	Bot           *bot.Service
	SSH           *sshx.SSH
	Tailnet       *tailnet.Node
	Backup        *backup.Service
	Namers        []Namer
	Owners        []SubjectOwner
	Closing       <-chan struct{}
}

type handler struct {
	Deps
	secure bool
	namers map[string]Namer
}

// Register adds the platform's routes to r and returns the layout Shell builder.
func Register(r web.Routes, d Deps) func(c *echo.Context, title, path string) ui.Shell {
	h := &handler{Deps: d, secure: d.Cfg.BaseURL != nil && d.Cfg.BaseURL.Scheme == "https", namers: map[string]Namer{}}
	for _, n := range d.Namers {
		for _, t := range n.SubjectTypes() {
			h.namers[t] = n
		}
	}
	type rt struct {
		m, p string
		h    echo.HandlerFunc
	}
	mount := func(g *echo.Group, pre string, rs ...rt) {
		for _, x := range rs {
			g.Add(x.m, pre+x.p, x.h)
		}
	}
	// Open routes (HEAD /login prevents a redirect loop on HEAD for unknown paths).
	mount(r.Open, "",
		rt{"GET", "/login", h.loginPage}, rt{"HEAD", "/login", h.loginPage}, rt{"POST", "/login", h.login}, rt{"POST", "/login/code", h.loginCode},
		rt{"POST", "/login/passkey/options", h.loginPasskeyOptions}, rt{"POST", "/login/passkey", h.loginPasskey},
		rt{"GET", "/setup/:token", h.setupPage}, rt{"POST", "/setup/:token", h.setupPost},
	)
	// Signed-in member routes (everyMember).
	mount(r.Member, "",
		rt{"POST", "/logout", h.logout}, rt{"GET", "/", h.dashboard}, rt{"GET", "/search", h.search}, rt{"POST", "/notifications/:id/retry", withID(h.notificationRetry)},
	)
	mount(r.Member, "/settings",
		rt{"GET", "", func(c *echo.Context) error { return web.Redirect(c, "/settings/general") }},
		rt{"GET", "/general", h.generalPage}, rt{"POST", "/general/language", h.setLanguage}, rt{"GET", "/security", h.securityPage},
		rt{"POST", "/security/password", h.changePassword}, rt{"POST", "/security/totp/setup", h.totpSetup}, rt{"POST", "/security/totp/enable", h.totpEnable},
		rt{"POST", "/security/totp/disable", h.totpDisable}, rt{"POST", "/security/passkeys/options", h.passkeyOptions}, rt{"POST", "/security/passkeys", h.passkeyAdd},
		rt{"POST", "/security/passkeys/:id/remove", withID(h.passkeyRemove)}, rt{"POST", "/security/sessions/:id/sign-out", withID(h.signOutSession)},
		rt{"POST", "/security/sessions/sign-out-everywhere", h.signOutEverywhere}, rt{"GET", "/notifications", h.notificationsPage},
		rt{"POST", "/notifications/:type", h.notificationsSet}, rt{"POST", "/notifications/telegram/detect", h.notificationsDetect},
		rt{"POST", "/notifications/telegram/chat", h.notificationsChat}, rt{"POST", "/notifications/telegram/test", h.notificationsTest},
	)
	mount(r.Area(access.Activity).View, "",
		rt{"GET", "/jobs", h.jobsPage}, rt{"GET", "/jobs/cell", h.jobsCell}, rt{"GET", "/activity", h.activityPage},
		rt{"GET", "/jobs/:id", web.WithID("id", h.loadJob, h.jobPage)}, rt{"GET", "/jobs/:id/stream", web.WithID("id", h.loadJob, h.jobStream)},
		rt{"GET", "/jobs/:id/log.txt", web.WithID("id", h.loadJob, h.jobLogText)},
		rt{"POST", "/jobs/:id/cancel", web.PostAct("id", h.loadMutableJob, h.cancelJob, func(j jobs.Job) string { return jobHref(j.ID) })},
		rt{"POST", "/jobs/:id/retry", web.WithID("id", h.loadMutableJob, h.jobRetry)},
	)
	cfg := r.Area(access.Settings).Manage
	cfg.POST("/jobs/demo", h.runDemo)
	mount(cfg, "/settings",
		rt{"POST", "/general", h.generalSave}, rt{"POST", "/security/lockout", h.saveLockout}, rt{"GET", "/members", h.membersPage},
		rt{"GET", "/members/new", h.memberNewPage}, rt{"POST", "/members", h.memberAdd}, rt{"GET", "/members/:id", withID(h.memberPage)},
		rt{"POST", "/members/:id/access", withID(h.memberAccess)}, rt{"POST", "/members/:id/setup-link", withID(h.memberSetupLink)},
		rt{"POST", "/members/:id/remove", withID(h.memberRemove)}, rt{"GET", "/integrations", h.integrationsPage}, rt{"GET", "/integrations/tailnet", h.tailnetPage},
		rt{"POST", "/integrations/tailnet/reauth", h.tailnetReauth}, rt{"GET", "/integrations/telegram", h.telegramPage},
		rt{"POST", "/integrations/telegram/token", h.telegramToken}, rt{"GET", "/ssh", h.sshPage}, rt{"POST", "/ssh/regenerate", h.sshRegenerate},
		rt{"POST", "/ssh/personal-keys", h.sshPersonalKeys}, rt{"POST", "/ssh/hosts/:id/accept", withID(h.sshAccept)}, rt{"POST", "/ssh/hosts/:id/forget", withID(h.sshForget)},
		rt{"GET", "/backups", h.backupsPage}, rt{"POST", "/backups", h.backupsSave}, rt{"POST", "/backups/run", h.backupsRun}, rt{"GET", "/backups/latest", h.backupsLatest},
	)
	return h.shell
}

type errMap struct {
	err error
	key string
}

func errKey(err error, table ...errMap) string {
	for _, m := range table {
		if errors.Is(err, m.err) {
			return m.key
		}
	}
	return ""
}
func fieldErrs(err error) (settings.FieldErrors, bool) {
	var fe settings.FieldErrors
	ok := errors.As(err, &fe)
	return fe, ok
}
func withID(fn func(*echo.Context, int64) error) echo.HandlerFunc {
	return func(c *echo.Context) error {
		id, err := web.ParamID(c, "id")
		if err != nil {
			return err
		}
		return fn(c, id)
	}
}
func redirectErr(c *echo.Context, to string, err error, notFound ...error) error {
	if err != nil {
		return web.NotFound(err, notFound...)
	}
	return web.Redirect(c, to)
}
func ignore(err, target error) error { return pick(errors.Is(err, target), nil, err) }
func i64(id int64) string            { return strconv.FormatInt(id, 10) }
func or(s, fb string) string         { return pick(s != "", s, fb) }
func tr(ctx context.Context, k, fb string) string {
	return pick(i18n.From(ctx).Has(k), i18n.T(ctx, k), fb)
}
func pick[T any](cond bool, a, b T) T {
	if cond {
		return a
	}
	return b
}
func parseSubject(s string) events.Subject {
	t, id, ok := strings.Cut(s, ":")
	return pick(ok, events.Subject{Type: t, ID: id}, events.Subject{})
}
func cfm(strength int, title, body, name string, cons ...string) *ui.Confirm {
	return &ui.Confirm{Strength: strength, Title: title, Body: body, Name: name, Consequences: cons}
}
func pwField(id, name, label, ac string) ui.FieldView {
	return ui.FieldView{ID: id, Name: name, Type: "password", Label: label, Autocomplete: ac, Required: true}
}
func queryHidden(fq web.Query, skip ...string) map[string]string {
	out := map[string]string{}
	for k, vs := range fq {
		if len(vs) > 0 && !slices.Contains(skip, k) {
			out[k] = vs[0]
		}
	}
	return out
}

var groupOrder = []string{"overview", "servers", "subscriptions", "routing", "routerscripts", "system"}

func (h *handler) setShell(c *echo.Context, title string) ui.Shell {
	return h.shell(c, title, "/settings")
}

func (h *handler) shell(c *echo.Context, title, path string) ui.Shell {
	ctx, q := c.Request().Context(), web.FromContext(c.Request().Context())
	nav := h.navGroups(q.Grant)
	s := ui.Shell{Title: title, Path: path, Lang: q.Loc.Lang, Grant: q.Grant, Nav: nav, Keys: keymap(nav), PageKeys: "ui.hints.default"}
	if q.Grant.Sees(access.Activity) {
		s.JobsCell = h.jobsCellView(c)
	}
	if q.Session != nil {
		s.CSRF = q.Session.CSRF
	}
	if q.Member != nil {
		s.Member = q.Member.Username
		if bad, err := h.Notify.LatestFailed(ctx, q.Member.ID); err != nil {
			h.Log.Error("pages: notification health", "error", err)
		} else if bad {
			s.Warning = &ui.HeaderWarning{Text: i18n.T(ctx, "ui.warn.telegram_failing"), Href: "/#failed-notifications"}
		}
	}
	return s
}

func (h *handler) navGroups(g access.Grant) []ui.NavGroup {
	by := map[string][]ui.NavItem{}
	for _, it := range h.Nav {
		if g.Reaches(it.Area, it.Level) {
			by[it.Group] = append(by[it.Group], it)
		}
	}
	var out []ui.NavGroup
	for _, name := range append(slices.Clone(groupOrder), slices.Sorted(maps.Keys(by))...) {
		if items := by[name]; len(items) > 0 {
			sort.SliceStable(items, func(i, j int) bool { return items[i].Order < items[j].Order })
			out = append(out, ui.NavGroup{Label: "nav.group." + name, Items: items})
			delete(by, name)
		}
	}
	return out
}

func keymap(nav []ui.NavGroup) ui.Keymap {
	goTo := ui.KeyGroup{Where: "keys.goto"}
	for _, ng := range nav {
		for _, it := range ng.Items {
			if it.GoKey != "" {
				goTo.Keys = append(goTo.Keys, ui.Key{Keys: "g " + it.GoKey, What: it.Label})
			}
		}
	}
	return ui.Keymap{
		{Where: "keys.anywhere", Keys: []ui.Key{{Keys: "/", What: "keys.search"}, {Keys: ":", What: "keys.actions"}, {Keys: "?", What: "keys.keys"}, {Keys: "esc", What: "keys.esc"}, {Keys: "g g  G", What: "keys.top_bottom"}, {Keys: "⌃D ⌃U", What: "keys.half"}, {Keys: "i", What: "keys.field"}}},
		goTo,
		{Where: "keys.lists", Keys: []ui.Key{{Keys: "j k", What: "keys.move"}, {Keys: "⌃N ⌃P", What: "keys.move_ctrl"}, {Keys: "↵", What: "keys.open"}, {Keys: "e", What: "keys.edit"}, {Keys: "x", What: "keys.delete"}}},
		{Where: "keys.settings", Keys: []ui.Key{{Keys: "[ ]", What: "keys.sections"}, {Keys: "⌘↵", What: "keys.save"}}},
		{Where: "keys.log", Keys: []ui.Key{{Keys: "f", What: "keys.follow"}, {Keys: "G", What: "keys.log_end"}}},
	}
}

type dashboardView struct {
	NotConfigured, NoChat bool
	Failed                []notify.Notification
	Areas                 []ui.DashboardArea
}

func (v dashboardView) quiet() bool {
	return !v.NotConfigured && !v.NoChat && len(v.Failed) == 0 && len(v.Areas) == 0
}

func (h *handler) dashboard(c *echo.Context) error {
	ctx, q := c.Request().Context(), web.FromContext(c.Request().Context())
	var v dashboardView
	if ok, err := h.Notify.Configured(ctx); err != nil {
		h.Log.Error("pages: notifications configured", "error", err)
	} else {
		v.NotConfigured, v.NoChat = !ok && q.Grant.Can(access.Settings, access.LevelManage), ok && q.Member.TelegramChatID == ""
	}
	if failed, err := h.Notify.Failed(ctx, q.Member.ID, time.Now().Add(-failedWindow), 20); err != nil {
		h.Log.Error("pages: failed notifications", "error", err)
	} else {
		if blocked := c.QueryParam("retry_blocked"); blocked != "" {
			for i, n := range failed {
				if i64(n.ID) == blocked {
					failed[i].LastError = strings.TrimSpace(i18n.T(ctx, "dash.retry_blocked") + " " + n.LastError)
				}
			}
		}
		v.Failed = failed
	}
	for _, d := range h.Dashboards {
		if areas, err := d.Dashboard(ctx, web.Who(ctx)); err != nil {
			h.Log.Error("pages: dashboard area", "error", err)
		} else {
			for _, a := range areas {
				if a.Area.Valid() && q.Grant.Reaches(a.Area, a.Level) {
					v.Areas = append(v.Areas, a)
				}
			}
		}
	}
	sort.SliceStable(v.Areas, func(i, j int) bool { return v.Areas[i].Order < v.Areas[j].Order })
	return web.Render(c, http.StatusOK, dashboardPage(h.shell(c, i18n.T(ctx, "nav.dashboard"), "/"), v))
}

func (h *handler) search(c *echo.Context) error {
	const limit = 20
	ctx, qCtx := c.Request().Context(), web.FromContext(c.Request().Context())
	loc, g, q := qCtx.Loc, qCtx.Grant, strings.ToLower(strings.TrimSpace(c.QueryParam("q")))
	match := func(s string) bool { return q == "" || strings.Contains(strings.ToLower(s), q) }
	var hits []ui.SearchHit
	for _, ng := range h.navGroups(g) {
		for _, it := range ng.Items {
			if l := loc.T(it.Label); match(l) {
				hits = append(hits, ui.SearchHit{Label: l, Meta: loc.T(ng.Label), Href: it.Href})
			}
		}
	}
	for _, p := range h.SettingsPages {
		if l := loc.T(p.Title); g.Sees(p.Area) && (match(l) || match(loc.T("nav.settings"))) {
			hits = append(hits, ui.SearchHit{Label: l, Meta: loc.T("nav.settings"), Href: "/settings/" + p.Slug})
		}
	}
	for _, s := range h.Searchers {
		if q == "" {
			break
		}
		if found, err := s.Search(ctx, web.Who(ctx), q, limit); err != nil {
			h.Log.Warn("search", "error", err)
		} else {
			for _, hit := range found {
				if hit.Area.Valid() && g.Sees(hit.Area) {
					hits = append(hits, hit)
				}
			}
		}
	}
	return web.Render(c, http.StatusOK, searchHits(hits[:min(len(hits), limit)]))
}

func (h *handler) own(ctx context.Context) (*events.Own, error) {
	w := web.Who(ctx)
	if _, ok := w.Scope(access.Activity).Member(); !ok {
		return nil, nil
	}
	o := &events.Own{Actors: events.MemberActors(w.Member), Subjects: []events.Subject{auth.MemberSubject(w.Member)}}
	if w.Member == 1 {
		o.Subjects = append(o.Subjects, events.Subject{Type: "admin", ID: "1"})
	}
	for _, m := range h.Owners {
		subs, err := m.OwnedSubjects(ctx, w.Member)
		if err != nil {
			return nil, err
		}
		o.Subjects = append(o.Subjects, subs...)
	}
	return o, nil
}

func resolveFor[T any](h *handler, ctx context.Context, list []T, fn func(T) events.Subject) map[events.Subject]ui.SubjectRef {
	subs := make([]events.Subject, len(list))
	for i, it := range list {
		subs[i] = fn(it)
	}
	return h.resolveSubjects(ctx, subs)
}

func (h *handler) resolveSubjects(ctx context.Context, subs []events.Subject) map[events.Subject]ui.SubjectRef {
	ids, seen := map[string][]string{}, map[events.Subject]bool{}
	for _, sub := range subs {
		if sub.Type != "" && !seen[sub] {
			seen[sub], ids[sub.Type] = true, append(ids[sub.Type], sub.ID)
		}
	}
	out := map[events.Subject]ui.SubjectRef{}
	for _, t := range slices.Sorted(maps.Keys(ids)) {
		fn := platformSubjects
		if n, ok := h.namers[t]; ok {
			fn = n.NameSubjects
		}
		named, err := fn(ctx, t, ids[t])
		if err != nil {
			h.Log.Error("pages: naming subjects", "type", t, "error", err)
		}
		for _, id := range ids[t] {
			sub := events.Subject{Type: t, ID: id}
			ref, ok := named[id]
			out[sub] = pick(ok, ref, ui.SubjectRef{Label: sub.String()})
		}
	}
	return out
}

func platformSubjects(ctx context.Context, typ string, ids []string) (map[string]ui.SubjectRef, error) {
	out := make(map[string]ui.SubjectRef, len(ids))
	for _, id := range ids {
		switch typ {
		case "member", "admin":
			mid := auth.SubjectMember(events.Subject{Type: typ, ID: id})
			name, ok := web.MemberName(ctx, mid)
			out[id] = ui.SubjectRef{Label: pick(ok, name, typ+":"+id), Href: pick(web.Can(ctx, access.Settings, access.LevelManage), memberHref(mid), "")}
		case "job":
			out[id] = ui.SubjectRef{Label: "#" + id, Href: "/jobs/" + id}
		case "settings":
			out[id] = ui.SubjectRef{Label: tr(ctx, "settings."+id, id), Href: "/settings/" + id}
		case "schedule":
			out[id] = ui.SubjectRef{Label: id, Href: "/jobs?type=" + id}
		default:
			return nil, fmt.Errorf("no namer for subject type %q", typ)
		}
	}
	return out, nil
}
