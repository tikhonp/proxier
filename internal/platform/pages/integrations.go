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
	"github.com/tikhonp/proxier/internal/platform/backup"
	"github.com/tikhonp/proxier/internal/platform/bot"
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

const failedWindow = 7 * 24 * time.Hour

type (
	telegramBot struct {
		Username, TokenErr string
		TokenSet, Saved    bool
	}
	ruleGroup struct {
		Module  string
		Rules   []notify.Rule
		Changed int
	}
	chatView struct {
		Bot, ID, Title, Err string
		MaySetUpBot, Saved  bool
	}
	notificationsView struct {
		Groups     []ruleGroup
		OnlyChange bool
		Total      int
		Chat       chatView
	}
	sshView struct {
		Line, Fingerprint, Keys, KeysErr, Saved string
		Hosts                                   []sshx.KnownHost
		KeysChanged                             bool
	}
	backupsView struct {
		Section settings.Section
		Values  []settings.Value
		Errs    settings.FieldErrors
		List    []backup.Backup
		Saved   bool
	}
)

var tailnetKinds = map[tailnet.State]string{tailnet.Running: "ok", tailnet.Starting: "running", tailnet.NeedsLogin: "look", tailnet.Error: "broken"}

func tailnetStatusKind(s tailnet.State) string { return or(tailnetKinds[s], "unknown") }
func (v chatView) Label() string               { return or(v.Title, v.ID) }
func backupSize(n int64) string {
	const mb = 1 << 20
	return pick(n < mb, i64((n+1023)/1024)+" KB", strconv.FormatFloat(float64(n)/mb, 'f', 1, 64)+" MB")
}

// ---- Integrations, Telegram & Tailnet --------------------------------------

func (h *handler) integrationsPage(c *echo.Context) error {
	ctx := c.Request().Context()
	b, ts := h.telegramBot(ctx), h.Tailnet.Status(ctx)
	rows := []ui.IntegrationRow{
		{Name: "Telegram", Href: "/settings/integrations/telegram", On: b.TokenSet, SetUp: true,
			State: pick(b.TokenSet, i18n.T(ctx, "integrations.telegram.state", i18n.Args{"bot": "@" + b.Username}), i18n.T(ctx, "integrations.not_configured"))},
		{Name: "Tailnet", Href: "/settings/integrations/tailnet", On: ts.State == tailnet.Running,
			State: i18n.T(ctx, "tailnet.state."+string(ts.State)) + pick(ts.State == tailnet.Running && ts.IP.IsValid(), " · "+ts.IP.String(), "")},
	}
	for _, m := range h.Integrators {
		rows = append(rows, m.Integrations(ctx)...)
	}
	return web.Render(c, http.StatusOK, integrationsPage(h.setShell(c, i18n.T(ctx, "settings.integrations")), h.SettingsPages, rows))
}

func (h *handler) telegramBot(ctx context.Context) telegramBot {
	get := func(k string) string {
		v, err := h.Settings.Get(ctx, k)
		if err != nil {
			h.Log.Error("pages: telegram settings", "key", k, "error", err)
		}
		return v
	}
	return telegramBot{Username: get("telegram.bot_username"), TokenSet: get("telegram.bot_token") != ""}
}

func (h *handler) telegramPage(c *echo.Context) error {
	b := h.telegramBot(c.Request().Context())
	b.Saved = c.QueryParam("saved") == "token"
	return web.Render(c, http.StatusOK, telegramPage(h.setShell(c, "Telegram"), h.SettingsPages, b))
}

func (h *handler) telegramToken(c *echo.Context) error {
	ctx, b := c.Request().Context(), h.telegramBot(c.Request().Context())
	fail := func(msg string) error {
		b.TokenErr = msg
		return web.Render(c, http.StatusUnprocessableEntity, telegramPage(h.setShell(c, "Telegram"), h.SettingsPages, b))
	}
	token := strings.TrimSpace(c.FormValue("token"))
	if token == "" {
		return fail(i18n.T(ctx, "telegram.token.empty"))
	}
	me, err := h.Telegram.Client(token).GetMe(ctx)
	var api *telegram.APIError
	switch {
	case errors.As(err, &api) && api.Code >= 400 && api.Code < 500:
		return fail(i18n.T(ctx, "telegram.token.refused"))
	case err != nil:
		h.Log.Warn("pages: telegram getMe", "error", err)
		return fail(i18n.T(ctx, "telegram.unreachable"))
	}
	err = h.Settings.Set(ctx, web.ActorOf(c), "telegram", map[string]string{"telegram.bot_token": token, "telegram.bot_username": me.Username})
	if fe, ok := fieldErrs(err); ok {
		return fail(fe["telegram.bot_token"])
	}
	return redirectErr(c, "/settings/integrations/telegram?saved=token", err)
}

func (h *handler) tailnetPage(c *echo.Context) error {
	return web.Render(c, http.StatusOK, tailnetPage(h.setShell(c, "Tailnet"), h.SettingsPages, h.Tailnet.Status(c.Request().Context()), c.QueryParam("saved") == "reauth", ""))
}

