// Package links manages named secret URLs serving subscriptions: lifecycle,
// token sealing, expiry parsing, public fetch serving, alerts, cut-offs, and maintenance.
package links

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jmoiron/sqlx"
	"github.com/labstack/echo/v5"
	"github.com/tikhonp/proxier/internal/modules/servers"
	"github.com/tikhonp/proxier/internal/modules/subscriptions/conf"
	"github.com/tikhonp/proxier/internal/modules/subscriptions/linkpage"
	"github.com/tikhonp/proxier/internal/modules/subscriptions/output"
	"github.com/tikhonp/proxier/internal/modules/subscriptions/subs"
	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/geoip"
	"github.com/tikhonp/proxier/internal/platform/i18n"
	"github.com/tikhonp/proxier/internal/platform/jobs"
	"github.com/tikhonp/proxier/internal/platform/settings"
	"github.com/tikhonp/proxier/internal/platform/vault"
)

var (
	ErrNotFound     = errors.New("links: no such link")
	ErrDeleted      = errors.New("links: the link is deleted")
	ErrNoRotator    = errors.New("links: no rotator")
	ErrNotRetryable = errors.New("links: only a failed rotation can be retried")
	tokenShape      = regexp.MustCompile(`^[A-Za-z0-9_-]{20,64}$`)
	appPatterns     = [][]string{
		{previewApp, "google-read-aloud", "telegrambot", "whatsapp", "facebookexternalhit", "slackbot", "discordbot", "twitterbot", "linkedinbot", "skypeuripreview", "vkshare"},
		{"Happ", "happ"}, {"v2RayTun", "v2raytun"}, {"Hiddify", "hiddify"}, {"Shadowrocket", "shadowrocket"}, {"Streisand", "streisand"},
		{"v2rayNG", "v2rayng"}, {"v2rayN", "v2rayn"}, {"FoXray", "foxray"}, {"Throne", "throne"}, {"NekoBox / NekoRay", "nekobox", "nekoray"},
		{"Karing", "karing"}, {"INCY", "incy"}, {"Stash", "stash"}, {"sing-box", "sing-box", "sfi", "sfa", "sfm"},
		{"Clash / mihomo", "clash", "mihomo", "meta"}, {"Browser", "mozilla"}, {"curl / scripts", "curl", "wget", "python", "go-http-client"},
	}
)

const (
	MaxName, MaxNote, MaxAlertLimit, MaxUA                                  = 80, 1000, 1000, 256
	AlertWindow                                                             = 24 * time.Hour
	JobExpiryScan                                                           = "subscriptions.expiry_scan"
	JobSharedScan                                                           = "subscriptions.shared_scan"
	JobCountries                                                            = "subscriptions.network_countries"
	ReasonNotInService                                                      = "not in service"
	ReasonNothing                                                           = "no rotatable values"
	ReasonRotationOff                                                       = "rotation off"
	CutOffSubscriberName                                                    = "subscriptions.cutoff"
	previewApp                                                              = "Link preview"
	countedSQL                                                              = ` AND app <> '` + previewApp + `'`
	appKeySQL                                                               = `CASE WHEN app = '' THEN 'ua:' || user_agent ELSE app END`
	linkCols                                                                = `l.id, l.owner_id AS ownerid, coalesce(l.subscription_id, 0) AS subscriptionid, l.name, l.note, l.state, l.expires_at AS expires, l.language AS lang, coalesce(l.format, '') AS format, coalesce(l.alert_networks, 0) AS alertnetworks, coalesce(l.alert_apps, 0) AS alertapps, l.alerts_muted AS alertsmuted, l.alerted_at AS alertedat, l.created_at AS createdat, l.disabled_at AS disabledat, l.deleted_at AS deletedat, l.last_fetch_at AS lastfetchat, l.last_fetch_app AS lastfetchapp, l.last_fetch_network AS lastfetchnetwork`
	cutoffItemCols                                                          = `cutoff_id AS cutoffid, position, server_id AS serverid, server_name AS servername, state, coalesce(job_id, 0) AS jobid, error`
	countryFresh, countryRetry, lookupSince, allUnhealthyEvery, lookupBatch = 30 * 24 * time.Hour, 24 * time.Hour, 7 * 24 * time.Hour, time.Hour, 50
)

