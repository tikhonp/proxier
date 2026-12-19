// Package agent hands a router script's draft to a coding agent via /agent/v1/router-script.
package agent

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/labstack/echo/v5"
	"github.com/tikhonp/proxier/internal/modules/routerscripts/params"
	"github.com/tikhonp/proxier/internal/modules/routerscripts/scripts"
	"github.com/tikhonp/proxier/internal/platform/agentapi"
	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/i18n"
	"github.com/tikhonp/proxier/internal/platform/vault"
)

//go:embed parameters.md
var ParameterDocs string

const (
	JobType, APIPrefix, Masked = "routerscripts.agent_sessions", "/agent/v1/router-script", "MASKED-BY-PROXIER"
	maxBody                    = 2 * scripts.MaxBody
)

var (
	ErrNoDraft, ErrNotFound, ErrNotOpen = scripts.ErrNoDraft, agentapi.ErrNotFound, agentapi.ErrNotOpen
	ErrNoProblem, ErrBadAgent           = agentapi.ErrNoProblem, agentapi.ErrBadAgent
	ErrMaskLeft                         = errors.New("masked value with nothing to restore")
)

type (
	Session = agentapi.Session
	Opened  = agentapi.Opened
	Open    struct {
		ScriptID       int64
		Problem, Agent string
		For            time.Duration
		IncludeDiff    bool
	}
	Deps struct {
		DB      *db.DB
		Events  *events.Catalog
		Vault   *vault.Vault
		Scripts *scripts.Service
		I18n    *i18n.Catalog
		Log     *slog.Logger
		BaseURL string
		Now     func() time.Time
	}
	Service struct {
		Deps
		*agentapi.Manager
	}
)

