package pages

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/labstack/echo/v5"
	"github.com/tikhonp/proxier/internal/modules/routerscripts/generations"
	"github.com/tikhonp/proxier/internal/modules/routerscripts/params"
	"github.com/tikhonp/proxier/internal/modules/routerscripts/scripts"
	"github.com/tikhonp/proxier/internal/modules/routerscripts/store"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/i18n"
	"github.com/tikhonp/proxier/internal/platform/ui"
	"github.com/tikhonp/proxier/internal/platform/web"
)

type panelProblem struct {
	Line      int
	Sev, Text string
}

type panelView struct {
	Live     bool
	ScriptID int64
	P        params.Script
	Vals     map[string]string
	Problems []panelProblem
}

func makePanel(ctx context.Context, p params.Script, fs []params.Finding, scriptID int64, live bool) panelView {
	return panelView{Live: live, ScriptID: scriptID, P: p, Vals: params.Eval(p, nil), Problems: toProblems(ctx, fs)}
}

func toProblems(ctx context.Context, fs []params.Finding) []panelProblem {
	out := make([]panelProblem, len(fs))
	for i, f := range fs {
		out[i] = panelProblem{f.Line, f.Severity, findingText(ctx, f)}
	}
	return out
}

func (h *handler) panel(c *echo.Context, s scripts.Script) error {
	ctx, basedOn := c.Request().Context(), 0
	if d, err := h.Scripts.Draft(ctx, s.ID); err == nil {
		basedOn = d.BasedOn
	} else if !errors.Is(err, scripts.ErrNoDraft) {
		return err
	}
	p, fs, err := h.Scripts.ReportFor(ctx, s.ID, c.FormValue("body"), basedOn)
	if err != nil {
		return err
	}
	return web.Render(c, http.StatusOK, paramsPanel(makePanel(ctx, p, fs, s.ID, true)))
}

type scriptView struct {
	S                             scripts.Script
	Line, Band, BandKind, BodyErr string
	Stale, Draft, CanGenerate     bool
	BasedOn, Revision, Next       int
	Body                          string
	Panel                         panelView
	Versions                      []scripts.Version
	Generations                   int
	GenRows                       []generations.Row
	Activity                      []ui.EventLine
	Agent                         *ui.AgentBandView
}

func (h *handler) page(c *echo.Context, s scripts.Script) error {
	ctx, v := c.Request().Context(), scriptView{S: s, BandKind: "pine"}
	switch q := c.QueryParam; {
	case q("created") == "1":
		v.Band = i18n.T(ctx, "scripts.band.created")
	case q("saved") == "1":
		v.Band = i18n.T(ctx, "scripts.band.saved")
	case q("published") != "":
		v.Band = i18n.T(ctx, "scripts.band.published", i18n.Args{"version": q("published")})
	case q("current") != "":
		v.Band = i18n.T(ctx, "scripts.band.current", i18n.Args{"version": q("current")})
	case q("discarded") == "1":
		v.Band = i18n.T(ctx, "scripts.band.discarded")
	case q("revoked") == "1":
		v.Band = i18n.T(ctx, "rscripts.agent.band.revoked")
	}
	if d, err := h.Scripts.Draft(ctx, s.ID); err == nil {
		v.Draft, v.BasedOn, v.Body, v.Revision = true, d.BasedOn, d.Body, d.Revision
	} else if !errors.Is(err, scripts.ErrNoDraft) {
		return err
	}
	return h.renderPage(c, http.StatusOK, v)
}

