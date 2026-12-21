package pages

import (
	"context"
	"errors"
	"net/http"
	"strconv"

	"github.com/a-h/templ"
	"github.com/labstack/echo/v5"
	"github.com/tikhonp/proxier/internal/modules/routing/mihomo"
	"github.com/tikhonp/proxier/internal/platform/agentapi"
	"github.com/tikhonp/proxier/internal/platform/ui"
	"github.com/tikhonp/proxier/internal/platform/web"
)

func mhAgentHref(id int64) string { return mihomoTplHref(id) + "/agent" }
func mhStaleBand(ctx context.Context, id int64) templ.Component {
	return ui.DraftStaleBand(tr(ctx, "mihomo.stale.title"), tr(ctx, "routing.stale.body"), mihomoTplHref(id)+"/edit", "mh.reload", tr(ctx, "routing.stale.reload"), "", false)
}

func (h *handler) mhAgentBand(ctx context.Context, t mihomo.Template) (*ui.AgentBandView, error) {
	sess, err := h.Mihomo.Agent.Current(ctx, t.ID)
	if errors.Is(err, agentapi.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &ui.AgentBandView{
		ID: sess.ID, Agent: sess.Agent, Problem: agentapi.FirstLine(sess.Problem, 120),
		CountsText:    tr(ctx, "routing.agent.band.counts", A{"saves": sess.Saves}),
		ActivityHref:  "/activity?subject=mihomo_template:" + i64(t.ID) + "&actor=agent:" + i64(sess.ID),
		ChangesAction: "mh.agent_changes", RevokeAction: "mh.agent_revoke",
		RevokeHref: mhAgentHref(t.ID) + "/" + i64(sess.ID) + "/revoke", RevokeBody: tr(ctx, "routing.agent.revoke.body"),
		ExpiresAt: sess.ExpiresAt.Time, CanRevoke: scope(ctx).Writes(t.OwnerID),
	}, nil
}

func (h *handler) mhAgentPoll(c *echo.Context, t mihomo.Template) error {
	ctx := c.Request().Context()
	_, err := h.Mihomo.Agent.Current(ctx, t.ID)
	if err != nil && !errors.Is(err, agentapi.ErrNotFound) {
		return err
	}
	return web.Render(c, http.StatusOK, agentapi.PollResponse(t.Version, web.QueryInt(c, "version"), err == nil, ui.DraftPoller(mihomoTplHref(t.ID)+"/version"), mhStaleBand(ctx, t.ID)))
}

func (h *handler) mhAgentRevoke(c *echo.Context, t mihomo.Template) (string, error) {
	sid, err := web.ParamID(c, "sid")
	if err == nil {
		err = h.Mihomo.Agent.Revoke(c.Request().Context(), t.ID, sid, web.ActorOf(c))
	}
	if errors.Is(err, agentapi.ErrNotOpen) {
		err = nil
	}
	return mihomoTplHref(t.ID) + "?revoked=1", web.NotFound(err, agentapi.ErrNotFound)
}

func (h *handler) mhAgent(c *echo.Context, t mihomo.Template) error {
	ctx := c.Request().Context()
	title := tr(ctx, "mihomo.agent.title")
	shell := h.shell(c, title, mihomoPath)
	crumbs := mihomoCrumbs(ctx, "templates", tr(ctx, "mihomo.templates"), mihomoTplPath, t.ID, t.Name, tr(ctx, "agent.handoff.short"))
	form := ui.AgentFormView{
		Crumbs: crumbs, Title: title, Subtitle: t.Name + " · v" + strconv.Itoa(t.Version) + " · " + trN(ctx, "mihomo.configs_n", t.Configs),
		Action: mhAgentHref(t.ID), FormID: agentapi.NewFormID(), Agent: "claude-code", For: "120",
		ProblemHelp: tr(ctx, "mihomo.agent.help"), LiveAlert: tr(ctx, "mihomo.agent.live"),
		SubmitAction: "mh.agent_create", CancelHref: mihomoTplHref(t.ID),
		Can:  []string{tr(ctx, "mihomo.agent.edit"), tr(ctx, "mihomo.agent.check")},
		Cant: []string{tr(ctx, "mihomo.agent.wiring"), tr(ctx, "mihomo.agent.urls")},
	}
	if c.Request().Method == http.MethodGet {
		return web.Render(c, http.StatusOK, mhAgentFormPage(shell, form))
	}
	res := ui.AgentResultView{Crumbs: crumbs, Title: title, AgainHref: form.Action, AgainAction: "mh.agent_again"}
	if fid := c.FormValue("form_id"); fid == "" || !h.forms.Take(fid) {
		res.Repeated = true
		return web.Render(c, http.StatusOK, ui.AgentResultPage(shell, res))
	}
	form.Problem, form.Agent, form.For = c.FormValue("problem"), c.FormValue("agent"), c.FormValue("for")
	opened, err := h.Mihomo.OpenAgent(ctx, t, form.Problem, form.Agent, agentapi.FormDuration(form.For), web.ActorOf(c))
	key := agentapi.FormErrorKey(err)
	if errors.Is(err, mihomo.ErrMask) {
		key = "mihomo.agent.mask_error"
	}
	if key != "" {
		form.Error = tr(ctx, key)
		return web.Render(c, http.StatusUnprocessableEntity, mhAgentFormPage(shell, form))
	}
	if err != nil {
		return web.NotFound(err, mihomo.ErrNoVersion)
	}
	web.NoStore(c)
	res.Masked, res.Prompt, res.Size = agentapi.Mask(opened.Prompt, opened.Token), opened.Prompt, agentapi.PromptSize(opened.Prompt)
	res.ExpiresAt, res.ExpiresKey, res.RevokeKey, res.CopyAction = opened.ExpiresAt, "mihomo.agent.expires", "mihomo.agent.revoke", "mh.agent_copy"
	res.Links = []ui.AgentResultLink{{Href: form.CancelHref, Label: tr(ctx, "mihomo.agent.back"), Action: "mh.agent_back"}}
	return web.Render(c, http.StatusOK, ui.AgentResultPage(shell, res))
}
