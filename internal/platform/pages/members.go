package pages

import (
	"errors"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/labstack/echo/v5"
	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/auth"
	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/i18n"
	"github.com/tikhonp/proxier/internal/platform/ui"
	"github.com/tikhonp/proxier/internal/platform/web"
)

func memberHref(id int64) string { return "/settings/members/" + strconv.FormatInt(id, 10) }

func (h *handler) setupURL(token string) string {
	return h.Cfg.BaseURL.JoinPath("setup", token).String()
}

func maskSetupURL(u string) string {
	if i := strings.LastIndex(u, "/"); i >= 0 {
		return u[:i+1] + "•••"
	}
	return "•••"
}

type accessForm struct {
	Grant, From, Mine access.Grant
	Disabled          bool
	Errs              map[access.Area]bool
}

func parseGrant(c *echo.Context) (access.Grant, error) {
	var g access.Grant
	for _, a := range access.Areas() {
		raw := c.FormValue("level." + string(a))
		if raw == "" {
			continue
		}
		l, err := access.ParseLevel(a, raw)
		if err != nil {
			return g, echo.NewHTTPError(http.StatusBadRequest, err.Error())
		}
		g = g.With(a, l)
	}
	return g, nil
}

func overreachErrs(err error) map[access.Area]bool {
	var over *auth.OverreachError
	if !errors.As(err, &over) {
		return nil
	}
	out := make(map[access.Area]bool, len(over.Areas))
	for _, a := range over.Areas {
		out[a] = true
	}
	return out
}

func memberAuthErr(err error) error {
	if errors.Is(err, auth.ErrNotAllowed) {
		return access.Forbidden(access.Settings)
	}
	return web.NotFound(err, auth.ErrNoMember)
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
		row := memberRow{RosterEntry: r, Me: r.ID == me}
		if r.Removed() {
			removed = append(removed, row)
		} else {
			in = append(in, row)
		}
	}
	s := h.shell(c, i18n.T(ctx, "settings.members"), "/settings")
	return web.Render(c, http.StatusOK, membersPage(s, h.SettingsPages, in, removed, c.QueryParam("removed")))
}

type memberNewView struct {
	Username string
	Access   accessForm
	Err      string // i18n key
}

func (h *handler) memberNewPage(c *echo.Context) error {
	q := web.FromContext(c.Request().Context())
	return h.renderMemberNew(c, http.StatusOK, memberNewView{Access: accessForm{Grant: access.PresetViewer.Grant().Within(q.Grant), Mine: q.Grant}})
}

func (h *handler) renderMemberNew(c *echo.Context, status int, v memberNewView) error {
	ctx := c.Request().Context()
	return web.Render(c, status, memberNewPage(h.shell(c, i18n.T(ctx, "members.new"), "/settings"), h.SettingsPages, v))
}

func (h *handler) memberAdd(c *echo.Context) error {
	ctx := c.Request().Context()
	q := web.FromContext(ctx)
	g, err := parseGrant(c)
	if err != nil {
		return err
	}
	v := memberNewView{Username: c.FormValue("username"), Access: accessForm{Grant: g, Mine: q.Grant}}
	id, _, err := h.Auth.AddMember(ctx, *q.Session, c.FormValue("password"), v.Username, g)
	switch {
	case err == nil:
		return web.Redirect(c, memberHref(id)+"?added=1")
	case errors.Is(err, auth.ErrWrongCredentials):
		v.Err = "members.err.password"
	case errors.Is(err, auth.ErrUsernameTaken):
		v.Err = "members.err.taken"
	case errors.Is(err, auth.ErrUsernameLength):
		v.Err = "members.err.username"
	case overreachErrs(err) != nil:
		v.Err, v.Access.Errs = "members.err.above", overreachErrs(err)
	default:
		return memberAuthErr(err)
	}
	return h.renderMemberNew(c, http.StatusUnprocessableEntity, v)
}

type memberRow struct {
	auth.RosterEntry
	Me bool
}

type memberView struct {
	M                                       auth.RosterEntry
	Me, Added                               bool
	Access                                  accessForm
	SetupURL, Done, Err, LinkErr, CreatedBy string
	Expires                                 db.Time
}