func (h *handler) renderPage(c *echo.Context, code int, v scriptView) error {
	ctx, s := c.Request().Context(), v.S
	var err error
	if v.Versions, err = h.Scripts.Versions(ctx, s.ID); err != nil {
		return err
	}
	v.Next = nextVersion(v.Versions)
	if v.Generations, err = h.Scripts.Generations(ctx, s.ID); err != nil {
		return err
	}
	if v.GenRows, err = h.Generations.OfScript(ctx, s.ID, scope(ctx)); err != nil {
		return err
	}
	v.CanGenerate = !s.Archived && s.Current > 0
	if v.Draft {
		p, fs, err := h.Scripts.ReportFor(ctx, s.ID, v.Body, v.BasedOn)
		if err != nil {
			return err
		}
		v.Panel = makePanel(ctx, p, fs, s.ID, true)
		if v.Agent, err = h.agentBand(c, s.ID); err != nil {
			return err
		}
	}
	v.Line = statusLine(ctx, s, v)
	v.Activity, err = web.RecentActivity(ctx, h.DB.R, scripts.Subject(s.ID), s.Name, 10, func(e events.Event, _ i18n.Args) (string, string) {
		if e.Type == "routerscript.archived" {
			if events.Bool(e.Payload, "archived") {
				return "scripts.event.archived", ""
			}
			return "scripts.event.unarchived", ""
		}
		return "", ""
	})
	if err != nil {
		return err
	}
	sh := h.shell(c, s.Name, ListPath)
	if v.Draft {
		sh.Scripts = []string{"js/editor.bundle.js"}
		sh.Keys = append(sh.Keys, ui.CodeKeys)
	}
	return web.Render(c, code, scriptPage(sh, v))
}

func genKind(draft bool) ui.ActionKind {
	if draft {
		return ui.Ordinary
	}
	return ui.Primary
}

func stateWord(ctx context.Context, state string) string {
	if state == "" {
		state = "none"
	}
	return i18n.T(ctx, "generations.router_state."+state)
}

var routerKinds = map[string]string{"awaiting": "unknown", "active": "ok", "paused": "paused", "removing": "gone", "removed": "gone"}

func routerStateKind(state string) string {
	if k := routerKinds[state]; k != "" {
		return k
	}
	return "off"
}

func statusLine(ctx context.Context, s scripts.Script, v scriptView) string {
	parts := []string{i18n.T(ctx, "scripts.no_version")}
	if s.Current > 0 {
		parts[0] = i18n.T(ctx, "scripts.line.current", i18n.Args{"version": itoa(s.Current)})
	}
	if v.Draft && v.BasedOn > 0 {
		parts = append(parts, i18n.T(ctx, "scripts.line.draft_based", i18n.Args{"version": itoa(v.BasedOn)}))
	} else if v.Draft {
		parts = append(parts, i18n.T(ctx, "scripts.line.draft"))
	}
	if s.Current > 0 {
		parts = append(parts, i18n.From(ctx).N("scripts.line.gens", int64(v.Generations)))
	}
	if s.Archived {
		parts = append(parts, i18n.T(ctx, "scripts.archived"))
	}
	return strings.Join(parts, " · ")
}

func (h *handler) edit(c *echo.Context, s scripts.Script) error {
	if _, err := h.Scripts.EditDraft(c.Request().Context(), s.ID, web.ActorOf(c)); err != nil {
		return web.NotFound(err, scripts.ErrNotFound, scripts.ErrNoVersion, scripts.ErrNoDraft)
	}
	return web.Redirect(c, ScriptHref(s.ID)+"#draft")
}

func (h *handler) saveDraft(c *echo.Context, s scripts.Script) error {
	ctx := c.Request().Context()
	d, err := h.Scripts.Draft(ctx, s.ID)
	if errors.Is(err, scripts.ErrNoDraft) {
		return web.Redirect(c, ScriptHref(s.ID))
	}
	if err != nil {
		return err
	}
	body, err := formBody(c, "body", d.Body)
	if err != nil {
		return err
	}
	rev, _ := strconv.Atoi(c.FormValue("revision"))
	_, err = h.Scripts.SaveDraft(ctx, s.ID, rev, body, web.ActorOf(c))
	v := scriptView{S: s, Draft: true, BasedOn: d.BasedOn, Body: body, Revision: rev}
	var fe store.FieldErrors
	switch {
	case errors.Is(err, scripts.ErrDraftChanged):
		v.Stale = true
		return h.renderPage(c, http.StatusConflict, v)
	case errors.As(err, &fe):
		v.BodyErr = i18n.T(ctx, fe["body"])
		return h.renderPage(c, http.StatusUnprocessableEntity, v)
	case err != nil:
		return err
	}
	if c.FormValue("next") == "publish" {
		return web.Redirect(c, ScriptHref(s.ID)+"/publish")
	}
	return web.Redirect(c, ScriptHref(s.ID)+"?saved=1#draft")
}

