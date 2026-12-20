package agentapi

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/a-h/templ"
	"github.com/jmoiron/sqlx"
	"github.com/labstack/echo/v5"
	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/jobs"
	"github.com/tikhonp/proxier/internal/platform/vault"
)

var (
	ErrNotFound     = db.ErrNotFound
	ErrNotOpen      = errors.New("the session is not open")
	ErrNoProblem    = errors.New("say what the agent should do")
	ErrBadAgent     = errors.New("unknown agent")
	ErrSessionEnded = errors.New(SessionEnded)
)

const sessionKey = "agentSession"

// Session is one stored agent session row across any module's agent_sessions table.
type Session struct {
	ID          int64   `db:"id"`
	TargetID    int64   `db:"target_id"`
	TokenLookup []byte  `db:"token_lookup"`
	Problem     string  `db:"problem"`
	Context     string  `db:"context"`
	Agent       string  `db:"agent"`
	OpenedAt    db.Time `db:"opened_at"`
	ExpiresAt   db.Time `db:"expires_at"`
	ClosedAt    db.Time `db:"closed_at"`
	CloseReason string  `db:"close_reason"`
	Saves       int     `db:"saves"`
	Validations int     `db:"validations"`
	Requests    int     `db:"requests"`
	MinuteStart db.Time `db:"minute_start"`
	MinuteCount int     `db:"minute_count"`
}

// Open reports whether the session has not been closed.
func (s Session) Open() bool { return s.ClosedAt.IsZero() }

// Opened is the answer to opening a session. The token is shown once.
type Opened struct {
	SessionID int64
	Token     string
	Prompt    string
	ExpiresAt time.Time
}

// Spec configures a Manager for one module's agent session table and events.
type Spec struct {
	Table          string
	TargetCol      string
	HasContext     bool
	HasValidations bool
	OpenedEvent    string
	ClosedEvent    string
	JobType        string
	CoalescingKey  string
	MaxBody        int64
	Subject        func(targetID int64) events.Subject
	// StampOpenedTime puts the opened time explicitly on the opened/closed events.
	StampTime bool

	DB     *db.DB
	Events *events.Catalog
	Vault  *vault.Vault
	Log    *slog.Logger
	Now    func() time.Time
}

// Manager runs the shared session store, lifecycle, expiry schedule and Echo
// bearer-auth middleware for one module's agent API.
type Manager struct {
	Spec
	selectCols string
}

// NewManager builds a Manager for s.
func NewManager(s Spec) *Manager {
	ctxCol := "'' AS context"
	if s.HasContext {
		ctxCol = "context"
	}
	valCol := "0 AS validations"
	if s.HasValidations {
		valCol = "validations"
	}
	cols := fmt.Sprintf(
		`SELECT id, %s AS target_id, token_lookup, problem, %s, agent, opened_at, expires_at, closed_at,
		COALESCE(close_reason, '') AS close_reason, saves, %s, requests, minute_start, minute_count FROM %s`,
		s.TargetCol, ctxCol, valCol, s.Table,
	)
	return &Manager{Spec: s, selectCols: cols}
}

func (m *Manager) now() db.Time {
	if m.Now != nil {
		return db.At(m.Now())
	}
	return db.Now()
}

func (m *Manager) nowTime() time.Time {
	if m.Now != nil {
		return m.Now()
	}
	return time.Now()
}

// ByID returns one session.
func (m *Manager) ByID(ctx context.Context, q sqlx.QueryerContext, id int64) (Session, error) {
	return db.Get[Session](ctx, q, m.selectCols+` WHERE id = ?`, id)
}

// ByToken finds a session by vault.Lookup(token), closed ones too.
func (m *Manager) ByToken(ctx context.Context, q sqlx.QueryerContext, lookup []byte) (Session, error) {
	return db.Get[Session](ctx, q, m.selectCols+` WHERE token_lookup = ?`, lookup)
}

// OpenSessionOf returns the target's open session, ErrNotFound when none.
func (m *Manager) OpenSessionOf(ctx context.Context, q sqlx.QueryerContext, targetID int64) (Session, error) {
	return db.Get[Session](ctx, q, m.selectCols+` WHERE `+m.TargetCol+` = ? AND closed_at IS NULL`, targetID)
}

