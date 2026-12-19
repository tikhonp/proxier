package agent

import (
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"

	"github.com/jmoiron/sqlx"
	"github.com/labstack/echo/v5"
	"github.com/tikhonp/proxier/internal/modules/routerscripts/params"
	"github.com/tikhonp/proxier/internal/modules/routerscripts/scripts"
	"github.com/tikhonp/proxier/internal/modules/routerscripts/store"
	"github.com/tikhonp/proxier/internal/platform/agentapi"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/i18n"
)

//go:embed parameters.md
var ParameterDocs string

const (
	APIPrefix = "/agent/v1/router-script"
	Masked    = "MASKED-BY-PROXIER"
	maxBody   = 2 * scripts.MaxBody
)

var ErrMaskLeft = errors.New("masked value with nothing to restore")

func Hidden(p params.Param) bool { return p.Default != "" && p.IsSecret() }

func maskBody(body string) string {
	raw := []byte(body)
	s, vals := params.Parse(raw), map[string]string{}
	for _, p := range s.Params {
		if Hidden(p) {
			vals[p.Name] = Masked
		}
	}
	if len(vals) == 0 {
		return body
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
		if orig, ok := saved.Param(p.Name); !ok || !Hidden(orig) {
			return "", fmt.Errorf("%w: %s", ErrMaskLeft, p.Name)
		} else {
			vals[p.Name] = orig.Default
		}
	}
	if len(vals) == 0 {
		return posted, nil
	}
	out, err := params.FillParsed(raw, cur, vals)
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrMaskLeft, err)
	}
	return string(out), nil
}

func (s *Service) Routes(g *echo.Group) {
	a := g.Group(APIPrefix, s.Auth)
	a.GET("/context", s.withDraft(s.getContext))
	a.GET("/draft", s.withDraft(s.getDraft))
	a.PUT("/draft", s.withDraft(s.putDraft))
	a.POST("/draft/check", s.withDraft(s.checkDraft))
	a.GET("/docs/parameters", func(c *echo.Context) error {
		return c.Blob(http.StatusOK, "text/markdown; charset=utf-8", []byte(ParameterDocs))
	})
}

func noDraft(c *echo.Context) error {
	return agentapi.Fail(c, http.StatusConflict, "the script has no draft")
}

func (s *Service) withDraft(fn func(*echo.Context, Session, scripts.Draft) error) echo.HandlerFunc {
	return func(c *echo.Context) error {
		sess := agentapi.SessionFrom(c)
		d, err := s.Scripts.Draft(c.Request().Context(), sess.TargetID)
		if err != nil {
			return noDraft(c)
		}
		return fn(c, sess, d)
	}
}

func (s *Service) check(c *echo.Context, scriptID int64, body string, basedOn int) (map[string]any, error) {
	_, fs, err := s.Scripts.ReportFor(c.Request().Context(), scriptID, body, basedOn)
	if err != nil {
		return nil, err
	}
	type finding struct {
		Line     int    `json:"line,omitempty"`
		Severity string `json:"severity"`
		Message  string `json:"message"`
	}
	type param struct {
		Name        string   `json:"name"`
		Line        int      `json:"line"`
		Default     string   `json:"default"`
		Hidden      bool     `json:"hidden,omitempty"`
		Description string   `json:"description,omitempty"`
		Annotations []string `json:"annotations,omitempty"`
	}
	type comp struct {
		Name  string `json:"name"`
		Line  int    `json:"line"`
		Expr  string `json:"expr"`
		Value string `json:"value,omitempty"`
	}
	shown, loc := params.Parse([]byte(maskBody(body))), s.I18n.Localizer(i18n.EN, nil)
	findings, ps, cs, nErr, nWarn := []finding{}, []param{}, []comp{}, 0, 0
	for _, f := range fs {
		findings = append(findings, finding{f.Line, f.Severity, loc.T(f.Key, i18n.PlainArgs(f.Args))})
		if f.Severity == params.Error {
			nErr++
		} else {
			nWarn++
		}
	}
	for _, p := range shown.Params {
		ps = append(ps, param{p.Name, p.Line, p.Default, p.Default == Masked && Hidden(p), p.Description, p.Annotations.Strings()})
	}
	vals := params.Eval(shown, nil)
	for _, cv := range shown.Computed {
		cs = append(cs, comp{cv.Name, cv.Line, cv.Expr, vals[cv.Name]})
	}
	return map[string]any{
		"ok": nErr == 0, "errors": nErr, "warnings": nWarn, "findings": findings,
		"parameters_block": shown.Block, "end_marker": shown.Ended, "parameters": ps, "computed": cs,
	}, nil
}

