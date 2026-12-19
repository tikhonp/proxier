// Package notify renders, queues, groups, and delivers event notifications.
package notify

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/auth"
	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/i18n"
	"github.com/tikhonp/proxier/internal/platform/jobs"
	"github.com/tikhonp/proxier/internal/platform/settings"
	"github.com/tikhonp/proxier/internal/platform/ui"
)

// FailedEvent is recorded when a notification fails delivery; never notifies.
var FailedEvent = events.Type{
	Name: "notification.failed", Module: "platform",
	Description: "A notification could not be delivered.",
	Variant: func(p map[string]any) string {
		if _, ok := p["to"]; ok {
			return "to"
		}
		return ""
	},
}

const (
	eventPrefix = "notification."
	Queued      = "queued"
	Sent        = "sent"
	Failed      = "failed"
)

// Message is a rendered plain-text notification.
type Message struct {
	Emoji  string `json:"emoji"`
	Title  string `json:"title"`
	Body   string `json:"body"`
	URL    string `json:"url"`
	Button string `json:"button"`
}

func (m *Message) Scan(src any) error {
	var j db.JSON[Message]
	if err := j.Scan(src); err != nil {
		return err
	}
	*m = j.V
	return nil
}

// Channel delivers rendered messages to a member's destination.
type Channel interface {
	Name() string
	Configured(ctx context.Context) (bool, error)
	Address(m auth.Member) string
	Send(ctx context.Context, to string, m Message) error
}

// RateLimitedError asks the sender to defer delivery for RetryAfter.
type RateLimitedError struct{ RetryAfter time.Duration }

func (e *RateLimitedError) Error() string {
	return fmt.Sprintf("rate limited, retry after %s", e.RetryAfter)
}

// Renderer is module.NotificationRenderer.
type Renderer interface {
	RenderNotification(ctx context.Context, e events.Event, loc *i18n.Localizer) (Message, bool, error)
}

// SubjectNamer is module.SubjectNamer.
type SubjectNamer interface {
	SubjectTypes() []string
	NameSubjects(ctx context.Context, typ string, ids []string) (map[string]ui.SubjectRef, error)
}

// Rule is a member's notification rule for one event type.
type Rule struct {
	Type    events.Type
	Enabled bool
	Default bool
}

// Notification is a stored delivery record for one member.
type Notification struct {
	ID        int64   `db:"id"`
	EventID   int64   `db:"event_id"`
	JobID     int64   `db:"job_id"`
	MemberID  int64   `db:"member_id"`
	Channel   string  `db:"channel"`
	State     string  `db:"state"`
	Message   Message `db:"message"`
	Attempts  int     `db:"attempts"`
	LastError string  `db:"last_error"`
	CreatedAt db.Time `db:"created_at"`
	SentAt    db.Time `db:"sent_at"`
}

var (
	ErrUnknownRule = errors.New("notify: no rule for this event type")
	ErrNotFailed   = errors.New("notify: only failed notifications can be retried")
)

// Service manages notification rules, rendering, queueing, and delivery.
type Service struct {
	Now func() time.Time

	d    *db.DB
	ev   *events.Catalog
	cat  *i18n.Catalog
	j    *jobs.System
	a    *auth.Service
	st   *settings.Store
	base *url.URL
	log  *slog.Logger

	mu        sync.RWMutex
	channels  []Channel
	renderers map[string]Renderer
	namers    map[string]SubjectNamer
	owners    []SubjectOwner
}

func New(d *db.DB, ev *events.Catalog, cat *i18n.Catalog, j *jobs.System, a *auth.Service, st *settings.Store,
	baseURL *url.URL, log *slog.Logger) *Service {
	return &Service{Now: time.Now, d: d, ev: ev, cat: cat, j: j, a: a, st: st, base: baseURL, log: log,
		renderers: map[string]Renderer{}, namers: map[string]SubjectNamer{}}
}

func (s *Service) AddChannel(c Channel) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, o := range s.channels {
		if o.Name() == c.Name() {
			return fmt.Errorf("notify: channel %q registered twice", c.Name())
		}
	}
	s.channels = append(s.channels, c)
	return nil
}

func (s *Service) AddRenderer(module string, r Renderer) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, dup := s.renderers[module]; dup {
		return fmt.Errorf("notify: renderer of %q registered twice", module)
	}
	s.renderers[module] = r
	return nil
}

func (s *Service) AddNamer(n SubjectNamer) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, t := range n.SubjectTypes() {
		if _, dup := s.namers[t]; dup {
			return fmt.Errorf("notify: subject type %q named twice", t)
		}
		s.namers[t] = n
	}
	return nil
}

func (s *Service) channel(name string) Channel {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, c := range s.channels {
		if c.Name() == name {
			return c
		}
	}
	return nil
}

