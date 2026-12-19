// Package links manages named secret URLs serving subscriptions: lifecycle,
// token sealing, expiry parsing, response rendering, and background maintenance.
package links

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jmoiron/sqlx"
	"github.com/tikhonp/proxier/internal/modules/servers"
	"github.com/tikhonp/proxier/internal/modules/subscriptions/conf"
	"github.com/tikhonp/proxier/internal/modules/subscriptions/output"
	"github.com/tikhonp/proxier/internal/modules/subscriptions/store"
	"github.com/tikhonp/proxier/internal/modules/subscriptions/subs"
	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/i18n"
	"github.com/tikhonp/proxier/internal/platform/jobs"
	"github.com/tikhonp/proxier/internal/platform/settings"
	"github.com/tikhonp/proxier/internal/platform/vault"
)

var (
	ErrNotFound = errors.New("links: no such link")
	ErrDeleted  = errors.New("links: the link is deleted")
)

const (
	MaxName       = 80
	MaxNote       = 1000
	JobExpiryScan = "subscriptions.expiry_scan"
)

type Link struct {
	ID, OwnerID, SubscriptionID                                       int64
	Name, Note, State, Format, LastFetchApp, LastFetchNetwork         string
	Lang                                                              i18n.Lang
	AlertNetworks, AlertApps                                          int
	AlertsMuted                                                       bool
	Expires, AlertedAt, CreatedAt, DisabledAt, DeletedAt, LastFetchAt time.Time
}

func (l Link) Expired(now time.Time) bool              { return !l.Expires.IsZero() && !now.Before(l.Expires) }
func (l Link) TombstoneEnds(d time.Duration) time.Time { return l.DeletedAt.Add(d) }
func (l Link) Status(now time.Time) string {
	if l.State == "active" && l.Expired(now) {
		return "expired"
	}
	return l.State
}

func fromRow(r store.Link) Link {
	return Link{
		ID: r.ID, OwnerID: r.OwnerID, SubscriptionID: int64(r.SubscriptionID), Name: r.Name, Note: r.Note, State: r.State,
		Expires: r.ExpiresAt.Time, Lang: i18n.Lang(r.Language), Format: r.Format.String,
		AlertNetworks: int(r.AlertNetworks), AlertApps: int(r.AlertApps), AlertsMuted: r.AlertsMuted,
		AlertedAt: r.AlertedAt.Time, CreatedAt: r.CreatedAt.Time, DisabledAt: r.DisabledAt.Time,
		DeletedAt: r.DeletedAt.Time, LastFetchAt: r.LastFetchAt.Time, LastFetchApp: r.LastFetchApp, LastFetchNetwork: r.LastFetchNetwork,
	}
}

type New struct {
	Name, Note     string
	SubscriptionID int64
	Expires        time.Time
	Lang           i18n.Lang
}
type Edit struct {
	Name, Note, Format string
	Lang               i18n.Lang
}
type Deps struct {
	DB       *db.DB
	Vault    *vault.Vault
	Events   *events.Catalog
	Settings *settings.Store
	I18n     *i18n.Catalog
	Subs     *subs.Service
	Now      func() time.Time
	BaseURL  *url.URL
	Log      *slog.Logger
	Jobs     *jobs.System
	Rotator  servers.Rotator
}
type Service struct{ d Deps }

func NewService(d Deps) *Service {
	if d.Now == nil {
		d.Now = time.Now
	}
	return &Service{d: d}
}

func Subject(id int64) events.Subject { return events.IntSubject("link", id) }
func tokenAAD(id int64) string        { return "link:" + strconv.FormatInt(id, 10) + ":token" }
func (s *Service) now() db.Time       { return db.At(s.d.Now()) }
func (s *Service) Zone(ctx context.Context) *time.Location {
	return s.d.Settings.Location(ctx, time.UTC)
}
func (s *Service) Tombstone(ctx context.Context) (time.Duration, error) {
	return s.d.Settings.GetDuration(ctx, conf.Tombstone)
}
func (s *Service) URL(token string) string {
	return strings.TrimSuffix(s.d.BaseURL.String(), "/") + "/s/" + token
}

