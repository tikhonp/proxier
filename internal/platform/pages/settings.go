package pages

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strings"

	"github.com/labstack/echo/v5"
	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/auth"
	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/i18n"
	"github.com/tikhonp/proxier/internal/platform/settings"
	"github.com/tikhonp/proxier/internal/platform/ui"
	"github.com/tikhonp/proxier/internal/platform/web"
)

func (h *handler) sectionValues(ctx context.Context, name string, submitted map[string]string) ([]settings.Value, settings.Section, error) {
	sec, _ := web.FindSection(h.Settings, name)
	vals, err := web.LoadSectionValues(ctx, h.Settings, sec, submitted)
	return vals, sec, err
}

func (h *handler) saveSection(c *echo.Context, name, redirect string, onErr func(map[string]string, settings.FieldErrors) error) error {
	sec, _ := web.FindSection(h.Settings, name)
	values := web.ReadSectionForm(c, sec)
	err := h.Settings.Set(c.Request().Context(), web.ActorOf(c), name, values)
	if fe, ok := fieldErrs(err); ok {
		return onErr(values, fe)
	}
	return redirectErr(c, redirect, err)
}

func (h *handler) setLanguage(c *echo.Context) error {
	l := i18n.Lang(c.FormValue("lang"))
	if !l.Valid() {
		return echo.NewHTTPError(http.StatusBadRequest, "unknown language")
	}
	ctx := c.Request().Context()
	return redirectErr(c, "/settings/general?language=saved", h.Auth.SetLanguage(ctx, web.FromContext(ctx).Member.ID, l))
}

func (h *handler) generalPage(c *echo.Context) error {
	return h.renderGeneral(c, http.StatusOK, nil, nil, c.QueryParam("saved") == "1")
}

func (h *handler) renderGeneral(c *echo.Context, status int, submitted map[string]string, errs settings.FieldErrors, saved bool) error {
	ctx := c.Request().Context()
	vals, sec, err := h.sectionValues(ctx, "general", submitted)
	if err != nil {
		return err
	}
	return web.Render(c, status, generalPage(h.setShell(c, i18n.T(ctx, "settings.general")), h.SettingsPages, sec, vals, errs, saved, h.Cfg.BaseURL.String(), c.QueryParam("language") == "saved"))
}

func (h *handler) generalSave(c *echo.Context) error {
	return h.saveSection(c, "general", "/settings/general?saved=1", func(v map[string]string, fe settings.FieldErrors) error {
		return h.renderGeneral(c, http.StatusUnprocessableEntity, v, fe, false)
	})
}

type securityView struct {
	Current                                                 int64
	TOTPOn, PasskeysOn, PasswordDone, LockoutSaved          bool
	PasswordErr, TOTPErr, TOTPDone, PasskeyErr, PasskeyDone string
	TOTPSetup                                               *auth.TOTPSetup
	Passkeys                                                []auth.Passkey
	Sessions, Ended                                         []auth.Session
	Section                                                 settings.Section
	Values                                                  []settings.Value
	LockoutErrs                                             settings.FieldErrors
	LockoutVals                                             map[string]string
}

func (h *handler) securityPage(c *echo.Context) error {
	t, p := c.QueryParam("totp"), c.QueryParam("passkey")
	return h.renderSecurity(c, http.StatusOK, securityView{
		PasswordDone: c.QueryParam("password") == "changed", LockoutSaved: c.QueryParam("saved") == "1",
		TOTPDone: pick(t == "on" || t == "off", t, ""), PasskeyDone: pick(p == "added" || p == "removed", p, ""),
	})
}

func (h *handler) renderSecurity(c *echo.Context, status int, v securityView) error {
	ctx, q := c.Request().Context(), web.FromContext(c.Request().Context())
	mid := q.Member.ID
	var err error
	if v.Sessions, err = h.Auth.Sessions(ctx, mid); err == nil {
		v.Ended, err = h.Auth.RecentEnded(ctx, mid, 10)
	}
	if err == nil {
		v.Values, v.Section, err = h.sectionValues(ctx, "security", v.LockoutVals)
	}
	if err == nil {
		v.TOTPOn, err = h.Auth.TOTPEnabled(ctx, mid)
	}
	if err == nil {
		v.Passkeys, err = h.Auth.Passkeys(ctx, mid)
	}
	if err != nil {
		return err
	}
	v.Current, v.PasskeysOn = q.Session.ID, h.Auth.PasskeysOn()
	return web.Render(c, status, securityPage(h.setShell(c, i18n.T(ctx, "settings.security")), h.SettingsPages, v))
}

