package store

import (
	"context"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/tikhonp/proxier/internal/platform/db"
)

const (
	CountryFresh = 30 * 24 * time.Hour
	CountryRetry = 24 * time.Hour
	appKey       = `CASE WHEN app = '' THEN 'ua:' || user_agent ELSE app END`
	PreviewApp   = "Link preview"
	counted      = ` AND app <> '` + PreviewApp + `'`
)

type Fetch struct {
	ID        int64   `db:"id"`
	LinkID    int64   `db:"link_id"`
	At        db.Time `db:"at"`
	IP        string  `db:"ip"`
	Network   string  `db:"network"`
	UserAgent string  `db:"user_agent"`
	App       string  `db:"app"`
	Format    string  `db:"format"`
	Outcome   string  `db:"outcome"`
	Country   string  `db:"country"`
}

func InsertFetch(ctx context.Context, x sqlx.ExtContext, f Fetch) (int64, error) {
	return db.Insert(ctx, x, `INSERT INTO subs_fetches (link_id, at, ip, network, user_agent, app, format, outcome) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		f.LinkID, f.At, f.IP, f.Network, f.UserAgent, f.App, f.Format, f.Outcome)
}
func Fetches(ctx context.Context, q sqlx.QueryerContext, linkID, before int64, limit int) ([]Fetch, error) {
	query, args := `SELECT f.id, f.link_id, f.at, f.ip, f.network, f.user_agent, f.app, f.format, f.outcome, coalesce(c.country, '') AS country FROM subs_fetches f LEFT JOIN subs_network_countries c ON c.network = f.network WHERE f.link_id = ?`, []any{linkID}
	if before > 0 {
		query, args = query+` AND f.id < ?`, append(args, before)
	}
	return db.Select[Fetch](ctx, q, query+` ORDER BY f.id DESC LIMIT ?`, append(args, limit)...)
}
func FetchCountsSince(ctx context.Context, q sqlx.QueryerContext, since db.Time) (map[int64]int, error) {
	return db.SelectMap[int64, int](ctx, q, `SELECT link_id AS k, count(*) AS v FROM subs_fetches WHERE at >= ? GROUP BY link_id`, since)
}

type WindowCount struct {
	LinkID   int64 `db:"link_id"`
	Networks int   `db:"networks"`
	Apps     int   `db:"apps"`
}

func WindowCounts(ctx context.Context, q sqlx.QueryerContext, since, until db.Time, linkID int64) ([]WindowCount, error) {
	query, args := `SELECT link_id, count(DISTINCT network) AS networks, count(DISTINCT `+appKey+`) AS apps FROM subs_fetches WHERE at > ? AND at <= ?`+counted, []any{since, until}
	if linkID != 0 {
		query, args = query+` AND link_id = ?`, append(args, linkID)
	}
	return db.Select[WindowCount](ctx, q, query+` GROUP BY link_id ORDER BY link_id`, args...)
}

type Group struct {
	Key     string `db:"k"`
	Country string `db:"country"`
	Fetches int    `db:"n"`
}

func FetchNetworks(ctx context.Context, q sqlx.QueryerContext, linkID int64, since db.Time) ([]Group, error) {
	return db.Select[Group](ctx, q, `SELECT f.network AS k, coalesce(c.country, '') AS country, count(*) AS n FROM subs_fetches f LEFT JOIN subs_network_countries c ON c.network = f.network WHERE f.link_id = ? AND f.at > ?`+counted+` GROUP BY f.network ORDER BY n DESC, k`, linkID, since)
}
func FetchApps(ctx context.Context, q sqlx.QueryerContext, linkID int64, since db.Time) ([]Group, error) {
	return db.Select[Group](ctx, q, `SELECT `+appKey+` AS k, '' AS country, count(*) AS n FROM subs_fetches WHERE link_id = ? AND at > ?`+counted+` GROUP BY k ORDER BY n DESC, k`, linkID, since)
}
func PruneFetches(ctx context.Context, x sqlx.ExtContext, before db.Time) (int64, error) {
	return db.ExecAffected(ctx, x, `DELETE FROM subs_fetches WHERE at < ?`, before)
}
func HasNetworkCountry(ctx context.Context, q sqlx.QueryerContext, network string) (bool, error) {
	return db.Exists(ctx, q, `SELECT count(*) FROM subs_network_countries WHERE network = ?`, network)
}
func NetworksToLookUp(ctx context.Context, q sqlx.QueryerContext, since db.Time, limit int) ([]string, error) {
	return db.Select[string](ctx, q, `SELECT DISTINCT f.network FROM subs_fetches f WHERE f.at >= ? AND NOT EXISTS (SELECT 1 FROM subs_network_countries c WHERE c.network = f.network) ORDER BY f.network LIMIT ?`, since, limit)
}
func PutNetworkCountry(ctx context.Context, x sqlx.ExtContext, network, country string, at db.Time) error {
	return db.Exec(ctx, x, `INSERT INTO subs_network_countries (network, country, looked_up_at) VALUES (?, ?, ?) ON CONFLICT (network) DO UPDATE SET country = excluded.country, looked_up_at = excluded.looked_up_at`, network, country, at)
}
func PruneCountries(ctx context.Context, x sqlx.ExtContext, fresh, retry db.Time) (int64, error) {
	return db.ExecAffected(ctx, x, `DELETE FROM subs_network_countries WHERE (country <> '' AND looked_up_at <= ?) OR (country = '' AND looked_up_at <= ?)`, fresh, retry)
}
