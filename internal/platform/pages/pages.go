// Package pages holds the platform's own admin pages: sign-in, dashboard,
// settings, search. Other modules add theirs through module.RouteDeclarer.
package pages

import (
	"context"
	"log/slog"
	"maps"
	"slices"
	"sort"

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

// Searcher is module.Searcher: things for the search pop-up's "Go to".
type Searcher interface {
	Search(ctx context.Context, w access.Who, q string, limit int) ([]ui.SearchHit, error)
}

// Integrator is a module with rows on Settings → Integrations.
type Integrator interface {
	Integrations(ctx context.Context) []ui.IntegrationRow
}

// SubjectOwner is module.SubjectOwner: the subjects a member owns.
type SubjectOwner interface {
	OwnedSubjects(ctx context.Context, member int64) ([]events.Subject, error)
}

// Dashboarder is a module with areas on the dashboard.
type Dashboarder interface {
	Dashboard(ctx context.Context, w access.Who) ([]ui.DashboardArea, error)
}

// Deps is what the handlers need. Nav, SettingsPages and Searchers are
// collected from every module.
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
	Query         sqlx.QueryerContext // the read pool, for Activity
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
	names  *subjectNames
}

// Register adds the platform's routes to r and returns the builder of the
// layout's data, which modules' pages use through web.Routes.Shell.
func Register(r web.Routes, d Deps) func(c *echo.Context, title, path string) ui.Shell {
	h := &handler{Deps: d, secure: d.Cfg.BaseURL != nil && d.Cfg.BaseURL.Scheme == "https",
		names: newSubjectNames(d.Log, d.Namers)}

	r.Open.GET("/login", h.loginPage)
	// a HEAD that matches no route meets the session check, which sends it to
	// /login: the page itself must answer HEAD, or that is a redirect loop
	r.Open.HEAD("/login", h.loginPage)
	r.Open.POST("/login", h.login)
	r.Open.POST("/login/code", h.loginCode)
	r.Open.POST("/login/passkey/options", h.loginPasskeyOptions)
	r.Open.POST("/login/passkey", h.loginPasskey)
	r.Open.GET("/setup/:token", h.setupPage)
	r.Open.POST("/setup/:token", h.setupPost)

	me := r.Member
	me.POST("/logout", h.logout)
	me.GET("/", h.dashboard)
	me.GET("/search", h.search)
	me.GET("/settings", func(c *echo.Context) error { return web.Redirect(c, "/settings/general") })
	me.GET("/settings/general", h.generalPage)
	me.POST("/settings/general/language", h.setLanguage)
	me.GET("/settings/security", h.securityPage)
	me.POST("/settings/security/password", h.changePassword)
	me.POST("/settings/security/totp/setup", h.totpSetup)
	me.POST("/settings/security/totp/enable", h.totpEnable)
	me.POST("/settings/security/totp/disable", h.totpDisable)
	me.POST("/settings/security/passkeys/options", h.passkeyOptions)
	me.POST("/settings/security/passkeys", h.passkeyAdd)
	me.POST("/settings/security/passkeys/:id/remove", h.passkeyRemove)
	me.POST("/settings/security/sessions/:id/sign-out", h.signOutSession)
	me.POST("/settings/security/sessions/sign-out-everywhere", h.signOutEverywhere)
	me.GET("/settings/notifications", h.notificationsPage)
	me.POST("/settings/notifications/:type", h.notificationsSet)
	me.POST("/settings/notifications/telegram/detect", h.notificationsDetect)
	me.POST("/settings/notifications/telegram/chat", h.notificationsChat)
	me.POST("/settings/notifications/telegram/test", h.notificationsTest)
	me.POST("/notifications/:id/retry", h.notificationRetry)

	activity := r.Area(access.Activity).View
	activity.GET("/jobs", h.jobsPage)
	activity.GET("/jobs/cell", h.jobsCell)
	activity.GET("/jobs/:id", h.jobPage)
	activity.GET("/jobs/:id/stream", h.jobStream)
	activity.GET("/jobs/:id/log.txt", h.jobLogText)
	activity.POST("/jobs/:id/cancel", h.jobCancel)
	activity.POST("/jobs/:id/retry", h.jobRetry)
	activity.GET("/activity", h.activityPage)

	cfg := r.Area(access.Settings).Manage
	cfg.POST("/jobs/demo", h.runDemo)
	cfg.POST("/settings/general", h.generalSave)
	cfg.POST("/settings/security/lockout", h.saveLockout)
	cfg.GET("/settings/members", h.membersPage)
	cfg.GET("/settings/members/new", h.memberNewPage)
	cfg.POST("/settings/members", h.memberAdd)
	cfg.GET("/settings/members/:id", h.memberPage)
	cfg.POST("/settings/members/:id/access", h.memberAccess)
	cfg.POST("/settings/members/:id/setup-link", h.memberSetupLink)
	cfg.POST("/settings/members/:id/remove", h.memberRemove)
	cfg.GET("/settings/integrations", h.integrationsPage)
	cfg.GET("/settings/integrations/tailnet", h.tailnetPage)
	cfg.POST("/settings/integrations/tailnet/reauth", h.tailnetReauth)
	cfg.GET("/settings/integrations/telegram", h.telegramPage)
	cfg.POST("/settings/integrations/telegram/token", h.telegramToken)
	cfg.GET("/settings/ssh", h.sshPage)
	cfg.POST("/settings/ssh/regenerate", h.sshRegenerate)
	cfg.POST("/settings/ssh/personal-keys", h.sshPersonalKeys)
	cfg.POST("/settings/ssh/hosts/:id/accept", h.sshAccept)
	cfg.POST("/settings/ssh/hosts/:id/forget", h.sshForget)
	cfg.GET("/settings/backups", h.backupsPage)
	cfg.POST("/settings/backups", h.backupsSave)
	cfg.POST("/settings/backups/run", h.backupsRun)
	cfg.GET("/settings/backups/latest", h.backupsLatest)
	return h.shell
}

