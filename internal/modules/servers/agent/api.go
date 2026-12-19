package agent

import (
	"crypto/sha256"
	_ "embed"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"unicode/utf8"

	"github.com/jmoiron/sqlx"
	"github.com/labstack/echo/v5"
	"github.com/tikhonp/proxier/internal/modules/servers/manifest"
	"github.com/tikhonp/proxier/internal/modules/servers/store"
	"github.com/tikhonp/proxier/internal/modules/servers/templates"
	"github.com/tikhonp/proxier/internal/platform/agentapi"
	"github.com/tikhonp/proxier/internal/platform/events"
)

//go:embed manifest.md
var ManifestDocs string

const (
	apiPrefix = "/agent/v1"
	maxBody   = templates.MaxFileBytes
)

func (s *Service) Routes(g *echo.Group) {
	a := g.Group(apiPrefix, s.Auth)
	a.GET("/context", s.getContext)
	a.GET("/draft", s.getDraft)
	a.GET("/draft/files/*", s.getFile)
	a.PUT("/draft/files/*", s.putFile)
	a.DELETE("/draft/files/*", s.deleteFile)
	a.POST("/draft/validate", s.validateDraft)
	a.POST("/draft/preview", s.previewDraft)
	a.GET("/docs/manifest", func(c *echo.Context) error {
		return c.Blob(http.StatusOK, "text/markdown; charset=utf-8", []byte(ManifestDocs))
	})
}

func fileETag(revision int, content []byte) string {
	sum := sha256.Sum256(content)
	return fmt.Sprintf(`"%d-%x"`, revision, sum[:8])
}

func (s *Service) draftOrFail(c *echo.Context, targetID int64) (templates.Draft, bool, error) {
	d, err := s.Templates.Draft(c.Request().Context(), targetID)
	if err != nil {
		return d, false, agentapi.Fail(c, http.StatusConflict, "the template has no draft")
	}
	return d, true, nil
}

func (s *Service) getContext(c *echo.Context) error {
	ctx, sess := c.Request().Context(), agentapi.SessionFrom(c)
	t, err := store.GetTemplate(ctx, s.DB.R, sess.TargetID)
	if err != nil {
		return agentapi.Ended(c)
	}
	d, ok, err := s.draftOrFail(c, sess.TargetID)
	if !ok {
		return err
	}
	cx := ContextOf(sess)
	out := map[string]any{
		"problem": sess.Problem, "agent": sess.Agent, "expires_at": sess.ExpiresAt.Time,
		"template": map[string]any{"name": t.Name, "slug": t.Slug, "base_version": d.BasedOn, "revision": d.Revision},
		"links":    map[string]string{"draft": apiPrefix + "/draft", "docs_manifest": apiPrefix + "/docs/manifest", "validate": apiPrefix + "/draft/validate"},
	}
	if cx.Report != nil {
		out["report"] = cx.Report
	}
	if cx.Job != nil {
		out["failed_job"] = cx.Job
	}
	if len(cx.Servers) > 0 {
		out["previews"] = serverNames(cx.Servers)
	}
	if cx.Diff {
		var base map[string][]byte
		if d.BasedOn > 0 {
			v, err := s.Templates.Version(ctx, sess.TargetID, d.BasedOn)
			if err != nil {
				return err
			}
			base = v.Files
		}
		diffs := []map[string]any{}
		for _, f := range templates.Diff(base, d.Files) {
			if f.Change != templates.Unchanged {
				item := map[string]any{"path": f.Path, "change": f.Change}
				if f.Binary {
					item["binary"] = true
				}
				if f.Unified != "" {
					item["unified"] = f.Unified
				}
				diffs = append(diffs, item)
			}
		}
		out["diff"] = diffs
	} else {
		out["diff"] = nil
	}
	return c.JSON(http.StatusOK, out)
}