func (h *handler) failSecurity(c *echo.Context, v securityView) error {
	return h.renderSecurity(c, http.StatusUnprocessableEntity, v)
}
func (h *handler) clearAndLogin(c *echo.Context) error {
	web.ClearSessionCookie(c, h.secure)
	return web.Redirect(c, "/login")
}
func passwordErrKey(err error) string {
	return errKey(err, errMap{auth.ErrWrongCredentials, "settings.password.wrong"}, errMap{auth.ErrPasswordTooShort, "settings.password.short"}, errMap{auth.ErrPasswordTooLong, "settings.password.long"})
}

func (h *handler) changePassword(c *echo.Context) error {
	ctx, pw := c.Request().Context(), c.FormValue("new")
	if pw != c.FormValue("again") {
		return h.failSecurity(c, securityView{PasswordErr: "settings.password.mismatch"})
	}
	err := h.Auth.ChangePassword(ctx, *web.FromContext(ctx).Session, c.FormValue("old"), pw)
	if key := passwordErrKey(err); key != "" {
		return h.failSecurity(c, securityView{PasswordErr: key})
	}
	return redirectErr(c, "/settings/security?password=changed", err)
}

func (h *handler) saveLockout(c *echo.Context) error {
	return h.saveSection(c, "security", "/settings/security?saved=1", func(v map[string]string, fe settings.FieldErrors) error {
		return h.failSecurity(c, securityView{LockoutErrs: fe, LockoutVals: v})
	})
}

func (h *handler) signOutSession(c *echo.Context, id int64) error {
	ctx, q := c.Request().Context(), web.FromContext(c.Request().Context())
	self := q.Session.ID == id
	if err := h.Auth.SignOut(ctx, q.Member.ID, id, pick(self, "self", "settings")); err != nil {
		return err
	}
	if self {
		return h.clearAndLogin(c)
	}
	return web.Redirect(c, "/settings/security")
}

func (h *handler) signOutEverywhere(c *echo.Context) error {
	ctx := c.Request().Context()
	if _, err := h.Auth.SignOutEverywhere(ctx, web.FromContext(ctx).Member.ID); err != nil {
		return err
	}
	return h.clearAndLogin(c)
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
	switch err := h.Auth.EnableTOTP(ctx, session, token, c.FormValue("code")); {
	case err == nil, errors.Is(err, auth.ErrTOTPOn):
		return web.Redirect(c, "/settings/security"+pick(err == nil, "?totp=on", ""))
	case errors.Is(err, auth.ErrWrongCode):
		if setup, rerr := h.Auth.ResumeTOTP(ctx, session, token); rerr == nil {
			return h.failSecurity(c, securityView{TOTPSetup: &setup, TOTPErr: "settings.totp.wrong"})
		}
		return h.failSecurity(c, securityView{TOTPErr: "settings.totp.expired"})
	case errors.Is(err, auth.ErrSetupExpired), errors.Is(err, auth.ErrSetupInvalid):
		return h.failSecurity(c, securityView{TOTPErr: "settings.totp.expired"})
	default:
		return err
	}
}

func (h *handler) totpDisable(c *echo.Context) error {
	ctx := c.Request().Context()
	switch err := h.Auth.DisableTOTP(ctx, web.FromContext(ctx).Member.ID, c.FormValue("password")); {
	case errors.Is(err, auth.ErrWrongCredentials):
		return h.failSecurity(c, securityView{TOTPErr: "settings.password.wrong"})
	case errors.Is(err, auth.ErrTOTPOff):
		return web.Redirect(c, "/settings/security")
	default:
		return redirectErr(c, "/settings/security?totp=off", err)
	}
}