var groupOrder = []string{"overview", "servers", "subscriptions", "routing", "routerscripts", "system"}

func (h *handler) shell(c *echo.Context, title, path string) ui.Shell {
	ctx := c.Request().Context()
	q := web.FromContext(ctx)
	s := ui.Shell{
		Title: title, Path: path, Lang: q.Loc.Lang, Grant: q.Grant,
		Nav: h.navGroups(q.Grant), Keys: h.keymap(q.Grant), PageKeys: "ui.hints.default",
	}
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
	add := func(name string) {
		items := by[name]
		if len(items) == 0 {
			return
		}
		sort.SliceStable(items, func(i, j int) bool { return items[i].Order < items[j].Order })
		out = append(out, ui.NavGroup{Label: "nav.group." + name, Items: items})
		delete(by, name)
	}
	for _, g := range groupOrder {
		add(g)
	}
	for _, g := range slices.Sorted(maps.Keys(by)) {
		add(g)
	}
	return out
}

func (h *handler) keymap(g access.Grant) ui.Keymap {
	goTo := ui.KeyGroup{Where: "keys.goto"}
	for _, ng := range h.navGroups(g) {
		for _, it := range ng.Items {
			if it.GoKey != "" {
				goTo.Keys = append(goTo.Keys, ui.Key{Keys: "g " + it.GoKey, What: it.Label})
			}
		}
	}
	return ui.Keymap{
		{Where: "keys.anywhere", Keys: []ui.Key{
			{Keys: "/", What: "keys.search"}, {Keys: ":", What: "keys.actions"}, {Keys: "?", What: "keys.keys"}, {Keys: "esc", What: "keys.esc"},
			{Keys: "g g  G", What: "keys.top_bottom"}, {Keys: "⌃D ⌃U", What: "keys.half"}, {Keys: "i", What: "keys.field"},
		}},
		goTo,
		{Where: "keys.lists", Keys: []ui.Key{{Keys: "j k", What: "keys.move"}, {Keys: "⌃N ⌃P", What: "keys.move_ctrl"}, {Keys: "↵", What: "keys.open"},
			{Keys: "e", What: "keys.edit"}, {Keys: "x", What: "keys.delete"}}},
		{Where: "keys.settings", Keys: []ui.Key{{Keys: "[ ]", What: "keys.sections"}, {Keys: "⌘↵", What: "keys.save"}}},
		{Where: "keys.log", Keys: []ui.Key{{Keys: "f", What: "keys.follow"}, {Keys: "G", What: "keys.log_end"}}},
	}
}