func (s *Service) getDraft(c *echo.Context) error {
	d, ok, err := s.draftOrFail(c, agentapi.SessionFrom(c).TargetID)
	if !ok {
		return err
	}
	files := make([]map[string]any, 0, len(d.Files))
	for _, p := range slices.Sorted(maps.Keys(d.Files)) {
		files = append(files, map[string]any{"path": p, "size": len(d.Files[p]), "etag": fileETag(d.Revision, d.Files[p])})
	}
	tag := agentapi.ETag(d.Revision)
	c.Response().Header().Set("ETag", tag)
	return c.JSON(http.StatusOK, map[string]any{
		"revision": d.Revision, "etag": tag, "based_on": d.BasedOn,
		"manifest": string(d.Files[manifest.Name]), "files": files,
	})
}

func (s *Service) getFile(c *echo.Context) error {
	p := c.Param("*")
	d, ok, err := s.draftOrFail(c, agentapi.SessionFrom(c).TargetID)
	if !ok {
		return err
	}
	content, exists := d.Files[p]
	if !exists || !templates.ValidPath(p) {
		return agentapi.Fail(c, http.StatusNotFound, "no such file")
	}
	c.Response().Header().Set("ETag", fileETag(d.Revision, content))
	ct := "text/plain; charset=utf-8"
	if !utf8.Valid(content) {
		ct = "application/octet-stream"
	}
	return c.Blob(http.StatusOK, ct, content)
}

func (s *Service) putFile(c *echo.Context) error {
	p := c.Param("*")
	if !templates.ValidPath(p) {
		return agentapi.Fail(c, http.StatusBadRequest, "bad path")
	}
	body, err := agentapi.ReadBody(c, "the file is over 1 MiB")
	if err != nil {
		return err
	}
	return s.write(c, p, body, false)
}

func (s *Service) deleteFile(c *echo.Context) error {
	p := c.Param("*")
	if !templates.ValidPath(p) {
		return agentapi.Fail(c, http.StatusBadRequest, "bad path")
	}
	return s.write(c, p, nil, true)
}

func (s *Service) write(c *echo.Context, p string, body []byte, remove bool) error {
	ctx, sess := c.Request().Context(), agentapi.SessionFrom(c)
	d, ok, err := s.draftOrFail(c, sess.TargetID)
	if !ok {
		return err
	}
	old, exists := d.Files[p]
	if remove && !exists {
		return agentapi.Fail(c, http.StatusNotFound, "no such file")
	}
	ifMatch, ifNone := c.Request().Header.Get("If-Match"), c.Request().Header.Get("If-None-Match")
	switch {
	case exists && ifMatch == "":
		return agentapi.Fail(c, http.StatusPreconditionRequired, "send If-Match with the file's ETag")
	case exists && !agentapi.Matches(ifMatch, fileETag(d.Revision, old)):
		return agentapi.Fail(c, http.StatusPreconditionFailed, "the draft changed")
	case !exists && ifMatch != "":
		return agentapi.Fail(c, http.StatusPreconditionFailed, "the draft changed")
	case !exists && ifNone != "*":
		return agentapi.Fail(c, http.StatusPreconditionRequired, "the file does not exist: send If-None-Match: * to create it")
	}
	files := maps.Clone(d.Files)
	if remove {
		delete(files, p)
	} else {
		if !exists && len(files) >= templates.MaxImportFiles {
			return agentapi.Fail(c, http.StatusRequestEntityTooLarge, "the draft already has 500 files")
		}
		files[p] = body
		total := 0
		for _, b := range files {
			total += len(b)
		}
		if total > templates.MaxDraftBytes {
			return agentapi.Fail(c, http.StatusRequestEntityTooLarge, "the draft would be over 10 MiB")
		}
	}
	rev, err := s.Templates.SaveDraftIn(ctx, sess.TargetID, d.Revision, files, templates.ByAgent, events.AgentActor(sess.ID), func(tx *sqlx.Tx, changed bool) error {
		if err := s.StillOpen(ctx, tx, sess); err != nil {
			return err
		}
		if changed {
			return s.AddSave(ctx, tx, sess.ID)
		}
		return nil
	})
	switch {
	case errors.Is(err, templates.ErrDraftChanged):
		return agentapi.Fail(c, http.StatusPreconditionFailed, "the draft changed")
	case errors.Is(err, agentapi.ErrSessionEnded):
		return agentapi.Ended(c)
	case errors.Is(err, templates.ErrNoDraft):
		return agentapi.Fail(c, http.StatusConflict, "the template has no draft")
	case err != nil:
		s.Log.Error("agent: saving a file", "error", err)
		return agentapi.Fail(c, http.StatusInternalServerError, "internal error")
	}
	if remove {
		return c.JSON(http.StatusOK, map[string]any{"revision": rev, "path": p, "deleted": true})
	}
	tag := fileETag(rev, body)
	c.Response().Header().Set("ETag", tag)
	status := http.StatusOK
	if !exists {
		status = http.StatusCreated
	}
	return c.JSON(status, map[string]any{"revision": rev, "path": p, "etag": tag})
}