func nullTime(t time.Time) db.Time {
	if t.IsZero() {
		return db.Time{}
	}
	return db.At(t)
}
func timeText(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(db.TimeLayout)
}
func (s *Service) record(ctx context.Context, tx *sqlx.Tx, typ string, id int64, actor string, payload map[string]any) error {
	_, err := s.d.Events.Record(ctx, tx, events.Event{Time: s.now(), Type: typ, Subject: Subject(id), Actor: actor, Payload: payload})
	return err
}
func (s *Service) Ended(ctx context.Context, l Link) (bool, error) {
	if l.State != "deleted" {
		return false, nil
	}
	period, err := s.Tombstone(ctx)
	return err == nil && !s.d.Now().Before(l.TombstoneEnds(period)), err
}
func (s *Service) DefaultLang(ctx context.Context) i18n.Lang {
	if v, err := s.d.Settings.Get(ctx, conf.LinkLanguage); err == nil && i18n.Lang(v).Valid() {
		return i18n.Lang(v)
	}
	return i18n.RU
}

func checkFields(fe store.FieldErrors, name, note string, lang i18n.Lang) {
	if n := utf8.RuneCountInString(name); n == 0 {
		fe["name"] = "links.err.name_required"
	} else if n > MaxName {
		fe["name"] = "links.err.name_long"
	}
	if utf8.RuneCountInString(note) > MaxNote {
		fe["note"] = "links.err.note_long"
	}
	if !lang.Valid() {
		fe["language"] = "links.err.language"
	}
}
func (s *Service) nameTaken(ctx context.Context, tx *sqlx.Tx, fe store.FieldErrors, name string, except int64) error {
	if fe["name"] != "" {
		return nil
	}
	taken, err := store.LinkNameTaken(ctx, tx, name, except)
	if taken {
		fe["name"] = "links.err.name_taken"
	}
	return err
}
func (s *Service) sealToken(ctx context.Context, tx *sqlx.Tx, id int64, token string) error {
	return store.SetToken(ctx, tx, id, s.d.Vault.SealString(token, tokenAAD(id)), s.d.Vault.Lookup(token))
}
func getSub(ctx context.Context, q sqlx.QueryerContext, id int64, scope access.Scope) (store.Subscription, error) {
	sub, err := store.GetSubscription(ctx, q, id, scope)
	if errors.Is(err, store.ErrNotFound) {
		return sub, subs.ErrNotFound
	}
	return sub, err
}

func (s *Service) Create(ctx context.Context, w access.Who, n New, actor string) (int64, error) {
	var id int64
	return id, s.d.DB.Write(ctx, func(tx *sqlx.Tx) (err error) { id, _, err = s.CreateTx(ctx, tx, w, n, actor); return })
}

func (s *Service) CreateTx(ctx context.Context, tx *sqlx.Tx, w access.Who, n New, actor string) (int64, string, error) {
	n.Name, n.Note = strings.TrimSpace(n.Name), strings.TrimSpace(n.Note)
	fe := store.FieldErrors{}
	checkFields(fe, n.Name, n.Note, n.Lang)
	if !n.Expires.IsZero() && !n.Expires.After(s.d.Now()) {
		fe["expiry"] = "links.err.expiry_past"
	}
	sub, err := getSub(ctx, tx, n.SubscriptionID, w.Scope(access.Subscriptions).Writable())
	if errors.Is(err, subs.ErrNotFound) {
		fe["subscription"] = "links.err.subscription"
	} else if err != nil {
		return 0, "", err
	}
	if err := s.nameTaken(ctx, tx, fe, n.Name, 0); err != nil {
		return 0, "", err
	}
	if len(fe) > 0 {
		return 0, "", fe
	}
	token := vault.NewToken()
	id, err := store.InsertLink(ctx, tx, store.Link{
		OwnerID: w.Member, SubscriptionID: db.NullInt64(n.SubscriptionID), Name: n.Name, Note: n.Note,
		ExpiresAt: nullTime(n.Expires), Language: string(n.Lang), CreatedAt: s.now(),
	}, s.d.Vault.Lookup(token))
	if err != nil {
		if store.Unique(err, "subs_links.name") {
			return 0, "", store.FieldErrors{"name": "links.err.name_taken"}
		}
		return 0, "", err
	}
	if err := s.sealToken(ctx, tx, id, token); err != nil {
		return 0, "", err
	}
	return id, token, s.record(ctx, tx, "link.created", id, actor, map[string]any{"subscription": sub.Name, "expiry": timeText(n.Expires)})
}