func passkeyJSON(c *echo.Context, token string, opts []byte) error {
	return c.JSON(http.StatusOK, map[string]any{"token": token, "options": json.RawMessage(opts)})
}
func passkeyError(c *echo.Context, status int, key string) error {
	return c.JSON(status, map[string]string{"error": i18n.T(c.Request().Context(), key)})
}
func passkeyFinishErr(c *echo.Context, err error, rejectStatus int) error {
	switch {
	case errors.Is(err, auth.ErrCeremonyExpired):
		return passkeyError(c, http.StatusConflict, "auth.passkey.expired")
	case errors.Is(err, auth.ErrPasskeyRejected):
		return passkeyError(c, rejectStatus, "auth.passkey.rejected")
	default:
		return web.NotFound(err, auth.ErrPasskeysOff)
	}
}

func (h *handler) passkeyOptions(c *echo.Context) error {
	ctx := c.Request().Context()
	opts, token, err := h.Auth.BeginPasskey(ctx, *web.FromContext(ctx).Session, c.FormValue("name"), c.FormValue("password"))
	if key := errKey(err, errMap{auth.ErrWrongCredentials, "settings.password.wrong"}, errMap{auth.ErrPasskeyName, "settings.passkeys.bad_name"}); key != "" {
		return passkeyError(c, http.StatusUnprocessableEntity, key)
	}
	if err != nil {
		return web.NotFound(err, auth.ErrPasskeysOff)
	}
	return passkeyJSON(c, token, opts)
}

func (h *handler) passkeyAdd(c *echo.Context) error {
	a, err := readPasskeyAnswer(c)
	if err != nil {
		return passkeyError(c, http.StatusBadRequest, "auth.passkey.rejected")
	}
	ctx := c.Request().Context()
	if err = h.Auth.FinishPasskey(ctx, *web.FromContext(ctx).Session, a.Token, a.Credential); err != nil {
		return passkeyFinishErr(c, err, http.StatusUnprocessableEntity)
	}
	return c.JSON(http.StatusOK, map[string]string{"redirect": "/settings/security?passkey=added"})
}

func (h *handler) passkeyRemove(c *echo.Context, id int64) error {
	ctx := c.Request().Context()
	switch err := h.Auth.RemovePasskey(ctx, web.FromContext(ctx).Member.ID, id, c.FormValue("password")); {
	case errors.Is(err, auth.ErrWrongCredentials):
		return h.failSecurity(c, securityView{PasskeyErr: "settings.password.wrong"})
	case errors.Is(err, auth.ErrNoPasskey):
		return h.renderSecurity(c, http.StatusNotFound, securityView{PasskeyErr: "settings.passkeys.gone"})
	default:
		return redirectErr(c, "/settings/security?passkey=removed", err)
	}
}

// ---- Sign-in & sign-out ----------------------------------------------------

const maxPasskeyBody = 64 << 10

func lockedMinutes(l *auth.LockedError) int { return max(int(math.Ceil(l.For.Minutes())), 1) }

func (h *handler) renderSignIn(c *echo.Context, status int, v ui.SignInView) error {
	if h.Auth.PasskeysOn() {
		on, err := h.Auth.HasPasskeys(c.Request().Context())
		if err != nil {
			return err
		}
		v.Passkeys = on
	}
	return web.Render(c, status, ui.SignIn(v))
}

func (h *handler) finishSignIn(c *echo.Context, sess auth.Session, next string) error {
	web.SetSessionCookie(c, h.secure, sess)
	return web.Redirect(c, next)
}

func (h *handler) loginPage(c *echo.Context) error {
	next := web.SafeNext(c.QueryParam("next"))
	if web.FromContext(c.Request().Context()).Session != nil {
		return web.Redirect(c, next)
	}
	e := c.QueryParam("ended")
	return h.renderSignIn(c, http.StatusOK, ui.SignInView{Next: next, Ended: pick(e == "idle" || e == "absolute", e, "")})
}

func (h *handler) signInStep(c *echo.Context, res auth.SignInResult, err error, next, user string, onErr func(error) error) error {
	var locked *auth.LockedError
	switch {
	case errors.As(err, &locked):
		return h.renderSignIn(c, http.StatusTooManyRequests, ui.SignInView{Next: next, Username: user, Error: "locked", LockedMin: lockedMinutes(locked)})
	case err != nil:
		return onErr(err)
	case res.Pending != "":
		return web.Render(c, http.StatusOK, ui.SignInCode(ui.SignInView{Next: next, Pending: res.Pending}))
	}
	return h.finishSignIn(c, res.Session, next)
}

