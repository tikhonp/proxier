// Package pages holds the subscriptions module's handlers and templates.
package pages

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/a-h/templ"
	"github.com/labstack/echo/v5"
	"github.com/tikhonp/proxier/internal/modules/subscriptions/alerts"
	"github.com/tikhonp/proxier/internal/modules/subscriptions/conf"
	"github.com/tikhonp/proxier/internal/modules/subscriptions/links"
	"github.com/tikhonp/proxier/internal/modules/subscriptions/store"
	"github.com/tikhonp/proxier/internal/modules/subscriptions/subs"
	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/i18n"
	"github.com/tikhonp/proxier/internal/platform/settings"
	"github.com/tikhonp/proxier/internal/platform/ui"
	"github.com/tikhonp/proxier/internal/platform/web"
)

type Deps struct {
	Subs     *subs.Service
	Links    *links.Service
	Alerts   *alerts.Service
	DB       *db.DB
	Settings *settings.Store
	Now      func() time.Time
}

type handler struct {
	Deps
	shell func(c *echo.Context, title, path string) ui.Shell
}

var (
	healthKinds   = map[string]string{"healthy": "ok", "degraded": "look", "blocked": "blocked", "down": "broken", "unknown": "unknown", "paused": "paused"}
	healthClasses = map[string]string{"blocked": "iris", "down": "love", "degraded": "gold"}
	statusKinds   = map[string]string{"active": "ok", "disabled": "off", "expired": "off", "deleted": "gone"}
	cutoffStates  = map[string]string{"waiting": "unknown", "running": "running", "done": "ok", "failed": "broken", "skipped": "off"}
	cutoffReasons = map[string]string{
		links.ReasonNotInService: "cutoff.reason.not_in_service",
		links.ReasonNothing:      "cutoff.reason.nothing",
		links.ReasonRotationOff:  "cutoff.reason.rotation_off",
	}
	linkStates = []string{"live", "active", "disabled", "expired", "deleted", "all"}
)

func Register(r web.Routes, d Deps) {
	sub, rotates := r.Area(access.Subscriptions), web.Require(access.Servers, access.LevelManage)
	h := &handler{Deps: d, shell: r.Shell}

	sub.View.GET("/subscriptions", h.list)
	sub.Manage.GET("/subscriptions/new", h.newPage)
	sub.Manage.POST("/subscriptions", h.create)
	sub.View.GET("/subscriptions/:id", h.page)
	sub.Manage.POST("/subscriptions/:id", h.save)
	sub.Manage.GET("/subscriptions/:id/servers/add", h.addPage)
	sub.Manage.POST("/subscriptions/:id/servers", h.add)
	sub.Manage.POST("/subscriptions/:id/servers/order", h.order)
	sub.Manage.POST("/subscriptions/:id/servers/:server/remove", h.remove)
	sub.Manage.POST("/subscriptions/:id/servers/:server/move", h.move)
	sub.View.GET("/subscriptions/:id/preview", h.preview)
	sub.Manage.GET("/subscriptions/:id/delete", h.deletePage)
	sub.Manage.POST("/subscriptions/:id/delete", h.deletePost)
	sub.Manage.POST("/subscriptions/:id/move-links", h.moveLinks)

	sub.View.GET("/links", h.linkList)
	sub.Manage.GET("/links/new", h.newLinkPage)
	sub.Manage.POST("/links", h.createLink)
	sub.View.GET("/links/:id", h.linkPage)
	sub.Manage.GET("/links/:id/url", h.tokenFragment(false))
	sub.Manage.GET("/links/:id/qr", h.tokenFragment(true))
	sub.Manage.POST("/links/:id/disable", h.act(h.Links.Disable, ""))
	sub.Manage.POST("/links/:id/enable", h.act(h.Links.Enable, ""))
	sub.Manage.POST("/links/:id/regenerate", h.act(h.Links.RegenerateToken, "?regenerated=1"))
	sub.Manage.GET("/links/:id/subscription", h.formPage("subscription"))
	sub.Manage.POST("/links/:id/subscription", h.postLinkForm("subscription"))
	sub.Manage.GET("/links/:id/expiry", h.formPage("expiry"))
	sub.Manage.POST("/links/:id/expiry", h.postLinkForm("expiry"))
	sub.Manage.GET("/links/:id/edit", h.formPage("edit"))
	sub.Manage.POST("/links/:id/edit", h.postLinkForm("edit"))
	sub.Manage.POST("/links/:id/delete", h.act(h.Links.Delete, "/links"))
	sub.Manage.GET("/links/:id/cutoff", h.cutoffPlan, rotates)
	sub.Manage.POST("/links/:id/cutoff", h.cutoffAct(false), rotates)
	sub.View.GET("/links/:id/cutoff/status", h.cutoffStatus)
	sub.Manage.POST("/links/:id/cutoff/:position/retry", h.cutoffAct(true), rotates)
	sub.View.GET("/links/:id/alerts", h.alertsPage)
	sub.Manage.POST("/links/:id/alerts", h.saveAlerts)

	web.RegisterSettingsSection(r.Area(access.Settings).Manage, web.SettingsSectionConfig{
		Store: d.Settings, Routes: r, Section: conf.Section.Name, Slug: "subscriptions",
		TitleKey: "settings.subscriptions", NoteKey: "subs.settings.note",
	})
}

