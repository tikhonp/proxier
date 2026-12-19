package pages

import (
	"errors"
	"net/http"
	"strings"

	"github.com/a-h/templ"
	"github.com/labstack/echo/v5"
	"github.com/tikhonp/proxier/internal/modules/routerscripts/agent"
	"github.com/tikhonp/proxier/internal/modules/routerscripts/params"
	"github.com/tikhonp/proxier/internal/modules/routerscripts/scripts"
	"github.com/tikhonp/proxier/internal/platform/agentapi"
	"github.com/tikhonp/proxier/internal/platform/i18n"
	"github.com/tikhonp/proxier/internal/platform/ui"
	"github.com/tikhonp/proxier/internal/platform/web"
)

func agentHref(id int64) string { return ScriptHref(id) + "/agent" }

func (h *handler) agentBand(c *echo.Context, scriptID int64) (*ui.AgentBandView, error) {
	ctx := c.Request().Context()
	sess, err := h.Agent.Current(ctx, scriptID)
	if errors.Is(err, agent.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &ui.AgentBandView{
		ID: sess.ID, Agent: sess.Agent, Problem: agentapi.FirstLine(sess.Problem, 120),
		CountsText:    i18n.T(ctx, "rscripts.agent.band.counts", i18n.Args{"saves": sess.Saves}),
		ActivityHref:  "/activity?module=routerscripts&actor=agent:" + i64(sess.ID),
		ChangesAction: "rs.agent_changes", RevokeAction: "rs.agent_revoke",
		RevokeHref: agentHref(scriptID) + "/" + i64(sess.ID) + "/revoke",
		RevokeBody: i18n.T(ctx, "agent.revoke.body"), ExpiresAt: sess.ExpiresAt.Time, CanRevoke: true,
	}, nil
}

type agentFormView struct {
	Form    ui.AgentFormView
	BasedOn int
	Hidden  string
	Diff    bool
}

func (h *handler) renderAgentForm(c *echo.Context, status int, s scripts.Script, problem, ag, dur, errMsg string, diff bool) error {
	ctx := c.Request().Context()
	t := func(k string, a ...i18n.Args) string { return i18n.T(ctx, k, a...) }
	d, err := h.Scripts.Draft(ctx, s.ID)
	if errors.Is(err, scripts.ErrNoDraft) {
		return web.Redirect(c, ScriptHref(s.ID))
	}
	if err != nil {
		return err
	}
	var hidden []string
	for _, p := range params.Parse([]byte(d.Body)).Params {
		if agent.Hidden(p) {
			hidden = append(hidden, p.Name)
		}
	}
	base := t("agent.no_base")
	if d.BasedOn > 0 {
		base = t("agent.based_on", i18n.Args{"v": d.BasedOn})
	}
	title := t("agent.title")
	return web.Render(c, status, agentFormPage(h.shell(c, title, ListPath), agentFormView{
		BasedOn: d.BasedOn, Hidden: strings.Join(hidden, ", "), Diff: diff,
		Form: ui.AgentFormView{
			Crumbs: rsCrumbs(ctx, s.ID, s.Name, t("agent.handoff.short")),
			Title:  title, Subtitle: s.Name + " · " + base + " · " + t("agent.for_whom"),
			Action: agentHref(s.ID), FormID: agentapi.NewFormID(),
			Problem: problem, ProblemHelp: t("agent.problem.help"), Agent: ag, For: dur, Error: errMsg,
			Can:          []string{t("rscripts.agent.can.1"), t("rscripts.agent.can.2"), t("rscripts.agent.can.3")},
			Cant:         []string{t("rscripts.agent.cant.1"), t("rscripts.agent.cant.2"), t("rscripts.agent.cant.3"), t("rscripts.agent.cant.4")},
			SubmitAction: "rs.agent_create", CancelHref: ScriptHref(s.ID) + "#draft",
		},
	}))
}

func (h *handler) agentOpen(c *echo.Context, s scripts.Script) error {
	ctx := c.Request().Context()
	title, crumbs := i18n.T(ctx, "agent.title"), rsCrumbs(ctx, s.ID, s.Name, i18n.T(ctx, "agent.handoff.short"))
	if fid := c.FormValue("form_id"); fid != "" && !h.forms.Take(fid) {
		return web.Render(c, http.StatusOK, ui.AgentResultPage(h.shell(c, title, ListPath), ui.AgentResultView{
			Crumbs: crumbs, Title: title, Repeated: true, AgainHref: agentHref(s.ID), AgainAction: "rs.agent_again",
		}))
	}
	problem, ag, dur, diff := c.FormValue("problem"), c.FormValue("agent"), c.FormValue("for"), c.FormValue("diff") == "1"
	opened, err := h.Agent.OpenSession(ctx, agent.Open{ScriptID: s.ID, Problem: problem, Agent: ag, For: agentapi.FormDuration(dur), IncludeDiff: diff}, web.ActorOf(c))
	if key := agentapi.FormErrorKey(err); key != "" {
		return h.renderAgentForm(c, http.StatusUnprocessableEntity, s, problem, ag, dur, i18n.T(ctx, key), diff)
	}
	if errors.Is(err, agent.ErrNoDraft) {
		return web.Redirect(c, ScriptHref(s.ID))
	}
	if err != nil {
		return web.NotFound(err, scripts.ErrNotFound, scripts.ErrNoVersion, scripts.ErrNoDraft)
	}
	return web.Render(c, http.StatusOK, ui.AgentResultPage(h.shell(c, title, ListPath), ui.AgentResultView{
		Crumbs: crumbs, Title: title, Masked: agentapi.Mask(opened.Prompt, opened.Token), Prompt: opened.Prompt, Size: agentapi.PromptSize(opened.Prompt),
		ExpiresKey: "agent.secret.expires", RevokeKey: "rscripts.agent.secret.revoke", CopyAction: "rs.agent_copy", ExpiresAt: opened.ExpiresAt,
		Links: []ui.AgentResultLink{{Href: ScriptHref(s.ID) + "#draft", Label: i18n.T(ctx, "rscripts.agent.to_editor"), Action: "rs.agent_to_draft"}},
	}))
}

func (h *handler) agentRevoke(c *echo.Context, s scripts.Script) error {
	sid, err := web.ParamID(c, "sid")
	if err != nil {
		return err
	}
	if err := h.Agent.Revoke(c.Request().Context(), s.ID, sid, web.ActorOf(c)); errors.Is(err, agent.ErrNotFound) {
		return echo.ErrNotFound
	} else if err != nil && !errors.Is(err, agent.ErrNotOpen) {
		return err
	}
	return web.Redirect(c, ScriptHref(s.ID)+"?revoked=1#draft")
}

func (h *handler) draftRevision(c *echo.Context, s scripts.Script) error {
	ctx := c.Request().Context()
	d, err := h.Scripts.Draft(ctx, s.ID)
	if err != nil {
		return web.Render(c, http.StatusOK, templ.NopComponent)
	}
	_, sessErr := h.Agent.Current(ctx, s.ID)
	if sessErr != nil && !errors.Is(sessErr, agent.ErrNotFound) {
		return sessErr
	}
	return web.Render(c, http.StatusOK, agentapi.PollResponse(
		d.Revision, web.QueryInt(c, "revision"), sessErr == nil,
		ui.DraftPoller(ScriptHref(s.ID)+"/draft/revision"),
		ui.DraftStaleBand(i18n.T(ctx, "rscripts.agent.stale.title"), i18n.T(ctx, "scripts.stale.body"),
			ScriptHref(s.ID)+"#draft", "rs.reload", i18n.T(ctx, "scripts.stale.reload"), "", false),
	))
}
