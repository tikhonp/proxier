package pages

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/labstack/echo/v5"
	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/bot"
	"github.com/tikhonp/proxier/internal/platform/i18n"
	"github.com/tikhonp/proxier/internal/platform/notify"
	"github.com/tikhonp/proxier/internal/platform/notify/telegram"
	"github.com/tikhonp/proxier/internal/platform/web"
)

type ruleGroup struct {
	Module  string
	Rules   []notify.Rule
	Changed int
}

type notificationsView struct {
	Groups     []ruleGroup
	OnlyChange bool
	Total      int
	Chat       chatView
}

type chatView struct {
	Bot, ID, Title string
	MaySetUpBot    bool
	Saved          bool
	Err            string // translated
}

func (v chatView) Label() string {
	if v.Title != "" {
		return v.Title
	}
	return v.ID
}

func (h *handler) chatView(ctx context.Context) chatView {
	q := web.FromContext(ctx)
	v := chatView{ID: q.Member.TelegramChatID, Title: q.Member.TelegramChatTitle,
		MaySetUpBot: q.Grant.Can(access.Settings, access.LevelManage)}
	if b := h.telegramBot(ctx); b.TokenSet {
		v.Bot = b.Username
	}
	return v
}

func (h *handler) notificationsPage(c *echo.Context) error {
	v := h.chatView(c.Request().Context())
	v.Saved = c.QueryParam("saved") == "chat"
	return h.renderNotifications(c, http.StatusOK, v)
}

func (h *handler) renderNotifications(c *echo.Context, status int, chat chatView) error {
	ctx := c.Request().Context()
	q := web.FromContext(ctx)
	rules, err := h.Notify.Rules(ctx, q.Member.ID, q.Grant)
	if err != nil {
		return err
	}
	only := c.QueryParam("show") == "changed"
	v := notificationsView{OnlyChange: only, Total: len(rules), Chat: chat}
	by := map[string][]notify.Rule{}
	for _, r := range rules {
		if only && r.Enabled == r.Default {
			continue
		}
		by[r.Type.Module] = append(by[r.Type.Module], r)
	}
	for _, m := range slices.Sorted(maps.Keys(by)) {
		g := ruleGroup{Module: m, Rules: by[m]}
		for _, r := range g.Rules {
			if r.Enabled != r.Default {
				g.Changed++
			}
		}
		v.Groups = append(v.Groups, g)
	}
	return web.Render(c, status, notificationsPage(h.shell(c, i18n.T(ctx, "settings.notifications"), "/settings"), h.SettingsPages, v))
}

func (h *handler) notificationsSet(c *echo.Context) error {
	ctx := c.Request().Context()
	var on bool
	switch c.FormValue("enabled") {
	case "1":
		on = true
	case "0":
	default:
		return echo.ErrBadRequest
	}
	q := web.FromContext(ctx)
	if err := h.Notify.SetRule(ctx, q.Member.ID, q.Grant, c.Param("type"), on); err != nil {
		return web.NotFound(err, notify.ErrUnknownRule)
	}
	to := "/settings/notifications"
	if c.FormValue("show") == "changed" {
		to += "?show=changed"
	}
	return web.Redirect(c, to+"#rule-"+c.Param("type"))
}

type detectView struct {
	Chats    []bot.Chat
	Username string
	Err      string // translated
}

func (h *handler) notificationsDetect(c *echo.Context) error {
	ctx := c.Request().Context()
	tg := h.telegramBot(ctx)
	if !tg.TokenSet {
		return web.Render(c, http.StatusOK, detectFragment(detectView{Err: i18n.T(ctx, "telegram.detect.no_token")}))
	}
	roster, err := h.Auth.Roster(ctx)
	if err != nil {
		return err
	}
	me := web.FromContext(ctx).Member.ID
	taken := map[string]bool{}
	for _, m := range roster {
		if m.ID != me && !m.Removed() && m.TelegramChatID != "" {
			taken[m.TelegramChatID] = true
		}
	}
	chats, err := h.Bot.Chats(ctx)
	if err != nil {
		return err
	}
	v := detectView{Username: tg.Username}
	for _, ch := range chats {
		takenByName := ch.Username != "" && taken["@"+ch.Username]
		if !taken[strconv.FormatInt(ch.ID, 10)] && !takenByName {
			v.Chats = append(v.Chats, ch)
		}
	}
	return web.Render(c, http.StatusOK, detectFragment(v))
}

func (h *handler) notificationsChat(c *echo.Context) error {
	ctx := c.Request().Context()
	id, title := strings.TrimSpace(c.FormValue("chat_id")), strings.TrimSpace(c.FormValue("chat_title"))
	if telegram.ValidChatID(id) != nil || len(title) > 128 {
		v := h.chatView(ctx)
		v.Err = i18n.T(ctx, "telegram.chat.invalid")
		return h.renderNotifications(c, http.StatusUnprocessableEntity, v)
	}
	if err := h.Auth.SetTelegramChat(ctx, web.FromContext(ctx).Member.ID, id, title); err != nil {
		return err
	}
	return web.Redirect(c, "/settings/notifications?saved=chat")
}

type testView struct {
	OK  bool
	Err string
}

func (h *handler) notificationsTest(c *echo.Context) error {
	ctx := c.Request().Context()
	v := h.chatView(ctx)
	if v.Bot == "" || v.ID == "" {
		return web.Render(c, http.StatusOK, testFragment(testView{Err: i18n.T(ctx, "telegram.test.not_configured")}))
	}
	var link string
	if h.Cfg.BaseURL != nil {
		link = h.Cfg.BaseURL.JoinPath("settings", "notifications").String()
	}
	err := h.Telegram.Send(ctx, v.ID, notify.Message{
		Emoji: "🟢", Title: i18n.T(ctx, "telegram.test.title"), Body: i18n.T(ctx, "telegram.test.body"),
		URL: link, Button: i18n.T(ctx, "notify.open"),
	})
	if err != nil {
		h.Log.Warn("pages: telegram test", "error", err)
		return web.Render(c, http.StatusOK, testFragment(testView{Err: err.Error()}))
	}
	return web.Render(c, http.StatusOK, testFragment(testView{OK: true}))
}

func (h *handler) notificationRetry(c *echo.Context) error {
	id, err := web.ParamID(c, "id")
	if err != nil {
		return err
	}
	ctx := c.Request().Context()
	if err := h.Notify.Retry(ctx, web.FromContext(ctx).Member.ID, id); err != nil && !errors.Is(err, notify.ErrNotFailed) {
		return err
	}
	return web.Redirect(c, "/")
}

const failedWindow = 7 * 24 * time.Hour

func moduleLabel(ctx context.Context, module string) string {
	return tr(ctx, "notifications.module."+module, module)
}