func (s *Service) Get(ctx context.Context, id int64, scope access.Scope) (Link, error) {
	r, err := store.GetLink(ctx, s.d.DB.R, id, scope)
	if errors.Is(err, store.ErrNotFound) {
		return Link{}, ErrNotFound
	}
	return fromRow(r), err
}

func (s *Service) ByToken(ctx context.Context, token string) (Link, bool, error) {
	r, err := store.LinkByLookup(ctx, s.d.DB.R, s.d.Vault.Lookup(token))
	if errors.Is(err, store.ErrNotFound) {
		return Link{}, false, nil
	}
	return fromRow(r), err == nil, err
}

func (s *Service) Token(ctx context.Context, id int64, scope access.Scope) (string, error) {
	if l, err := s.Get(ctx, id, scope); err != nil {
		return "", err
	} else if l.State == "deleted" {
		return "", ErrDeleted
	}
	blob, err := store.Token(ctx, s.d.DB.R, id)
	if err != nil {
		return "", err
	}
	return s.d.Vault.OpenString(blob, tokenAAD(id))
}

func ToChange(ctx context.Context, q sqlx.QueryerContext, id int64, scope access.Scope) (store.Link, error) {
	l, err := store.GetLink(ctx, q, id, scope)
	switch {
	case errors.Is(err, store.ErrNotFound):
		return l, ErrNotFound
	case err != nil:
		return l, err
	case !scope.Writes(l.OwnerID):
		return l, access.Forbidden(access.Subscriptions)
	case l.State == "deleted":
		return l, ErrDeleted
	default:
		return l, nil
	}
}

func (s *Service) change(ctx context.Context, id int64, scope access.Scope, fn func(*sqlx.Tx, store.Link) error) error {
	return s.d.DB.Write(ctx, func(tx *sqlx.Tx) error {
		l, err := ToChange(ctx, tx, id, scope)
		if err != nil {
			return err
		}
		return fn(tx, l)
	})
}

func (s *Service) setState(ctx context.Context, id int64, scope access.Scope, state, ev, actor string) error {
	return s.change(ctx, id, scope, func(tx *sqlx.Tx, l store.Link) error {
		if l.State == state {
			return nil
		}
		var dis, del db.Time
		if state == "disabled" {
			dis = s.now()
		} else if state == "deleted" {
			dis, del = l.DisabledAt, s.now()
		}
		if err := store.SetLinkState(ctx, tx, id, state, dis, del); err != nil {
			return err
		}
		return s.record(ctx, tx, ev, id, actor, nil)
	})
}

func (s *Service) Disable(ctx context.Context, id int64, scope access.Scope, actor string) error {
	return s.setState(ctx, id, scope, "disabled", "link.disabled", actor)
}
func (s *Service) Enable(ctx context.Context, id int64, scope access.Scope, actor string) error {
	return s.setState(ctx, id, scope, "active", "link.enabled", actor)
}
func (s *Service) Delete(ctx context.Context, id int64, scope access.Scope, actor string) error {
	return s.setState(ctx, id, scope, "deleted", "link.deleted", actor)
}
func (s *Service) RegenerateToken(ctx context.Context, id int64, scope access.Scope, actor string) error {
	token := vault.NewToken()
	return s.change(ctx, id, scope, func(tx *sqlx.Tx, _ store.Link) error {
		if err := s.sealToken(ctx, tx, id, token); err != nil {
			return err
		}
		return s.record(ctx, tx, "link.token_regenerated", id, actor, nil)
	})
}

func (s *Service) move(ctx context.Context, tx *sqlx.Tx, id int64, fromName string, to int64, toName, actor string) error {
	if err := store.SetLinkSubscription(ctx, tx, id, to); err != nil {
		return err
	}
	return s.record(ctx, tx, "link.subscription_changed", id, actor, map[string]any{"from": fromName, "to": toName})
}

