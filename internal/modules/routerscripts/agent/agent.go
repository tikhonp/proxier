// Package agent hands a router script's draft to a coding agent via /agent/v1/router-script.
package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/tikhonp/proxier/internal/modules/routerscripts/scripts"
	"github.com/tikhonp/proxier/internal/platform/agentapi"
	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/i18n"
	"github.com/tikhonp/proxier/internal/platform/vault"
)

const JobType = "routerscripts.agent_sessions"

var (
	ErrNoDraft   = scripts.ErrNoDraft
	ErrNotFound  = agentapi.ErrNotFound
	ErrNotOpen   = agentapi.ErrNotOpen
	ErrNoProblem = agentapi.ErrNoProblem
	ErrBadAgent  = agentapi.ErrBadAgent
)

type (
	Session = agentapi.Session
	Opened  = agentapi.Opened
)

type Deps struct {
	DB      *db.DB
	Events  *events.Catalog
	Vault   *vault.Vault
	Scripts *scripts.Service
	I18n    *i18n.Catalog
	Log     *slog.Logger
	BaseURL string
	Now     func() time.Time
}

type Service struct {
	Deps
	*agentapi.Manager
}

func New(d Deps) *Service {
	return &Service{
		Deps: d,
		Manager: agentapi.NewManager(agentapi.Spec{
			Table: "rscripts_agent_sessions", TargetCol: "script_id", HasContext: true,
			OpenedEvent: "routerscript.agent_session_opened", ClosedEvent: "routerscript.agent_session_closed",
			JobType: JobType, CoalescingKey: "agent_sessions", MaxBody: maxBody,
			Subject: scripts.Subject, StampTime: true,
			DB: d.DB, Events: d.Events, Vault: d.Vault, Log: d.Log, Now: d.Now,
		}),
	}
}

type Open struct {
	ScriptID       int64
	Problem, Agent string
	For            time.Duration
	IncludeDiff    bool
}

type sessContext struct {
	Diff bool `json:"diff,omitempty"`
}

func (s *Service) OpenSession(ctx context.Context, o Open, actor string) (Opened, error) {
	problem, dur, err := agentapi.ValidateOpen(o.Problem, o.Agent, o.For)
	if err != nil {
		return Opened{}, err
	}
	sc, err := s.Scripts.Get(ctx, o.ScriptID)
	if err != nil {
		return Opened{}, err
	}
	draft, err := s.Scripts.Draft(ctx, o.ScriptID)
	if err != nil {
		return Opened{}, err
	}
	diff := o.IncludeDiff && draft.BasedOn > 0
	raw, _ := json.Marshal(sessContext{Diff: diff})
	id, token, expires, err := s.Open(ctx, agentapi.OpenInput{
		TargetID: o.ScriptID, Problem: problem, Agent: o.Agent, For: dur, ContextJSON: string(raw),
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
