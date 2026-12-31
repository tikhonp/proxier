// Package notify renders, queues, groups, and delivers event notifications.
package notify

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/url"
	"slices"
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

const (
	eventPrefix         = "notification."
	SubscriberName      = "platform.notifier"
	deliverType         = "platform.notify"
	GroupWindow         = 2 * time.Minute
	Queued              = "queued"
	Sent                = "sent"
	Failed              = "failed"
	notificationColumns = `id, event_id, COALESCE(job_id, 0) AS job_id, channel, member_id, state, message, attempts, last_error, created_at, sent_at`
)

var (
	FailedEvent = events.Type{
		Name: "notification.failed", Module: "platform", Description: "A notification could not be delivered.",
		Variant: func(p map[string]any) string {
			if _, ok := p["to"]; ok {
				return "to"
			}
			return ""
		},
	}
	ErrUnknownRule = errors.New("notify: no rule for this event type")
	ErrNotFailed   = errors.New("notify: only failed notifications can be retried")
)

type Message struct {
	Emoji  string `json:"emoji"`
	Title  string `json:"title"`
	Body   string `json:"body"`
	URL    string `json:"url"`
	Button string `json:"button"`
}

func (m *Message) Scan(src any) error {
	var j db.JSON[Message]
	err := j.Scan(src)
	if err == nil {
		*m = j.V
	}
	return err
}

type Channel interface {
	Name() string
	Configured(ctx context.Context) (bool, error)
	Address(m auth.Member) string
	Send(ctx context.Context, to string, m Message) error
}
type RateLimitedError struct{ RetryAfter time.Duration }

func (e *RateLimitedError) Error() string {
	return fmt.Sprintf("rate limited, retry after %s", e.RetryAfter)
}

type Renderer interface {
	RenderNotification(ctx context.Context, e events.Event, loc *i18n.Localizer) (Message, bool, error)
}
type SubjectNamer interface {
	SubjectTypes() []string
	NameSubjects(ctx context.Context, typ string, ids []string) (map[string]ui.SubjectRef, error)
}
type SubjectOwner interface {
	Owner(ctx context.Context, s events.Subject) (member int64, ok bool, err error)
}
type Rule struct {
	Type    events.Type
	Enabled bool
	Default bool
}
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

type Service struct {
	Now       func() time.Time
	d         *db.DB
	ev        *events.Catalog
	cat       *i18n.Catalog
	j         *jobs.System
	a         *auth.Service
	st        *settings.Store
	base      *url.URL
	log       *slog.Logger
	mu        sync.RWMutex
	channels  []Channel
	renderers map[string]Renderer
	namers    map[string]SubjectNamer
	owners    []SubjectOwner
}

func New(d *db.DB, ev *events.Catalog, cat *i18n.Catalog, j *jobs.System, a *auth.Service, st *settings.Store, baseURL *url.URL, log *slog.Logger) *Service {
	return &Service{Now: time.Now, d: d, ev: ev, cat: cat, j: j, a: a, st: st, base: baseURL, log: log,
		renderers: map[string]Renderer{}, namers: map[string]SubjectNamer{}}
}

func (s *Service) AddChannel(c Channel) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if slices.ContainsFunc(s.channels, func(o Channel) bool { return o.Name() == c.Name() }) {
		return fmt.Errorf("notify: channel %q registered twice", c.Name())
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
func (s *Service) AddOwner(o SubjectOwner) {
	s.mu.Lock()
	s.owners = append(s.owners, o)
	s.mu.Unlock()
}
func (s *Service) allChannels() []Channel {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return slices.Clone(s.channels)
}

func (s *Service) Configured(ctx context.Context) (bool, error) {
	for _, c := range s.allChannels() {
		if ok, err := c.Configured(ctx); err != nil || ok {
			return ok, err
		}
	}
	return false, nil
}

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
		on, ok := set[t.Name]
		if !ok {
			on = t.Notify
		}
		out = append(out, Rule{Type: t, Enabled: on, Default: t.Notify})
	}
	return out, nil
}