func (s *Service) ChangeSubscription(ctx context.Context, id int64, scope access.Scope, subscriptionID int64, actor string) error {
	return s.change(ctx, id, scope, func(tx *sqlx.Tx, l store.Link) error {
		if int64(l.SubscriptionID) == subscriptionID {
			return nil
		}
		from, err := store.GetSubscription(ctx, tx, int64(l.SubscriptionID), access.All)
		if err != nil {
			return err
		}
		next, err := getSub(ctx, tx, subscriptionID, scope.Writable())
		if err != nil {
			return err
		}
		return s.move(ctx, tx, l.ID, from.Name, subscriptionID, next.Name, actor)
	})
}

func (s *Service) MoveAll(ctx context.Context, fromSub, toSub int64, scope access.Scope, actor string) (int, error) {
	if fromSub == toSub {
		return 0, subs.ErrNotFound
	}
	moved := 0
	return moved, s.d.DB.Write(ctx, func(tx *sqlx.Tx) error {
		from, err := getSub(ctx, tx, fromSub, scope.Writable())
		if err != nil {
			return err
		}
		to, err := getSub(ctx, tx, toSub, scope.Writable())
		if err != nil {
			return err
		}
		list, err := store.LinksOfSubscription(ctx, tx, fromSub, scope.Writable())
		if err != nil {
			return err
		}
		for _, l := range list {
			if l.State != "deleted" {
				if err := s.move(ctx, tx, l.ID, from.Name, toSub, to.Name, actor); err != nil {
					return err
				}
				moved++
			}
		}
		return nil
	})
}

func (s *Service) SetExpiry(ctx context.Context, id int64, scope access.Scope, expires time.Time, actor string) error {
	if !expires.IsZero() && !expires.After(s.d.Now()) {
		return store.FieldErrors{"expiry": "links.err.expiry_past"}
	}
	next := nullTime(expires)
	return s.change(ctx, id, scope, func(tx *sqlx.Tx, l store.Link) error {
		if l.ExpiresAt.Equal(next.Time) {
			return nil
		}
		if err := store.SetLinkExpiry(ctx, tx, id, next); err != nil {
			return err
		}
		return s.record(ctx, tx, "link.expiry_changed", id, actor, map[string]any{"from": timeText(l.ExpiresAt.Time), "to": timeText(next.Time)})
	})
}

func (s *Service) Edit(ctx context.Context, id int64, scope access.Scope, e Edit, actor string) error {
	e.Name, e.Note = strings.TrimSpace(e.Name), strings.TrimSpace(e.Note)
	fe := store.FieldErrors{}
	checkFields(fe, e.Name, e.Note, e.Lang)
	return s.change(ctx, id, scope, func(tx *sqlx.Tx, l store.Link) error {
		if err := s.nameTaken(ctx, tx, fe, e.Name, id); err != nil {
			return err
		}
		if e.Format != "" {
			if sub, err := store.GetSubscription(ctx, tx, int64(l.SubscriptionID), access.All); err != nil {
				return err
			} else if !slices.Contains(sub.Formats, e.Format) {
				fe["format"] = "links.err.format"
			}
		}
		if len(fe) > 0 {
			return fe
		}
		var fields []string
		for _, c := range []struct {
			k string
			d bool
		}{{"name", l.Name != e.Name}, {"note", l.Note != e.Note}, {"language", l.Language != string(e.Lang)}, {"format", l.Format.String != e.Format}} {
			if c.d {
				fields = append(fields, c.k)
			}
		}
		if len(fields) == 0 {
			return nil
		}
		if err := store.EditLink(ctx, tx, id, e.Name, e.Note, string(e.Lang), sql.NullString{String: e.Format, Valid: e.Format != ""}); err != nil {
			if store.Unique(err, "subs_links.name") {
				return store.FieldErrors{"name": "links.err.name_taken"}
			}
			return err
		}
		return s.record(ctx, tx, "link.changed", id, actor, map[string]any{"fields": strings.Join(fields, ", ")})
	})
}

