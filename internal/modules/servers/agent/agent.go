// Package agent hands a template draft to a coding agent
// (docs/processes/servers/template-authoring.md).
package agent

import (
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jmoiron/sqlx"
	"github.com/labstack/echo/v5"
	"github.com/tikhonp/proxier/internal/modules/servers/finding"
	"github.com/tikhonp/proxier/internal/modules/servers/manifest"
	"github.com/tikhonp/proxier/internal/modules/servers/render"
	"github.com/tikhonp/proxier/internal/modules/servers/store"
	"github.com/tikhonp/proxier/internal/modules/servers/templates"
	"github.com/tikhonp/proxier/internal/platform/agentapi"
	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/jobs"
	"github.com/tikhonp/proxier/internal/platform/vault"
)

//go:embed manifest.md
var ManifestDocs string

const (
	JobType          = "servers.agent_sessions"
	apiPrefix        = "/agent/v1"
	maxBody          = templates.MaxFileBytes
	maxLogLines      = 300
	maxLogBytes      = 64 << 10
	maxFailedOffered = 10
)

var (
	ErrNoDraft   = templates.ErrNoDraft
	ErrNotFound  = store.ErrNotFound
	ErrNotOpen   = agentapi.ErrNotOpen
	ErrNoProblem = agentapi.ErrNoProblem
	ErrBadAgent  = agentapi.ErrBadAgent
	ErrBadJob    = errors.New("that job does not belong to a server of this template")
	ErrBadServer = errors.New("that server is not an active server of this template")
)

type (
	Deps struct {
		DB        *db.DB
		Events    *events.Catalog
		Vault     *vault.Vault
		Templates *templates.Service
		Jobs      *jobs.System
		Log       *slog.Logger
		BaseURL   string
		Preview   func(ctx context.Context, serverID int64) (func(m *manifest.Manifest, slug string) (render.Context, error), error)
	}
	Service struct {
		Deps
		*agentapi.Manager
	}
	Open struct {
		TemplateID, JobID          int64
		Problem, Agent             string
		For                        time.Duration
		IncludeReport, IncludeDiff bool
		ServerIDs                  []int64
	}
	Opened         = agentapi.Opened
	ReportSnapshot struct {
		At       time.Time         `json:"at"`
		Errors   int               `json:"errors"`
		Warnings int               `json:"warnings"`
		Findings []finding.Finding `json:"findings"`
	}
	JobSnapshot struct {
		ID        int64    `json:"id"`
		Type      string   `json:"type"`
		Server    string   `json:"server"`
		State     string   `json:"state"`
		ErrorStep string   `json:"error_step,omitempty"`
		Error     string   `json:"error,omitempty"`
		Truncated bool     `json:"truncated,omitempty"`
		Log       []string `json:"log"`
	}
	Context struct {
		Report  *ReportSnapshot   `json:"report,omitempty"`
		Job     *JobSnapshot      `json:"job,omitempty"`
		Servers []store.ServerRef `json:"servers,omitempty"`
		Diff    bool              `json:"diff,omitempty"`
	}
	FailedJob struct {
		ID                            int64
		Type, ServerName, Step, Error string
		At                            time.Time
	}
	PromptData struct {
		Agent, Template, Problem, BaseURL, Token string
		Expires                                  time.Time
		Context                                  Context
		BasedOn                                  int
	}
)

func New(d Deps) *Service {
	return &Service{
		Deps: d,
		Manager: agentapi.NewManager(agentapi.Spec{
			Table: "servers_agent_sessions", TargetCol: "template_id", HasContext: true, HasValidations: true,
			OpenedEvent: "template.agent_session_opened", ClosedEvent: "template.agent_session_closed",
			JobType: JobType, CoalescingKey: "agent_sessions", MaxBody: maxBody,
			Subject: func(id int64) events.Subject { return events.Subject{Type: "template", ID: fmt.Sprint(id)} },
			DB:      d.DB, Events: d.Events, Vault: d.Vault, Log: d.Log, Now: time.Now,
		}),
	}
}

func ContextOf(sess agentapi.Session) (c Context) {
	_ = json.Unmarshal([]byte(sess.Context), &c)
	return
}

func serverNames(svs []store.ServerRef) []string {
	out := make([]string, len(svs))
	for i, sv := range svs {
		out[i] = sv.Name
	}
	return out
}

