package pages

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/a-h/templ"
	"github.com/labstack/echo/v5"
	"github.com/tikhonp/proxier/internal/modules/servers/conf"
	"github.com/tikhonp/proxier/internal/modules/servers/dns"
	"github.com/tikhonp/proxier/internal/modules/servers/dns/cloudflare"
	"github.com/tikhonp/proxier/internal/modules/servers/render"
	"github.com/tikhonp/proxier/internal/platform/i18n"
	"github.com/tikhonp/proxier/internal/platform/settings"
	"github.com/tikhonp/proxier/internal/platform/ui"
	"github.com/tikhonp/proxier/internal/platform/web"
)

// ---- Settings → Servers -----------------------------------------------------

func (h *handler) patternWarning(ctx context.Context) (string, bool, error) {
	pattern, err := h.Settings.Get(ctx, conf.HostnamePatternKey)
	if err != nil || pattern == "" {
		return pick(err == nil, i18n.T(ctx, "servers.settings.pattern_warning"), ""), false, err
	}
	host, err := render.Hostname(pattern, "xx", 1)
	if err != nil {
		return "", false, nil
	}
	if _, ok, err := h.DNS.Covers(ctx, host); err != nil || ok {
		return "", false, err
	}
	return i18n.T(ctx, "servers.settings.zone_warning", i18n.Args{"host": host}), true, nil
}

func (h *handler) renderServersSettings(c *echo.Context, status int, submitted map[string]string, errs settings.FieldErrors) error {
	ctx := c.Request().Context()
	vals, err := web.LoadSectionValues(ctx, h.Settings, conf.Section, submitted)
	if err != nil {
		return err
	}
	warn, zone, err := h.patternWarning(ctx)
	if err != nil {
		return err
	}
	var alert templ.Component
	if warn != "" {
		alert = patternWarningAlert(warn, zone)
	}
	return web.Render(c, status, ui.SettingsSectionPage(h.shell(c, i18n.T(ctx, "settings.servers"), "/settings"), h.settingsPages(), ui.SettingsSectionView{
		Slug: "servers", TitleKey: "settings.servers", NoteKey: "servers.settings.note", Action: "/settings/servers",
		Section: conf.Section, Values: vals, Errors: errs, Saved: c.QueryParam("saved") == "1", Alert: alert,
	}))
}

func (h *handler) saveServersSettings(c *echo.Context) error {
	form, _ := c.FormValues()
	vals := map[string]string{}
	for _, f := range conf.Section.Fields {
		if vs := form[f.Key]; len(vs) > 0 {
			vals[f.Key] = vs[0]
		}
	}
	var fe settings.FieldErrors
	if err := h.Settings.Set(c.Request().Context(), web.ActorOf(c), "servers", vals); errors.As(err, &fe) {
		return h.renderServersSettings(c, http.StatusUnprocessableEntity, vals, fe)
	} else if err != nil {
		return err
	}
	return web.Redirect(c, "/settings/servers?saved=1")
}

// ---- Settings → Integrations → Cloudflare -----------------------------------

type cfView struct {
	TokenSet                 bool
	Allowed                  []string
	Listed                   []cloudflare.Zone
	ListErr, TokenErr, Saved string
}

func (h *handler) cfClient(ctx context.Context) (*cloudflare.Client, bool, error) {
	tok, err := h.Settings.Get(ctx, cloudflare.TokenKey)
	if err != nil || tok == "" {
		return nil, false, err
	}
	return h.CloudflareClient(tok), true, nil
}

func cfErr(ctx context.Context, err error) string {
	return i18n.T(ctx, pick(errors.Is(err, cloudflare.ErrTokenRejected), "servers.cloudflare.refused", "servers.cloudflare.unreachable"))
}

func cfZones(ctx context.Context, c *cloudflare.Client, timeout time.Duration) ([]cloudflare.Zone, error) {
	tctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	return c.Zones(tctx)
}