func (s *Service) SetRule(ctx context.Context, member int64, g access.Grant, eventType string, enabled bool) error {
	t, ok := s.ev.Lookup(eventType)
	if !ok || strings.HasPrefix(eventType, eventPrefix) || !mayReceive(t, g) {
		return fmt.Errorf("%w: %q", ErrUnknownRule, eventType)
	}
	return s.d.Write(ctx, func(tx *sqlx.Tx) error {
		stored, found, err := db.GetOpt[bool](ctx, tx, `SELECT enabled FROM notification_rules WHERE member_id = ? AND event_type = ?`, member, eventType)
		if err != nil || (found && stored == enabled) || (!found && t.Notify == enabled) {
			return err
		}
		if enabled == t.Notify {
			err = db.Exec(ctx, tx, `DELETE FROM notification_rules WHERE member_id = ? AND event_type = ?`, member, eventType)
		} else {
			err = db.Exec(ctx, tx, `INSERT INTO notification_rules (member_id, event_type, enabled, updated_at) VALUES (?, ?, ?, ?) ON CONFLICT (member_id, event_type) DO UPDATE SET enabled = excluded.enabled, updated_at = excluded.updated_at`,
				member, eventType, enabled, db.At(s.Now()))
		}
		if err != nil {
			return err
		}
		_, err = s.ev.Record(ctx, tx, events.Event{Type: auth.NotificationsChangedEvent, Actor: events.MemberActor(member), Subject: auth.MemberSubject(member), Payload: map[string]any{"keys": "notifications." + eventType}})
		return err
	})
}

func (s *Service) Get(ctx context.Context, id int64) (Notification, error) {
	var n Notification
	err := s.d.R.GetContext(ctx, &n, `SELECT `+notificationColumns+` FROM notifications WHERE id = ?`, id)
	return n, err
}
func (s *Service) Failed(ctx context.Context, member int64, since time.Time, limit int) ([]Notification, error) {
	return db.Select[Notification](ctx, s.d.R, `SELECT `+notificationColumns+` FROM notifications WHERE member_id = ? AND state = 'failed' AND created_at >= ? ORDER BY id DESC LIMIT ?`, member, db.At(since), limit)
}
func (s *Service) LatestFailed(ctx context.Context, member int64) (bool, error) {
	state, ok, err := db.GetOpt[string](ctx, s.d.R, `SELECT state FROM notifications WHERE member_id = ? AND state != 'queued' ORDER BY id DESC LIMIT 1`, member)
	return ok && state == Failed, err
}

// A legacy retry could grow before delivery. Only compare groups that
// cover all outstanding messages, then prefer the largest and most recent.
const (
	deliveryIDs     = `COALESCE(j.payload -> 'notification_ids', j.payload -> 'notification_id')`
	deliveryMembers = `FROM jobs j, json_each(` + deliveryIDs + `) n
		WHERE j.queue = 'notify' AND json_valid(j.payload) AND n.type = 'integer'`
	deliverySize     = `COALESCE(json_array_length(j.payload, '$.notification_ids'), 1)`
	completeDelivery = `(SELECT count(*) > 0 AND count(*) = count(msg.id)
		FROM json_each(` + deliveryIDs + `) m
		LEFT JOIN notifications msg ON m.type = 'integer' AND msg.id = m.value)`
	// A stale job_id can point to a deleted job or a group that lost
	// messages during cleanup. Neither can claim another delivery's messages.
	reservesGroup = `EXISTS (
		SELECT 1 FROM jobs j WHERE j.id = notifications.job_id AND j.queue = 'notify'
		AND (j.state IN ('queued', 'running', 'interrupted') OR
			(j.state IN ('failed', 'cancelled') AND json_valid(j.payload) AND ` + completeDelivery + `))
	)`
)