func (h *handler) discard(c *echo.Context, s scripts.Script) error {
	err := h.Scripts.DiscardDraft(c.Request().Context(), s.ID, web.ActorOf(c))
	if errors.Is(err, scripts.ErrNoVersion) {
		return echo.NewHTTPError(http.StatusConflict, "the script has no version")
	}
	if err != nil && !errors.Is(err, scripts.ErrNoDraft) {
		return err
	}
	return web.Redirect(c, ScriptHref(s.ID)+"?discarded=1")
}

type publishView struct {
	S                        scripts.Script
	Next, Revision           int
	Errors, Warnings         []panelProblem
	Notes, NotesErr          string
	Confirm, Unticked, Stale bool
	Generations              int
}

func (h *handler) renderPublish(c *echo.Context, code int, v publishView) error {
	ctx := c.Request().Context()
	vs, err := h.Scripts.Versions(ctx, v.S.ID)
	if err != nil {
		return err
	}
	v.Next = nextVersion(vs)
	if v.Generations, err = h.Scripts.Generations(ctx, v.S.ID); err != nil {
		return err
	}
	if !v.Stale {
		_, fs, err := h.Scripts.Report(ctx, v.S.ID)
		if err != nil {
			return err
		}
		errs, warns := params.SplitFindings(fs)
		v.Errors, v.Warnings = toProblems(ctx, errs), toProblems(ctx, warns)
	}
	title := i18n.T(ctx, "scripts.publish.title", i18n.Args{"version": itoa(v.Next)})
	return web.Render(c, code, publishPage(h.shell(c, title, ListPath), v, title))
}

func (h *handler) publishPage(c *echo.Context, s scripts.Script) error {
	d, err := h.Scripts.Draft(c.Request().Context(), s.ID)
	if errors.Is(err, scripts.ErrNoDraft) {
		return web.Redirect(c, ScriptHref(s.ID))
	}
	if err != nil {
		return err
	}
	return h.renderPublish(c, http.StatusOK, publishView{S: s, Revision: d.Revision})
}

func (h *handler) publish(c *echo.Context, s scripts.Script) error {
	ctx := c.Request().Context()
	rev, _ := strconv.Atoi(c.FormValue("revision"))
	v := publishView{S: s, Revision: rev, Notes: c.FormValue("notes"), Confirm: c.FormValue("confirm") == "1"}
	n, err := h.Scripts.Publish(ctx, s.ID, rev, v.Notes, v.Confirm, web.ActorOf(c))
	var pe *scripts.PublishError
	var fe store.FieldErrors
	switch {
	case errors.Is(err, scripts.ErrNoDraft):
		return web.Redirect(c, ScriptHref(s.ID))
	case errors.Is(err, scripts.ErrDraftChanged):
		v.Stale = true
		return h.renderPublish(c, http.StatusConflict, v)
	case errors.As(err, &pe):
		v.Unticked = !pe.Blocked
		return h.renderPublish(c, http.StatusUnprocessableEntity, v)
	case errors.As(err, &fe):
		v.NotesErr = i18n.T(ctx, fe["notes"])
		return h.renderPublish(c, http.StatusUnprocessableEntity, v)
	case err != nil:
		return err
	}
	return web.Redirect(c, ScriptHref(s.ID)+"?published="+itoa(n))
}