func (h *handler) cloudflareState(ctx context.Context) (cfView, error) {
	zones, err := h.Settings.Get(ctx, cloudflare.ZonesKey)
	if err != nil {
		return cfView{}, err
	}
	c, ok, err := h.cfClient(ctx)
	if err != nil {
		return cfView{}, err
	}
	v := cfView{Allowed: dns.SplitZones(zones), TokenSet: ok}
	if ok {
		if zs, err := cfZones(ctx, c, 20*time.Second); err != nil {
			h.Log.Warn("pages: cloudflare zones", "error", err)
			v.ListErr = cfErr(ctx, err)
		} else {
			v.Listed = zs
		}
	}
	return v, nil
}

func (h *handler) renderCloudflare(c *echo.Context, status int, v cfView) error {
	return web.Render(c, status, cloudflarePage(h.shell(c, "Cloudflare", "/settings"), h.settingsPages(), v))
}

func (h *handler) cloudflarePage(c *echo.Context) error {
	v, err := h.cloudflareState(c.Request().Context())
	if err != nil {
		return err
	}
	v.Saved = c.QueryParam("saved")
	return h.renderCloudflare(c, http.StatusOK, v)
}

func (h *handler) cloudflareToken(c *echo.Context) error {
	ctx, token := c.Request().Context(), strings.TrimSpace(c.FormValue("token"))
	fail := func(status int, msg string) error {
		v, err := h.cloudflareState(ctx)
		if err != nil {
			return err
		}
		v.TokenErr = msg
		return h.renderCloudflare(c, status, v)
	}
	if token == "" {
		return fail(http.StatusUnprocessableEntity, i18n.T(ctx, "servers.cloudflare.token_empty"))
	}
	client := h.CloudflareClient(token)
	vctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	err := client.VerifyToken(vctx)
	if err == nil {
		_, err = client.Zones(vctx)
	}
	if err != nil {
		h.Log.Warn("pages: cloudflare token check", "error", err)
		return fail(pick(errors.Is(err, cloudflare.ErrTokenRejected), http.StatusUnprocessableEntity, http.StatusBadGateway), cfErr(ctx, err))
	}
	if err := h.Settings.Set(ctx, web.ActorOf(c), "cloudflare", map[string]string{cloudflare.TokenKey: token}); err != nil {
		return err
	}
	return web.Redirect(c, "/settings/integrations/cloudflare?saved=token")
}

func (h *handler) cloudflareZones(c *echo.Context) error {
	ctx := c.Request().Context()
	v, err := h.cloudflareState(ctx)
	if err != nil {
		return err
	}
	if !v.TokenSet {
		v.TokenErr = i18n.T(ctx, "servers.cloudflare.no_token")
		return h.renderCloudflare(c, http.StatusUnprocessableEntity, v)
	}
	if v.Listed == nil {
		return h.renderCloudflare(c, http.StatusBadGateway, v)
	}
	form, _ := c.FormValues()
	var ticked []string
	for _, z := range v.Listed {
		if slices.Contains(form["zone"], z.Name) {
			ticked = append(ticked, z.Name)
		}
	}
	if err := h.Settings.Set(ctx, web.ActorOf(c), "cloudflare", map[string]string{cloudflare.ZonesKey: strings.Join(ticked, ",")}); err != nil {
		return err
	}
	return web.Redirect(c, "/settings/integrations/cloudflare?saved=zones")
}

func (h *handler) cloudflareTest(c *echo.Context) error {
	ctx := c.Request().Context()
	client, ok, err := h.cfClient(ctx)
	if err != nil {
		return err
	}
	if !ok {
		return web.Render(c, http.StatusOK, cloudflareTestFragment(0, i18n.T(ctx, "servers.cloudflare.no_token")))
	}
	if zs, err := cfZones(ctx, client, 30*time.Second); err != nil {
		h.Log.Warn("pages: cloudflare test", "error", err)
		return web.Render(c, http.StatusOK, cloudflareTestFragment(0, cfErr(ctx, err)))
	} else {
		return web.Render(c, http.StatusOK, cloudflareTestFragment(len(zs), ""))
	}
}