func (s *Service) OfSubscription(ctx context.Context, subID int64, scope access.Scope) ([]Link, error) {
	list, err := store.LinksOfSubscription(ctx, s.d.DB.R, subID, scope)
	var out []Link
	for _, r := range list {
		if r.State != "deleted" {
			out = append(out, fromRow(r))
		}
	}
	return out, err
}

type Filter struct {
	Name, State    string
	SubscriptionID int64
	ExpiringWithin time.Duration
}
type Row struct {
	Link
	Subscription string
	Fetches24h   int
}

func (f Filter) Matches(l Link, now time.Time) bool {
	st := l.Status(now)
	if (f.State == "" || f.State == "live") && st == "deleted" || (f.State != "" && f.State != "live" && f.State != "all" && st != f.State) {
		return false
	}
	if f.SubscriptionID != 0 && l.SubscriptionID != f.SubscriptionID {
		return false
	}
	if f.Name != "" && !strings.Contains(strings.ToLower(l.Name), strings.ToLower(strings.TrimSpace(f.Name))) {
		return false
	}
	return f.ExpiringWithin <= 0 || (st == "active" && !l.Expires.IsZero() && l.Expires.Sub(now) <= f.ExpiringWithin)
}

func (s *Service) List(ctx context.Context, scope access.Scope, f Filter) ([]Row, error) {
	all, err := store.ListLinks(ctx, s.d.DB.R, scope)
	if err != nil {
		return nil, err
	}
	names, err := store.SubNames(ctx, s.d.DB.R)
	if err != nil {
		return nil, err
	}
	now := s.d.Now()
	counts, err := store.FetchCountsSince(ctx, s.d.DB.R, db.At(now.Add(-24*time.Hour)))
	if err != nil {
		return nil, err
	}
	var out []Row
	for _, r := range all {
		if l := fromRow(r); f.Matches(l, now) {
			out = append(out, Row{Link: l, Subscription: names[l.SubscriptionID], Fetches24h: counts[l.ID]})
		}
	}
	slices.SortStableFunc(out, func(a, b Row) int {
		if a.LastFetchAt.IsZero() != b.LastFetchAt.IsZero() {
			if a.LastFetchAt.IsZero() {
				return 1
			}
			return -1
		}
		if c := b.LastFetchAt.Compare(a.LastFetchAt); c != 0 {
			return c
		}
		return cmp.Compare(a.Name, b.Name)
	})
	return out, nil
}

func (s *Service) Fetches(ctx context.Context, id, before int64, limit int) ([]store.Fetch, error) {
	return store.Fetches(ctx, s.d.DB.R, id, before, limit)
}

type Served struct {
	output.Response
	Format, Title, Contact string
	Loc                    *i18n.Localizer
}

func (s *Service) Serve(ctx context.Context, l Link, query string, masked bool) (Served, error) {
	sub := subs.Subscription{Formats: output.Names(), DefaultFormat: "uri-plain", UpdateHours: 12, Title: l.Name}
	var served []output.Server
	if l.State != "deleted" || l.SubscriptionID != 0 {
		var err error
		if sub, err = s.d.Subs.Get(ctx, l.SubscriptionID, access.All); err != nil {
			return Served{}, err
		}
		members, err := s.d.Subs.Members(ctx, sub.ID, access.All)
		if err != nil {
			return Served{}, err
		}
		served = subs.InService(members)
	}
	format, err := output.PickFormat(query, sub.Formats, sub.DefaultFormat, l.Format)
	if err != nil {
		return Served{}, err
	}
	contact, err := s.d.Settings.Get(ctx, "general.admin_contact")
	if err != nil {
		return Served{}, err
	}
	loc := s.d.I18n.Localizer(l.Lang, s.Zone(ctx))
	resp, err := output.Build(loc, output.Request{
		Link: output.Link{State: l.State, Expires: l.Expires}, Title: sub.Title, UpdateHours: sub.UpdateHours,
		Format: format, Servers: served, Hide: sub.Hide, Contact: contact, Now: s.d.Now(), Masked: masked, ScoreNames: sub.ScoreNames,
	})
	return Served{Response: resp, Format: format, Title: sub.Title, Contact: contact, Loc: loc}, err
}