func (s *Service) Retry(ctx context.Context, member, id int64) error {
	const selected = `SELECT id FROM notifications WHERE id = ? AND member_id = ? AND state = 'failed' AND sent_at IS NULL`
	candidates, err := db.Select[int64](ctx, s.d.R, `SELECT j.id `+deliveryMembers+`
		AND j.state IN ('failed', 'cancelled') AND n.value = (`+selected+`)
		GROUP BY j.id HAVING `+completeDelivery+`
		ORDER BY `+deliverySize+` DESC, j.id DESC`, id, member)
	if err != nil {
		return err
	}
	// A retry can finish while we try overlapping groups. Recheck the
	// selected message before each attempt so we never retry a sibling alone.
	result := ErrNotFailed
	for _, jobID := range candidates {
		err := s.d.Write(ctx, func(tx *sqlx.Tx) error {
			failed, err := db.Exists(ctx, tx, `SELECT EXISTS (`+selected+`)`, id, member)
			if err != nil {
				return err
			}
			if !failed {
				return ErrNotFailed
			}
			_, err = s.j.RetryWithTx(ctx, tx, jobID, events.MemberActor(member), jobs.RetryOptions{})
			return err
		})
		if err == nil {
			s.j.Kick()
			return nil
		}
		if errors.Is(err, jobs.ErrNotRetryable) {
			result = err
		} else if !errors.Is(err, jobs.ErrNotFound) {
			return err
		}
	}
	return result
}

func (s *Service) Subscriber() events.Subscriber {
	return events.Subscriber{Name: SubscriberName, Handle: s.handle}
}