func (h *handler) tailnetReauth(c *echo.Context) error {
	ctx, key := c.Request().Context(), strings.TrimSpace(c.FormValue("authkey"))
	if key == "" {
		return web.Render(c, http.StatusUnprocessableEntity, tailnetPage(h.setShell(c, "Tailnet"), h.SettingsPages, h.Tailnet.Status(ctx), false, i18n.T(ctx, "tailnet.authkey.empty")))
	}
	if err := h.Tailnet.Reauthenticate(ctx, key); err != nil {
		h.Log.Warn("pages: tailnet reauthenticate", "error", err)
		return web.Render(c, http.StatusUnprocessableEntity, tailnetPage(h.setShell(c, "Tailnet"), h.SettingsPages, h.Tailnet.Status(ctx), false, err.Error()))
	}
	return web.Redirect(c, "/settings/integrations/tailnet?saved=reauth")
}

// ---- Notifications ---------------------------------------------------------

func (h *handler) chatView(ctx context.Context) chatView {
	q, b := web.FromContext(ctx), h.telegramBot(ctx)
	return chatView{Bot: pick(b.TokenSet, b.Username, ""), ID: q.Member.TelegramChatID, Title: q.Member.TelegramChatTitle, MaySetUpBot: q.Grant.Can(access.Settings, access.LevelManage)}
}

func (h *handler) notificationsPage(c *echo.Context) error {
	v := h.chatView(c.Request().Context())
	v.Saved = c.QueryParam("saved") == "chat"
	return h.renderNotifications(c, http.StatusOK, v)
}