func (h *handler) login(c *echo.Context) error {
	user, next := c.FormValue("username"), web.SafeNext(c.FormValue("next"))
	res, err := h.Auth.SignIn(c.Request().Context(), user, c.FormValue("password"), c.RealIP(), c.Request().UserAgent())
	return h.signInStep(c, res, err, next, user, func(err error) error {
		if errors.Is(err, auth.ErrWrongCredentials) {
			return h.renderSignIn(c, http.StatusUnauthorized, ui.SignInView{Next: next, Username: user, Error: "wrong"})
		}
		return err
	})
}

func (h *handler) loginCode(c *echo.Context) error {
	pending, next := c.FormValue("pending"), web.SafeNext(c.FormValue("next"))
	res, err := h.Auth.SignInCode(c.Request().Context(), pending, c.FormValue("code"), c.RealIP(), c.Request().UserAgent())
	return h.signInStep(c, res, err, next, "", func(err error) error {
		if errors.Is(err, auth.ErrSignInExpired) {
			return h.renderSignIn(c, http.StatusUnauthorized, ui.SignInView{Next: next, Error: "code_expired"})
		}
		if errors.Is(err, auth.ErrWrongCode) {
			return web.Render(c, http.StatusUnauthorized, ui.SignInCode(ui.SignInView{Next: next, Pending: pending, Error: "code"}))
		}
		return err
	})
}

type passkeyAnswer struct {
	Token      string          `json:"token"`
	Next       string          `json:"next"`
	Credential json.RawMessage `json:"credential"`
}

func readPasskeyAnswer(c *echo.Context) (passkeyAnswer, error) {
	var a passkeyAnswer
	err := json.NewDecoder(io.LimitReader(c.Request().Body, maxPasskeyBody)).Decode(&a)
	return a, err
}

func (h *handler) loginPasskeyOptions(c *echo.Context) error {
	opts, token, err := h.Auth.BeginPasskeySignIn()
	if err != nil {
		return web.NotFound(err, auth.ErrPasskeysOff)
	}
	return passkeyJSON(c, token, opts)
}

func (h *handler) loginPasskey(c *echo.Context) error {
	a, err := readPasskeyAnswer(c)
	if err != nil {
		return passkeyError(c, http.StatusBadRequest, "auth.passkey.rejected")
	}
	res, err := h.Auth.FinishPasskeySignIn(c.Request().Context(), a.Token, a.Credential, c.RealIP(), c.Request().UserAgent())
	var locked *auth.LockedError
	if errors.As(err, &locked) {
		return c.JSON(http.StatusTooManyRequests, map[string]string{"error": i18n.N(c.Request().Context(), "auth.locked", int64(lockedMinutes(locked)))})
	}
	if err != nil {
		return passkeyFinishErr(c, err, http.StatusUnauthorized)
	}
	web.SetSessionCookie(c, h.secure, res.Session)
	return c.JSON(http.StatusOK, map[string]string{"redirect": web.SafeNext(a.Next)})
}

func (h *handler) logout(c *echo.Context) error {
	ctx := c.Request().Context()
	if s := web.FromContext(ctx).Session; s != nil {
		if err := h.Auth.SignOut(ctx, s.MemberID, s.ID, "self"); err != nil {
			return err
		}
	}
	return h.clearAndLogin(c)
}

// ---- Members & setup links -------------------------------------------------

type (
	accessForm struct {
		Grant, From, Mine access.Grant
		Disabled          bool
		Errs              map[access.Area]bool
	}
	memberRow struct {
		auth.RosterEntry
		Me bool
	}
	memberNewView struct {
		Username, Err string
		Access        accessForm
	}
	memberView struct {
		M                                       auth.RosterEntry
		Me, Added                               bool
		Access                                  accessForm
		SetupURL, Done, Err, LinkErr, CreatedBy string
		Expires                                 db.Time
	}
)

func memberHref(id int64) string { return "/settings/members/" + i64(id) }
func maskSetupURL(u string) string {
	if i := strings.LastIndex(u, "/"); i >= 0 {
		return u[:i+1] + "•••"
	}
	return "•••"
}