func (s *Service) validateDraft(c *echo.Context) error {
	ctx, sess := c.Request().Context(), agentapi.SessionFrom(c)
	report, err := s.Templates.ValidateDraftIn(ctx, sess.TargetID, templates.ByAgent, events.AgentActor(sess.ID), func(tx *sqlx.Tx) error {
		if err := s.StillOpen(ctx, tx, sess); err != nil {
			return err
		}
		return s.AddValidation(ctx, tx, sess.ID)
	})
	switch {
	case errors.Is(err, agentapi.ErrSessionEnded):
		return agentapi.Ended(c)
	case errors.Is(err, templates.ErrNoDraft):
		return agentapi.Fail(c, http.StatusConflict, "the template has no draft")
	case err != nil:
		s.Log.Error("agent: validating", "error", err)
		return agentapi.Fail(c, http.StatusInternalServerError, "internal error")
	}
	d, ok, err := s.draftOrFail(c, sess.TargetID)
	if !ok {
		return err
	}
	return c.JSON(http.StatusOK, map[string]any{
		"ok": report.OK(), "errors": len(report.Errors()), "warnings": len(report.Warnings()),
		"findings": nonNilFindings(report.Findings), "revision": d.Revision,
	})
}

func (s *Service) previewDraft(c *echo.Context) error {
	ctx, sess := c.Request().Context(), agentapi.SessionFrom(c)
	name := c.QueryParam("server")
	var id int64
	for _, sv := range ContextOf(sess).Servers {
		if sv.Name == name {
			id = sv.ID
			break
		}
	}
	if id == 0 {
		return agentapi.Fail(c, http.StatusForbidden, "this session may not preview that server")
	}
	if _, err := store.ServerOfTemplateByName(ctx, s.DB.R, sess.TargetID, name); err != nil {
		return agentapi.Fail(c, http.StatusConflict, "that server is no longer active")
	}
	d, ok, err := s.draftOrFail(c, sess.TargetID)
	if !ok {
		return err
	}
	build, err := s.Preview(ctx, id)
	if err != nil {
		s.Log.Error("agent: preview context", "error", err)
		return agentapi.Fail(c, http.StatusInternalServerError, "internal error")
	}
	pv, err := s.Templates.PreviewFor(ctx, sess.TargetID, d.Files, build)
	if err != nil {
		s.Log.Error("agent: preview", "error", err)
		return agentapi.Fail(c, http.StatusInternalServerError, "internal error")
	}
	files := make([]map[string]any, 0, len(pv.Files))
	for _, f := range pv.Files {
		item := map[string]any{"path": f.Path, "mode": strconv.FormatUint(uint64(f.Mode.Perm()), 8), "size": len(f.Content)}
		if utf8.Valid(f.Content) {
			item["content"] = string(f.Content)
		} else {
			item["binary"] = true
		}
		files = append(files, item)
	}
	c.Response().Header().Set("ETag", agentapi.ETag(d.Revision))
	return c.JSON(http.StatusOK, map[string]any{"server": name, "revision": d.Revision, "files": files, "findings": nonNilFindings(pv.Findings), "masked": true})
}
