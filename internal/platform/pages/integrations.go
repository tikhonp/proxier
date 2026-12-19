package pages

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/labstack/echo/v5"
	"github.com/tikhonp/proxier/internal/platform/i18n"
	"github.com/tikhonp/proxier/internal/platform/notify/telegram"
	"github.com/tikhonp/proxier/internal/platform/settings"
	"github.com/tikhonp/proxier/internal/platform/tailnet"
	"github.com/tikhonp/proxier/internal/platform/ui"
	"github.com/tikhonp/proxier/internal/platform/web"
)

func (h *handler) integrationsPage(c *echo.Context) error {
	ctx := c.Request().Context()
	b := h.telegramBot(ctx)
	state := i18n.T(ctx, "integrations.not_configured")
	if b.TokenSet {
		state = i18n.T(ctx, "integrations.telegram.state", i18n.Args{"bot": "@" + b.Username})
	}
	ts := h.Tailnet.Status(ctx)
	tsState := i18n.T(ctx, "tailnet.state."+string(ts.State))
	if ts.State == tailnet.Running && ts.IP.IsValid() {
		tsState += " · " + ts.IP.String()
	}
	rows := []ui.IntegrationRow{
		{Name: "Telegram", Href: "/settings/integrations/telegram", State: state, On: b.TokenSet, SetUp: true},
		{Name: "Tailnet", Href: "/settings/integrations/tailnet", State: tsState, On: ts.State == tailnet.Running},
	}
	for _, m := range h.Integrators {
		rows = append(rows, m.Integrations(ctx)...)
	}
	return web.Render(c, http.StatusOK, integrationsPage(h.shell(c, i18n.T(ctx, "settings.integrations"), "/settings"), h.SettingsPages, rows))
}

type telegramBot struct {
	Username string
	TokenSet bool
	Saved    bool
	TokenErr string // translated
}

func (h *handler) telegramBot(ctx context.Context) telegramBot {
	get := func(key string) string {
		v, e := h.Settings.Get(ctx, key)
		if e != nil {
			h.Log.Error("pages: telegram settings", "key", key, "error", e)
		}
		return v
	}
	return telegramBot{Username: get("telegram.bot_username"), TokenSet: get("telegram.bot_token") != ""}
}

func (h *handler) telegramPage(c *echo.Context) error {
	b := h.telegramBot(c.Request().Context())
	b.Saved = c.QueryParam("saved") == "token"
	return h.renderTelegram(c, http.StatusOK, b)
}

func (h *handler) renderTelegram(c *echo.Context, status int, b telegramBot) error {
	return web.Render(c, status, telegramPage(h.shell(c, "Telegram", "/settings"), h.SettingsPages, b))
}

func (h *handler) telegramToken(c *echo.Context) error {
	ctx := c.Request().Context()
	b := h.telegramBot(ctx)
	fail := func(msg string) error {
		b.TokenErr = i18n.T(ctx, msg)
		return h.renderTelegram(c, http.StatusUnprocessableEntity, b)
	}
	token := strings.TrimSpace(c.FormValue("token"))
	if token == "" {
		return fail("telegram.token.empty")
	}
	me, err := h.Telegram.Client(token).GetMe(ctx)
	var api *telegram.APIError
	switch {
	case errors.As(err, &api) && api.Code >= 400 && api.Code < 500:
		return fail("telegram.token.refused")
	case err != nil:
		h.Log.Warn("pages: telegram getMe", "error", err)
		return fail("telegram.unreachable")
	}
	if err = h.Settings.Set(ctx, web.ActorOf(c), "telegram", map[string]string{
		"telegram.bot_token": token, "telegram.bot_username": me.Username,
	}); err != nil {
		var fe settings.FieldErrors
		if errors.As(err, &fe) {
			b.TokenErr = fe["telegram.bot_token"]
			return h.renderTelegram(c, http.StatusUnprocessableEntity, b)
		}
		return err
	}
	return web.Redirect(c, "/settings/integrations/telegram?saved=token")
}
