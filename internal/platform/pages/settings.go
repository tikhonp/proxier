package pages

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"

	"github.com/labstack/echo/v5"
	"github.com/tikhonp/proxier/internal/platform/auth"
	"github.com/tikhonp/proxier/internal/platform/i18n"
	"github.com/tikhonp/proxier/internal/platform/settings"
	"github.com/tikhonp/proxier/internal/platform/web"
)

func (h *handler) sectionValues(ctx context.Context, name string, submitted map[string]string) ([]settings.Value, settings.Section, error) {
	sec, _ := web.FindSection(h.Settings, name)
	vals, err := web.LoadSectionValues(ctx, h.Settings, sec, submitted)
	return vals, sec, err
}

func (h *handler) submitted(c *echo.Context, sec settings.Section) map[string]string {
	out := map[string]string{}
	form, _ := c.FormValues()
	for _, f := range sec.Fields {
		if vs, ok := form[f.Key]; ok && len(vs) > 0 {
			out[f.Key] = vs[0]
		}
	}
	return out
}

func (h *handler) saveSection(c *echo.Context, name, redirect string, onErr func(map[string]string, settings.FieldErrors) error) error {
	ctx := c.Request().Context()
	sec, _ := web.FindSection(h.Settings, name)
	values := h.submitted(c, sec)
	if err := h.Settings.Set(ctx, web.ActorOf(c), name, values); err != nil {
		var fe settings.FieldErrors
		if errors.As(err, &fe) {
			return onErr(values, fe)
		}
		return err
	}
	return web.Redirect(c, redirect)
}

func (h *handler) generalPage(c *echo.Context) error {
	return h.renderGeneral(c, http.StatusOK, nil, nil, c.QueryParam("saved") == "1")
}

// setLanguage changes the member's own language.
func (h *handler) setLanguage(c *echo.Context) error {
	l := i18n.Lang(c.FormValue("lang"))
	if !l.Valid() {
		return echo.NewHTTPError(http.StatusBadRequest, "unknown language")
	}
	ctx := c.Request().Context()
	if err := h.Auth.SetLanguage(ctx, web.FromContext(ctx).Member.ID, l); err != nil {
		return err
	}
	return web.Redirect(c, "/settings/general?language=saved")
}

func (h *handler) renderGeneral(c *echo.Context, status int, submitted map[string]string, errs settings.FieldErrors, saved bool) error {
	ctx := c.Request().Context()
	vals, sec, err := h.sectionValues(ctx, "general", submitted)
	if err != nil {
		return err
	}
	s := h.shell(c, i18n.T(ctx, "settings.general"), "/settings")
	lang := generalLang{Current: s.Lang, Saved: c.QueryParam("language") == "saved"}
	return web.Render(c, status, generalPage(s, h.SettingsPages, sec, vals, errs, saved, h.Cfg.BaseURL.String(), lang))
}

func (h *handler) generalSave(c *echo.Context) error {
	return h.saveSection(c, "general", "/settings/general?saved=1", func(v map[string]string, fe settings.FieldErrors) error {
		return h.renderGeneral(c, http.StatusUnprocessableEntity, v, fe, false)
	})
}

type securityView struct {
	PasswordErr, TOTPErr, TOTPDone, PasskeyErr, PasskeyDone string
	PasswordDone, LockoutSaved                              bool
	LockoutErrs                                             settings.FieldErrors
	LockoutVals                                             map[string]string
	TOTPSetup                                               *auth.TOTPSetup
}

func (h *handler) securityPage(c *echo.Context) error {
	v := securityView{
		PasswordDone: c.QueryParam("password") == "changed",
		LockoutSaved: c.QueryParam("saved") == "1",
	}
	if t := c.QueryParam("totp"); t == "on" || t == "off" {
		v.TOTPDone = t
	}
	if p := c.QueryParam("passkey"); p == "added" || p == "removed" {
		v.PasskeyDone = p
	}
	return h.renderSecurity(c, http.StatusOK, v)
}

