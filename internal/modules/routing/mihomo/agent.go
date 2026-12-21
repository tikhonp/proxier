package mihomo

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/labstack/echo/v5"
	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/agentapi"
	"github.com/tikhonp/proxier/internal/platform/events"
)

const AgentPrefix = "/agent/v1/mihomo"

func newAgentManager(d Deps) *agentapi.Manager {
	return agentapi.NewManager(agentapi.Spec{
		Table: "routing_mihomo_agent_sessions", TargetCol: "template_id",
		OpenedEvent: "routing.mihomo_agent_session_opened", ClosedEvent: "routing.mihomo_agent_session_closed",
		JobType: "routing.mihomo_agent_sessions", CoalescingKey: "mihomo_agent_sessions",
		MaxBody: 2 * MaxTemplate, Subject: TemplateSubject, StampTime: true,
		DB: d.DB, Events: d.Events, Vault: d.Vault, Log: d.Log, Now: d.Now,
	})
}

func (s *Service) OpenAgent(ctx context.Context, t Template, problem, agent string, duration time.Duration, actor string) (agentapi.Opened, error) {
	problem, duration, err := agentapi.ValidateOpen(problem, agent, duration)
	if err != nil {
		return agentapi.Opened{}, err
	}
	v, err := s.TemplateVersion(ctx, t.ID, 0)
	if err != nil {
		return agentapi.Opened{}, err
	}
	if _, err = maskTemplate(v.Content); err != nil {
		return agentapi.Opened{}, err
	}
	id, token, expires, err := s.Agent.Open(ctx, agentapi.OpenInput{TargetID: t.ID, Problem: problem, Agent: agent, For: duration}, actor)
	if err != nil {
		return agentapi.Opened{}, err
	}
	var b strings.Builder
	agentapi.WritePromptHeader(&b, agentapi.PromptHeader{
		Agent: agent, What: "one shared Mihomo template to edit", Task: fmt.Sprintf("edit the Mihomo template %q", t.Name),
		Problem: problem, APIURL: s.base() + AgentPrefix, Token: token, Scope: "this one template", Expires: expires,
	})
	b.WriteString(`## Editing config.yaml

Every save is live. All configs using this template get the latest version on their next fetch. Work only through this API.

1. Start with GET /context for the current version and number of configs. GET /template returns the saved YAML and its ETag. GET /output previews it with example URLs.
2. Keep the placeholders in YAML strings. {{proxy_url}} supplies the subscription, {{rules_url}} and {{rules_yaml_url}} supply the text and YAML rule providers, and {{proxier_host}} supplies the Proxier hostname. Use each URL placeholder as the entire url field of the matching provider. Leave each MASKED-BY-PROXIER value in place. Keep the original URL of any provider with masked headers. After a save, read the template again before editing. Proxier masks new provider URLs and inline payloads.
3. POST /template/check with the proposed YAML, or an empty body to check the saved version. Proxier checks for a single non-empty UTF-8 YAML mapping of at most 256 KiB. It does not run Mihomo.
4. PUT /template with the complete checked YAML and If-Match set to the ETag. An optional ?note= describes the version in at most 200 characters. On 412 read the latest template and reapply your edit. A 401 ends the session. Limit requests to 60 per minute and 600 total.

Keep unrelated settings and comments. Report the version you saved, your changes and any checks the owner still needs to run.
`)
	return agentapi.Opened{SessionID: id, Token: token, ExpiresAt: expires, Prompt: b.String()}, nil
}

func (s *Service) AgentRoutes(g *echo.Group) {
	a := g.Group(AgentPrefix, s.Agent.Auth)
	a.GET("/context", s.agentRequest)
	a.GET("/template", s.agentRequest)
	a.GET("/output", s.agentRequest)
	a.POST("/template/check", s.agentRequest)
	a.PUT("/template", s.agentRequest)
}

func (s *Service) agentRequest(c *echo.Context) error {
	c.Response().Header().Set("Cache-Control", "no-store")
	ctx, sess := c.Request().Context(), agentapi.SessionFrom(c)
	t, err := s.GetTemplate(ctx, sess.TargetID, access.All)
	if err != nil {
		return s.agentError(c, err)
	}
	v, err := s.TemplateVersion(ctx, t.ID, t.Version)
	if err != nil {
		return s.agentError(c, err)
	}
	body, err := maskTemplate(v.Content)
	if err != nil {
		return s.agentError(c, err)
	}
	tag := agentapi.ETag(v.Number)
	switch c.Request().Method {
	case http.MethodGet:
		switch c.Path() {
		case AgentPrefix + "/context":
			return c.JSON(http.StatusOK, map[string]any{
				"problem": sess.Problem, "agent": sess.Agent, "expires_at": sess.ExpiresAt.Time,
				"template":     map[string]any{"name": t.Name, "version": v.Number, "configs": t.Configs},
				"masked_value": masked, "hidden": len(body.hidden),
			})
		case AgentPrefix + "/output":
			const host = "proxier.example"
			return c.Blob(http.StatusOK, "text/yaml; charset=utf-8", RenderConfig(body.visible, "https://"+host+"/s/example?format=mihomo", "https://"+host+"/r/example/rules.txt", "https://"+host+"/r/example/rules.yaml", host))
		default:
			c.Response().Header().Set("ETag", tag)
			return c.String(http.StatusOK, body.visible)
		}
	case http.MethodPut:
		if ok, err := agentapi.RequireIfMatch(c, tag, "send If-Match with the template's ETag", ErrTemplateChanged.Error()); !ok {
			return err
		}
	}
	raw, ok, err := agentapi.ReadBody(c, "the request body is too large")
	if !ok {
		return err
	}
	checkOnly := c.Request().Method == http.MethodPost
	saved := checkOnly && len(raw) == 0
	content := v.Content
	if !saved {
		content, err = body.restore(string(raw))
	}
	issues := []string{}
	if err != nil {
		issues = append(issues, err.Error())
	}
	check := map[string]any{"ok": err == nil, "errors": issues}
	if checkOnly {
		return c.JSON(http.StatusOK, map[string]any{"version": v.Number, "saved": saved, "check": check})
	}
	if err != nil {
		return agentapi.Fail(c, http.StatusUnprocessableEntity, err.Error())
	}
	note := cmp.Or(strings.TrimSpace(c.QueryParam("note")), "saved by an agent")
	if utf8.RuneCountInString(note) > MaxNote {
		return agentapi.Fail(c, http.StatusUnprocessableEntity, "the note is over 200 characters")
	}
	n, changed, err := s.saveTemplate(ctx, t.ID, access.All, v.Number, "", content, note, events.AgentActor(sess.ID), &sess)
	if err != nil {
		return s.agentError(c, err)
	}
	tag = agentapi.ETag(n)
	c.Response().Header().Set("ETag", tag)
	return c.JSON(http.StatusOK, map[string]any{"version": n, "etag": tag, "changed": changed, "check": check})
}

func (s *Service) agentError(c *echo.Context, err error) error {
	switch {
	case errors.Is(err, ErrTemplateNotFound), errors.Is(err, ErrNoVersion), errors.Is(err, agentapi.ErrSessionEnded), errors.Is(err, agentapi.ErrNotFound):
		return agentapi.Ended(c)
	case errors.Is(err, ErrTemplateChanged):
		return agentapi.Fail(c, http.StatusPreconditionFailed, err.Error())
	case errors.Is(err, ErrMask):
		return agentapi.Fail(c, http.StatusUnprocessableEntity, err.Error())
	}
	s.d.Log.Error("mihomo agent request", "error", err)
	return agentapi.Fail(c, http.StatusInternalServerError, "internal error")
}