func (s *Service) allChannels() []Channel {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return append([]Channel(nil), s.channels...)
}

// Configured reports whether any registered channel can send.
func (s *Service) Configured(ctx context.Context) (bool, error) {
	for _, c := range s.allChannels() {
		if ok, err := c.Configured(ctx); err != nil || ok {
			return ok, err
		}
	}
	return false, nil
}

// Rules lists every event type reachable under grant g with member's override.
func (s *Service) Rules(ctx context.Context, member int64, g access.Grant) ([]Rule, error) {
	set, err := db.SelectMap[string, bool](ctx, s.d.R, `SELECT event_type AS k, enabled AS v FROM notification_rules WHERE member_id = ?`, member)
	if err != nil {
		return nil, fmt.Errorf("notify: rules: %w", err)
	}
	var out []Rule
	for _, t := range s.ev.Types() {
		if strings.HasPrefix(t.Name, eventPrefix) || !mayReceive(t, g) {
			continue
		}
		on, changed := set[t.Name]
		if !changed {
			on = t.Notify
		}
		out = append(out, Rule{Type: t, Enabled: on, Default: t.Notify})
	}
	return out, nil
}

// SetRule updates one member rule, deleting the row when back at its default.
func (s *Service) SetRule(ctx context.Context, member int64, g access.Grant, eventType string, enabled bool) error {
	t, ok := s.ev.Lookup(eventType)
	if !ok || strings.HasPrefix(eventType, eventPrefix) || !mayReceive(t, g) {
		return fmt.Errorf("%w: %q", ErrUnknownRule, eventType)
	}
	return s.d.Write(ctx, func(tx *sqlx.Tx) error {
		stored, found, err := db.GetOpt[bool](ctx, tx, `SELECT enabled FROM notification_rules WHERE member_id = ? AND event_type = ?`, member, eventType)
		if err != nil {
			return err
		}
		cur := t.Notify
		if found {
			cur = stored
		}
		if cur == enabled {
			return nil
		}
		if enabled == t.Notify {
			err = db.Exec(ctx, tx, `DELETE FROM notification_rules WHERE member_id = ? AND event_type = ?`, member, eventType)
		} else {
			err = db.Exec(ctx, tx, `
				INSERT INTO notification_rules (member_id, event_type, enabled, updated_at) VALUES (?, ?, ?, ?)
				ON CONFLICT (member_id, event_type) DO UPDATE SET enabled = excluded.enabled, updated_at = excluded.updated_at`,
				member, eventType, enabled, db.At(s.Now()))
		}
		if err != nil {
			return err
		}
		_, err = s.ev.Record(ctx, tx, events.Event{
			Type: auth.NotificationsChangedEvent, Actor: events.MemberActor(member), Subject: auth.MemberSubject(member),
			Payload: map[string]any{"keys": "notifications." + eventType},
		})
		return err
	})
}

const notificationColumns = `id, event_id, COALESCE(job_id, 0) AS job_id, channel, member_id, state, message, attempts, last_error, created_at, sent_at`

func (s *Service) Get(ctx context.Context, id int64) (Notification, error) {
	var n Notification
	return n, s.d.R.GetContext(ctx, &n, `SELECT `+notificationColumns+` FROM notifications WHERE id = ?`, id)
}

func (s *Service) Failed(ctx context.Context, member int64, since time.Time, limit int) ([]Notification, error) {
	out, err := db.Select[Notification](ctx, s.d.R, `
		SELECT `+notificationColumns+` FROM notifications
		WHERE member_id = ? AND state = 'failed' AND created_at >= ? ORDER BY id DESC LIMIT ?`, member, db.At(since), limit)
	if err != nil {
		return nil, fmt.Errorf("notify: failed list: %w", err)
	}
	return out, nil
}

func (s *Service) LatestFailed(ctx context.Context, member int64) (bool, error) {
	state, ok, err := db.GetOpt[string](ctx, s.d.R, `SELECT state FROM notifications WHERE member_id = ? AND state != 'queued' ORDER BY id DESC LIMIT 1`, member)
	return ok && state == Failed, err
}

func (s *Service) Retry(ctx context.Context, member, id int64) error {
	n, err := s.Get(ctx, id)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && (n.State != Failed || n.JobID == 0 || n.MemberID != member)) {
		return ErrNotFailed
	}
	if err != nil {
		return err
	}
	newID, err := s.j.Retry(ctx, n.JobID, events.MemberActor(member))
	if err != nil {
		return err
	}
	return s.d.Write(ctx, func(tx *sqlx.Tx) error {
		return db.Exec(ctx, tx, `UPDATE notifications SET state = 'queued', job_id = ?, last_error = '' WHERE job_id IN (?, ?) AND state = 'failed'`, newID, newID, n.JobID)
	})
}
