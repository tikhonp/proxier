// Package agent hands a Shadowrocket config's base config to a coding agent
// through /agent/v1/shadowrocket. Hidden values never leave Proxier (mask.go).
package agent

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jmoiron/sqlx"
	"github.com/labstack/echo/v5"
	"github.com/tikhonp/proxier/internal/modules/routing/shadowrocket"
	"github.com/tikhonp/proxier/internal/modules/routing/store"
	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/agentapi"
	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/vault"
)

const (
	JobType     = "routing.shadowrocket_agent_sessions"
	APIPrefix   = "/agent/v1/shadowrocket"
	maxBody     = 2 * shadowrocket.MaxBase
	defaultNote = "saved by an agent"
)

var (
	ErrNotFound  = agentapi.ErrNotFound
	ErrNotOpen   = agentapi.ErrNotOpen
	ErrNoProblem = agentapi.ErrNoProblem
	ErrBadAgent  = agentapi.ErrBadAgent
)

type Deps struct {
	DB           *db.DB
	Events       *events.Catalog
	Vault        *vault.Vault
	Shadowrocket *shadowrocket.Service
	Log          *slog.Logger
	BaseURL      string
	Now          func() time.Time
}

type Service struct {
	Deps
	*agentapi.Manager
}

type Open struct {
	ConfigID       int64
	Problem, Agent string
	For            time.Duration
}

type Opened = agentapi.Opened

type PromptData struct {
	Agent, Config, Problem, BaseURL, Token string
	Expires                                time.Time
}

func New(d Deps) *Service {
	if d.Now == nil {
		d.Now = time.Now
	}
	if d.Log == nil {
		d.Log = slog.Default()
	}
	return &Service{Deps: d, Manager: agentapi.NewManager(agentapi.Spec{
		Table: "routing_shadowrocket_agent_sessions", TargetCol: "config_id",
		OpenedEvent: "routing.shadowrocket_agent_session_opened", ClosedEvent: "routing.shadowrocket_agent_session_closed",
		JobType: JobType, CoalescingKey: "shadowrocket_agent_sessions",
		MaxBody: maxBody, Subject: shadowrocket.Subject, StampTime: true,
		DB: d.DB, Events: d.Events, Vault: d.Vault, Log: d.Log, Now: d.Now,
	})}
}

func (s *Service) OpenSession(ctx context.Context, o Open, actor string) (Opened, error) {
	problem, dur, err := agentapi.ValidateOpen(o.Problem, o.Agent, o.For)
	if err != nil {
		return Opened{}, err
	}
	cfg, err := s.Shadowrocket.Get(ctx, o.ConfigID, access.All)
	if errors.Is(err, shadowrocket.ErrNotFound) {
		return Opened{}, ErrNotFound
	}
	if err != nil {
		return Opened{}, err
	}
	id, token, expires, err := s.Manager.Open(ctx, agentapi.OpenInput{TargetID: o.ConfigID, Problem: problem, Agent: o.Agent, For: dur}, actor)
	if err != nil {
		return Opened{}, err
	}
	return Opened{
		SessionID: id, Token: token, ExpiresAt: expires,
		Prompt: Prompt(PromptData{Agent: o.Agent, Config: cfg.File(), Problem: problem, BaseURL: s.BaseURL, Token: token, Expires: expires}),
	}, nil
}

