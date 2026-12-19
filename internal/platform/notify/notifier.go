package notify

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/tikhonp/proxier/internal/platform/auth"
	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/i18n"
	"github.com/tikhonp/proxier/internal/platform/jobs"
	"github.com/tikhonp/proxier/internal/platform/ui"
)

const SubscriberName = "platform.notifier"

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
	res, err := tx.ExecContext(ctx, `
		INSERT INTO notifications (event_id, channel, member_id, lang, message, state, created_at)
		VALUES (?, ?, ?, ?, ?, 'queued', ?)
		ON CONFLICT (event_id, channel, member_id) DO NOTHING`, e.ID, c.Name(), member, string(lang), string(msg), db.At(s.Now()))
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

func (s *Service) render(ctx context.Context, e events.Event, t events.Type, lang i18n.Lang) Message {
	loc := s.cat.Localizer(lang, s.st.Location(ctx, time.UTC))
	ctx = i18n.WithLocalizer(ctx, loc)
	ref := s.name(ctx, e.Subject)
	msg, err := s.compose(ctx, e, t, loc, ref)
	if err != nil {
		s.log.Error("notify: render", "event", e.ID, "type", e.Type, "error", err)
		msg = Message{Title: e.Type}
	}
	if msg.Emoji == "" {
		msg.Emoji = t.Emoji
	}
	if msg.URL == "" {
		msg.URL = s.link(ref.Href)
	}
	if msg.URL != "" && msg.Button == "" {
		msg.Button = loc.T("notify.open")
	}
	return msg
}

func (s *Service) compose(ctx context.Context, e events.Event, t events.Type, loc *i18n.Localizer, ref ui.SubjectRef) (Message, error) {
	s.mu.RLock()
	r := s.renderers[e.Module]
	s.mu.RUnlock()
	if r != nil {
		if m, ok, err := r.RenderNotification(ctx, e, loc); err != nil || ok {
			return m, err
		}
	}
	args := i18n.Args{"subject": ref.Label, "actor": e.Actor}
	for k, v := range e.Payload {
		if _, taken := args[k]; !taken {
			args[k] = v
		}
	}
	key := "notify." + e.Type
	if !loc.Has(key) {
		return Message{}, fmt.Errorf("no text %q", key)
	}
	m := Message{Title: loc.T(key, args)}
	if t.Variant != nil {
		if v := t.Variant(e.Payload); v != "" && loc.Has(key+".body_"+v) {
			m.Body = loc.T(key+".body_"+v, args)
			return m, nil
		}
	}
	if loc.Has(key + ".body") {
		m.Body = loc.T(key+".body", args)
	}
	return m, nil
}

func (s *Service) link(href string) string {
	if s.base == nil {
		return ""
	}
	if href == "" {
		href = "/activity"
	}
	return strings.TrimRight(s.base.String(), "/") + href
}

func (s *Service) rebase(raw string) string {
	if raw == "" || s.base == nil {
		return raw
	}
	if u, err := url.Parse(raw); err == nil && u.Host != "" {
		u.Scheme, u.Host, u.User = s.base.Scheme, s.base.Host, nil
		return u.String()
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
	var named map[string]ui.SubjectRef
	var err error
	if n != nil {
		named, err = n.NameSubjects(ctx, sub.Type, []string{sub.ID})
	} else {
		named, err = s.platformNames(ctx, sub)
	}
	if err != nil {
		s.log.Error("notify: naming a subject", "subject", sub.String(), "error", err)
	}
	if ref, ok := named[sub.ID]; ok {
		return ref
	}
	return ui.SubjectRef{Label: sub.String()}
}

func (s *Service) platformNames(ctx context.Context, sub events.Subject) (map[string]ui.SubjectRef, error) {
	var ref ui.SubjectRef
	switch sub.Type {
	case "member", "admin":
		ref = ui.SubjectRef{Label: sub.String(), Href: "/settings/security"}
		if m, err := s.a.Member(ctx, auth.SubjectMember(sub)); err == nil {
			ref.Label = m.Username
		}
	case "job":
		label := "#" + sub.ID
		if typ, err := db.Get[string](ctx, s.d.R, `SELECT type FROM jobs WHERE id = ?`, sub.ID); err == nil {
			title := typ
			if k := "job." + typ; i18n.From(ctx).Has(k) {
				title = i18n.T(ctx, k)
			}
			label = i18n.T(ctx, "notify.job_name", i18n.Args{"id": sub.ID, "type": title})
		}
		ref = ui.SubjectRef{Label: label, Href: "/jobs/" + sub.ID}
	case "settings":
		ref = ui.SubjectRef{Label: sub.ID, Href: "/settings/" + sub.ID}
		if k := "settings." + sub.ID; i18n.From(ctx).Has(k) {
			ref.Label = i18n.T(ctx, k)
		}
		if sub.ID == "telegram" {
			ref.Href = "/settings/integrations/telegram"
		}
	case "schedule":
		ref = ui.SubjectRef{Label: sub.ID, Href: "/jobs?type=" + sub.ID}
	default:
		return nil, nil
	}
	return map[string]ui.SubjectRef{sub.ID: ref}, nil
}
