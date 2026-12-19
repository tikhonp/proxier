package pages

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/labstack/echo/v5"
	"github.com/tikhonp/proxier/internal/platform/i18n"
	"github.com/tikhonp/proxier/internal/platform/settings"
	"github.com/tikhonp/proxier/internal/platform/sshx"
	"github.com/tikhonp/proxier/internal/platform/web"
)

type sshView struct {
	Line, Fingerprint string
	Hosts             []sshx.KnownHost
	Keys              string
	KeysChanged       bool
	KeysErr           string // translated
	Saved             string // regenerated | keys | accepted | forgotten
}

func (h *handler) sshPage(c *echo.Context) error {
	return h.renderSSH(c, http.StatusOK, sshView{Saved: c.QueryParam("saved")})
}

func (h *handler) renderSSH(c *echo.Context, status int, v sshView) error {
	ctx := c.Request().Context()
	var err error
	if v.Line, v.Fingerprint, err = h.SSH.PublicKey(ctx); err != nil {
		return err
	}
	if v.Hosts, err = h.SSH.KnownHosts(ctx); err != nil {
		return err
	}
	if v.KeysErr == "" {
		val, err := h.Settings.Lookup(ctx, sshx.PersonalKeysField)
		if err != nil {
			return err
		}
		v.Keys, v.KeysChanged = val.Value, !val.IsDefault
	}
	return web.Render(c, status, sshPage(h.shell(c, i18n.T(ctx, "settings.ssh"), "/settings"), h.SettingsPages, v))
}

func (h *handler) sshRegenerate(c *echo.Context) error {
	if err := h.SSH.Regenerate(c.Request().Context(), web.ActorOf(c)); err != nil {
		return err
	}
	return web.Redirect(c, "/settings/ssh?saved=regenerated")
}

func (h *handler) sshPersonalKeys(c *echo.Context) error {
	ctx := c.Request().Context()
	text := strings.ReplaceAll(c.FormValue("keys"), "\r\n", "\n")
	if err := h.Settings.Set(ctx, web.ActorOf(c), "ssh", map[string]string{sshx.PersonalKeysField: text}); err != nil {
		var fe settings.FieldErrors
		if errors.As(err, &fe) {
			return h.renderSSH(c, http.StatusUnprocessableEntity, sshView{Keys: text, KeysErr: fe[sshx.PersonalKeysField]})
		}
		return err
	}
	return web.Redirect(c, "/settings/ssh?saved=keys")
}

func (h *handler) sshAccept(c *echo.Context) error {
	id, err := web.ParamID(c, "id")
	if err != nil {
		return err
	}
	if err := h.SSH.Accept(c.Request().Context(), id, web.ActorOf(c)); err != nil && !errors.Is(err, sshx.ErrNoPending) {
		return web.NotFound(err, sshx.ErrNotFound)
	}
	return web.Redirect(c, "/settings/ssh?saved=accepted")
}

func (h *handler) sshForget(c *echo.Context) error {
	id, err := web.ParamID(c, "id")
	if err != nil {
		return err
	}
	if err := h.SSH.Forget(c.Request().Context(), id, web.ActorOf(c)); err != nil {
		return web.NotFound(err, sshx.ErrNotFound)
	}
	return web.Redirect(c, "/settings/ssh?saved=forgotten")
}

func hostCount(ctx context.Context, n int) string {
	return i18n.N(ctx, "ssh.hosts_count", int64(n))
}
