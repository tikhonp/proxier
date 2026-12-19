// Package agent hands a template draft to a coding agent
// (docs/processes/servers/template-authoring.md).
package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/jmoiron/sqlx"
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

const (
	JobType          = "servers.agent_sessions"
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

type Deps struct {
	DB        *db.DB
	Events    *events.Catalog
	Vault     *vault.Vault
	Templates *templates.Service
	Jobs      *jobs.System
	Log       *slog.Logger
	BaseURL   string
	Preview   func(ctx context.Context, serverID int64) (func(m *manifest.Manifest, slug string) (render.Context, error), error)
}

type Service struct {
	Deps
	*agentapi.Manager
}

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

type Open struct {
	TemplateID                 int64
	Problem, Agent             string
	For                        time.Duration
	IncludeReport, IncludeDiff bool
	JobID                      int64
	ServerIDs                  []int64
}

type Opened = agentapi.Opened

type ReportSnapshot struct {
	At       time.Time         `json:"at"`
	Errors   int               `json:"errors"`
	Warnings int               `json:"warnings"`
	Findings []finding.Finding `json:"findings"`
}

type JobSnapshot struct {
	ID        int64    `json:"id"`
	Type      string   `json:"type"`
	Server    string   `json:"server"`
	State     string   `json:"state"`
	ErrorStep string   `json:"error_step,omitempty"`
	Error     string   `json:"error,omitempty"`
	Truncated bool     `json:"truncated,omitempty"`
	Log       []string `json:"log"`
}

type Context struct {
	Report  *ReportSnapshot   `json:"report,omitempty"`
	Job     *JobSnapshot      `json:"job,omitempty"`
	Servers []store.ServerRef `json:"servers,omitempty"`
	Diff    bool              `json:"diff,omitempty"`
}

func ContextOf(sess agentapi.Session) (c Context) {
	_ = json.Unmarshal([]byte(sess.Context), &c)
	return c
}

type FailedJob struct {
	ID                            int64
	Type, ServerName, Step, Error string
	At                            time.Time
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

func (s *Service) FailedJobs(ctx context.Context, templateID int64) ([]FailedJob, error) {
	all, err := store.ListServers(ctx, s.DB.R)
	if err != nil {
		return nil, err
	}
	var out []FailedJob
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
	if len(out) > maxFailedOffered {
		out = out[:maxFailedOffered]
	}
	return out, nil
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
		size += len(text) + 1
		if size > maxLogBytes {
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

// --- prompt

type PromptData struct {
	Agent, Template, Problem, BaseURL, Token string
	Expires                                  time.Time
	Context                                  Context
	BasedOn                                  int
}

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