func nonNilFindings(fs []finding.Finding) []finding.Finding {
	if fs == nil {
		return []finding.Finding{}
	}
	return fs
}

func (s *Service) FailedJobs(ctx context.Context, templateID int64) (out []FailedJob, err error) {
	all, err := store.ListServers(ctx, s.DB.R)
	if err != nil {
		return nil, err
	}
	for _, sv := range all {
		if sv.TemplateID != templateID {
			continue
		}
		js, err := s.Jobs.List(ctx, jobs.Filter{States: []jobs.State{jobs.Failed}, Subject: store.ServerSubject(sv.ID), Limit: 3})
		if err != nil {
			return nil, err
		}
		for _, j := range js {
			out = append(out, FailedJob{ID: j.ID, Type: j.Type, ServerName: sv.Name, Step: j.ErrorStep, Error: j.Error, At: j.FinishedAt.Time})
		}
	}
	slices.SortFunc(out, func(a, b FailedJob) int { return b.At.Compare(a.At) })
	return out[:min(len(out), maxFailedOffered)], nil
}

func (s *Service) OpenSession(ctx context.Context, o Open, actor string) (Opened, error) {
	problem, dur, err := agentapi.ValidateOpen(o.Problem, o.Agent, o.For)
	if err != nil {
		return Opened{}, err
	}
	t, err := store.GetTemplate(ctx, s.DB.R, o.TemplateID)
	if err != nil {
		return Opened{}, err
	}
	draft, err := s.Templates.Draft(ctx, o.TemplateID)
	if err != nil {
		return Opened{}, err
	}
	c, err := s.buildContext(ctx, o)
	if err != nil {
		return Opened{}, err
	}
	raw, _ := json.Marshal(c)
	summary := map[string]any{"report": c.Report != nil, "diff": c.Diff, "servers": serverNames(c.Servers)}
	if c.Job != nil {
		summary["job"] = c.Job.ID
	}
	id, token, expires, err := s.Open(ctx, agentapi.OpenInput{
		TargetID: o.TemplateID, Problem: problem, Agent: o.Agent, For: dur, ContextJSON: string(raw),
		OpenedPayload: func(_ int64, exp db.Time) map[string]any {
			return map[string]any{"expires_at": exp.Format(db.TimeLayout), "agent": o.Agent, "context": summary}
		},
	}, actor)
	if err != nil {
		return Opened{}, err
	}
	return Opened{
		SessionID: id, Token: token, ExpiresAt: expires,
		Prompt: Prompt(PromptData{Agent: o.Agent, Template: t.Name, Problem: problem, BaseURL: s.BaseURL, Token: token, Expires: expires, Context: c, BasedOn: draft.BasedOn}),
	}, nil
}

func (s *Service) buildContext(ctx context.Context, o Open) (Context, error) {
	c := Context{Diff: o.IncludeDiff}
	if o.IncludeReport {
		r, err := s.Templates.Report(ctx, o.TemplateID)
		if err != nil {
			return c, err
		}
		c.Report = &ReportSnapshot{At: s.Now().UTC(), Errors: len(r.Errors()), Warnings: len(r.Warnings()), Findings: nonNilFindings(r.Findings)}
	}
	if o.JobID > 0 {
		j, err := s.jobSnapshot(ctx, o.TemplateID, o.JobID)
		if err != nil {
			return c, err
		}
		c.Job = &j
	}
	seen := map[int64]bool{}
	for _, id := range o.ServerIDs {
		if seen[id] {
			continue
		}
		seen[id] = true
		sv, err := store.GetServer(ctx, s.DB.R, id)
		if err != nil || sv.TemplateID != o.TemplateID || sv.State != "active" || sv.Retiring() {
			return c, ErrBadServer
		}
		c.Servers = append(c.Servers, store.ServerRef{ID: sv.ID, Name: sv.Name})
	}
	return c, nil
}