func (s *Service) getContext(c *echo.Context, sess Session, d scripts.Draft) error {
	ctx := c.Request().Context()
	sc, err := s.Scripts.Get(ctx, sess.TargetID)
	if err != nil {
		return agentapi.Ended(c)
	}
	chk, err := s.check(c, sess.TargetID, d.Body, d.BasedOn)
	if err != nil {
		return err
	}
	var scCtx sessContext
	_ = json.Unmarshal([]byte(sess.Context), &scCtx)
	var diff *string
	if scCtx.Diff && d.BasedOn > 0 {
		base, err := s.Scripts.Version(ctx, sess.TargetID, d.BasedOn)
		if err != nil {
			return err
		}
		str := ""
		if a, b := maskBody(base.Body), maskBody(d.Body); a != b {
			str = scripts.Unified(sc.Slug, strconv.Itoa(d.BasedOn), scripts.DraftRef, a, b)
		}
		diff = &str
	}
	return c.JSON(http.StatusOK, map[string]any{
		"problem": sess.Problem, "agent": sess.Agent, "expires_at": sess.ExpiresAt.Time, "masked_value": Masked,
		"script": map[string]any{"name": sc.Name, "slug": sc.Slug, "base_version": d.BasedOn, "revision": d.Revision},
		"check":  chk, "diff": diff,
		"links": map[string]string{"draft": APIPrefix + "/draft", "check": APIPrefix + "/draft/check", "docs_parameters": APIPrefix + "/docs/parameters"},
	})
}

func (s *Service) getDraft(c *echo.Context, _ Session, d scripts.Draft) error {
	c.Response().Header().Set("ETag", agentapi.ETag(d.Revision))
	return c.Blob(http.StatusOK, "text/plain; charset=utf-8", []byte(maskBody(d.Body)))
}

func readBody(c *echo.Context, stored string) (string, bool, error) {
	raw, err := agentapi.ReadBody(c, "the request body is too large")
	if err != nil || raw == nil {
		return "", false, err
	}
	body, err := unmask(scripts.Normalize(string(raw), stored), stored)
	if err != nil {
		return "", false, agentapi.Fail(c, http.StatusUnprocessableEntity,
			err.Error()+": keep "+Masked+" only where the draft you read had it, and keep the parameter's name and quotes")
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
	var fe store.FieldErrors
	switch {
	case errors.Is(err, scripts.ErrDraftChanged):
		return agentapi.Fail(c, http.StatusPreconditionFailed, "the draft changed")
	case errors.Is(err, agentapi.ErrSessionEnded):
		return agentapi.Ended(c)
	case errors.Is(err, scripts.ErrNoDraft):
		return noDraft(c)
	case errors.As(err, &fe):
		return agentapi.Fail(c, http.StatusUnprocessableEntity, s.I18n.Localizer(i18n.EN, nil).T(fe["body"]))
	case err != nil:
		s.Log.Error("rscripts agent: saving the draft", "error", err)
		return agentapi.Fail(c, http.StatusInternalServerError, "internal error")
	}
	report, err := s.check(c, sess.TargetID, body, d.BasedOn)
	if err != nil {
		return err
	}
	tag := agentapi.ETag(rev)
	c.Response().Header().Set("ETag", tag)
	return c.JSON(http.StatusOK, map[string]any{"revision": rev, "etag": tag, "changed": changed, "check": report})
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
	if err != nil {
		return err
	}
	return c.JSON(http.StatusOK, map[string]any{"revision": d.Revision, "saved": saved, "check": report})
}