func parseGrant(c *echo.Context) (access.Grant, error) {
	var g access.Grant
	for _, a := range access.Areas() {
		if raw := c.FormValue("level." + string(a)); raw != "" {
			l, err := access.ParseLevel(a, raw)
			if err != nil {
				return g, echo.NewHTTPError(http.StatusBadRequest, err.Error())
			}
			g = g.With(a, l)
		}
	}
	return g, nil
}

func memberErr(err error) (string, map[access.Area]bool) {
	if k := errKey(err, errMap{auth.ErrWrongCredentials, "members.err.password"}, errMap{auth.ErrUsernameTaken, "members.err.taken"},
		errMap{auth.ErrUsernameLength, "members.err.username"}, errMap{auth.ErrOwnAccess, "members.err.own"}, errMap{auth.ErrLastSettingsManager, "members.err.last"}); k != "" {
		return k, nil
	}
	var ov *auth.OverreachError
	if errors.As(err, &ov) {
		over := make(map[access.Area]bool, len(ov.Areas))
		for _, a := range ov.Areas {
			over[a] = true
		}
		return "members.err.above", over
	}
	return "", nil
}

func memberAuthErr(err error) error {
	return pick(errors.Is(err, auth.ErrNotAllowed), access.Forbidden(access.Settings), web.NotFound(err, auth.ErrNoMember))
}

func (h *handler) membersPage(c *echo.Context) error {
	ctx := c.Request().Context()
	roster, err := h.Auth.Roster(ctx)
	if err != nil {
		return err
	}
	me := web.FromContext(ctx).Member.ID
	var in, removed []memberRow
	for _, r := range roster {
		if row := (memberRow{RosterEntry: r, Me: r.ID == me}); r.Removed() {
			removed = append(removed, row)
		} else {
			in = append(in, row)
		}
	}
	return web.Render(c, http.StatusOK, membersPage(h.setShell(c, i18n.T(ctx, "settings.members")), h.SettingsPages, in, removed, c.QueryParam("removed")))
}

func (h *handler) memberNewPage(c *echo.Context) error {
	ctx, q := c.Request().Context(), web.FromContext(c.Request().Context())
	return web.Render(c, http.StatusOK, memberNewPage(h.setShell(c, i18n.T(ctx, "members.new")), h.SettingsPages,
		memberNewView{Access: accessForm{Grant: access.PresetViewer.Grant().Within(q.Grant), Mine: q.Grant}}))
}

func (h *handler) memberAdd(c *echo.Context) error {
	ctx, q := c.Request().Context(), web.FromContext(c.Request().Context())
	g, err := parseGrant(c)
	if err != nil {
		return err
	}
	v := memberNewView{Username: c.FormValue("username"), Access: accessForm{Grant: g, Mine: q.Grant}}
	id, _, err := h.Auth.AddMember(ctx, *q.Session, c.FormValue("password"), v.Username, g)
	if err == nil {
		return web.Redirect(c, memberHref(id)+"?added=1")
	}
	if key, over := memberErr(err); key != "" {
		v.Err, v.Access.Errs = key, over
		return web.Render(c, http.StatusUnprocessableEntity, memberNewPage(h.setShell(c, i18n.T(ctx, "members.new")), h.SettingsPages, v))
	}
	return memberAuthErr(err)
}

func (h *handler) memberPage(c *echo.Context, id int64) error {
	d := c.QueryParam("done")
	return h.renderMember(c, id, http.StatusOK, memberView{Added: c.QueryParam("added") == "1", Done: pick(d == "access" || d == "link", d, "")}, nil)
}

func (h *handler) renderMember(c *echo.Context, id int64, status int, v memberView, grant *access.Grant) error {
	ctx, q := c.Request().Context(), web.FromContext(c.Request().Context())
	roster, err := h.Auth.Roster(ctx)
	if err != nil {
		return err
	}
	i := slices.IndexFunc(roster, func(r auth.RosterEntry) bool { return r.ID == id })
	if i < 0 {
		return echo.ErrNotFound
	}
	v.M, v.Me, v.CreatedBy = roster[i], id == q.Member.ID, web.ActorName(ctx, roster[i].CreatedBy)
	g := v.M.Grant
	if grant != nil {
		g = *grant
	}
	v.Access = accessForm{Grant: g, From: v.M.Grant, Mine: q.Grant, Disabled: v.Me || v.M.Removed(), Errs: v.Access.Errs}
	if !v.M.Removed() && !v.M.SetUp() {
		token, expires, ok, err := h.Auth.SetupLinkToken(ctx, id)
		if err != nil {
			return err
		}
		v.Expires, v.SetupURL = expires, pick(ok, h.Cfg.BaseURL.JoinPath("setup", token).String(), "")
		web.NoStore(c)
	}
	return web.Render(c, status, memberPage(h.setShell(c, v.M.Username), h.SettingsPages, v))
}