func (h *handler) renderNotifications(c *echo.Context, status int, chat chatView) error {
	ctx, q := c.Request().Context(), web.FromContext(c.Request().Context())
	rules, err := h.Notify.Rules(ctx, q.Member.ID, q.Grant)
	if err != nil {
		return err
	}
	only := c.QueryParam("show") == "changed"
	v, by := notificationsView{OnlyChange: only, Total: len(rules), Chat: chat}, map[string][]notify.Rule{}
	for _, r := range rules {
		if !only || r.Enabled != r.Default {
			by[r.Type.Module] = append(by[r.Type.Module], r)
		}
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
	return web.Render(c, status, notificationsPage(h.setShell(c, i18n.T(ctx, "settings.notifications")), h.SettingsPages, v))
}

func (h *handler) notificationsSet(c *echo.Context) error {
	en := c.FormValue("enabled")
	if en != "0" && en != "1" {
		return echo.ErrBadRequest
	}
	ctx, q := c.Request().Context(), web.FromContext(c.Request().Context())
	return redirectErr(c, "/settings/notifications"+pick(c.FormValue("show") == "changed", "?show=changed", "")+"#rule-"+c.Param("type"),
		h.Notify.SetRule(ctx, q.Member.ID, q.Grant, c.Param("type"), en == "1"), notify.ErrUnknownRule)
}

func (h *handler) notificationsDetect(c *echo.Context) error {
	ctx := c.Request().Context()
	tg := h.telegramBot(ctx)
	if !tg.TokenSet {
		return web.Render(c, http.StatusOK, detectFragment(nil, "", i18n.T(ctx, "telegram.detect.no_token")))
	}
	roster, err := h.Auth.Roster(ctx)
	if err != nil {
		return err
	}
	chats, err := h.Bot.Chats(ctx)
	if err != nil {
		return err
	}
	me, taken := web.FromContext(ctx).Member.ID, map[string]bool{}
	for _, m := range roster {
		if m.ID != me && !m.Removed() && m.TelegramChatID != "" {
			taken[m.TelegramChatID] = true
		}
	}
	var avail []bot.Chat
	for _, ch := range chats {
		if !taken[i64(ch.ID)] && (ch.Username == "" || !taken["@"+ch.Username]) {
			avail = append(avail, ch)
		}
	}
	return web.Render(c, http.StatusOK, detectFragment(avail, tg.Username, ""))
}

func (h *handler) notificationsChat(c *echo.Context) error {
	ctx, id, title := c.Request().Context(), strings.TrimSpace(c.FormValue("chat_id")), strings.TrimSpace(c.FormValue("chat_title"))
	if telegram.ValidChatID(id) != nil || len(title) > 128 {
		v := h.chatView(ctx)
		v.Err = i18n.T(ctx, "telegram.chat.invalid")
		return h.renderNotifications(c, http.StatusUnprocessableEntity, v)
	}
	return redirectErr(c, "/settings/notifications?saved=chat", h.Auth.SetTelegramChat(ctx, web.FromContext(ctx).Member.ID, id, title))
}

func (h *handler) notificationsTest(c *echo.Context) error {
	ctx, v := c.Request().Context(), h.chatView(c.Request().Context())
	if v.Bot == "" || v.ID == "" {
		return web.Render(c, http.StatusOK, testFragment(false, i18n.T(ctx, "telegram.test.not_configured")))
	}
	var link string
	if h.Cfg.BaseURL != nil {
		link = h.Cfg.BaseURL.JoinPath("settings", "notifications").String()
	}
	if err := h.Telegram.Send(ctx, v.ID, notify.Message{
		Emoji: "🟢", Title: i18n.T(ctx, "telegram.test.title"), Body: i18n.T(ctx, "telegram.test.body"), URL: link, Button: i18n.T(ctx, "notify.open"),
	}); err != nil {
		h.Log.Warn("pages: telegram test", "error", err)
		return web.Render(c, http.StatusOK, testFragment(false, err.Error()))
	}
	return web.Render(c, http.StatusOK, testFragment(true, ""))
}

func (h *handler) notificationRetry(c *echo.Context, id int64) error {
	ctx := c.Request().Context()
	err := h.Notify.Retry(ctx, web.FromContext(ctx).Member.ID, id)
	if errors.Is(err, jobs.ErrNotRetryable) {
		return web.Redirect(c, "/?retry_blocked="+i64(id)+"#failed-notifications")
	}
	return redirectErr(c, "/", ignore(err, notify.ErrNotFailed))
}

// ---- SSH & Backups ---------------------------------------------------------

func (h *handler) sshPage(c *echo.Context) error {
	return h.renderSSH(c, http.StatusOK, sshView{Saved: c.QueryParam("saved")})
}

func (h *handler) renderSSH(c *echo.Context, status int, v sshView) error {
	ctx := c.Request().Context()
	var err error
	if v.Line, v.Fingerprint, err = h.SSH.PublicKey(ctx); err == nil {
		v.Hosts, err = h.SSH.KnownHosts(ctx)
	}
	if err == nil && v.KeysErr == "" {
		if val, e := h.Settings.Lookup(ctx, sshx.PersonalKeysField); e != nil {
			err = e
		} else {
			v.Keys, v.KeysChanged = val.Value, !val.IsDefault
		}
	}
	if err != nil {
		return err
	}
	return web.Render(c, status, sshPage(h.setShell(c, i18n.T(ctx, "settings.ssh")), h.SettingsPages, v))
}

func (h *handler) sshRegenerate(c *echo.Context) error {
	return redirectErr(c, "/settings/ssh?saved=regenerated", h.SSH.Regenerate(c.Request().Context(), web.ActorOf(c)))
}
func (h *handler) sshAccept(c *echo.Context, id int64) error {
	return redirectErr(c, "/settings/ssh?saved=accepted", ignore(h.SSH.Accept(c.Request().Context(), id, web.ActorOf(c)), sshx.ErrNoPending), sshx.ErrNotFound)
}
func (h *handler) sshForget(c *echo.Context, id int64) error {
	return redirectErr(c, "/settings/ssh?saved=forgotten", h.SSH.Forget(c.Request().Context(), id, web.ActorOf(c)), sshx.ErrNotFound)
}

func (h *handler) sshPersonalKeys(c *echo.Context) error {
	text := strings.ReplaceAll(c.FormValue("keys"), "\r\n", "\n")
	err := h.Settings.Set(c.Request().Context(), web.ActorOf(c), "ssh", map[string]string{sshx.PersonalKeysField: text})
	if fe, ok := fieldErrs(err); ok {
		return h.renderSSH(c, http.StatusUnprocessableEntity, sshView{Keys: text, KeysErr: fe[sshx.PersonalKeysField]})
	}
	return redirectErr(c, "/settings/ssh?saved=keys", err)
}

func (h *handler) backupsPage(c *echo.Context) error {
	return h.renderBackups(c, http.StatusOK, nil, nil, c.QueryParam("saved") == "1")
}

func (h *handler) renderBackups(c *echo.Context, status int, submitted map[string]string, errs settings.FieldErrors, saved bool) error {
	ctx := c.Request().Context()
	vals, sec, err := h.sectionValues(ctx, "backups", submitted)
	if err != nil {
		return err
	}
	list, err := h.Backup.List()
	if err != nil {
		return err
	}
	return web.Render(c, status, backupsPage(h.setShell(c, i18n.T(ctx, "settings.backups")), h.SettingsPages, backupsView{Section: sec, Values: vals, Errs: errs, List: list, Saved: saved}))
}

func (h *handler) backupsSave(c *echo.Context) error {
	return h.saveSection(c, "backups", "/settings/backups?saved=1", func(v map[string]string, fe settings.FieldErrors) error {
		return h.renderBackups(c, http.StatusUnprocessableEntity, v, fe, false)
	})
}

func (h *handler) backupsRun(c *echo.Context) error {
	req := h.Backup.Request()
	req.CreatedBy = web.ActorOf(c)
	e, err := h.Jobs.EnqueueNow(c.Request().Context(), req)
	return redirectErr(c, jobHref(e.ID), err)
}

func (h *handler) backupsLatest(c *echo.Context) error {
	b, rc, err := h.Backup.Latest()
	if err != nil {
		return web.NotFound(err, backup.ErrNone)
	}
	defer func() { _ = rc.Close() }()
	hd := c.Response().Header()
	hd.Set("Content-Disposition", `attachment; filename="`+b.Name+`"`)
	hd.Set("Content-Length", i64(b.Size))
	web.NoStore(c)
	return c.Stream(http.StatusOK, "application/vnd.sqlite3", rc)
}