func Prompt(d PromptData) string {
	var b strings.Builder
	agentapi.WritePromptHeader(&b, agentapi.PromptHeader{
		Agent: d.Agent, What: "the base config of one of its hosted Shadowrocket configs to change",
		Task:    fmt.Sprintf("change the base config of the Shadowrocket config %q", d.Config),
		Problem: d.Problem, APIURL: strings.TrimRight(d.BaseURL, "/") + APIPrefix,
		Token: d.Token, Scope: "this one base config", Expires: d.Expires,
	})
	fmt.Fprintf(&b, `## The config

The base config is a hand-written Shadowrocket config (`+"`[General]`"+`, `+"`[Rule]`"+`, `+"`[Host]`"+`, `+"`[URL Rewrite]`"+`, `+"`[MITM]`"+` and so on). An iPhone subscribes to its URL. On every fetch Proxier copies the base byte for byte and inserts the rules of a routing list into `+"`[Rule]`"+`: before its first `+"`FINAL,`"+` line, or at the end of the section followed by `+"`FINAL,DIRECT`"+`. The base must keep its `+"`[Rule]`"+` section. Do not write those inserted rules into the base: `+"`GET /output`"+` shows what the phone gets with them.

## API

| Request | Does |
|---|---|
| `+"`GET /context`"+` | The problem, the config's name, routing list, rule policy and base version, the check of the base and where its hidden values are. Start here. |
| `+"`GET /base`"+` | The whole base config as text, with its `+"`ETag`"+`. |
| `+"`PUT /base`"+` | Replace the base config (the request body is the whole file). Send `+"`If-Match: <the ETag>`"+`. A stale ETag gets `+"`412`"+`: read again and redo the edit. Add `+"`?note=`"+` (at most 200 characters) to say what the version changes. The answer has the new ETag and the check. |
| `+"`POST /base/check`"+` | Check the saved base (empty body), or the base in the body without saving it: what a save would refuse, and where Proxier inserts its rules. |
| `+"`GET /output`"+` | What the phone gets now: the saved base with the routing list's rules inserted. |

Every save changes the ETag. The base is at most 256 KiB of UTF-8 text, at most 60 requests a minute and 600 in all. A `+"`401`"+` with "session ended" means the access is over.

## Rules

- Work only through this API. You cannot change the config's routing list, policy or URL, or touch anything else, and you must not try.
- **Every save is live.** It becomes the next base version, and the phone gets it on its next refresh. Save only a base you have checked; the owner can restore an older version.
- Secret values are never visible: every `+"`[Proxy]`"+` line's value and `+"`[MITM]`"+`'s `+"`ca-p12`"+` and `+"`ca-passphrase`"+` read as `+"`%s`"+`. Leave that value as it is, under the same key in the same section, and Proxier keeps the real one; do not try to recover it.
- Edit the smallest thing that fixes the problem. Keep what the owner did not ask you to change, comments and line order included.
- The config must stay valid for Shadowrocket. You cannot run it on the phone; reason carefully about Shadowrocket's syntax.
- Finish by saying what you changed and why, the versions you saved, and anything that still needs the owner's attention.
`, Masked)
	return b.String()
}

// ---- HTTP API ---------------------------------------------------------------

func (s *Service) Routes(g *echo.Group) {
	a := g.Group(APIPrefix, s.Auth)
	a.GET("/context", s.getContext)
	a.GET("/base", s.getBase)
	a.PUT("/base", s.putBase)
	a.POST("/base/check", s.checkBase)
	a.GET("/output", s.getOutput)
}

func (s *Service) current(c *echo.Context) (shadowrocket.Config, shadowrocket.Version, error) {
	ctx, id := c.Request().Context(), agentapi.SessionFrom(c).TargetID
	cfg, err := s.Shadowrocket.Get(ctx, id, access.All)
	if err != nil {
		return cfg, shadowrocket.Version{}, err
	}
	v, err := s.Shadowrocket.Version(ctx, id, 0)
	return cfg, v, err
}

func (s *Service) gone(c *echo.Context, err error) error {
	if errors.Is(err, shadowrocket.ErrNotFound) || errors.Is(err, shadowrocket.ErrNoVersion) {
		return agentapi.Ended(c)
	}
	s.Log.Error("shadowrocket agent: reading the config", "error", err)
	return agentapi.Fail(c, http.StatusInternalServerError, "internal error")
}

type checkJSON struct {
	OK          bool     `json:"ok"`
	Errors      []string `json:"errors"`
	Bytes       int      `json:"bytes"`
	Lines       int      `json:"lines"`
	RuleSection int      `json:"rule_section_line"`
	Final       int      `json:"final_line"`
	InsertAt    string   `json:"rules_inserted"`
	Hidden      []Spot   `json:"hidden"`
}

func check(body string) checkJSON {
	out := checkJSON{Errors: []string{}, Hidden: Spots(body), Bytes: len(body), Lines: strings.Count(body, "\n")}
	if body != "" && !strings.HasSuffix(body, "\n") {
		out.Lines++
	}
	if out.Hidden == nil {
		out.Hidden = []Spot{}
	}
	if err := shadowrocket.Validate([]byte(body)); err != nil {
		out.Errors = append(out.Errors, strings.TrimPrefix(err.Error(), "shadowrocket: "))
	}
	if body == "" {
		out.Errors = append(out.Errors, "the base config is empty")
	}
	out.OK = len(out.Errors) == 0
	p := shadowrocket.Where([]byte(maskBody(body)))
	out.RuleSection, out.Final = p.Rule, p.Final
	switch {
	case p.Rule == 0:
		out.InsertAt = "nowhere: there is no [Rule] section"
	case p.Before == 0:
		out.InsertAt = "after the last line"
	default:
		out.InsertAt = "before line " + strconv.Itoa(p.Before)
	}
	if p.Rule > 0 && p.Final == 0 {
		out.InsertAt += ", followed by FINAL,DIRECT"
	}
	return out
}