func (s *Service) handle(ctx context.Context, tx *sqlx.Tx, e events.Event) error {
	if strings.HasPrefix(e.Type, eventPrefix) || (e.Type == "job.failed" && e.Payload["type"] == deliverType) {
		return nil
	}
	t, ok := s.ev.Lookup(e.Type)
	if !ok || (t.NotifyIf != nil && !t.NotifyIf(e.Payload)) {
		return nil
	}
	var chans []Channel
	for _, c := range s.allChannels() {
		if ok, err := c.Configured(ctx); err != nil {
			return err
		} else if ok {
			chans = append(chans, c)
		}
	}
	if len(chans) == 0 {
		return nil
	}
	to, err := s.recipients(ctx, tx, e, t)
	if err != nil {
		return err
	}
	byLang := map[i18n.Lang]Message{}
	for _, c := range chans {
		for _, m := range to {
			if c.Address(m) == "" {
				continue
			}
			lang := i18n.EN
			if m.Language.Valid() {
				lang = m.Language
			}
			msg, done := byLang[lang]
			if !done {
				msg = s.render(ctx, e, t, lang)
				byLang[lang] = msg
			}
			if err := s.queue(ctx, tx, e, t, c, m.ID, lang, msg); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *Service) queue(ctx context.Context, tx *sqlx.Tx, e events.Event, t events.Type, c Channel, member int64, lang i18n.Lang, m Message) error {
	msg, err := json.Marshal(m)
	if err != nil {
		return err
	}
	res, err := tx.ExecContext(ctx, `INSERT INTO notifications (event_id, channel, member_id, lang, message, state, created_at) VALUES (?, ?, ?, ?, ?, 'queued', ?) ON CONFLICT (event_id, channel, member_id) DO NOTHING`,
		e.ID, c.Name(), member, string(lang), string(msg), db.At(s.Now()))
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil
	}
	id, err := res.LastInsertId()
	if err != nil {
		return err
	}
	req := jobs.Request{Type: deliverType, Payload: map[string]any{"notification_id": id}, CreatedBy: fmt.Sprintf("event:%d", e.ID)}
	if t.Group != nil {
		if key := t.Group(e.Payload); key != "" {
			req.Payload = deliverPayload{IDs: []int64{id}, Type: e.Type, Key: key}
			req.CoalescingKey = fmt.Sprintf("group:%s:%d:%s:%s", c.Name(), member, e.Type, key)
			req.Delay = GroupWindow
		}
	}
	q, err := s.j.Enqueue(ctx, tx, req)
	if err != nil {
		return err
	}
	return db.Exec(ctx, tx, `UPDATE notifications SET job_id = ? WHERE id = ?`, q.ID, id)
}

func inAudience(t events.Type, g access.Grant, owns bool) bool {
	switch t.Audience {
	case events.AudienceSubject:
		return owns
	case events.AudienceSettings:
		return g.Can(access.Settings, access.LevelManage)
	}
	return owns || managesArea(g, t.Module)
}
func managesArea(g access.Grant, module string) bool {
	switch a := access.AreaOfModule(module); a {
	case access.Servers, access.Settings:
		return g.Can(access.Servers, access.LevelManage) || g.Can(access.Settings, access.LevelManage)
	default:
		return g.Can(a, a.Top())
	}
}
func mayReceive(t events.Type, g access.Grant) bool {
	if t.Audience != events.AudienceArea {
		return inAudience(t, g, true)
	}
	a := access.AreaOfModule(t.Module)
	return managesArea(g, t.Module) || a.ManageLevel() == access.LevelOwn && g.Sees(a)
}

func (s *Service) recipients(ctx context.Context, tx *sqlx.Tx, e events.Event, t events.Type) ([]auth.Member, error) {
	rules, err := db.SelectMap[int64, bool](ctx, tx, `SELECT member_id AS k, enabled AS v FROM notification_rules WHERE event_type = ?`, e.Type)
	if err != nil {
		return nil, err
	}
	owner, owned, err := s.owner(ctx, e.Subject)
	if err != nil {
		return nil, err
	}
	roster, err := s.a.Roster(ctx)
	if err != nil {
		return nil, err
	}
	var out []auth.Member
	for _, m := range roster {
		if m.Removed() || !m.SetUp() {
			continue
		}
		on, chosen := rules[m.ID]
		if !chosen {
			on = t.Notify
		}
		if on && inAudience(t, m.Grant, owned && owner == m.ID) {
			out = append(out, m.Member)
		}
	}
	return out, nil
}

func (s *Service) owner(ctx context.Context, sub events.Subject) (int64, bool, error) {
	switch sub.Type {
	case "":
		return 0, false, nil
	case "member", "admin":
		id := auth.SubjectMember(sub)
		return id, id > 0, nil
	}
	s.mu.RLock()
	owners := slices.Clone(s.owners)
	s.mu.RUnlock()
	for _, o := range owners {
		if id, ok, err := o.Owner(ctx, sub); err != nil || ok {
			return id, ok, err
		}
	}
	return 0, false, nil
}

func (s *Service) render(ctx context.Context, e events.Event, t events.Type, lang i18n.Lang) Message {
	loc := s.cat.Localizer(lang, s.st.Location(ctx, time.UTC))
	ctx = i18n.WithLocalizer(ctx, loc)
	ref := s.name(ctx, e.Subject)
	var msg Message
	var ok bool
	var err error
	s.mu.RLock()
	r := s.renderers[e.Module]
	s.mu.RUnlock()
	if r != nil {
		msg, ok, err = r.RenderNotification(ctx, e, loc)
	}
	if err == nil && !ok {
		args := i18n.Args{}
		maps.Copy(args, e.Payload)
		args["subject"], args["actor"] = ref.Label, e.Actor
		key := "notify." + e.Type
		if !loc.Has(key) {
			err = fmt.Errorf("no text %q", key)
		} else {
			msg.Title = loc.T(key, args)
			bodyKey := key + ".body"
			if t.Variant != nil {
				if v := t.Variant(e.Payload); v != "" && loc.Has(bodyKey+"_"+v) {
					bodyKey += "_" + v
				}
			}
			if loc.Has(bodyKey) {
				msg.Body = loc.T(bodyKey, args)
			}
		}
	}
	if err != nil {
		s.log.Error("notify: render", "event", e.ID, "type", e.Type, "error", err)
		msg = Message{Title: e.Type}
	}
	msg.Emoji, msg.URL = cmp.Or(msg.Emoji, t.Emoji), cmp.Or(msg.URL, s.link(ref.Href))
	if msg.URL != "" {
		msg.Button = cmp.Or(msg.Button, loc.T("notify.open"))
	}
	return msg
}

func (s *Service) link(href string) string {
	if s.base == nil {
		return ""
	}
	return strings.TrimRight(s.base.String(), "/") + cmp.Or(href, "/activity")
}
func (s *Service) rebase(raw string) string {
	if raw != "" && s.base != nil {
		if u, err := url.Parse(raw); err == nil && u.Host != "" {
			u.Scheme, u.Host, u.User = s.base.Scheme, s.base.Host, nil
			return u.String()
		}
	}
	return raw
}

func (s *Service) name(ctx context.Context, sub events.Subject) ui.SubjectRef {
	if sub.Type == "" {
		return ui.SubjectRef{}
	}
	s.mu.RLock()
	n := s.namers[sub.Type]
	s.mu.RUnlock()
	if n != nil {
		named, err := n.NameSubjects(ctx, sub.Type, []string{sub.ID})
		if err != nil {
			s.log.Error("notify: naming a subject", "subject", sub.String(), "error", err)
		}
		if ref, ok := named[sub.ID]; ok {
			return ref
		}
		return ui.SubjectRef{Label: sub.String()}
	}
	tr := func(key, fallback string) string {
		if i18n.From(ctx).Has(key) {
			return i18n.T(ctx, key)
		}
		return fallback
	}
	switch sub.Type {
	case "member", "admin":
		label := sub.String()
		if m, err := s.a.Member(ctx, auth.SubjectMember(sub)); err == nil {
			label = m.Username
		}
		return ui.SubjectRef{Label: label, Href: "/settings/security"}
	case "job":
		label := "#" + sub.ID
		if typ, err := db.Get[string](ctx, s.d.R, `SELECT type FROM jobs WHERE id = ?`, sub.ID); err == nil {
			label = i18n.T(ctx, "notify.job_name", i18n.Args{"id": sub.ID, "type": tr("job."+typ, typ)})
		}
		return ui.SubjectRef{Label: label, Href: "/jobs/" + sub.ID}
	case "settings":
		href := "/settings/" + sub.ID
		if sub.ID == "telegram" {
			href = "/settings/integrations/telegram"
		}
		return ui.SubjectRef{Label: tr("settings."+sub.ID, sub.ID), Href: href}
	case "schedule":
		return ui.SubjectRef{Label: sub.ID, Href: "/jobs?type=" + sub.ID}
	}
	return ui.SubjectRef{Label: sub.String()}
}

func (s *Service) JobType() jobs.Type {
	return jobs.Type{
		Name: deliverType, Queue: jobs.Notify, MaxAttempts: 4,
		Backoff:  []time.Duration{10 * time.Second, time.Minute, 5 * time.Minute},
		Steps:    []jobs.Step{{Name: "send", Run: s.send}},
		Merge:    mergeGroup,
		OnRetry:  requeue,
		OnFailed: s.giveUp,
		OnCancelled: func(ctx context.Context, tx *sqlx.Tx, j jobs.Info, by string) error {
			return s.giveUp(ctx, tx, j, errors.New("cancelled by "+by))
		},
	}
}

type deliverPayload struct {
	ID   int64   `json:"notification_id,omitempty"`
	IDs  []int64 `json:"notification_ids,omitempty"`
	Type string  `json:"type,omitempty"`
	Key  string  `json:"key,omitempty"`
}

func (p deliverPayload) ids() []int64 {
	if len(p.IDs) > 0 {
		return p.IDs
	}
	return []int64{p.ID}
}

// Older retries could pick up more messages before their first send. Use the
// payload because the original messages can still point to an earlier job.
func retryIDs(ctx context.Context, q sqlx.QueryerContext, sourceID int64, j jobs.Info) ([]int64, error) {
	var p deliverPayload
	if j.DecodePayload(&p) != nil {
		return nil, nil
	}
	ids := p.ids()
	// An older retry could mark messages queued after its job had failed.
	// Check for a live delivery before reclaiming any unsent messages.
	return db.SelectIn[int64](ctx, q, `WITH members AS (
			SELECT id, state, sent_at, job_id FROM notifications WHERE id IN (?)
		), unsent AS (
			SELECT id, job_id FROM members WHERE state != 'sent' AND sent_at IS NULL
		), reserved AS (
			SELECT j.id `+deliveryMembers+`
			AND j.id != ? AND j.state IN ('queued', 'running', 'interrupted', 'failed', 'cancelled')
			AND n.value IN (SELECT id FROM unsent)
			GROUP BY j.id HAVING j.state IN ('queued', 'running', 'interrupted') OR
				(count(*) = (SELECT count(*) FROM unsent) AND (`+deliverySize+`, j.id) > (?, ?) AND `+completeDelivery+`)
		)
		SELECT id FROM unsent
		WHERE (SELECT count(*) FROM members) = ? AND NOT EXISTS (SELECT 1 FROM reserved)
		AND NOT EXISTS (
			SELECT 1 FROM jobs WHERE id IN (SELECT job_id FROM unsent)
			AND queue = 'notify' AND state IN ('queued', 'running', 'interrupted')
		)
		AND NOT EXISTS (
			SELECT 1 FROM notifications WHERE state IN ('failed', 'queued') AND sent_at IS NULL
			AND job_id != ? AND job_id IN (SELECT job_id FROM unsent) AND id NOT IN (SELECT id FROM members)
			AND `+reservesGroup+`
		)`, ids, j.ID, len(ids), sourceID, len(ids), sourceID)
}

func (s *Service) CanRetry(ctx context.Context, j jobs.Info) (bool, error) {
	ids, err := retryIDs(ctx, s.d.R, j.ID, j)
	return len(ids) > 0, err
}

// Both retry actions must claim the messages in the same transaction that
// queues the job, before cleanup or a worker can run.
func requeue(ctx context.Context, tx *sqlx.Tx, j jobs.Info) error {
	ids, err := retryIDs(ctx, tx, j.RetryOf, j)
	if err != nil {
		return err
	}
	if len(ids) == 0 {
		return jobs.ErrNotRetryable
	}
	return db.ExecIn(ctx, tx, `UPDATE notifications SET state = 'queued', job_id = ?, last_error = '' WHERE id IN (?)`, j.ID, ids)
}

func mergeGroup(queued, incoming json.RawMessage) (json.RawMessage, error) {
	var q, in deliverPayload
	if err := errors.Join(json.Unmarshal(queued, &q), json.Unmarshal(incoming, &in)); err != nil {
		return nil, err
	}
	for _, id := range in.ids() {
		if !slices.Contains(q.IDs, id) {
			q.IDs = append(q.IDs, id)
		}
	}
	return json.Marshal(q)
}
func (s *Service) execIn(ctx context.Context, q string, args ...any) error {
	return s.d.Write(ctx, func(tx *sqlx.Tx) error { return db.ExecIn(ctx, tx, q, args...) })
}

func (s *Service) send(ctx context.Context, r *jobs.Run) error {
	var p deliverPayload
	if err := r.Payload(&p); err != nil {
		return jobs.Permanent(err)
	}
	ids := p.ids()
	// Before an upgrade a cancelled job could mark a sent message failed
	// and queue a retry. The saved send time still proves it was delivered.
	if err := s.execIn(ctx, `UPDATE notifications SET job_id = ?,
		state = CASE WHEN sent_at IS NULL THEN state ELSE 'sent' END,
		last_error = CASE WHEN sent_at IS NULL THEN last_error ELSE '' END
		WHERE id IN (?) AND state != 'sent'`, r.Info().ID, ids); err != nil {
		return err
	}
	var todo []Notification
	var sending []int64
	for _, id := range ids {
		n, err := s.Get(ctx, id)
		if errors.Is(err, sql.ErrNoRows) && len(ids) > 1 {
			continue
		}
		if err != nil {
			return jobs.Permanent(fmt.Errorf("notification %d: %w", id, err))
		}
		if n.State != Sent {
			todo, sending = append(todo, n), append(sending, n.ID)
		}
	}
	if len(todo) == 0 {
		r.Log().Info("Already sent")
		return nil
	}
	first, chans := todo[0], s.allChannels()
	idx := slices.IndexFunc(chans, func(c Channel) bool { return c.Name() == first.Channel })
	if idx < 0 {
		return jobs.Permanent(fmt.Errorf("no channel %q", first.Channel))
	}
	ch := chans[idx]
	m, err := s.a.Member(ctx, first.MemberID)
	if err != nil {
		return jobs.Permanent(fmt.Errorf("recipient %d: %w", first.MemberID, err))
	}
	to := ch.Address(m)
	if m.Removed() {
		return jobs.Permanent(fmt.Errorf("%s was removed", m.Username))
	}
	if to == "" {
		return jobs.Permanent(fmt.Errorf("%s has no %s chat", m.Username, first.Channel))
	}
	msg := first.Message
	if len(todo) > 1 {
		if msg, err = s.groupMessage(ctx, p, todo); err != nil {
			return err
		}
	}
	msg.URL = s.rebase(msg.URL)
	r.Log().Info("Sending to %s: %s", first.Channel, msg.Title)
	err = ch.Send(ctx, to, msg)
	var rl *RateLimitedError
	if errors.As(err, &rl) {
		return jobs.Defer(rl.RetryAfter, "the channel asked to wait")
	}
	if err != nil {
		return cmp.Or(s.execIn(ctx, `UPDATE notifications SET attempts = attempts + 1, last_error = ? WHERE id IN (?)`, cut(err.Error(), 500), sending), err)
	}
	return s.execIn(ctx, `UPDATE notifications SET state = 'sent', attempts = attempts + 1, last_error = '', sent_at = ? WHERE id IN (?)`, db.At(s.Now()), sending)
}

func (s *Service) groupMessage(ctx context.Context, p deliverPayload, ns []Notification) (Message, error) {
	lang, err := db.Get[string](ctx, s.d.R, `SELECT lang FROM notifications WHERE id = ?`, ns[0].ID)
	if err != nil {
		return Message{}, err
	}
	loc := s.cat.Localizer(i18n.Lang(lang), s.st.Location(ctx, time.UTC))
	key := "notify." + p.Type + ".group." + p.Key
	if !loc.Has(key) {
		key = "notify.group"
	}
	lines := make([]string, len(ns))
	for i, n := range ns {
		if lines[i] = n.Message.Title; n.Message.Body != "" {
			lines[i] += ": " + n.Message.Body
		}
	}
	href := ""
	if t, ok := s.ev.Lookup(p.Type); ok {
		href = t.GroupHref
	}
	m := Message{Emoji: ns[0].Message.Emoji, Title: loc.N(key, int64(len(ns))), Body: strings.Join(lines, "\n"), URL: s.link(href)}
	if m.URL != "" {
		m.Button = loc.T("notify.open")
	}
	return m, nil
}

func (s *Service) giveUp(ctx context.Context, tx *sqlx.Tx, j jobs.Info, cause error) error {
	// Older retries claimed their messages only when sending started.
	// On cancellation, reclaim the group only if no newer job took a member.
	n, ok, err := db.GetOpt[Notification](ctx, tx, `WITH unsent AS (
			SELECT id, job_id FROM notifications WHERE state != 'sent' AND sent_at IS NULL
			AND id IN (SELECT n.value `+deliveryMembers+` AND j.id = ?)
		)
		UPDATE notifications SET state = 'failed', last_error = ?, job_id = ?
		WHERE id IN (
			SELECT id FROM unsent WHERE job_id = ? OR NOT EXISTS (SELECT 1 FROM unsent WHERE job_id > ?)
		) RETURNING id, event_id, channel, member_id`, j.ID, cut(cause.Error(), 500), j.ID, j.ID, j.ID)
	if err != nil {
		s.log.Error("notify: giving up", "job", j.ID, "error", err)
		return nil
	}
	if !ok {
		return nil
	}
	to := events.MemberActor(n.MemberID)
	if m, err := s.a.Member(ctx, n.MemberID); err == nil {
		to = m.Username
	}
	_, err = s.ev.Record(ctx, tx, events.Event{
		Type: FailedEvent.Name, Actor: j.Actor(), Subject: events.Subject{Type: "event", ID: fmt.Sprint(n.EventID)},
		Payload: map[string]any{"channel": n.Channel, "to": to, "error": cut(cause.Error(), 500)},
	})
	return err
}

func cut(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n])
	}
	return s
}