func New(d Deps) *Service {
	return &Service{Deps: d, Manager: agentapi.NewManager(agentapi.Spec{
		Table: "rscripts_agent_sessions", TargetCol: "script_id", HasContext: true,
		OpenedEvent: "routerscript.agent_session_opened", ClosedEvent: "routerscript.agent_session_closed",
		JobType: JobType, CoalescingKey: "agent_sessions", MaxBody: maxBody, Subject: scripts.Subject, StampTime: true,
		DB: d.DB, Events: d.Events, Vault: d.Vault, Log: d.Log, Now: d.Now,
	})}
}
func Hidden(p params.Param) bool { return p.Default != "" && p.IsSecret() }
func setIf(m map[string]any, cond bool, k string, v any) {
	if cond {
		m[k] = v
	}
}
func jsonOr(c *echo.Context, err error, v any) error {
	if err != nil {
		return err
	}
	return c.JSON(200, v)
}
func maskBody(body string) string {
	raw := []byte(body)
	s, vals := params.Parse(raw), map[string]string{}
	for _, p := range s.Params {
		if Hidden(p) {
			vals[p.Name] = Masked
		}
	}
	out, err := params.FillParsed(raw, s, vals)
	if err != nil {
		panic(fmt.Sprintf("agent: masking: %v", err))
	}
	return string(out)
}
func unmask(posted, stored string) (string, error) {
	saved, raw := params.Parse([]byte(stored)), []byte(posted)
	cur, vals := params.Parse(raw), map[string]string{}
	for _, p := range cur.Params {
		if p.Default != Masked {
			continue
		}
		orig, ok := saved.Param(p.Name)
		if !ok || !Hidden(orig) {
			return "", fmt.Errorf("%w: %s", ErrMaskLeft, p.Name)
		}
		vals[p.Name] = orig.Default
	}
	out, err := params.FillParsed(raw, cur, vals)
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrMaskLeft, err)
	}
	return string(out), nil
}
func (s *Service) OpenSession(ctx context.Context, o Open, actor string) (Opened, error) {
	problem, dur, err := agentapi.ValidateOpen(o.Problem, o.Agent, o.For)
	var sc scripts.Script
	var draft scripts.Draft
	if err == nil {
		if sc, err = s.Scripts.Get(ctx, o.ScriptID); err == nil {
			draft, err = s.Scripts.Draft(ctx, o.ScriptID)
		}
	}
	if err != nil {
		return Opened{}, err
	}
	diff, raw := o.IncludeDiff && draft.BasedOn > 0, `{}`
	if diff {
		raw = `{"diff":true}`
	}
	id, token, expires, err := s.Open(ctx, agentapi.OpenInput{
		TargetID: o.ScriptID, Problem: problem, Agent: o.Agent, For: dur, ContextJSON: raw,
		OpenedPayload: func(id int64, exp db.Time) map[string]any {
			return map[string]any{"expires_at": exp.Format(db.TimeLayout), "agent": o.Agent, "context": map[string]any{"diff": diff}, "session": id}
		},
	}, actor)
	if err != nil {
		return Opened{}, err
	}
	var b strings.Builder
	agentapi.WritePromptHeader(&b, agentapi.PromptHeader{
		Agent: o.Agent, What: "the draft of one of its MikroTik router scripts to change",
		Task: fmt.Sprintf("change the draft of the router script %q", sc.Name), Problem: problem,
		APIURL: strings.TrimRight(s.BaseURL, "/") + APIPrefix, Token: token, Scope: "this one draft", Expires: expires,
	})
	fmt.Fprintf(&b, promptBody, Masked)
	if draft.BasedOn > 0 {
		fmt.Fprintf(&b, "\nThe draft is based on version %d of the script.\n", draft.BasedOn)
	}
	if diff {
		b.WriteString("\n`GET /context` also holds the diff against the base version.\n")
	}
	return Opened{SessionID: id, Token: token, ExpiresAt: expires, Prompt: b.String()}, nil
}
func (s *Service) Routes(g *echo.Group) {
	a := g.Group(APIPrefix, s.Auth)
	a.GET("/context", s.withDraft(s.getContext))
	a.GET("/draft", s.withDraft(func(c *echo.Context, _ Session, d scripts.Draft) error {
		c.Response().Header().Set("ETag", agentapi.ETag(d.Revision))
		return c.Blob(200, "text/plain; charset=utf-8", []byte(maskBody(d.Body)))
	}))
	a.PUT("/draft", s.withDraft(s.putDraft))
	a.POST("/draft/check", s.withDraft(s.checkDraft))
	a.GET("/docs/parameters", func(c *echo.Context) error { return c.Blob(200, "text/markdown; charset=utf-8", []byte(ParameterDocs)) })
}
func (s *Service) withDraft(fn func(*echo.Context, Session, scripts.Draft) error) echo.HandlerFunc {
	return func(c *echo.Context) error {
		sess := agentapi.SessionFrom(c)
		d, err := s.Scripts.Draft(c.Request().Context(), sess.TargetID)
		if err != nil {
			return agentapi.Fail(c, 409, "the script has no draft")
		}
		return fn(c, sess, d)
	}
}
func (s *Service) check(c *echo.Context, scriptID int64, body string, basedOn int) (map[string]any, error) {
	_, fs, err := s.Scripts.ReportFor(c.Request().Context(), scriptID, body, basedOn)
	if err != nil {
		return nil, err
	}
	shown, loc := params.Parse([]byte(maskBody(body))), s.I18n.Localizer(i18n.EN, nil)
	findings, ps, cs, nErr := []map[string]any{}, []map[string]any{}, []map[string]any{}, 0
	for _, f := range fs {
		m := map[string]any{"severity": f.Severity, "message": loc.T(f.Key, i18n.PlainArgs(f.Args))}
		setIf(m, f.Line != 0, "line", f.Line)
		findings = append(findings, m)
		if f.Severity == params.Error {
			nErr++
		}
	}
	for _, p := range shown.Params {
		m, an := map[string]any{"name": p.Name, "line": p.Line, "default": p.Default}, p.Annotations.Strings()
		setIf(m, p.Default == Masked && Hidden(p), "hidden", true)
		setIf(m, p.Description != "", "description", p.Description)
		setIf(m, len(an) > 0, "annotations", an)
		ps = append(ps, m)
	}
	vals := params.Eval(shown, nil)
	for _, cv := range shown.Computed {
		m := map[string]any{"name": cv.Name, "line": cv.Line, "expr": cv.Expr}
		setIf(m, vals[cv.Name] != "", "value", vals[cv.Name])
		cs = append(cs, m)
	}
	return map[string]any{"ok": nErr == 0, "errors": nErr, "warnings": len(fs) - nErr, "findings": findings, "parameters_block": shown.Block, "end_marker": shown.Ended, "parameters": ps, "computed": cs}, nil
}
func (s *Service) getContext(c *echo.Context, sess Session, d scripts.Draft) error {
	ctx := c.Request().Context()
	sc, err := s.Scripts.Get(ctx, sess.TargetID)
	if err != nil {
		return agentapi.Ended(c)
	}
	chk, err := s.check(c, sess.TargetID, d.Body, d.BasedOn)
	var scCtx struct{ Diff bool }
	_ = json.Unmarshal([]byte(sess.Context), &scCtx)
	var diff *string
	if err == nil && scCtx.Diff && d.BasedOn > 0 {
		var base scripts.Version
		if base, err = s.Scripts.Version(ctx, sess.TargetID, d.BasedOn); err == nil {
			str := ""
			if a, b := maskBody(base.Body), maskBody(d.Body); a != b {
				str = scripts.Unified(sc.Slug, strconv.Itoa(d.BasedOn), scripts.DraftRef, a, b)
			}
			diff = &str
		}
	}
	return jsonOr(c, err, map[string]any{
		"problem": sess.Problem, "agent": sess.Agent, "expires_at": sess.ExpiresAt.Time, "masked_value": Masked,
		"script": map[string]any{"name": sc.Name, "slug": sc.Slug, "base_version": d.BasedOn, "revision": d.Revision},
		"check":  chk, "diff": diff,
		"links": map[string]string{"draft": APIPrefix + "/draft", "check": APIPrefix + "/draft/check", "docs_parameters": APIPrefix + "/docs/parameters"},
	})
}
func readBody(c *echo.Context, stored string) (string, bool, error) {
	raw, err := agentapi.ReadBody(c, "the request body is too large")
	if err != nil || raw == nil {
		return "", false, err
	}
	body, err := unmask(scripts.Normalize(string(raw), stored), stored)
	if err != nil {
		return "", false, agentapi.Fail(c, 422, err.Error()+": keep "+Masked+" only where the draft you read had it, and keep the parameter's name and quotes")
	}
	return body, true, nil
}
func (s *Service) putDraft(c *echo.Context, sess Session, d scripts.Draft) error {
	ctx := c.Request().Context()
	if ok, err := agentapi.RequireIfMatch(c, agentapi.ETag(d.Revision), "send If-Match with the draft's ETag", "the draft changed"); !ok {
		return err
	}
	body, ok, err := readBody(c, d.Body)
	if !ok {
		return err
	}
	changed := false
	rev, err := s.Scripts.SaveDraftIn(ctx, sess.TargetID, d.Revision, body, events.AgentActor(sess.ID), func(tx *sqlx.Tx, ch bool) error {
		if err := s.StillOpen(ctx, tx, sess); err != nil {
			return err
		}
		if changed = ch; ch {
			return s.AddSave(ctx, tx, sess.ID)
		}
		return nil
	})
	var fe db.FieldErrors
	switch {
	case errors.Is(err, scripts.ErrDraftChanged):
		return agentapi.Fail(c, 412, "the draft changed")
	case errors.Is(err, agentapi.ErrSessionEnded):
		return agentapi.Ended(c)
	case errors.Is(err, scripts.ErrNoDraft):
		return agentapi.Fail(c, 409, "the script has no draft")
	case errors.As(err, &fe):
		return agentapi.Fail(c, 422, s.I18n.Localizer(i18n.EN, nil).T(fe["body"]))
	case err != nil:
		s.Log.Error("rscripts agent: saving the draft", "error", err)
		return agentapi.Fail(c, http.StatusInternalServerError, "internal error")
	}
	report, err := s.check(c, sess.TargetID, body, d.BasedOn)
	tag := agentapi.ETag(rev)
	if err == nil {
		c.Response().Header().Set("ETag", tag)
	}
	return jsonOr(c, err, map[string]any{"revision": rev, "etag": tag, "changed": changed, "check": report})
}
func (s *Service) checkDraft(c *echo.Context, sess Session, d scripts.Draft) error {
	body, ok, err := readBody(c, d.Body)
	if !ok {
		return err
	}
	saved := body == ""
	if saved {
		body = d.Body
	}
	report, err := s.check(c, sess.TargetID, body, d.BasedOn)
	return jsonOr(c, err, map[string]any{"revision": d.Revision, "saved": saved, "check": report})
}