func (s *Service) getContext(c *echo.Context) error {
	sess := agentapi.SessionFrom(c)
	cfg, v, err := s.current(c)
	if err != nil {
		return s.gone(c, err)
	}
	return c.JSON(http.StatusOK, map[string]any{
		"problem": sess.Problem, "agent": sess.Agent, "expires_at": sess.ExpiresAt.Time, "masked_value": Masked, "check": check(v.Content),
		"config": map[string]any{"name": cfg.Name, "file": cfg.File(), "routing_list": cfg.List, "rule_policy": cfg.Policy, "rules_inserted": cfg.Rules, "enabled": cfg.Enabled, "base_version": v.Number},
		"links":  map[string]any{"base": APIPrefix + "/base", "check": APIPrefix + "/base/check", "output": APIPrefix + "/output"},
	})
}

func (s *Service) getBase(c *echo.Context) error {
	_, v, err := s.current(c)
	if err != nil {
		return s.gone(c, err)
	}
	c.Response().Header().Set("ETag", agentapi.ETag(v.Number))
	return c.Blob(http.StatusOK, "text/plain; charset=utf-8", []byte(maskBody(v.Content)))
}

func (s *Service) getOutput(c *echo.Context) error {
	_, v, err := s.current(c)
	if err != nil {
		return s.gone(c, err)
	}
	out, err := s.Shadowrocket.OutputOf(c.Request().Context(), agentapi.SessionFrom(c).TargetID, maskBody(v.Content))
	if err != nil {
		return s.gone(c, err)
	}
	return c.Blob(http.StatusOK, "text/plain; charset=utf-8", out)
}

func readBody(c *echo.Context, stored string) (string, bool, error) {
	raw, err := agentapi.ReadBody(c, "the request body is too large")
	if err != nil {
		return "", false, err
	}
	s := string(raw)
	if first, _, _ := strings.Cut(stored, "\n"); strings.HasSuffix(first, "\r") && !strings.Contains(s, "\r") {
		s = strings.ReplaceAll(s, "\n", "\r\n")
	}
	body, err := unmask(s, stored)
	if err != nil {
		return "", false, agentapi.Fail(c, http.StatusUnprocessableEntity,
			err.Error()+": keep "+Masked+" only where the base you read had it, under the same key in the same section")
	}
	return body, true, nil
}

func (s *Service) putBase(c *echo.Context) error {
	ctx, sess := c.Request().Context(), agentapi.SessionFrom(c)
	_, v, err := s.current(c)
	if err != nil {
		return s.gone(c, err)
	}
	if ok, err := agentapi.RequireIfMatch(c, agentapi.ETag(v.Number), "send If-Match with the base's ETag", "the base config changed"); !ok {
		return err
	}
	body, ok, err := readBody(c, v.Content)
	if !ok {
		return err
	}
	if body == "" {
		return agentapi.Fail(c, http.StatusUnprocessableEntity, "the base config is empty")
	}
	note := strings.TrimSpace(c.QueryParam("note"))
	if note == "" {
		note = defaultNote
	}
	if utf8.RuneCountInString(note) > shadowrocket.MaxNote {
		return agentapi.Fail(c, http.StatusUnprocessableEntity, "the note is over 200 characters")
	}
	changed := false
	n, _, err := s.Shadowrocket.SaveBaseIn(ctx, sess.TargetID, access.All, v.Number, body, note, events.AgentActor(sess.ID), func(tx *sqlx.Tx, ch bool) error {
		if err := s.StillOpen(ctx, tx, sess); err != nil {
			return err
		}
		changed = ch
		if ch {
			return s.AddSave(ctx, tx, sess.ID)
		}
		return nil
	})
	switch {
	case errors.Is(err, shadowrocket.ErrBaseChanged):
		return agentapi.Fail(c, http.StatusPreconditionFailed, "the base config changed")
	case errors.Is(err, agentapi.ErrSessionEnded), errors.Is(err, shadowrocket.ErrNotFound):
		return agentapi.Ended(c)
	case errors.As(err, new(store.FieldErrors)):
		msg := "the base config is refused"
		if errs := check(body).Errors; len(errs) > 0 {
			msg = errs[0]
		}
		return agentapi.Fail(c, http.StatusUnprocessableEntity, msg)
	case err != nil:
		s.Log.Error("shadowrocket agent: saving the base", "error", err)
		return agentapi.Fail(c, http.StatusInternalServerError, "internal error")
	}
	tag := agentapi.ETag(n)
	c.Response().Header().Set("ETag", tag)
	return c.JSON(http.StatusOK, map[string]any{"version": n, "etag": tag, "changed": changed, "check": check(body)})
}

func (s *Service) checkBase(c *echo.Context) error {
	_, v, err := s.current(c)
	if err != nil {
		return s.gone(c, err)
	}
	body, ok, err := readBody(c, v.Content)
	if !ok {
		return err
	}
	saved := body == ""
	if saved {
		body = v.Content
	}
	return c.JSON(http.StatusOK, map[string]any{"version": v.Number, "saved": saved, "check": check(body)})
}