type (
	Link struct {
		ID, OwnerID, SubscriptionID                                       int64
		Name, Note, State, Format, LastFetchApp, LastFetchNetwork         string
		Lang                                                              i18n.Lang
		AlertNetworks, AlertApps                                          int
		AlertsMuted                                                       bool
		Expires, AlertedAt, CreatedAt, DisabledAt, DeletedAt, LastFetchAt db.Time
	}
	Fetch struct {
		ID, LinkID                                            int64
		At                                                    db.Time
		IP, Network, UserAgent, App, Format, Outcome, Country string
	}
	New struct {
		Name, Note     string
		SubscriptionID int64
		Expires        time.Time
		Lang           i18n.Lang
	}
	Edit struct {
		Name, Note, Format string
		Lang               i18n.Lang
	}
	Filter struct {
		Name, State    string
		SubscriptionID int64
		ExpiringWithin time.Duration
	}
	Row struct {
		Link
		Subscription string
		Fetches24h   int
	}
	Served struct {
		output.Response
		Format, Title, Contact string
		Loc                    *i18n.Localizer
	}
	CutOffPlan struct {
		Link                  Link
		Rotate, Skip          []PlanServer
		OtherLinks, OtherSubs int
		RotationOff           bool
	}
	PlanServer struct {
		ServerID             int64
		Name, Health, Reason string
	}
	CutOff struct {
		ID        int64
		CreatedAt db.Time
		CreatedBy string
		Items     []CutOffItem
	}
	CutOffItem struct {
		CutOffID, ServerID, JobID int64
		Position                  int
		ServerName, State, Error  string
	}
	AlertLimits struct {
		Networks, Apps int
		Muted, Default bool
	}
	AlertCount struct {
		Key, Country string
		Fetches      int
	}
	AlertCounts struct{ Networks, Apps []AlertCount }
	WindowCount struct {
		LinkID         int64
		Networks, Apps int
	}
	Deps struct {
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
	Service struct{ d Deps }
)

func grab[T any](ep *error, fn func() (T, error)) (v T) {
	if *ep == nil {
		v, *ep = fn()
	}
	return v
}
func exec(ctx context.Context, tx *sqlx.Tx, ep *error, q string, args ...any) {
	if *ep == nil {
		*ep = db.Exec(ctx, tx, q, args...)
	}
}
func changed(kv ...any) string {
	var out []string
	for i := 0; i < len(kv); i += 2 {
		if kv[i+1].(bool) {
			out = append(out, kv[i].(string))
		}
	}
	return strings.Join(out, ", ")
}
func NewService(d Deps) *Service {
	if d.Now == nil {
		d.Now = time.Now
	}
	return &Service{d: d}
}
func (l Link) Expired(now time.Time) bool              { return !l.Expires.IsZero() && !now.Before(l.Expires.Time) }
func (l Link) TombstoneEnds(d time.Duration) time.Time { return l.DeletedAt.Add(d) }
func (l Link) Status(now time.Time) string {
	if l.State == "active" && l.Expired(now) {
		return "expired"
	}
	return l.State
}
func (c CutOff) Busy() bool {
	return slices.ContainsFunc(c.Items, func(it CutOffItem) bool { return it.State == "waiting" || it.State == "running" })
}
func Subject(id int64) events.Subject { return events.IntSubject("link", id) }
func tokenAAD(id int64) string        { return "link:" + strconv.FormatInt(id, 10) + ":token" }
func (s *Service) CanCutOff() bool    { return s.d.Rotator != nil }
func (s *Service) Rotates(ctx context.Context) (bool, error) {
	return s.d.Settings.GetBool(ctx, conf.CutOffRotates)
}
func (s *Service) Zone(ctx context.Context) *time.Location {
	return s.d.Settings.Location(ctx, time.UTC)
}
func (s *Service) Tombstone(ctx context.Context) (time.Duration, error) {
	return s.d.Settings.GetDuration(ctx, conf.Tombstone)
}
func (s *Service) URL(token string) string {
	return strings.TrimSuffix(s.d.BaseURL.String(), "/") + "/s/" + token
}
func (s *Service) HasAlert(l Link, now time.Time) bool {
	return !l.AlertsMuted && !l.AlertedAt.IsZero() && now.Sub(l.AlertedAt.Time) < AlertWindow
}
func (s *Service) rec(ctx context.Context, tx *sqlx.Tx, ep *error, at time.Time, typ string, sub events.Subject, actor string, p map[string]any) {
	if *ep == nil {
		_, *ep = s.d.Events.Record(ctx, tx, events.Event{Time: db.At(at), Type: typ, Subject: sub, Actor: actor, Payload: p})
	}
}
func timeText(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(db.TimeLayout)
}
func (s *Service) DefaultLang(ctx context.Context) i18n.Lang {
	if v, err := s.d.Settings.Get(ctx, conf.LinkLanguage); err == nil && i18n.Lang(v).Valid() {
		return i18n.Lang(v)
	}
	return i18n.RU
}

func getOr[T any](ctx context.Context, q sqlx.QueryerContext, nf error, sql string, args ...any) (T, error) {
	v, err := db.Get[T](ctx, q, sql, args...)
	if errors.Is(err, db.ErrNotFound) {
		return v, nf
	}
	return v, err
}
func getLink(ctx context.Context, q sqlx.QueryerContext, id int64, scope access.Scope) (Link, error) {
	return getOr[Link](ctx, q, ErrNotFound, `SELECT `+linkCols+` FROM subs_links l WHERE l.id = ? AND ? IN (0, l.owner_id)`, id, scope)
}
func subName(ctx context.Context, q sqlx.QueryerContext, id int64, scope access.Scope) (string, error) {
	return getOr[string](ctx, q, subs.ErrNotFound, `SELECT name FROM subs_subscriptions WHERE id = ? AND ? IN (0, owner_id)`, id, scope)
}
func checkFields(ctx context.Context, tx *sqlx.Tx, fe db.FieldErrors, name, note string, lang i18n.Lang, except int64) error {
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
	if fe["name"] == "" {
		if taken, err := db.Exists(ctx, tx, `SELECT count(*) FROM subs_links WHERE name = ? AND state <> 'deleted' AND id <> ?`, name, except); err != nil {
			return err
		} else if taken {
			fe["name"] = "links.err.name_taken"
		}
	}
	if len(fe) > 0 {
		return fe
	}
	return nil
}
func (s *Service) sealToken(ctx context.Context, tx *sqlx.Tx, ep *error, id int64, token string) {
	exec(ctx, tx, ep, `UPDATE subs_links SET token = ?, token_lookup = ? WHERE id = ?`, s.d.Vault.SealString(token, tokenAAD(id)), s.d.Vault.Lookup(token), id)
}

func (s *Service) Create(ctx context.Context, w access.Who, n New, actor string) (id int64, err error) {
	err = s.d.DB.Write(ctx, func(tx *sqlx.Tx) error { id, _, err = s.CreateTx(ctx, tx, w, n, actor); return err })
	if err != nil {
		return 0, err
	}
	return id, nil
}
func (s *Service) CreateTx(ctx context.Context, tx *sqlx.Tx, w access.Who, n New, actor string) (int64, string, error) {
	n.Name, n.Note = strings.TrimSpace(n.Name), strings.TrimSpace(n.Note)
	fe := db.FieldErrors{}
	if !n.Expires.IsZero() && !n.Expires.After(s.d.Now()) {
		fe["expiry"] = "links.err.expiry_past"
	}
	sn, err := subName(ctx, tx, n.SubscriptionID, w.Scope(access.Subscriptions).Writable())
	if errors.Is(err, subs.ErrNotFound) {
		fe["subscription"], err = "links.err.subscription", nil
	}
	if err == nil {
		err = checkFields(ctx, tx, fe, n.Name, n.Note, n.Lang, 0)
	}
	if err != nil {
		return 0, "", err
	}
	token := vault.NewToken()
	id, err := db.Insert(ctx, tx, `INSERT INTO subs_links (owner_id, subscription_id, name, note, token, token_lookup, state, expires_at, language, created_at) VALUES (?, ?, ?, ?, X'', ?, 'active', ?, ?, ?)`,
		w.Member, db.NullInt64(n.SubscriptionID), n.Name, n.Note, s.d.Vault.Lookup(token), db.At(n.Expires), string(n.Lang), db.At(s.d.Now()))
	if db.Unique(err, "subs_links.name") {
		return 0, "", db.FieldErrors{"name": "links.err.name_taken"}
	}
	s.sealToken(ctx, tx, &err, id, token)
	s.rec(ctx, tx, &err, s.d.Now(), "link.created", Subject(id), actor, map[string]any{"subscription": sn, "expiry": timeText(n.Expires)})
	if err != nil {
		return 0, "", err
	}
	return id, token, nil
}

func (s *Service) Get(ctx context.Context, id int64, scope access.Scope) (Link, error) {
	return getLink(ctx, s.d.DB.R, id, scope)
}
func (s *Service) Token(ctx context.Context, id int64, scope access.Scope) (string, error) {
	r, err := getOr[struct {
		State string
		Token []byte
	}](ctx, s.d.DB.R, ErrNotFound, `SELECT state, token FROM subs_links WHERE id = ? AND ? IN (0, owner_id)`, id, scope)
	if err == nil && r.State == "deleted" {
		return "", ErrDeleted
	}
	tok := grab(&err, func() (string, error) { return s.d.Vault.OpenString(r.Token, tokenAAD(id)) })
	return tok, err
}
func toChange(ctx context.Context, q sqlx.QueryerContext, id int64, scope access.Scope) (Link, error) {
	l, err := getLink(ctx, q, id, scope)
	if err == nil && !scope.Writes(l.OwnerID) {
		err = access.Forbidden(access.Subscriptions)
	} else if err == nil && l.State == "deleted" {
		err = ErrDeleted
	}
	return l, err
}
func (s *Service) change(ctx context.Context, id int64, scope access.Scope, fn func(*sqlx.Tx, Link) error) error {
	return s.d.DB.Write(ctx, func(tx *sqlx.Tx) error {
		l, err := toChange(ctx, tx, id, scope)
		if err != nil {
			return err
		}
		return fn(tx, l)
	})
}
func (s *Service) setState(ctx context.Context, id int64, scope access.Scope, state, ev, actor string) error {
	return s.change(ctx, id, scope, func(tx *sqlx.Tx, l Link) (err error) {
		if l.State == state {
			return nil
		}
		var dis, del db.Time
		switch state {
		case "disabled":
			dis = db.At(s.d.Now())
		case "deleted":
			dis, del = l.DisabledAt, db.At(s.d.Now())
		}
		exec(ctx, tx, &err, `UPDATE subs_links SET state = ?, disabled_at = ?, deleted_at = ? WHERE id = ?`, state, dis, del, id)
		s.rec(ctx, tx, &err, s.d.Now(), ev, Subject(id), actor, nil)
		return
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
	return s.change(ctx, id, scope, func(tx *sqlx.Tx, _ Link) (err error) {
		s.sealToken(ctx, tx, &err, id, token)
		s.rec(ctx, tx, &err, s.d.Now(), "link.token_regenerated", Subject(id), actor, nil)
		return
	})
}
func (s *Service) move(ctx context.Context, tx *sqlx.Tx, ep *error, id int64, fromName string, to int64, toName, actor string) {
	exec(ctx, tx, ep, `UPDATE subs_links SET subscription_id = ? WHERE id = ?`, to, id)
	s.rec(ctx, tx, ep, s.d.Now(), "link.subscription_changed", Subject(id), actor, map[string]any{"from": fromName, "to": toName})
}
func (s *Service) ChangeSubscription(ctx context.Context, id int64, scope access.Scope, subscriptionID int64, actor string) error {
	return s.change(ctx, id, scope, func(tx *sqlx.Tx, l Link) error {
		if l.SubscriptionID == subscriptionID {
			return nil
		}
		from, err := db.Get[string](ctx, tx, `SELECT name FROM subs_subscriptions WHERE id = ?`, l.SubscriptionID)
		next := grab(&err, func() (string, error) { return subName(ctx, tx, subscriptionID, scope.Writable()) })
		s.move(ctx, tx, &err, l.ID, from, subscriptionID, next, actor)
		return err
	})
}
func (s *Service) MoveAll(ctx context.Context, fromSub, toSub int64, scope access.Scope, actor string) (moved int, err error) {
	if fromSub == toSub {
		return 0, subs.ErrNotFound
	}
	err = s.d.DB.Write(ctx, func(tx *sqlx.Tx) error {
		moved = 0
		w := scope.Writable()
		from, err := subName(ctx, tx, fromSub, w)
		to := grab(&err, func() (string, error) { return subName(ctx, tx, toSub, w) })
		for _, id := range grab(&err, func() ([]int64, error) {
			return db.Select[int64](ctx, tx, `SELECT id FROM subs_links WHERE subscription_id = ? AND state <> 'deleted' AND ? IN (0, owner_id) ORDER BY name, id`, fromSub, w)
		}) {
			if s.move(ctx, tx, &err, id, from, toSub, to, actor); err == nil {
				moved++
			}
		}
		return err
	})
	if err != nil {
		return 0, err
	}
	return moved, nil
}
func (s *Service) SetExpiry(ctx context.Context, id int64, scope access.Scope, expires time.Time, actor string) error {
	if !expires.IsZero() && !expires.After(s.d.Now()) {
		return db.FieldErrors{"expiry": "links.err.expiry_past"}
	}
	next := db.At(expires)
	return s.change(ctx, id, scope, func(tx *sqlx.Tx, l Link) (err error) {
		if !l.Expires.Equal(next.Time) {
			exec(ctx, tx, &err, `UPDATE subs_links SET expires_at = ?, expiry_warned_at = NULL, expired_at = NULL WHERE id = ?`, next, id)
			s.rec(ctx, tx, &err, s.d.Now(), "link.expiry_changed", Subject(id), actor, map[string]any{"from": timeText(l.Expires.Time), "to": timeText(next.Time)})
		}
		return
	})
}
func (s *Service) Edit(ctx context.Context, id int64, scope access.Scope, e Edit, actor string) error {
	e.Name, e.Note = strings.TrimSpace(e.Name), strings.TrimSpace(e.Note)
	fe := db.FieldErrors{}
	return s.change(ctx, id, scope, func(tx *sqlx.Tx, l Link) error {
		if e.Format != "" {
			if fmts, err := db.Get[db.CSV](ctx, tx, `SELECT formats FROM subs_subscriptions WHERE id = ?`, l.SubscriptionID); err != nil {
				return err
			} else if !slices.Contains(fmts, e.Format) {
				fe["format"] = "links.err.format"
			}
		}
		if err := checkFields(ctx, tx, fe, e.Name, e.Note, e.Lang, id); err != nil {
			return err
		}
		fields := changed("name", l.Name != e.Name, "note", l.Note != e.Note, "language", l.Lang != e.Lang, "format", l.Format != e.Format)
		if fields == "" {
			return nil
		}
		err := db.Exec(ctx, tx, `UPDATE subs_links SET name = ?, note = ?, language = ?, format = ? WHERE id = ?`, e.Name, e.Note, string(e.Lang), db.Nullable(e.Format), id)
		if db.Unique(err, "subs_links.name") {
			return db.FieldErrors{"name": "links.err.name_taken"}
		}
		s.rec(ctx, tx, &err, s.d.Now(), "link.changed", Subject(id), actor, map[string]any{"fields": fields})
		return err
	})
}

func (s *Service) OfSubscription(ctx context.Context, subID int64, scope access.Scope) ([]Link, error) {
	return db.Select[Link](ctx, s.d.DB.R, `SELECT `+linkCols+` FROM subs_links l WHERE l.subscription_id = ? AND l.state <> 'deleted' AND ? IN (0, l.owner_id) ORDER BY l.name, l.id`, subID, scope)
}
func (f Filter) Matches(l Link, now time.Time) bool {
	st := l.Status(now)
	switch f.State {
	case "", "live":
		if st == "deleted" {
			return false
		}
	case "all":
	default:
		if st != f.State {
			return false
		}
	}
	if f.SubscriptionID != 0 && l.SubscriptionID != f.SubscriptionID {
		return false
	}
	if f.Name != "" && !strings.Contains(strings.ToLower(l.Name), strings.ToLower(strings.TrimSpace(f.Name))) {
		return false
	}
	return f.ExpiringWithin <= 0 || st == "active" && !l.Expires.IsZero() && l.Expires.Sub(now) <= f.ExpiringWithin
}
func (s *Service) List(ctx context.Context, scope access.Scope, f Filter) (out []Row, err error) {
	now := s.d.Now()
	all, err := db.Select[Row](ctx, s.d.DB.R, `SELECT `+linkCols+`, coalesce(s.name, '') AS subscription, (SELECT count(*) FROM subs_fetches f WHERE f.link_id = l.id AND f.at >= ?) AS fetches24h FROM subs_links l LEFT JOIN subs_subscriptions s ON s.id = l.subscription_id WHERE ? IN (0, l.owner_id) ORDER BY l.id`, db.At(now.Add(-24*time.Hour)), scope)
	for _, r := range all {
		if f.Matches(r.Link, now) {
			out = append(out, r)
		}
	}
	slices.SortStableFunc(out, func(a, b Row) int {
		return cmp.Or(b.LastFetchAt.Compare(a.LastFetchAt.Time), cmp.Compare(a.Name, b.Name))
	})
	return out, err
}
func (s *Service) Fetches(ctx context.Context, id, before int64, limit int) ([]Fetch, error) {
	q, args := `SELECT f.id, f.link_id AS linkid, f.at, f.ip, f.network, f.user_agent AS useragent, f.app, f.format, f.outcome, coalesce(c.country, '') AS country FROM subs_fetches f LEFT JOIN subs_network_countries c ON c.network = f.network WHERE f.link_id = ?`, []any{id}
	if before > 0 {
		q, args = q+` AND f.id < ?`, append(args, before)
	}
	return db.Select[Fetch](ctx, s.d.DB.R, q+` ORDER BY f.id DESC LIMIT ?`, append(args, limit)...)
}
func (s *Service) Serve(ctx context.Context, l Link, query string, masked bool) (Served, error) {
	sub, err := subs.Subscription{Formats: output.Names(), DefaultFormat: "uri-plain", UpdateHours: 12, Title: l.Name}, error(nil)
	var members []subs.Member
	if l.State != "deleted" || l.SubscriptionID != 0 {
		sub = grab(&err, func() (subs.Subscription, error) { return s.d.Subs.Get(ctx, l.SubscriptionID, access.All) })
		members = grab(&err, func() ([]subs.Member, error) { return s.d.Subs.Members(ctx, sub.ID, access.All) })
		if err != nil {
			return Served{}, err
		}
	}
	loc := s.d.I18n.Localizer(l.Lang, s.Zone(ctx))
	resp, format, contact, err := s.d.Subs.BuildOutput(ctx, loc, sub, members, output.Link{State: l.State, Expires: l.Expires.Time}, query, l.Format, masked)
	return Served{resp, format, sub.Title, contact, loc}, err
}

func Detect(userAgent string) string {
	ua := strings.ToLower(userAgent)
	for _, a := range appPatterns {
		for _, p := range a[1:] {
			if strings.Contains(ua, p) {
				return a[0]
			}
		}
	}
	return ""
}
func TrimUA(ua string) string { return i18n.Truncate(ua, MaxUA, "") }
func Network(ip netip.Addr) string {
	if !ip.IsValid() {
		return ""
	}
	ip, bits := ip.Unmap(), 48
	if ip.Is4() {
		bits = 24
	}
	p, _ := ip.Prefix(bits)
	return p.Masked().String()
}
func (s *Service) RegisterPublic(g *echo.Group) {
	g.GET("/s/:token", s.servePublic)
	g.HEAD("/s/:token", s.servePublic)
}
func (s *Service) servePublic(c *echo.Context) error {
	ctx, token := c.Request().Context(), c.Param("token")
	if !tokenShape.MatchString(token) {
		return echo.ErrNotFound
	}
	l, ok, err := db.GetOpt[Link](ctx, s.d.DB.R, `SELECT `+linkCols+` FROM subs_links l WHERE l.token_lookup = ?`, s.d.Vault.Lookup(token))
	if ended := ok && l.State == "deleted" && !s.d.Now().Before(l.TombstoneEnds(grab(&err, func() (time.Duration, error) { return s.Tombstone(ctx) }))); err != nil || !ok || ended {
		return cmp.Or[error](err, echo.ErrNotFound)
	}
	query := c.QueryParam("format")
	sv, err := s.Serve(ctx, l, query, false)
	if errors.Is(err, output.ErrBadFormat) {
		return echo.NewHTTPError(400, http.StatusText(400))
	} else if err != nil {
		return err
	}
	h, req, isHead := c.Response().Header(), c.Request(), c.Request().Method == http.MethodHead
	app := Detect(req.UserAgent())
	if query == "" {
		h.Set("Vary", "Accept, User-Agent")
	}
	ct, recFmt, body := cmp.Or(sv.ContentType, "text/plain; charset=utf-8"), sv.Format, sv.Body
	if query == "" && (app == previewApp || app == "Browser" && strings.Contains(strings.ToLower(strings.Join(req.Header.Values("Accept"), ",")), "text/html")) {
		ct, recFmt = "text/html; charset=utf-8", "page"
		if !isHead {
			v := linkpage.View{Outcome: sv.Outcome, Contact: sv.Contact}
			if v.Works() {
				v.Title, v.Expires, v.URL, v.Open = sv.Title, l.Expires.Time, s.URL(token), linkpage.PlatformOf(req.UserAgent())
			} else {
				v.Message = output.StubText(sv.Loc, sv.Outcome, l.Expires.Time, "")
			}
			var buf bytes.Buffer
			if err := linkpage.Page(v).Render(i18n.WithLocalizer(ctx, sv.Loc), &buf); err != nil {
				return err
			}
			body = buf.Bytes()
		}
	} else {
		for _, hd := range sv.Headers {
			h[hd.Name] = []string{hd.Value} // keep lowercase header names for apps
		}
	}
	h.Set("Content-Type", ct)
	if isHead {
		return c.NoContent(200)
	}
	s.recordFetch(c, l, recFmt, sv.Response)
	return c.Blob(200, ct, body)
}
func (s *Service) recordFetch(c *echo.Context, l Link, format string, resp output.Response) {
	ctx, ip, ua := c.Request().Context(), c.RealIP(), c.Request().UserAgent()
	addr, _ := netip.ParseAddr(ip)
	network, app, now := Network(addr), Detect(ua), db.At(s.d.Now())
	if err := s.d.DB.Write(ctx, func(tx *sqlx.Tx) (err error) {
		exec(ctx, tx, &err, `INSERT INTO subs_fetches (link_id, at, ip, network, user_agent, app, format, outcome) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`, l.ID, now, ip, network, TrimUA(ua), app, format, resp.Outcome)
		exec(ctx, tx, &err, `UPDATE subs_links SET last_fetch_at = ?, last_fetch_app = ?, last_fetch_network = ? WHERE id = ?`, now, app, network, l.ID)
		if s.d.Jobs != nil && network != "" && grab(&err, func() (string, error) { return s.d.Settings.Get(ctx, conf.NetworkCountryURL) }) != "" {
			if !grab(&err, func() (bool, error) {
				return db.Exists(ctx, tx, `SELECT count(*) FROM subs_network_countries WHERE network = ?`, network)
			}) && err == nil {
				_, err = s.d.Jobs.Enqueue(ctx, tx, jobs.Request{Type: JobCountries, CoalescingKey: "network-countries", CreatedBy: events.ActorSystem})
			}
		}
		if err != nil || !resp.AllHidden {
			return err
		}
		if last := grab(&err, func() (db.Time, error) {
			return db.Get[db.Time](ctx, tx, `SELECT all_unhealthy_at FROM subs_subscriptions WHERE id = ?`, l.SubscriptionID)
		}); err != nil || (!last.IsZero() && now.Sub(last.Time) < allUnhealthyEvery) {
			return err
		}
		exec(ctx, tx, &err, `UPDATE subs_subscriptions SET all_unhealthy_at = ? WHERE id = ?`, now, l.SubscriptionID)
		names := make([]string, len(resp.Served))
		for i, sv := range resp.Served {
			names[i] = sv.Name
		}
		s.rec(ctx, tx, &err, now.Time, "subscription.all_unhealthy", subs.Subject(l.SubscriptionID), events.ActorSystem, map[string]any{"servers": strings.Join(names, ", "), "count": len(names)})
		return
	}); err != nil {
		s.d.Log.Error("subscriptions: record fetch", "link", l.ID, "error", err)
	}
}

func ParseExpiry(mode, date, clock string, zone *time.Location, now time.Time) (time.Time, error) {
	if mode != "on" {
		return time.Time{}, nil
	}
	day, err := time.ParseInLocation("2006-01-02", strings.TrimSpace(date), zone)
	if err != nil {
		return time.Time{}, db.FieldErrors{"expiry": "links.err.expiry_date"}
	}
	at := day.AddDate(0, 0, 1)
	if clock = strings.TrimSpace(clock); clock != "" {
		hm, err := time.Parse("15:04", clock)
		if err != nil {
			return time.Time{}, db.FieldErrors{"expiry": "links.err.expiry_time"}
		}
		at = time.Date(day.Year(), day.Month(), day.Day(), hm.Hour(), hm.Minute(), 0, 0, zone)
	}
	if !at.After(now) {
		return time.Time{}, db.FieldErrors{"expiry": "links.err.expiry_past"}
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
	type due struct {
		ID        int64
		ExpiresAt db.Time
	}
	at := db.At(now)
	return s.d.DB.Write(ctx, func(tx *sqlx.Tx) (err error) {
		for _, p := range []struct {
			where, col, typ string
			args            []any
		}{
			{`expires_at IS NOT NULL AND expires_at <= ? AND expired_at IS NULL`, `expired_at`, "link.expired", []any{at}},
			{`expires_at > ? AND expires_at <= ? AND expiry_warned_at IS NULL`, `expiry_warned_at`, "link.expiring_soon", []any{at, db.At(now.Add(warning))}},
		} {
			for _, d := range grab(&err, func() ([]due, error) {
				return db.Select[due](ctx, tx, `SELECT id, expires_at AS expiresat FROM subs_links WHERE state = 'active' AND `+p.where+` ORDER BY id`, p.args...)
			}) {
				exec(ctx, tx, &err, `UPDATE subs_links SET `+p.col+` = ? WHERE id = ?`, at, d.ID)
				s.rec(ctx, tx, &err, now, p.typ, Subject(d.ID), actor, map[string]any{"expiry": timeText(d.ExpiresAt.Time)})
			}
		}
		return
	})
}
func (s *Service) TombstoneStep(ctx context.Context, now time.Time) error {
	period, err := s.Tombstone(ctx)
	if err != nil {
		return err
	}
	return s.d.DB.Write(ctx, func(tx *sqlx.Tx) error {
		return db.Exec(ctx, tx, `UPDATE subs_links SET token = NULL, token_lookup = NULL WHERE state = 'deleted' AND deleted_at <= ? AND token IS NOT NULL`, db.At(now.Add(-period)))
	})
}
func (s *Service) PruneStep(ctx context.Context, now time.Time) error {
	retention, err := s.d.Settings.GetDuration(ctx, conf.FetchRetention)
	if err != nil {
		return err
	}
	return s.d.DB.Write(ctx, func(tx *sqlx.Tx) (err error) {
		exec(ctx, tx, &err, `DELETE FROM subs_fetches WHERE at < ?`, db.At(now.Add(-retention)))
		exec(ctx, tx, &err, `DELETE FROM subs_network_countries WHERE (country <> '' AND looked_up_at <= ?) OR (country = '' AND looked_up_at <= ?)`, db.At(now.Add(-countryFresh)), db.At(now.Add(-countryRetry)))
		return
	})
}

func (s *Service) WindowCounts(ctx context.Context, now time.Time) ([]WindowCount, error) {
	return db.Select[WindowCount](ctx, s.d.DB.R, `SELECT link_id AS linkid, count(DISTINCT network) AS networks, count(DISTINCT `+appKeySQL+`) AS apps FROM subs_fetches WHERE at > ? AND at <= ?`+countedSQL+` GROUP BY link_id ORDER BY link_id`, db.At(now.Add(-AlertWindow)), db.At(now))
}
func (s *Service) AlertCounts(ctx context.Context, linkID int64, since time.Time) (AlertCounts, error) {
	at := db.At(since)
	nets, err := db.Select[AlertCount](ctx, s.d.DB.R, `SELECT f.network AS key, coalesce(c.country, '') AS country, count(*) AS fetches FROM subs_fetches f LEFT JOIN subs_network_countries c ON c.network = f.network WHERE f.link_id = ? AND f.at > ?`+countedSQL+` GROUP BY f.network ORDER BY fetches DESC, key`, linkID, at)
	apps := grab(&err, func() ([]AlertCount, error) {
		return db.Select[AlertCount](ctx, s.d.DB.R, `SELECT `+appKeySQL+` AS key, '' AS country, count(*) AS fetches FROM subs_fetches WHERE link_id = ? AND at > ?`+countedSQL+` GROUP BY key ORDER BY fetches DESC, key`, linkID, at)
	})
	return AlertCounts{nets, apps}, err
}
func (s *Service) alertDefaults(ctx context.Context) (int, int, error) {
	n, err := s.d.Settings.GetInt(ctx, conf.AlertNetworks)
	a := grab(&err, func() (int64, error) { return s.d.Settings.GetInt(ctx, conf.AlertApps) })
	return int(n), int(a), err
}
func limitsOf(n, a int, muted bool, defN, defA int) AlertLimits {
	return AlertLimits{cmp.Or(n, defN), cmp.Or(a, defA), muted, n == 0 && a == 0}
}
func (s *Service) AlertLimits(ctx context.Context, l Link) (AlertLimits, error) {
	n, a, err := s.alertDefaults(ctx)
	return limitsOf(l.AlertNetworks, l.AlertApps, l.AlertsMuted, n, a), err
}
func (s *Service) SetAlertLimits(ctx context.Context, linkID int64, scope access.Scope, networks, apps int, muted bool, actor string) error {
	fe := db.FieldErrors{}
	if networks < 0 || networks > MaxAlertLimit {
		fe["networks"] = "alerts.err.limit"
	}
	if apps < 0 || apps > MaxAlertLimit {
		fe["apps"] = "alerts.err.limit"
	}
	if len(fe) > 0 {
		return fe
	}
	return s.change(ctx, linkID, scope, func(tx *sqlx.Tx, l Link) (err error) {
		if fields := changed("alert limits", networks != l.AlertNetworks || apps != l.AlertApps, "alerts muted", muted != l.AlertsMuted); fields != "" {
			exec(ctx, tx, &err, `UPDATE subs_links SET alert_networks = ?, alert_apps = ?, alerts_muted = ? WHERE id = ?`, db.Nullable(networks), db.Nullable(apps), muted, linkID)
			s.rec(ctx, tx, &err, s.d.Now(), "link.changed", Subject(linkID), actor, map[string]any{"fields": fields})
		}
		return
	})
}
func (s *Service) ScanAlerts(ctx context.Context, now time.Time, actor string) error {
	counts, err := s.WindowCounts(ctx, now)
	if err != nil || len(counts) == 0 {
		return err
	}
	defN, defA, err := s.alertDefaults(ctx)
	if err != nil {
		return err
	}
	at := db.At(now)
	return s.d.DB.Write(ctx, func(tx *sqlx.Tx) error {
		for _, c := range counts {
			l, err := getLink(ctx, tx, c.LinkID, access.All)
			if errors.Is(err, ErrNotFound) {
				continue
			}
			lim := limitsOf(l.AlertNetworks, l.AlertApps, l.AlertsMuted, defN, defA)
			if err == nil && !lim.Muted && (c.Networks > lim.Networks || c.Apps > lim.Apps) && (l.AlertedAt.IsZero() || now.Sub(l.AlertedAt.Time) >= AlertWindow) {
				exec(ctx, tx, &err, `UPDATE subs_links SET alerted_at = ? WHERE id = ?`, at, l.ID)
				s.rec(ctx, tx, &err, now, "link.shared_suspected", Subject(l.ID), actor, map[string]any{"networks": c.Networks, "apps": c.Apps, "window": "24h"})
			}
			if err != nil {
				return err
			}
		}
		return nil
	})
}
func (s *Service) LookupCountries(ctx context.Context, now time.Time) error {
	pattern, err := s.d.Settings.Get(ctx, conf.NetworkCountryURL)
	if err != nil || pattern == "" {
		return err
	}
	nets, err := db.Select[string](ctx, s.d.DB.R, `SELECT DISTINCT f.network FROM subs_fetches f WHERE f.at >= ? AND NOT EXISTS (SELECT 1 FROM subs_network_countries c WHERE c.network = f.network) ORDER BY f.network LIMIT ?`, db.At(now.Add(-lookupSince)), lookupBatch)
	if err != nil || len(nets) == 0 {
		return err
	}
	found := make([]string, len(nets))
	for i, n := range nets {
		if p, err := netip.ParsePrefix(n); err == nil {
			found[i] = geoip.Lookup(ctx, pattern, p.Masked().Addr().String())
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
	}
	at := db.At(now)
	return s.d.DB.Write(ctx, func(tx *sqlx.Tx) (err error) {
		for i, n := range nets {
			exec(ctx, tx, &err, `INSERT INTO subs_network_countries (network, country, looked_up_at) VALUES (?, ?, ?) ON CONFLICT (network) DO UPDATE SET country = excluded.country, looked_up_at = excluded.looked_up_at`, n, found[i], at)
		}
		return
	})
}
func (s *Service) JobTypes() []jobs.Type {
	return []jobs.Type{
		jobs.MaintenanceJob(JobExpiryScan,
			jobs.Step{Name: "expiry", Run: func(ctx context.Context, r *jobs.Run) error { return s.ExpiryStep(ctx, s.d.Now(), r.Info().Actor()) }},
			jobs.Step{Name: "tombstones", Run: func(ctx context.Context, _ *jobs.Run) error { return s.TombstoneStep(ctx, s.d.Now()) }},
			jobs.Step{Name: "prune", Run: func(ctx context.Context, _ *jobs.Run) error { return s.PruneStep(ctx, s.d.Now()) }},
		),
		jobs.MaintenanceJob(JobSharedScan, jobs.Step{Name: "scan", Run: func(ctx context.Context, r *jobs.Run) error { return s.ScanAlerts(ctx, s.d.Now(), r.Info().Actor()) }}),
		jobs.MaintenanceJob(JobCountries, jobs.Step{Name: "lookup", Run: func(ctx context.Context, _ *jobs.Run) error { return s.LookupCountries(ctx, s.d.Now()) }}),
	}
}
func (s *Service) Schedules() []jobs.Schedule {
	return []jobs.Schedule{jobs.Periodic(JobExpiryScan, 15*time.Minute, time.Minute, "expiry_scan"), jobs.Periodic(JobSharedScan, 15*time.Minute, time.Minute, "shared_scan")}
}

func (s *Service) rotRequest(ctx context.Context, serverID int64, actor string) (req jobs.Request, reason string, err error) {
	if on, err := s.Rotates(ctx); err != nil {
		return req, "", err
	} else if !on {
		return req, ReasonRotationOff, nil
	}
	if req, err = s.d.Rotator.RotationRequest(ctx, serverID, actor); errors.Is(err, servers.ErrNotActive) {
		return req, ReasonNotInService, nil
	} else if errors.Is(err, servers.ErrNothingToRotate) {
		return req, ReasonNothing, nil
	}
	return req, "", err
}
func cutOffItems(ctx context.Context, q sqlx.QueryerContext, cutoffID int64) ([]CutOffItem, error) {
	return db.Select[CutOffItem](ctx, q, `SELECT `+cutoffItemCols+` FROM subs_cutoff_items WHERE cutoff_id = ? ORDER BY position`, cutoffID)
}
func setCutOffItem(ctx context.Context, tx *sqlx.Tx, cutoffID int64, pos int, state string, jobID int64, errText string) error {
	return db.Exec(ctx, tx, `UPDATE subs_cutoff_items SET state = ?, job_id = ?, error = ? WHERE cutoff_id = ? AND position = ?`, state, db.NullInt64(jobID), errText, cutoffID, pos)
}
func (s *Service) cutOffWrite(ctx context.Context, linkID int64, scope access.Scope, fn func(*sqlx.Tx, Link) error) error {
	if s.d.Rotator == nil {
		return ErrNoRotator
	}
	err := s.change(ctx, linkID, scope, fn)
	if err == nil {
		s.d.Jobs.Kick()
	}
	return err
}
func (s *Service) PlanCutOff(ctx context.Context, linkID int64, scope access.Scope) (CutOffPlan, error) {
	if s.d.Rotator == nil {
		return CutOffPlan{}, ErrNoRotator
	}
	r, err := toChange(ctx, s.d.DB.R, linkID, scope)
	members := grab(&err, func() ([]subs.Member, error) { return s.d.Subs.Members(ctx, r.SubscriptionID, access.All) })
	p, rotating := CutOffPlan{Link: r, RotationOff: !grab(&err, func() (bool, error) { return s.Rotates(ctx) })}, []int64(nil)
	for _, m := range members {
		ps := PlanServer{ServerID: m.ServerID, Name: m.Name}
		if m.InService {
			ps.Health = m.Server.Health
		}
		if ps.Reason = grab(&err, func() (string, error) { _, rs, e := s.rotRequest(ctx, m.ServerID, ""); return rs, e }); ps.Reason != "" {
			p.Skip = append(p.Skip, ps)
		} else {
			p.Rotate, rotating = append(p.Rotate, ps), append(rotating, m.ServerID)
		}
	}
	if err != nil || len(rotating) == 0 {
		return p, err
	}
	q, args, err := sqlx.In(`SELECT count(*) AS links, count(DISTINCT subscription_id) AS subs FROM subs_links WHERE id <> ? AND state = 'active' AND (expires_at IS NULL OR expires_at > ?) AND subscription_id IN (SELECT subscription_id FROM subs_subscription_servers WHERE server_id IN (?))`, linkID, db.At(s.d.Now()), rotating)
	if err == nil {
		var c struct{ Links, Subs int }
		c, err = db.Get[struct{ Links, Subs int }](ctx, s.d.DB.R, q, args...)
		p.OtherLinks, p.OtherSubs = c.Links, c.Subs
	}
	return p, err
}
func (s *Service) CutOff(ctx context.Context, linkID int64, scope access.Scope, actor string) (id int64, err error) {
	err = s.cutOffWrite(ctx, linkID, scope, func(tx *sqlx.Tx, l Link) (err error) {
		now := db.At(s.d.Now())
		if l.State == "active" {
			exec(ctx, tx, &err, `UPDATE subs_links SET state = 'disabled', disabled_at = ?, deleted_at = NULL WHERE id = ?`, now, linkID)
			s.rec(ctx, tx, &err, now.Time, "link.disabled", Subject(linkID), actor, nil)
		}
		members := grab(&err, func() ([]PlanServer, error) {
			return db.Select[PlanServer](ctx, tx, `SELECT server_id AS serverid, server_name AS name FROM subs_subscription_servers WHERE subscription_id = ? ORDER BY position`, l.SubscriptionID)
		})
		id = grab(&err, func() (int64, error) {
			return db.Insert(ctx, tx, `INSERT INTO subs_cutoffs (link_id, created_at, created_by) VALUES (?, ?, ?)`, linkID, now, actor)
		})
		var rotate, skipped []string
		for i, m := range members {
			reason := grab(&err, func() (string, error) { _, r, e := s.rotRequest(ctx, m.ServerID, actor); return r, e })
			state := "waiting"
			if reason != "" {
				state, skipped = "skipped", append(skipped, m.Name)
			} else {
				rotate = append(rotate, m.Name)
			}
			exec(ctx, tx, &err, `INSERT INTO subs_cutoff_items (cutoff_id, position, server_id, server_name, state, error) VALUES (?, ?, ?, ?, ?, ?)`, id, i+1, m.ServerID, m.Name, state, reason)
		}
		if err == nil {
			err = s.advance(ctx, tx, id, actor)
		}
		s.rec(ctx, tx, &err, now.Time, "link.cut_off", Subject(linkID), actor, map[string]any{"servers": strings.Join(rotate, ", "), "skipped": strings.Join(skipped, ", ")})
		return
	})
	if err != nil {
		return 0, err
	}
	return id, nil
}
func (s *Service) advance(ctx context.Context, tx *sqlx.Tx, cutoffID int64, actor string) error {
	items, err := cutOffItems(ctx, tx, cutoffID)
	if err != nil || slices.ContainsFunc(items, func(it CutOffItem) bool { return it.State == "running" }) {
		return err
	}
	for _, it := range items {
		if it.State != "waiting" {
			continue
		}
		req, reason, err := s.rotRequest(ctx, it.ServerID, actor)
		if err != nil {
			return err
		}
		if reason != "" {
			if err = setCutOffItem(ctx, tx, cutoffID, it.Position, "skipped", 0, reason); err != nil {
				return err
			}
			continue
		}
		e, err := s.d.Jobs.Enqueue(ctx, tx, req)
		if err != nil {
			return err
		}
		return setCutOffItem(ctx, tx, cutoffID, it.Position, "running", e.ID, "")
	}
	return nil
}
func (s *Service) RetryCutOff(ctx context.Context, linkID int64, scope access.Scope, position int, actor string) error {
	return s.cutOffWrite(ctx, linkID, scope, func(tx *sqlx.Tx, _ Link) error {
		cid, ok, err := db.GetOpt[int64](ctx, tx, `SELECT id FROM subs_cutoffs WHERE link_id = ? ORDER BY id DESC LIMIT 1`, linkID)
		if err != nil || !ok {
			return cmp.Or(err, ErrNotRetryable)
		}
		if ok, err = db.ExecChanged(ctx, tx, `UPDATE subs_cutoff_items SET state = 'waiting', job_id = NULL, error = '' WHERE cutoff_id = ? AND position = ? AND state = 'failed'`, cid, position); err != nil || !ok {
			return cmp.Or(err, ErrNotRetryable)
		}
		return s.advance(ctx, tx, cid, actor)
	})
}
func (s *Service) LatestCutOff(ctx context.Context, linkID int64) (CutOff, bool, error) {
	c, ok, err := db.GetOpt[CutOff](ctx, s.d.DB.R, `SELECT id, created_at AS createdat, created_by AS createdby FROM subs_cutoffs WHERE link_id = ? ORDER BY id DESC LIMIT 1`, linkID)
	if err != nil || !ok {
		return CutOff{}, ok, err
	}
	c.Items, err = cutOffItems(ctx, s.d.DB.R, c.ID)
	return c, err == nil, err
}
func (s *Service) CutOffSubscriber() events.Subscriber {
	return events.Subscriber{Name: CutOffSubscriberName, Types: []string{"server.credentials_rotated", "server.redeploy_failed"}, Handle: s.onRotationEnded}
}
func (s *Service) onRotationEnded(ctx context.Context, tx *sqlx.Tx, e events.Event) error {
	jobID, ok := events.JobID(e.Actor)
	if s.d.Rotator == nil || !ok || (e.Type == "server.redeploy_failed" && e.Payload["kind"] != "rotate") {
		return nil
	}
	it, found, err := db.GetOpt[CutOffItem](ctx, tx, `SELECT `+cutoffItemCols+` FROM subs_cutoff_items WHERE job_id = ? AND state = 'running' LIMIT 1`, jobID)
	if err != nil || !found {
		return err
	}
	state, msg := "done", ""
	if e.Type == "server.redeploy_failed" {
		state, msg = "failed", "cancelled"
		if !events.Bool(e.Payload, "cancelled") {
			msg, _ = e.Payload["error"].(string)
		}
	}
	if err = setCutOffItem(ctx, tx, it.CutOffID, it.Position, state, jobID, msg); err != nil {
		return err
	}
	return s.advance(ctx, tx, it.CutOffID, "event:"+strconv.FormatInt(e.ID, 10))
}