// Insert stores a new open session row.
func (m *Manager) Insert(ctx context.Context, x sqlx.ExtContext, s Session) (int64, error) {
	if m.HasContext {
		return db.Insert(ctx, x, `INSERT INTO `+m.Table+` (`+m.TargetCol+`, token_lookup, problem, context, agent, opened_at, expires_at)
			VALUES (?, ?, ?, ?, ?, ?, ?)`, s.TargetID, s.TokenLookup, s.Problem, s.Context, s.Agent, s.OpenedAt, s.ExpiresAt)
	}
	return db.Insert(ctx, x, `INSERT INTO `+m.Table+` (`+m.TargetCol+`, token_lookup, problem, agent, opened_at, expires_at)
		VALUES (?, ?, ?, ?, ?, ?)`, s.TargetID, s.TokenLookup, s.Problem, s.Agent, s.OpenedAt, s.ExpiresAt)
}

// SetRate stores a session's request counters.
func (m *Manager) SetRate(ctx context.Context, x sqlx.ExtContext, id int64, r Rate) error {
	return db.Exec(ctx, x, `UPDATE `+m.Table+` SET requests = ?, minute_start = ?, minute_count = ? WHERE id = ?`,
		r.Requests, r.MinuteStart, r.MinuteCount, id)
}

// AddSave increments saves on session id.
func (m *Manager) AddSave(ctx context.Context, x sqlx.ExtContext, id int64) error {
	return db.Exec(ctx, x, `UPDATE `+m.Table+` SET saves = saves + 1 WHERE id = ?`, id)
}

// AddValidation increments validations on session id.
func (m *Manager) AddValidation(ctx context.Context, x sqlx.ExtContext, id int64) error {
	return db.Exec(ctx, x, `UPDATE `+m.Table+` SET validations = validations + 1 WHERE id = ?`, id)
}

// OpenInput holds the validated fields for opening a session.
type OpenInput struct {
	TargetID      int64
	Problem       string
	Agent         string
	For           time.Duration
	ContextJSON   string
	OpenedPayload func(id int64, expires db.Time) map[string]any
}

// ValidateOpen normalises and validates problem, agent and duration.
func ValidateOpen(problem, agent string, d time.Duration) (string, time.Duration, error) {
	p, ok := Problem(problem)
	if !ok {
		return "", 0, ErrNoProblem
	}
	if !KnownAgent(agent) {
		return "", 0, ErrBadAgent
	}
	return p, Clamp(d), nil
}

// Open replaces any open session of in.TargetID, inserts the new session and
// records OpenedEvent in one transaction.
func (m *Manager) Open(ctx context.Context, in OpenInput, actor string) (id int64, token string, expires time.Time, err error) {
	token = NewToken()
	opened := m.now()
	exp := db.At(opened.Add(in.For))
	err = m.DB.Write(ctx, func(tx *sqlx.Tx) error {
		if old, err := m.OpenSessionOf(ctx, tx, in.TargetID); err == nil {
			reason := "replaced"
			if !old.ExpiresAt.After(opened.Time) {
				reason = "expired"
			}
			if err := m.Close(ctx, tx, old, reason, actor); err != nil {
				return err
			}
		} else if !errors.Is(err, ErrNotFound) {
			return err
		}
		id, err = m.Insert(ctx, tx, Session{
			TargetID: in.TargetID, TokenLookup: m.Vault.Lookup(token), Problem: in.Problem,
			Context: in.ContextJSON, Agent: in.Agent, OpenedAt: opened, ExpiresAt: exp,
		})
		if err != nil {
			return err
		}
		payload := map[string]any{"expires_at": exp.Format(db.TimeLayout), "agent": in.Agent, "session": id}
		if in.OpenedPayload != nil {
			payload = in.OpenedPayload(id, exp)
		}
		ev := events.Event{Type: m.OpenedEvent, Subject: m.Subject(in.TargetID), Actor: actor, Payload: payload}
		if m.StampTime {
			ev.Time = opened
		}
		_, err = m.Events.Record(ctx, tx, ev)
		return err
	})
	if err != nil {
		return 0, "", time.Time{}, err
	}
	return id, token, exp.Time, nil
}

// Close ends an open session in tx and records ClosedEvent.
func (m *Manager) Close(ctx context.Context, tx *sqlx.Tx, sess Session, reason, actor string) error {
	now := m.now()
	ok, err := db.ExecChanged(ctx, tx, `UPDATE `+m.Table+` SET closed_at = ?, close_reason = ? WHERE id = ? AND closed_at IS NULL`, now, reason, sess.ID)
	if err != nil || !ok {
		return err
	}
	ev := events.Event{
		Type: m.ClosedEvent, Subject: m.Subject(sess.TargetID), Actor: actor,
		Payload: map[string]any{"reason": reason, "saves": sess.Saves, "session": sess.ID},
	}
	if m.StampTime {
		ev.Time = now
	}
	_, err = m.Events.Record(ctx, tx, ev)
	return err
}