func (s *Service) jobSnapshot(ctx context.Context, templateID, jobID int64) (JobSnapshot, error) {
	j, err := s.Jobs.Job(ctx, jobID)
	var sid int64
	if err != nil || j.Subject.Type != "server" {
		return JobSnapshot{}, ErrBadJob
	}
	if _, err := fmt.Sscan(j.Subject.ID, &sid); err != nil {
		return JobSnapshot{}, ErrBadJob
	}
	sv, err := store.GetServer(ctx, s.DB.R, sid)
	if err != nil || sv.TemplateID != templateID {
		return JobSnapshot{}, ErrBadJob
	}
	lines, err := s.Jobs.LogTail(ctx, jobID, maxLogLines)
	if err != nil {
		return JobSnapshot{}, err
	}
	snap := JobSnapshot{ID: j.ID, Type: j.Type, Server: sv.Name, State: string(j.State), ErrorStep: j.ErrorStep, Error: j.Error, Truncated: j.LogLines > len(lines), Log: []string{}}
	size := 0
	for i := len(lines) - 1; i >= 0; i-- {
		text := strings.TrimRight(lines[i].Text, "\n")
		if lines[i].Step != "" {
			text = "[" + lines[i].Step + "] " + text
		}
		if size += len(text) + 1; size > maxLogBytes {
			snap.Truncated = true
			break
		}
		snap.Log = append(snap.Log, text)
	}
	slices.Reverse(snap.Log)
	return snap, nil
}

func (s *Service) Revoke(ctx context.Context, sessionID int64, actor string) error {
	if err := s.Manager.Revoke(ctx, 0, sessionID, actor); errors.Is(err, agentapi.ErrNotFound) {
		return store.ErrNotFound
	} else {
		return err
	}
}
func (s *Service) CloseForDraft(ctx context.Context, tx *sqlx.Tx, templateID int64, reason, actor string) error {
	return s.CloseForTarget(ctx, tx, templateID, reason, actor)
}
func (s *Service) Current(ctx context.Context, templateID int64) (agentapi.Session, error) {
	sess, err := s.Manager.Current(ctx, templateID)
	if errors.Is(err, agentapi.ErrNotFound) {
		return agentapi.Session{}, store.ErrNotFound
	}
	return sess, err
}

// --- HTTP API

func (s *Service) Routes(g *echo.Group) {
	a := g.Group(apiPrefix, s.Auth)
	a.GET("/context", s.getContext)
	a.GET("/draft", s.getDraft)
	a.GET("/draft/files/*", s.getFile)
	a.PUT("/draft/files/*", func(c *echo.Context) error { return s.writeFile(c, false) })
	a.DELETE("/draft/files/*", func(c *echo.Context) error { return s.writeFile(c, true) })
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

func (s *Service) draftErr(c *echo.Context, op string, err error) error {
	switch {
	case errors.Is(err, templates.ErrDraftChanged):
		return agentapi.Fail(c, http.StatusPreconditionFailed, "the draft changed")
	case errors.Is(err, agentapi.ErrSessionEnded):
		return agentapi.Ended(c)
	case errors.Is(err, templates.ErrNoDraft):
		return agentapi.Fail(c, http.StatusConflict, "the template has no draft")
	default:
		s.Log.Error("agent: "+op, "error", err)
		return agentapi.Fail(c, http.StatusInternalServerError, "internal error")
	}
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
		"problem": sess.Problem, "agent": sess.Agent, "expires_at": sess.ExpiresAt.Time, "diff": nil,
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
			if f.Change == templates.Unchanged {
				continue
			}
			item := map[string]any{"path": f.Path, "change": f.Change}
			if f.Binary {
				item["binary"] = true
			}
			if f.Unified != "" {
				item["unified"] = f.Unified
			}
			diffs = append(diffs, item)
		}
		out["diff"] = diffs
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
	return c.JSON(http.StatusOK, map[string]any{"revision": d.Revision, "etag": tag, "based_on": d.BasedOn, "manifest": string(d.Files[manifest.Name]), "files": files})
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

func (s *Service) writeFile(c *echo.Context, remove bool) error {
	p := c.Param("*")
	if !templates.ValidPath(p) {
		return agentapi.Fail(c, http.StatusBadRequest, "bad path")
	}
	var body []byte
	if !remove {
		var ok bool
		var err error
		if body, ok, err = agentapi.ReadBody(c, "the file is over 1 MiB"); !ok {
			return err
		}
	}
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
	case exists && !agentapi.Matches(ifMatch, fileETag(d.Revision, old)), !exists && ifMatch != "":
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
		if err := s.StillOpen(ctx, tx, sess); err != nil || !changed {
			return err
		}
		return s.AddSave(ctx, tx, sess.ID)
	})
	if err != nil {
		return s.draftErr(c, "saving a file", err)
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
	if err != nil {
		return s.draftErr(c, "validating", err)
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
	ctx, sess, name := c.Request().Context(), agentapi.SessionFrom(c), c.QueryParam("server")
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
		return s.draftErr(c, "preview context", err)
	}
	pv, err := s.Templates.PreviewFor(ctx, sess.TargetID, d.Files, build)
	if err != nil {
		return s.draftErr(c, "preview", err)
	}
	files := make([]map[string]any, 0, len(pv.Files))
	for _, f := range pv.Files {
		item := map[string]any{"path": f.Path, "mode": strconv.FormatUint(uint64(f.Mode.Perm()), 8), "size": len(f.Content)}
		if utf8.Valid(f.Content) {
			if len(f.Content) > 0 {
				item["content"] = string(f.Content)
			}
		} else {
			item["binary"] = true
		}
		files = append(files, item)
	}
	c.Response().Header().Set("ETag", agentapi.ETag(d.Revision))
	return c.JSON(http.StatusOK, map[string]any{"server": name, "revision": d.Revision, "files": files, "findings": nonNilFindings(pv.Findings), "masked": true})
}

