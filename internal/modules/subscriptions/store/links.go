// Package store holds the SQL queries for the subscriptions module.
package store

import (
	"context"
	"database/sql"

	"github.com/jmoiron/sqlx"
	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/db"
)

type FieldErrors = db.FieldErrors

var ErrNotFound = db.ErrNotFound

func Unique(err error, column string) bool { return db.Unique(err, column) }

type Link struct {
	ID               int64          `db:"id"`
	OwnerID          int64          `db:"owner_id"`
	SubscriptionID   db.NullInt64   `db:"subscription_id"`
	Name             string         `db:"name"`
	Note             string         `db:"note"`
	State            string         `db:"state"`
	ExpiresAt        db.Time        `db:"expires_at"`
	Language         string         `db:"language"`
	Format           sql.NullString `db:"format"`
	AlertNetworks    db.NullInt64   `db:"alert_networks"`
	AlertApps        db.NullInt64   `db:"alert_apps"`
	AlertsMuted      bool           `db:"alerts_muted"`
	AlertedAt        db.Time        `db:"alerted_at"`
	ExpiryWarnedAt   db.Time        `db:"expiry_warned_at"`
	ExpiredAt        db.Time        `db:"expired_at"`
	CreatedAt        db.Time        `db:"created_at"`
	DisabledAt       db.Time        `db:"disabled_at"`
	DeletedAt        db.Time        `db:"deleted_at"`
	LastFetchAt      db.Time        `db:"last_fetch_at"`
	LastFetchApp     string         `db:"last_fetch_app"`
	LastFetchNetwork string         `db:"last_fetch_network"`
}

const linkCols = `id, owner_id, subscription_id, name, note, state, expires_at, language, format, alert_networks, alert_apps, alerts_muted, alerted_at, expiry_warned_at, expired_at, created_at, disabled_at, deleted_at, last_fetch_at, last_fetch_app, last_fetch_network`

func InsertLink(ctx context.Context, x sqlx.ExtContext, l Link, lookup []byte) (int64, error) {
	return db.Insert(ctx, x, `INSERT INTO subs_links (owner_id, subscription_id, name, note, token, token_lookup, state, expires_at, language, created_at) VALUES (?, ?, ?, ?, X'', ?, 'active', ?, ?, ?)`,
		l.OwnerID, l.SubscriptionID, l.Name, l.Note, lookup, l.ExpiresAt, l.Language, l.CreatedAt)
}
func SetToken(ctx context.Context, x sqlx.ExtContext, id int64, sealed, lookup []byte) error {
	return db.Exec(ctx, x, `UPDATE subs_links SET token = ?, token_lookup = ? WHERE id = ?`, sealed, lookup, id)
}
func Token(ctx context.Context, q sqlx.QueryerContext, id int64) ([]byte, error) {
	return db.Get[[]byte](ctx, q, `SELECT token FROM subs_links WHERE id = ?`, id)
}
func GetLink(ctx context.Context, q sqlx.QueryerContext, id int64, scope access.Scope) (Link, error) {
	return db.Get[Link](ctx, q, `SELECT `+linkCols+` FROM subs_links WHERE id = ? AND ? IN (0, owner_id)`, id, scope)
}
func LinkByLookup(ctx context.Context, q sqlx.QueryerContext, lookup []byte) (Link, error) {
	return db.Get[Link](ctx, q, `SELECT `+linkCols+` FROM subs_links WHERE token_lookup = ?`, lookup)
}
func ListLinks(ctx context.Context, q sqlx.QueryerContext, scope access.Scope) ([]Link, error) {
	return db.Select[Link](ctx, q, `SELECT `+linkCols+` FROM subs_links WHERE ? IN (0, owner_id) ORDER BY id`, scope)
}
func LinksOfSubscription(ctx context.Context, q sqlx.QueryerContext, subID int64, scope access.Scope) ([]Link, error) {
	return db.Select[Link](ctx, q, `SELECT `+linkCols+` FROM subs_links WHERE subscription_id = ? AND ? IN (0, owner_id) ORDER BY name, id`, subID, scope)
}

type LinkSummary struct {
	ID           int64   `db:"id"`
	Name         string  `db:"name"`
	Subscription string  `db:"sub_name"`
	State        string  `db:"state"`
	ExpiresAt    db.Time `db:"expires_at"`
}