const promptBody = `## The script

The draft is one RouterOS script (` + "`.rsc`" + `) that sets up a fresh MikroTik when it is imported. Its ` + "`PARAMETERS`" + ` block (` + "`:local`" + ` lines between ` + "`# PARAMETERS`" + ` and ` + "`# END PARAMETERS`" + `) holds the values Proxier fills in for each router; the comments above a ` + "`:local`" + ` line are its description and ` + "`# @…`" + ` annotations. Read ` + "`GET /docs/parameters`" + ` before you touch that block.

## API

| Request | Does |
|---|---|
| ` + "`GET /context`" + ` | The problem, the script's name and base version, the check of the draft and the context the owner chose. Start here. |
| ` + "`GET /draft`" + ` | The whole script as text, with its ` + "`ETag`" + `. |
| ` + "`PUT /draft`" + ` | Replace the script (the request body is the whole script). Send ` + "`If-Match: <the ETag>`" + `. A stale ETag gets ` + "`412`" + `: read again and redo the edit. The answer has the new ETag and the check. |
| ` + "`POST /draft/check`" + ` | Check the saved draft (empty body), or the script in the body without saving it: what publishing would refuse or warn about, and the parameters it reads. |
| ` + "`GET /docs/parameters`" + ` | The reference of the PARAMETERS block: literals, descriptions, groups, annotations, errors and warnings. |

Every save changes the ETag. The script is at most 512 KiB, at most 60 requests a minute and 600 in all. A ` + "`401`" + ` with "session ended" means the access is over.

## Rules

- Work only through this API. You cannot publish, discard, generate for a router, or touch anything else, and you must not try.
- Secret values are never visible: the defaults of ` + "`@secret`" + ` parameters and of the ` + "`@fill subscription-link`" + ` one read as ` + "`%s`" + `. Leave that value as it is, on the same parameter, and Proxier keeps the real one; do not try to recover it.
- Edit the smallest thing that fixes the problem. Keep what the owner did not ask you to change: parameter names especially, since routers and other parts of Proxier rely on them.
- The script must stay valid RouterOS that imports unchanged on the router. You cannot run it; reason carefully about RouterOS syntax and version.
- Check after your edits until the check has no errors. Mention every warning that remains.
- Never publish. The owner reviews the draft and publishes it.
- Finish by saying what you changed and why, and anything that still needs the owner's attention.
`