func scope(ctx context.Context) access.Scope               { return web.Scope(ctx, access.Subscriptions) }
func subHref(id int64) string                              { return "/subscriptions/" + i64(id) }
func linkHref(id int64) string                             { return "/links/" + i64(id) }
func i64(n int64) string                                   { return strconv.FormatInt(n, 10) }
func (h *handler) loc(ctx context.Context) *i18n.Localizer { return i18n.From(ctx).WithNow(h.Now) }
func (h *handler) zoneName(ctx context.Context) string     { return h.Links.Zone(ctx).String() }
func (h *handler) maskedURL() string                       { return h.Links.URL("") + strings.Repeat("•", 22) }

func (h *handler) render(c *echo.Context, status int, title, nav string, body func(ui.Shell) templ.Component) error {
	return web.Render(c, status, body(h.shell(c, title, nav)))
}

func (h *handler) load(c *echo.Context) (subs.Subscription, error) {
	id, err := web.ParamID(c, "id")
	if err != nil {
		return subs.Subscription{}, err
	}
	s, err := h.Subs.Get(c.Request().Context(), id, scope(c.Request().Context()))
	return s, web.NotFound(err, subs.ErrNotFound)
}

func (h *handler) loadToChange(c *echo.Context) (subs.Subscription, error) {
	s, err := h.load(c)
	if err != nil {
		return s, err
	}
	return s, web.MustWrite(c.Request().Context(), access.Subscriptions, s.OwnerID)
}

func (h *handler) loadLink(c *echo.Context) (links.Link, error) {
	id, err := web.ParamID(c, "id")
	if err != nil {
		return links.Link{}, err
	}
	l, err := h.Links.Get(c.Request().Context(), id, scope(c.Request().Context()))
	return l, web.NotFound(err, links.ErrNotFound)
}

func (h *handler) loadLinkToChange(c *echo.Context) (links.Link, error) {
	l, err := h.loadLink(c)
	if err != nil {
		return l, err
	}
	if err := web.MustWrite(c.Request().Context(), access.Subscriptions, l.OwnerID); err != nil {
		return l, err
	}
	if l.State == "deleted" {
		return l, actionErr(links.ErrDeleted)
	}
	return l, nil
}

func fieldErrs(ctx context.Context, err error) (map[string]string, bool) {
	var fe store.FieldErrors
	if errors.As(err, &fe) {
		return web.TranslateErrors(ctx, fe), true
	}
	return nil, false
}

func actionErr(err error) error {
	return web.StatusError(web.NotFound(err, links.ErrNotFound), http.StatusConflict, links.ErrDeleted)
}
func cutoffErr(err error) error {
	return actionErr(web.StatusError(web.NotFound(err, links.ErrNoRotator), http.StatusConflict, links.ErrNotRetryable))
}
func subCrumbs(ctx context.Context, s subs.Subscription, tail string) []ui.Crumb {
	return []ui.Crumb{{Label: i18n.T(ctx, "subs.title"), Href: "/subscriptions"}, {Label: s.Name, Href: subHref(s.ID)}, {Label: tail}}
}
func linkCrumbs(ctx context.Context, l links.Link, tail string) []ui.Crumb {
	return []ui.Crumb{{Label: i18n.T(ctx, "links.title"), Href: "/links"}, {Label: l.Name, Href: linkHref(l.ID)}, {Label: tail}}
}
func toSet(xs []string) map[string]bool {
	m := make(map[string]bool, len(xs))
	for _, x := range xs {
		m[x] = true
	}
	return m
}
func parseIntOr(s string, fallback int) int {
	if n, err := strconv.Atoi(strings.TrimSpace(s)); err == nil {
		return n
	}
	return fallback
}