// Revoke ends sessionID (checking targetID > 0 matches sess.TargetID when given).
func (m *Manager) Revoke(ctx context.Context, targetID, sessionID int64, actor string) error {
	return m.DB.Write(ctx, func(tx *sqlx.Tx) error {
		sess, err := m.ByID(ctx, tx, sessionID)
		if err != nil {
			return err
		}
		if targetID > 0 && sess.TargetID != targetID {
			return ErrNotFound
		}
		if !sess.Open() {
			return ErrNotOpen
		}
		return m.Close(ctx, tx, sess, "revoked", actor)
	})
}

// CloseForTarget ends the target's open session inside tx.
func (m *Manager) CloseForTarget(ctx context.Context, tx *sqlx.Tx, targetID int64, reason, actor string) error {
	sess, err := m.OpenSessionOf(ctx, tx, targetID)
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	return m.Close(ctx, tx, sess, reason, actor)
}

// Current returns the target's live open session, ErrNotFound when none or expired.
func (m *Manager) Current(ctx context.Context, targetID int64) (Session, error) {
	sess, err := m.OpenSessionOf(ctx, m.DB.R, targetID)
	if err != nil {
		return sess, err
	}
	if !sess.ExpiresAt.After(m.nowTime()) {
		return Session{}, ErrNotFound
	}
	return sess, nil
}

// Expire closes every open session whose time has passed and returns how many closed.
func (m *Manager) Expire(ctx context.Context, actor string) (int, error) {
	list, err := db.Select[Session](ctx, m.DB.R, m.selectCols+` WHERE closed_at IS NULL AND expires_at <= ? ORDER BY id`, m.now())
	if err != nil {
		return 0, err
	}
	n := 0
	for _, sess := range list {
		var closed bool
		err := m.DB.Write(ctx, func(tx *sqlx.Tx) error {
			cur, err := m.ByID(ctx, tx, sess.ID)
			if err != nil || !cur.Open() {
				return err
			}
			if err := m.Close(ctx, tx, cur, "expired", actor); err != nil {
				return err
			}
			closed = true
			return nil
		})
		if err != nil {
			return n, err
		}
		if closed {
			n++
		}
	}
	return n, nil
}

// JobTypes returns the expiry maintenance job.
func (m *Manager) JobTypes() []jobs.Type {
	return []jobs.Type{jobs.MaintenanceJob(m.JobType, jobs.Step{
		Name: "expire",
		Run: func(ctx context.Context, r *jobs.Run) error {
			n, err := m.Expire(ctx, r.Info().Actor())
			if n > 0 {
				r.Log().Info("Closed %d expired agent sessions", n)
			}
			return err
		},
	})}
}

// Schedule returns the 5-minute session expiry schedule.
func (m *Manager) Schedule() jobs.Schedule {
	return jobs.Periodic(m.JobType, 5*time.Minute, 0, m.CoalescingKey)
}

// Auth is the Echo middleware that authenticates the bearer token, enforces
// MaxBody, counts rate limits and stores the Session in c.
func (m *Manager) Auth(next echo.HandlerFunc) echo.HandlerFunc {
	return func(c *echo.Context) error {
		r := c.Request()
		tok := Bearer(r)
		if tok == "" {
			return Ended(c)
		}
		if r.ContentLength > m.MaxBody {
			return Fail(c, http.StatusRequestEntityTooLarge, "the request body is too large")
		}
		r.Body = http.MaxBytesReader(c.Response(), r.Body, m.MaxBody)

		var sess Session
		var status int
		var retry time.Duration
		now := m.now()
		err := m.DB.Write(r.Context(), func(tx *sqlx.Tx) error {
			var err error
			sess, err = m.ByToken(r.Context(), tx, m.Vault.Lookup(tok))
			if errors.Is(err, ErrNotFound) {
				status = http.StatusUnauthorized
				return nil
			}
			if err != nil {
				return err
			}
			if !sess.Open() || !sess.ExpiresAt.After(now.Time) {
				status = http.StatusUnauthorized
				return nil
			}
			rate, wait, ok := Rate{Requests: sess.Requests, MinuteStart: sess.MinuteStart, MinuteCount: sess.MinuteCount}.Count(now, sess.ExpiresAt)
			if !ok {
				status, retry = http.StatusTooManyRequests, wait
				return nil
			}
			sess.Requests = rate.Requests
			return m.SetRate(r.Context(), tx, sess.ID, rate)
		})
		if err != nil {
			if m.Log != nil {
				m.Log.Error("agent: counting a request", "table", m.Table, "error", err)
			}
			return Fail(c, http.StatusInternalServerError, "internal error")
		}
		switch status {
		case http.StatusUnauthorized:
			return Ended(c)
		case http.StatusTooManyRequests:
			return TooMany(c, retry)
		}
		c.Set(sessionKey, sess)
		return next(c)
	}
}