func (h *handler) memberAccess(c *echo.Context, id int64) error {
	g, err := parseGrant(c)
	if err != nil {
		return err
	}
	ctx := c.Request().Context()
	err = h.Auth.SetAccess(ctx, web.FromContext(ctx).Member.ID, id, g)
	if key, over := memberErr(err); key != "" {
		return h.renderMember(c, id, http.StatusUnprocessableEntity, memberView{Err: key, Access: accessForm{Errs: over}}, &g)
	}
	return redirectErr(c, memberHref(id)+"?done=access", memberAuthErr(err))
}

func (h *handler) memberSetupLink(c *echo.Context, id int64) error {
	ctx := c.Request().Context()
	switch _, err := h.Auth.NewSetupLink(ctx, *web.FromContext(ctx).Session, c.FormValue("password"), id); {
	case err == nil, errors.Is(err, auth.ErrAlreadySetUp):
		return web.Redirect(c, memberHref(id)+pick(err == nil, "?done=link", ""))
	case errors.Is(err, auth.ErrWrongCredentials):
		return h.renderMember(c, id, http.StatusUnprocessableEntity, memberView{LinkErr: "members.err.password"}, nil)
	default:
		return memberAuthErr(err)
	}
}

func (h *handler) memberRemove(c *echo.Context, id int64) error {
	ctx := c.Request().Context()
	r, err := h.Auth.RemoveMember(ctx, web.FromContext(ctx).Member.ID, id)
	if errors.Is(err, auth.ErrLastSettingsManager) {
		return h.renderMember(c, id, http.StatusConflict, memberView{Err: "members.err.last_remove"}, nil)
	}
	return redirectErr(c, "/settings/members?"+url.Values{"removed": {r.Username}}.Encode(), memberAuthErr(err))
}

func (h *handler) setupPage(c *echo.Context) error { return h.renderSetup(c, http.StatusOK, "") }

func (h *handler) renderSetup(c *echo.Context, status int, errKey string) error {
	ctx, token := c.Request().Context(), c.Param("token")
	web.NoStore(c)
	inv, err := h.Auth.SetupLink(ctx, token)
	if errors.Is(err, auth.ErrSetupLink) {
		return web.Render(c, http.StatusNotFound, ui.SetupGone())
	}
	if err != nil {
		return err
	}
	if q := web.FromContext(ctx); q.Member != nil {
		return web.Render(c, http.StatusConflict, ui.Setup(ui.SetupView{Username: inv.Username, SignedIn: q.Member.Username}))
	}
	return web.Render(c, status, ui.Setup(ui.SetupView{Token: token, Username: inv.Username, Err: errKey}))
}

func (h *handler) setupPost(c *echo.Context) error {
	ctx := c.Request().Context()
	if web.FromContext(ctx).Member != nil {
		return h.renderSetup(c, http.StatusConflict, "")
	}
	pw := c.FormValue("password")
	if pw != c.FormValue("again") {
		return h.renderSetup(c, http.StatusUnprocessableEntity, "settings.password.mismatch")
	}
	res, err := h.Auth.CompleteSetup(ctx, c.Param("token"), pw, i18n.From(ctx).Lang, c.RealIP(), c.Request().UserAgent())
	if err == nil {
		return h.finishSignIn(c, res.Session, "/")
	}
	if errors.Is(err, auth.ErrSetupLink) {
		return web.Render(c, http.StatusNotFound, ui.SetupGone())
	}
	if key := passwordErrKey(err); key != "" {
		return h.renderSetup(c, http.StatusUnprocessableEntity, key)
	}
	return err
}
