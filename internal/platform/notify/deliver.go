package notify

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/i18n"
	"github.com/tikhonp/proxier/internal/platform/jobs"
)

const (
	deliverType = "platform.notify"
	GroupWindow = 2 * time.Minute
)

// JobType is the delivery job: retried after 10s, 1m, 5m; never records job.failed.
func (s *Service) JobType() jobs.Type {
	return jobs.Type{
		Name: deliverType, Queue: jobs.Notify, MaxAttempts: 4,
		Backoff:  []time.Duration{10 * time.Second, time.Minute, 5 * time.Minute},
		Steps:    []jobs.Step{{Name: "send", Run: s.send}},
		Merge:    mergeGroup,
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

func mergeGroup(queued, incoming json.RawMessage) (json.RawMessage, error) {
	var q, in deliverPayload
	if err := json.Unmarshal(queued, &q); err != nil {
		return nil, err
	}
	if err := json.Unmarshal(incoming, &in); err != nil {
		return nil, err
	}
	for _, id := range in.ids() {
		if !slices.Contains(q.IDs, id) {
			q.IDs = append(q.IDs, id)
		}
	}
	return json.Marshal(q)
}

func (s *Service) send(ctx context.Context, r *jobs.Run) error {
	var p deliverPayload
	if err := r.Payload(&p); err != nil {
		return jobs.Permanent(err)
	}
	ids := p.ids()
	if err := s.d.Write(ctx, func(tx *sqlx.Tx) error {
		return db.ExecIn(ctx, tx, `UPDATE notifications SET job_id = ? WHERE id IN (?)`, r.Info().ID, ids)
	}); err != nil {
		return err
	}
	var todo []Notification
	for _, id := range ids {
		n, err := s.Get(ctx, id)
		if errors.Is(err, sql.ErrNoRows) && len(ids) > 1 {
			continue
		}
		if err != nil {
			return jobs.Permanent(fmt.Errorf("notification %d: %w", id, err))
		}
		if n.State != Sent {
			todo = append(todo, n)
		}
	}
	if len(todo) == 0 {
		r.Log().Info("Already sent")
		return nil
	}
	first := todo[0]
	ch := s.channel(first.Channel)
	if ch == nil {
		return jobs.Permanent(fmt.Errorf("no channel %q", first.Channel))
	}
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
	sending := make([]int64, len(todo))
	for i, n := range todo {
		sending[i] = n.ID
	}
	r.Log().Info("Sending to %s: %s", first.Channel, msg.Title)
	err = ch.Send(ctx, to, msg)
	var rl *RateLimitedError
	if errors.As(err, &rl) {
		return jobs.Defer(rl.RetryAfter, "the channel asked to wait")
	}
	if err != nil {
		if werr := s.d.Write(ctx, func(tx *sqlx.Tx) error {
			return db.ExecIn(ctx, tx, `UPDATE notifications SET attempts = attempts + 1, last_error = ? WHERE id IN (?)`, cut(err.Error(), 500), sending)
		}); werr != nil {
			return werr
		}
		return err
	}
	return s.d.Write(ctx, func(tx *sqlx.Tx) error {
		return db.ExecIn(ctx, tx, `UPDATE notifications SET state = 'sent', attempts = attempts + 1, last_error = '', sent_at = ? WHERE id IN (?)`, db.At(s.Now()), sending)
	})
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
		lines[i] = n.Message.Title
		if n.Message.Body != "" {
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
	n, err := db.Get[struct {
		ID       int64  `db:"id"`
		EventID  int64  `db:"event_id"`
		Channel  string `db:"channel"`
		MemberID int64  `db:"member_id"`
	}](ctx, tx, `UPDATE notifications SET state = 'failed', last_error = ? WHERE job_id = ? RETURNING id, event_id, channel, member_id`,
		cut(cause.Error(), 500), j.ID)
	if err != nil {
		s.log.Error("notify: giving up", "job", j.ID, "error", err)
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