func (h *handler) memberPage(c *echo.Context) error {
	v := memberView{Added: c.QueryParam("added") == "1"}
	if d := c.QueryParam("done"); d == "access" || d == "link" {
		v.Done = d
	}
	return h.renderMember(c, http.StatusOK, v, nil)
}

func (h *handler) renderMember(c *echo.Context, status int, v memberView, grant *access.Grant) error {
	id, err := web.ParamID(c, "id")
	if err != nil {
		return err
	}
	ctx := c.Request().Context()
	q := web.FromContext(ctx)
	roster, err := h.Auth.Roster(ctx)
	if err != nil {
		return err
	}
	i := slices.IndexFunc(roster, func(r auth.RosterEntry) bool { return r.ID == id })
	if i < 0 {
		return echo.ErrNotFound
	}
	v.M = roster[i]
	v.Me = id == q.Member.ID
	v.CreatedBy = web.ActorName(ctx, v.M.CreatedBy)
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
		v.Expires = expires
		if ok {
			v.SetupURL = h.setupURL(token)
		}
		web.NoStore(c)
	}
	return web.Render(c, status, memberPage(h.shell(c, v.M.Username, "/settings"), h.SettingsPages, v))
}

func (h *handler) memberAccess(c *echo.Context) error {
	id, err := web.ParamID(c, "id")
	if err != nil {
		return err
	}
	g, err := parseGrant(c)
	if err != nil {
		return err
	}
	ctx := c.Request().Context()
	var v memberView
	switch err = h.Auth.SetAccess(ctx, web.FromContext(ctx).Member.ID, id, g); {
	case err == nil:
		return web.Redirect(c, memberHref(id)+"?done=access")
	case errors.Is(err, auth.ErrOwnAccess):
		v.Err = "members.err.own"
	case errors.Is(err, auth.ErrLastSettingsManager):
		v.Err = "members.err.last"
	case overreachErrs(err) != nil:
		v.Err, v.Access.Errs = "members.err.above", overreachErrs(err)
	default:
		return memberAuthErr(err)
	}
	return h.renderMember(c, http.StatusUnprocessableEntity, v, &g)
}

func (h *handler) memberSetupLink(c *echo.Context) error {
	id, err := web.ParamID(c, "id")
	if err != nil {
		return err
	}
	ctx := c.Request().Context()
	var v memberView
	switch _, err = h.Auth.NewSetupLink(ctx, *web.FromContext(ctx).Session, c.FormValue("password"), id); {
	case err == nil:
		return web.Redirect(c, memberHref(id)+"?done=link")
	case errors.Is(err, auth.ErrWrongCredentials):
		v.LinkErr = "members.err.password"
	case errors.Is(err, auth.ErrAlreadySetUp):
		return web.Redirect(c, memberHref(id))
	default:
		return memberAuthErr(err)
	}
	return h.renderMember(c, http.StatusUnprocessableEntity, v, nil)
}

func (h *handler) memberRemove(c *echo.Context) error {
	id, err := web.ParamID(c, "id")
	if err != nil {
		return err
	}
	ctx := c.Request().Context()
	r, err := h.Auth.RemoveMember(ctx, web.FromContext(ctx).Member.ID, id)
	switch {
	case err == nil:
		return web.Redirect(c, "/settings/members?"+url.Values{"removed": {r.Username}}.Encode())
	case errors.Is(err, auth.ErrLastSettingsManager):
		return h.renderMember(c, http.StatusConflict, memberView{Err: "members.err.last_remove"}, nil)
	default:
		return memberAuthErr(err)
	}
}

func (h *handler) setupPage(c *echo.Context) error {
	return h.renderSetup(c, http.StatusOK, "")
}

func (h *handler) renderSetup(c *echo.Context, status int, errKey string) error {
	ctx := c.Request().Context()
	web.NoStore(c)
	token := c.Param("token")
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
		web.SetSessionCookie(c, h.secure, res.Session)
		return web.Redirect(c, "/")
	}
	if errors.Is(err, auth.ErrSetupLink) {
		return web.Render(c, http.StatusNotFound, ui.SetupGone())
	}
	if key := passwordErrKey(err); key != "" {
		return h.renderSetup(c, http.StatusUnprocessableEntity, key)
	}
	return err
}