// SessionFrom returns the authenticated Session stored by Auth.
func SessionFrom(c *echo.Context) Session { return c.Get(sessionKey).(Session) }

// StillOpen verifies inside a write transaction that sess has not been closed or expired.
func (m *Manager) StillOpen(ctx context.Context, tx *sqlx.Tx, sess Session) error {
	cur, err := m.ByID(ctx, tx, sess.ID)
	if err != nil {
		return err
	}
	if !cur.Open() || !cur.ExpiresAt.After(m.nowTime()) {
		return ErrSessionEnded
	}
	return nil
}

// ETag formats a revision or version number as a strong HTTP ETag.
func ETag(v int) string { return `"` + strconv.Itoa(v) + `"` }

// ReadBody reads the request body, reporting tooBig when MaxBytesReader trips.
// Returns (body, true, nil) on success, or (nil, false, responseErr) after writing the error.
func ReadBody(c *echo.Context, tooBigMsg string) ([]byte, bool, error) {
	body, err := io.ReadAll(c.Request().Body)
	if err != nil {
		var big *http.MaxBytesError
		if errors.As(err, &big) {
			return nil, false, Fail(c, http.StatusRequestEntityTooLarge, tooBigMsg)
		}
		return nil, false, Fail(c, http.StatusBadRequest, "could not read the request body")
	}
	return body, true, nil
}

// RequireIfMatch checks If-Match against wantETag, answering 428/412 on mismatch.
// Returns (true, nil) when matched, or (false, responseErr) after writing the error.
func RequireIfMatch(c *echo.Context, wantETag, missingMsg, staleMsg string) (bool, error) {
	im := c.Request().Header.Get("If-Match")
	if im == "" {
		return false, Fail(c, http.StatusPreconditionRequired, missingMsg)
	}
	if !Matches(im, wantETag) {
		return false, Fail(c, http.StatusPreconditionFailed, staleMsg)
	}
	return true, nil
}

// PromptHeader holds the common opening, task, problem and access fields of an agent prompt.
type PromptHeader struct {
	Agent   string
	What    string // e.g. "the draft of one of its server templates to fix"
	Task    string // e.g. `fix the draft of the template "foo"`
	Problem string
	APIURL  string
	Token   string
	Scope   string // e.g. "this one draft"
	Expires time.Time
}

var agentWho = map[string]string{
	"claude-code": "You are Claude Code.",
	"codex":       "You are Codex.",
	"other":       "You are a coding agent.",
}

// WritePromptHeader writes the opening, Task, Problem and Access sections to b.
func WritePromptHeader(b *strings.Builder, h PromptHeader) {
	fmt.Fprintf(b, "%s The owner of a Proxier instance has handed you %s.\n\n", agentWho[h.Agent], h.What)
	fmt.Fprintf(b, "# Task: %s\n\n", h.Task)
	fmt.Fprintf(b, "## The problem\n\n%s\n\n", h.Problem)
	fmt.Fprintf(b, "## Access\n\n")
	fmt.Fprintf(b, "- API: `%s`\n", h.APIURL)
	fmt.Fprintf(b, "- Every request carries `Authorization: Bearer %s`\n", h.Token)
	fmt.Fprintf(b, "- The token reaches %s and nothing else, and stops working at %s UTC (or earlier if the owner revokes it).\n", h.Scope, h.Expires.UTC().Format("2006-01-02 15:04"))
	fmt.Fprintf(b, "- The token is a secret. Do not print it, log it, or write it into any file.\n\n")
}

// FirstLine returns the first line of s truncated to maxRunes runes with "…".
func FirstLine(s string, maxRunes int) string {
	first, _, _ := strings.Cut(strings.TrimSpace(s), "\n")
	if r := []rune(first); len(r) > maxRunes {
		return string(r[:maxRunes]) + "…"
	}
	return first
}

// PromptSize formats a prompt's byte length as "X.Y KB".
func PromptSize(prompt string) string {
	return fmt.Sprintf("%.1f KB", float64(len(prompt))/1024)
}

// FormErrorKey maps common open-session errors to their shared i18n key.
func FormErrorKey(err error) string {
	switch {
	case errors.Is(err, ErrNoProblem):
		return "agent.err.problem"
	case errors.Is(err, ErrBadAgent):
		return "agent.err.agent"
	}
	return ""
}

// PollResponse picks the poller answer component for an editor watching a
// draft or base version while an agent session is open.
func PollResponse(currentRev, haveRev int, hasSession bool, poller, stale templ.Component) templ.Component {
	if currentRev != haveRev {
		return stale
	}
	if !hasSession {
		return templ.NopComponent
	}
	return poller
}