func ParseExpiry(mode, date, clock string, zone *time.Location, now time.Time) (time.Time, error) {
	if mode != "on" {
		return time.Time{}, nil
	}
	day, err := time.ParseInLocation("2006-01-02", strings.TrimSpace(date), zone)
	if err != nil {
		return time.Time{}, store.FieldErrors{"expiry": "links.err.expiry_date"}
	}
	at := day.AddDate(0, 0, 1)
	if clock = strings.TrimSpace(clock); clock != "" {
		hm, err := time.Parse("15:04", clock)
		if err != nil {
			return time.Time{}, store.FieldErrors{"expiry": "links.err.expiry_time"}
		}
		at = time.Date(day.Year(), day.Month(), day.Day(), hm.Hour(), hm.Minute(), 0, 0, zone)
	}
	if !at.After(now) {
		return time.Time{}, store.FieldErrors{"expiry": "links.err.expiry_past"}
	}
	return at.UTC(), nil
}

func DateOnly(expires time.Time, zone *time.Location) bool {
	t := expires.In(zone)
	return t.Hour() == 0 && t.Minute() == 0 && t.Second() == 0
}

func (s *Service) ExpiryStep(ctx context.Context, now time.Time, actor string) error {
	warning, err := s.d.Settings.GetDuration(ctx, conf.ExpiryWarning)
	if err != nil {
		return err
	}
	at := db.At(now)
	return s.d.DB.Write(ctx, func(tx *sqlx.Tx) error {
		run := func(due []store.Due, err error, mark func(context.Context, sqlx.ExtContext, int64, db.Time) error, typ string) error {
			if err != nil {
				return err
			}
			for _, d := range due {
				if err := mark(ctx, tx, d.ID, at); err != nil {
					return err
				}
				if _, err := s.d.Events.Record(ctx, tx, events.Event{Time: at, Type: typ, Subject: Subject(d.ID), Actor: actor, Payload: map[string]any{"expiry": timeText(d.ExpiresAt.Time)}}); err != nil {
					return err
				}
			}
			return nil
		}
		due, err := store.ExpiredUnmarked(ctx, tx, at)
		if err := run(due, err, store.MarkExpired, "link.expired"); err != nil {
			return err
		}
		soon, err := store.ExpiringUnwarned(ctx, tx, at, db.At(now.Add(warning)))
		return run(soon, err, store.MarkWarned, "link.expiring_soon")
	})
}

func (s *Service) TombstoneStep(ctx context.Context, now time.Time) error {
	period, err := s.Tombstone(ctx)
	if err != nil {
		return err
	}
	return s.d.DB.Write(ctx, func(tx *sqlx.Tx) error { _, err := store.EraseTombstones(ctx, tx, db.At(now.Add(-period))); return err })
}

func (s *Service) PruneStep(ctx context.Context, now time.Time) error {
	retention, err := s.d.Settings.GetDuration(ctx, conf.FetchRetention)
	if err != nil {
		return err
	}
	return s.d.DB.Write(ctx, func(tx *sqlx.Tx) error {
		if _, err := store.PruneFetches(ctx, tx, db.At(now.Add(-retention))); err != nil {
			return err
		}
		_, err := store.PruneCountries(ctx, tx, db.At(now.Add(-store.CountryFresh)), db.At(now.Add(-store.CountryRetry)))
		return err
	})
}

func (s *Service) JobType() jobs.Type {
	return jobs.MaintenanceJob(JobExpiryScan,
		jobs.Step{Name: "expiry", Run: func(ctx context.Context, r *jobs.Run) error { return s.ExpiryStep(ctx, s.d.Now(), r.Info().Actor()) }},
		jobs.Step{Name: "tombstones", Run: func(ctx context.Context, _ *jobs.Run) error { return s.TombstoneStep(ctx, s.d.Now()) }},
		jobs.Step{Name: "prune", Run: func(ctx context.Context, _ *jobs.Run) error { return s.PruneStep(ctx, s.d.Now()) }},
	)
}
func (s *Service) Schedule() jobs.Schedule {
	return jobs.Periodic(JobExpiryScan, 15*time.Minute, time.Minute, "expiry_scan")
}