// --- prompt

const promptBody = `## API

| Request | Does |
|---|---|
| ` + "`GET /context`" + ` | The problem, the context the owner chose, the template's name and base version, links. Start here. |
| ` + "`GET /draft`" + ` | The manifest and the list of files with their ETags. |
| ` + "`GET /draft/files/{path}`" + ` | One file, with its ` + "`ETag`" + `. |
| ` + "`PUT /draft/files/{path}`" + ` | Write a file (the request body is the file). Send ` + "`If-Match: <the file's ETag>`" + ` to change a file, ` + "`If-None-Match: *`" + ` to create one. A stale ETag gets ` + "`412`" + `: read again and redo the edit. |
| ` + "`DELETE /draft/files/{path}`" + ` | Delete a file (` + "`If-Match`" + ` as above). |
| ` + "`POST /draft/validate`" + ` | Run every check on the saved draft and return the report. |
| ` + "`POST /draft/preview?server={name}`" + ` | Render the saved draft for one of the servers listed in ` + "`/context`" + `, secrets masked. |
| ` + "`GET /docs/manifest`" + ` | The manifest reference and the rendering rules. Read it before you edit ` + "`manifest.yaml`" + `. |

Every save changes the draft's revision and with it every file's ETag; read a file again after any write. Files are at most 1 MiB, the draft at most 10 MiB, at most 60 requests a minute and 600 in all. A ` + "`401`" + ` with "session ended" means the access is over.

## Rules

- Work only through this API. You cannot publish, discard, import, deploy or touch anything else, and you must not try.
- Secret values are never visible: generated values and secret parameters render as ` + "`•••`" + `, and job logs are redacted. Do not try to recover them.
- Edit the smallest thing that fixes the problem. Keep what the owner did not ask you to change, endpoint keys especially.
- Validate after your edits (` + "`POST /draft/validate`" + `) until the report has no errors, and preview if servers were offered.
- Never publish. The owner reviews the draft and publishes it.
- Finish by saying what you changed and why, file by file, and anything that still needs the owner's attention.
`

func Prompt(d PromptData) string {
	var b strings.Builder
	agentapi.WritePromptHeader(&b, agentapi.PromptHeader{
		Agent: d.Agent, What: "the draft of one of its server templates to fix",
		Task: fmt.Sprintf("fix the draft of the template %q", d.Template), Problem: d.Problem,
		APIURL: strings.TrimRight(d.BaseURL, "/") + apiPrefix, Token: d.Token, Scope: "this one draft", Expires: d.Expires,
	})
	b.WriteString(promptBody)
	if d.BasedOn > 0 {
		fmt.Fprintf(&b, "\nThe draft is based on version %d of the template.\n", d.BasedOn)
	}
	var offered []string
	if d.Context.Report != nil {
		offered = append(offered, "the validation report as it was when you were given the draft")
	}
	if d.Context.Job != nil {
		offered = append(offered, fmt.Sprintf("the log of the failed job #%d (redacted)", d.Context.Job.ID))
	}
	if len(d.Context.Servers) > 0 {
		offered = append(offered, "a preview for "+strings.Join(serverNames(d.Context.Servers), ", "))
	}
	if d.Context.Diff {
		offered = append(offered, "the diff against the base version")
	}
	if len(offered) > 0 {
		fmt.Fprintf(&b, "\n`GET /context` also holds: %s.\n", strings.Join(offered, "; "))
	}
	return b.String()
}