func LiveLinkSummaries(ctx context.Context, q sqlx.QueryerContext, scope access.Scope) ([]LinkSummary, error) {
	return db.Select[LinkSummary](ctx, q, `SELECT l.id, l.name, coalesce(s.name, '') AS sub_name, l.state, l.expires_at FROM subs_links l LEFT JOIN subs_subscriptions s ON s.id = l.subscription_id WHERE l.state <> 'deleted' AND ? IN (0, l.owner_id) ORDER BY l.name, l.id`, scope)
}
func LinkNameTaken(ctx context.Context, q sqlx.QueryerContext, name string, except int64) (bool, error) {
	return db.Exists(ctx, q, `SELECT count(*) FROM subs_links WHERE name = ? AND state <> 'deleted' AND id <> ?`, name, except)
}
func SetLinkState(ctx context.Context, x sqlx.ExtContext, id int64, state string, disabledAt, deletedAt db.Time) error {
	return db.Exec(ctx, x, `UPDATE subs_links SET state = ?, disabled_at = ?, deleted_at = ? WHERE id = ?`, state, disabledAt, deletedAt, id)
}
func SetLinkSubscription(ctx context.Context, x sqlx.ExtContext, id, subID int64) error {
	return db.Exec(ctx, x, `UPDATE subs_links SET subscription_id = ? WHERE id = ?`, subID, id)
}
func SetLinkExpiry(ctx context.Context, x sqlx.ExtContext, id int64, expires db.Time) error {
	return db.Exec(ctx, x, `UPDATE subs_links SET expires_at = ?, expiry_warned_at = NULL, expired_at = NULL WHERE id = ?`, expires, id)
}
func EditLink(ctx context.Context, x sqlx.ExtContext, id int64, name, note, language string, format sql.NullString) error {
	return db.Exec(ctx, x, `UPDATE subs_links SET name = ?, note = ?, language = ?, format = ? WHERE id = ?`, name, note, language, format, id)
}
func SetLastFetch(ctx context.Context, x sqlx.ExtContext, id int64, at db.Time, app, network string) error {
	return db.Exec(ctx, x, `UPDATE subs_links SET last_fetch_at = ?, last_fetch_app = ?, last_fetch_network = ? WHERE id = ?`, at, app, network, id)
}
func SetAllUnhealthy(ctx context.Context, x sqlx.ExtContext, subID int64, at db.Time) error {
	return db.Exec(ctx, x, `UPDATE subs_subscriptions SET all_unhealthy_at = ? WHERE id = ?`, at, subID)
}

type Due struct {
	ID        int64   `db:"id"`
	ExpiresAt db.Time `db:"expires_at"`
}

func ExpiredUnmarked(ctx context.Context, q sqlx.QueryerContext, now db.Time) ([]Due, error) {
	return db.Select[Due](ctx, q, `SELECT id, expires_at FROM subs_links WHERE state = 'active' AND expires_at IS NOT NULL AND expires_at <= ? AND expired_at IS NULL ORDER BY id`, now)
}
func ExpiringUnwarned(ctx context.Context, q sqlx.QueryerContext, now, until db.Time) ([]Due, error) {
	return db.Select[Due](ctx, q, `SELECT id, expires_at FROM subs_links WHERE state = 'active' AND expires_at > ? AND expires_at <= ? AND expiry_warned_at IS NULL ORDER BY id`, now, until)
}
func MarkExpired(ctx context.Context, x sqlx.ExtContext, id int64, at db.Time) error {
	return db.Exec(ctx, x, `UPDATE subs_links SET expired_at = ? WHERE id = ?`, at, id)
}
func MarkWarned(ctx context.Context, x sqlx.ExtContext, id int64, at db.Time) error {
	return db.Exec(ctx, x, `UPDATE subs_links SET expiry_warned_at = ? WHERE id = ?`, at, id)
}
func EraseTombstones(ctx context.Context, x sqlx.ExtContext, before db.Time) (int64, error) {
	return db.ExecAffected(ctx, x, `UPDATE subs_links SET token = NULL, token_lookup = NULL WHERE state = 'deleted' AND deleted_at <= ? AND token IS NOT NULL`, before)
}
func SetAlertedAt(ctx context.Context, x sqlx.ExtContext, id int64, at db.Time) error {
	return db.Exec(ctx, x, `UPDATE subs_links SET alerted_at = ? WHERE id = ?`, at, id)
}
func SetAlertLimits(ctx context.Context, x sqlx.ExtContext, id int64, networks, apps db.NullInt64, muted bool) error {
	return db.Exec(ctx, x, `UPDATE subs_links SET alert_networks = ?, alert_apps = ?, alerts_muted = ? WHERE id = ?`, networks, apps, muted, id)
}