func (h *handler) renderSecurity(c *echo.Context, status int, v securityView) error {
	ctx := c.Request().Context()
	q := web.FromContext(ctx)
	sessions, err := h.Auth.Sessions(ctx, q.Member.ID)
	if err != nil {
		return err
	}
	ended, err := h.Auth.RecentEnded(ctx, q.Member.ID, 10)
	if err != nil {
		return err
	}
	vals, sec, err := h.sectionValues(ctx, "security", v.LockoutVals)
	if err != nil {
		return err
	}
	totpOn, err := h.Auth.TOTPEnabled(ctx, q.Member.ID)
	if err != nil {
		return err
	}
	passkeys, err := h.Auth.Passkeys(ctx, q.Member.ID)
	if err != nil {
		return err
	}
	s := h.shell(c, i18n.T(ctx, "settings.security"), "/settings")
	view := securityPageView{
		Current: q.Session.ID, Sessions: sessions, Ended: ended,
		PasswordErr: v.PasswordErr, PasswordDone: v.PasswordDone,
		Section: sec, Values: vals, LockoutErrs: v.LockoutErrs, LockoutSaved: v.LockoutSaved,
		TOTPOn: totpOn, TOTPSetup: v.TOTPSetup, TOTPErr: v.TOTPErr, TOTPDone: v.TOTPDone,
		PasskeysOn: h.Auth.PasskeysOn(), Passkeys: passkeys, PasskeyErr: v.PasskeyErr, PasskeyDone: v.PasskeyDone,
	}
	return web.Render(c, status, securityPage(s, h.SettingsPages, view))
}

func passwordErrKey(err error) string {
	switch {
	case errors.Is(err, auth.ErrWrongCredentials):
		return "settings.password.wrong"
	case errors.Is(err, auth.ErrPasswordTooShort):
		return "settings.password.short"
	case errors.Is(err, auth.ErrPasswordTooLong):
		return "settings.password.long"
	}
	return ""
}

func (h *handler) failSecurity(c *echo.Context, v securityView) error {
	return h.renderSecurity(c, http.StatusUnprocessableEntity, v)
}

func (h *handler) changePassword(c *echo.Context) error {
	ctx := c.Request().Context()
	old, pw, again := c.FormValue("old"), c.FormValue("new"), c.FormValue("again")
	if pw != again {
		return h.failSecurity(c, securityView{PasswordErr: "settings.password.mismatch"})
	}
	err := h.Auth.ChangePassword(ctx, *web.FromContext(ctx).Session, old, pw)
	if err == nil {
		return web.Redirect(c, "/settings/security?password=changed")
	}
	if key := passwordErrKey(err); key != "" {
		return h.failSecurity(c, securityView{PasswordErr: key})
	}
	return err
}

func (h *handler) saveLockout(c *echo.Context) error {
	return h.saveSection(c, "security", "/settings/security?saved=1", func(v map[string]string, fe settings.FieldErrors) error {
		return h.failSecurity(c, securityView{LockoutErrs: fe, LockoutVals: v})
	})
}

func (h *handler) signOutSession(c *echo.Context) error {
	id, err := web.ParamID(c, "id")
	if err != nil {
		return err
	}
	ctx := c.Request().Context()
	q := web.FromContext(ctx)
	reason, next := "settings", "/settings/security"
	if q.Session.ID == id {
		reason, next = "self", "/login"
	}
	if err := h.Auth.SignOut(ctx, q.Member.ID, id, reason); err != nil {
		return err
	}
	if q.Session.ID == id {
		web.ClearSessionCookie(c, h.secure)
	}
	return web.Redirect(c, next)
}

func (h *handler) signOutEverywhere(c *echo.Context) error {
	ctx := c.Request().Context()
	if _, err := h.Auth.SignOutEverywhere(ctx, web.FromContext(ctx).Member.ID); err != nil {
		return err
	}
	web.ClearSessionCookie(c, h.secure)
	return web.Redirect(c, "/login")
}

func (h *handler) totpSetup(c *echo.Context) error {
	ctx := c.Request().Context()
	setup, err := h.Auth.BeginTOTP(ctx, *web.FromContext(ctx).Session, c.FormValue("password"))
	switch {
	case errors.Is(err, auth.ErrWrongCredentials):
		return h.failSecurity(c, securityView{TOTPErr: "settings.password.wrong"})
	case errors.Is(err, auth.ErrTOTPOn):
		return web.Redirect(c, "/settings/security")
	case err != nil:
		return err
	}
	return h.renderSecurity(c, http.StatusOK, securityView{TOTPSetup: &setup})
}

