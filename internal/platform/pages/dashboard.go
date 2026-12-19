package pages

import (
	"net/http"
	"sort"
	"time"

	"github.com/labstack/echo/v5"
	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/i18n"
	"github.com/tikhonp/proxier/internal/platform/notify"
	"github.com/tikhonp/proxier/internal/platform/ui"
	"github.com/tikhonp/proxier/internal/platform/web"
)

type dashboardView struct {
	NotConfigured bool // no Telegram bot, shown to who sets it up
	NoChat        bool // a bot, but the member has no chat of their own
	Failed        []notify.Notification
	Areas         []ui.DashboardArea
}

func (h *handler) dashboard(c *echo.Context) error {
	ctx := c.Request().Context()
	q := web.FromContext(ctx)
	var v dashboardView
	if ok, err := h.Notify.Configured(ctx); err != nil {
		h.Log.Error("pages: notifications configured", "error", err)
	} else {
		v.NotConfigured = !ok && q.Grant.Can(access.Settings, access.LevelManage)
		v.NoChat = ok && q.Member.TelegramChatID == ""
	}
	if failed, err := h.Notify.Failed(ctx, q.Member.ID, time.Now().Add(-failedWindow), 20); err != nil {
		h.Log.Error("pages: failed notifications", "error", err)
	} else {
		v.Failed = failed
	}
	for _, d := range h.Dashboards {
		areas, err := d.Dashboard(ctx, web.Who(ctx))
		if err != nil {
			h.Log.Error("pages: dashboard area", "error", err)
			continue
		}
		for _, a := range areas {
			if a.Area.Valid() && q.Grant.Reaches(a.Area, a.Level) {
				v.Areas = append(v.Areas, a)
			}
		}
	}
	sort.SliceStable(v.Areas, func(i, j int) bool { return v.Areas[i].Order < v.Areas[j].Order })
	return web.Render(c, http.StatusOK, dashboardPage(h.shell(c, i18n.T(ctx, "nav.dashboard"), "/"), v))
}

func (v dashboardView) quiet() bool {
	return !v.NotConfigured && !v.NoChat && len(v.Failed) == 0 && len(v.Areas) == 0
}