type CutOff struct {
	ID        int64   `db:"id"`
	LinkID    int64   `db:"link_id"`
	CreatedAt db.Time `db:"created_at"`
	CreatedBy string  `db:"created_by"`
}

type CutOffItem struct {
	CutOffID   int64        `db:"cutoff_id"`
	Position   int          `db:"position"`
	ServerID   int64        `db:"server_id"`
	ServerName string       `db:"server_name"`
	State      string       `db:"state"`
	JobID      db.NullInt64 `db:"job_id"`
	Error      string       `db:"error"`
}

const cutOffItemCols = `cutoff_id, position, server_id, server_name, state, job_id, error`

func InsertCutOff(ctx context.Context, x sqlx.ExtContext, linkID int64, at db.Time, by string) (int64, error) {
	return db.Insert(ctx, x, `INSERT INTO subs_cutoffs (link_id, created_at, created_by) VALUES (?, ?, ?)`, linkID, at, by)
}
func InsertCutOffItem(ctx context.Context, x sqlx.ExtContext, it CutOffItem) error {
	return db.Exec(ctx, x, `INSERT INTO subs_cutoff_items (cutoff_id, position, server_id, server_name, state, error) VALUES (?, ?, ?, ?, ?, ?)`,
		it.CutOffID, it.Position, it.ServerID, it.ServerName, it.State, it.Error)
}
func LatestCutOff(ctx context.Context, q sqlx.QueryerContext, linkID int64) (CutOff, error) {
	return db.Get[CutOff](ctx, q, `SELECT id, link_id, created_at, created_by FROM subs_cutoffs WHERE link_id = ? ORDER BY id DESC LIMIT 1`, linkID)
}
func CutOffItems(ctx context.Context, q sqlx.QueryerContext, cutoffID int64) ([]CutOffItem, error) {
	return db.Select[CutOffItem](ctx, q, `SELECT `+cutOffItemCols+` FROM subs_cutoff_items WHERE cutoff_id = ? ORDER BY position`, cutoffID)
}
func RunningCutOffItem(ctx context.Context, q sqlx.QueryerContext, jobID int64) (CutOffItem, error) {
	return db.Get[CutOffItem](ctx, q, `SELECT `+cutOffItemCols+` FROM subs_cutoff_items WHERE job_id = ? AND state = 'running' LIMIT 1`, jobID)
}
func SetCutOffItem(ctx context.Context, x sqlx.ExtContext, cutoffID int64, position int, state string, jobID int64, errText string) error {
	return db.Exec(ctx, x, `UPDATE subs_cutoff_items SET state = ?, job_id = ?, error = ? WHERE cutoff_id = ? AND position = ?`,
		state, db.NullInt64(jobID), errText, cutoffID, position)
}
func OtherActiveLinks(ctx context.Context, q sqlx.QueryerContext, serverIDs []int64, except int64, now db.Time) (int, int, error) {
	if len(serverIDs) == 0 {
		return 0, 0, nil
	}
	query, args, err := sqlx.In(`SELECT count(*) AS links, count(DISTINCT subscription_id) AS subs FROM subs_links
		WHERE id <> ? AND state = 'active' AND (expires_at IS NULL OR expires_at > ?)
		AND subscription_id IN (SELECT subscription_id FROM subs_subscription_servers WHERE server_id IN (?))`, except, now, serverIDs)
	if err != nil {
		return 0, 0, err
	}
	r, err := db.Get[struct {
		Links int `db:"links"`
		Subs  int `db:"subs"`
	}](ctx, q, query, args...)
	return r.Links, r.Subs, err
}