func (h *handler) totpEnable(c *echo.Context) error {
	ctx := c.Request().Context()
	session, token := *web.FromContext(ctx).Session, c.FormValue("token")
	err := h.Auth.EnableTOTP(ctx, session, token, c.FormValue("code"))
	switch {
	case err == nil:
		return web.Redirect(c, "/settings/security?totp=on")
	case errors.Is(err, auth.ErrWrongCode):
		if setup, rerr := h.Auth.ResumeTOTP(ctx, session, token); rerr == nil {
			return h.failSecurity(c, securityView{TOTPSetup: &setup, TOTPErr: "settings.totp.wrong"})
		}
		return h.failSecurity(c, securityView{TOTPErr: "settings.totp.expired"})
	case errors.Is(err, auth.ErrSetupExpired), errors.Is(err, auth.ErrSetupInvalid):
		return h.failSecurity(c, securityView{TOTPErr: "settings.totp.expired"})
	case errors.Is(err, auth.ErrTOTPOn):
		return web.Redirect(c, "/settings/security")
	}
	return err
}

func (h *handler) totpDisable(c *echo.Context) error {
	ctx := c.Request().Context()
	switch err := h.Auth.DisableTOTP(ctx, web.FromContext(ctx).Member.ID, c.FormValue("password")); {
	case err == nil:
		return web.Redirect(c, "/settings/security?totp=off")
	case errors.Is(err, auth.ErrWrongCredentials):
		return h.failSecurity(c, securityView{TOTPErr: "settings.password.wrong"})
	case errors.Is(err, auth.ErrTOTPOff):
		return web.Redirect(c, "/settings/security")
	default:
		return err
	}
}

func (h *handler) passkeyOptions(c *echo.Context) error {
	ctx := c.Request().Context()
	opts, token, err := h.Auth.BeginPasskey(ctx, *web.FromContext(ctx).Session, c.FormValue("name"), c.FormValue("password"))
	switch {
	case errors.Is(err, auth.ErrWrongCredentials):
		return passkeyError(c, http.StatusUnprocessableEntity, "settings.password.wrong")
	case errors.Is(err, auth.ErrPasskeyName):
		return passkeyError(c, http.StatusUnprocessableEntity, "settings.passkeys.bad_name")
	case err != nil:
		return web.NotFound(err, auth.ErrPasskeysOff)
	}
	return c.JSON(http.StatusOK, map[string]any{"token": token, "options": json.RawMessage(opts)})
}

func (h *handler) passkeyAdd(c *echo.Context) error {
	ctx := c.Request().Context()
	a, err := readPasskeyAnswer(c)
	if err != nil {
		return passkeyError(c, http.StatusBadRequest, "auth.passkey.rejected")
	}
	switch err = h.Auth.FinishPasskey(ctx, *web.FromContext(ctx).Session, a.Token, a.Credential); {
	case errors.Is(err, auth.ErrCeremonyExpired):
		return passkeyError(c, http.StatusConflict, "auth.passkey.expired")
	case errors.Is(err, auth.ErrPasskeyRejected):
		return passkeyError(c, http.StatusUnprocessableEntity, "auth.passkey.rejected")
	case err != nil:
		return web.NotFound(err, auth.ErrPasskeysOff)
	}
	return c.JSON(http.StatusOK, map[string]string{"redirect": "/settings/security?passkey=added"})
}

func (h *handler) passkeyRemove(c *echo.Context) error {
	id, err := web.ParamID(c, "id")
	if err != nil {
		return err
	}
	ctx := c.Request().Context()
	switch err = h.Auth.RemovePasskey(ctx, web.FromContext(ctx).Member.ID, id, c.FormValue("password")); {
	case err == nil:
		return web.Redirect(c, "/settings/security?passkey=removed")
	case errors.Is(err, auth.ErrWrongCredentials):
		return h.renderSecurity(c, http.StatusUnprocessableEntity, securityView{PasskeyErr: "settings.password.wrong"})
	case errors.Is(err, auth.ErrNoPasskey):
		return h.renderSecurity(c, http.StatusNotFound, securityView{PasskeyErr: "settings.passkeys.gone"})
	default:
		return err
	}
}
