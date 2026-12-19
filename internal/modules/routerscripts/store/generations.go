package store

import (
	"context"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/db"
)

type Generation struct {
	ID               int64                      `db:"id"`
	OwnerID          int64                      `db:"owner_id"`
	ScriptID         int64                      `db:"script_id"`
	Version          int                        `db:"version"`
	RouterName       string                     `db:"router_name"`
	FileName         string                     `db:"file_name"`
	Vals             db.JSON[map[string]string] `db:"vals"`
	Secrets          []byte                     `db:"secrets"`
	Changed          db.CSV                     `db:"changed"`
	LinkID           int64                      `db:"link_id"`
	LinkName         string                     `db:"link_name"`
	LinkCreated      bool                       `db:"link_created"`
	RouterID         int64                      `db:"router_id"`
	RouterRegistered bool                       `db:"router_registered"`
	KeyFingerprint   string                     `db:"key_fingerprint"`
	CreatedAt        db.Time                    `db:"created_at"`
	CreatedBy        string                     `db:"created_by"`
}

const generationSelect = `SELECT id, owner_id, script_id, version, router_name, file_name, vals, secrets, changed,
	coalesce(link_id, 0) AS link_id, link_name, link_created, coalesce(router_id, 0) AS router_id, router_registered,
	key_fingerprint, created_at, created_by FROM rscripts_generations`

func InsertGeneration(ctx context.Context, x sqlx.ExtContext, g Generation) (int64, error) {
	return db.Insert(ctx, x, `INSERT INTO rscripts_generations (owner_id, script_id, version, router_name, file_name, created_at, created_by)
		VALUES (?, ?, ?, ?, ?, ?, ?)`, g.OwnerID, g.ScriptID, g.Version, g.RouterName, g.FileName, g.CreatedAt, g.CreatedBy)
}

func UpdateGeneration(ctx context.Context, x sqlx.ExtContext, g Generation) error {
	var secrets any
	if len(g.Secrets) > 0 {
		secrets = g.Secrets
	}
	return db.Exec(ctx, x, `UPDATE rscripts_generations SET vals = ?, secrets = ?, changed = ?, link_id = ?, link_name = ?,
		link_created = ?, router_id = ?, router_registered = ?, key_fingerprint = ? WHERE id = ?`,
		g.Vals, secrets, g.Changed, db.Nullable(g.LinkID), g.LinkName, g.LinkCreated, db.Nullable(g.RouterID), g.RouterRegistered, g.KeyFingerprint, g.ID)
}

func GetGeneration(ctx context.Context, q sqlx.QueryerContext, id int64, scope access.Scope) (Generation, error) {
	return db.Get[Generation](ctx, q, generationSelect+` WHERE id = ? AND ? IN (0, owner_id)`, id, scope)
}

func ScriptGenerations(ctx context.Context, q sqlx.QueryerContext, scriptID int64, scope access.Scope) ([]Generation, error) {
	return db.Select[Generation](ctx, q, generationSelect+` WHERE script_id = ? AND ? IN (0, owner_id) ORDER BY id DESC`, scriptID, scope)
}

func AllGenerations(ctx context.Context, q sqlx.QueryerContext, scope access.Scope) ([]Generation, error) {
	return db.Select[Generation](ctx, q, generationSelect+` WHERE ? IN (0, owner_id) ORDER BY id DESC`, scope)
}

type FetchURL struct {
	ID           int64   `db:"id"`
	GenerationID int64   `db:"generation_id"`
	State        string  `db:"state"` // waiting, used, expired, replaced
	CreatedAt    db.Time `db:"created_at"`
	CreatedBy    string  `db:"created_by"`
	ExpiresAt    db.Time `db:"expires_at"`
	EndedAt      db.Time `db:"ended_at"`
	IP           string  `db:"ip"`
	UserAgent    string  `db:"user_agent"`
}

func (u FetchURL) Live(now time.Time) bool {
	return u.State == "waiting" && now.Before(u.ExpiresAt.Time)
}

const fetchURLSelect = `SELECT id, generation_id, state, created_at, created_by, expires_at, ended_at, ip, user_agent FROM rscripts_fetch_urls`

func InsertFetchURL(ctx context.Context, x sqlx.ExtContext, u FetchURL, lookup []byte) (int64, error) {
	return db.Insert(ctx, x, `INSERT INTO rscripts_fetch_urls (generation_id, token, token_lookup, state, created_at, created_by, expires_at)
		VALUES (?, X'', ?, 'waiting', ?, ?, ?)`, u.GenerationID, lookup, u.CreatedAt, u.CreatedBy, u.ExpiresAt)
}

func SetFetchToken(ctx context.Context, x sqlx.ExtContext, id int64, sealed []byte) error {
	return db.Exec(ctx, x, `UPDATE rscripts_fetch_urls SET token = ? WHERE id = ? AND state = 'waiting'`, sealed, id)
}

func FetchToken(ctx context.Context, q sqlx.QueryerContext, id int64) ([]byte, error) {
	return db.Get[[]byte](ctx, q, `SELECT token FROM rscripts_fetch_urls WHERE id = ? AND state = 'waiting'`, id)
}

func WaitingFetchURL(ctx context.Context, q sqlx.QueryerContext, generationID int64) (FetchURL, error) {
	return db.Get[FetchURL](ctx, q, fetchURLSelect+` WHERE generation_id = ? AND state = 'waiting'`, generationID)
}

func FetchURLByLookup(ctx context.Context, q sqlx.QueryerContext, lookup []byte, now db.Time) (FetchURL, error) {
	return db.Get[FetchURL](ctx, q, fetchURLSelect+` WHERE token_lookup = ? AND state = 'waiting' AND expires_at > ?`, lookup, now)
}

func EndFetchURL(ctx context.Context, x sqlx.ExtContext, id int64, state string, at db.Time) error {
	return db.Exec(ctx, x, `UPDATE rscripts_fetch_urls SET state = ?, ended_at = ?, token = NULL, token_lookup = NULL
		WHERE id = ? AND state = 'waiting'`, state, at, id)
}

func UseFetchURL(ctx context.Context, x sqlx.ExtContext, id int64, now db.Time, ip, ua string) (bool, error) {
	return db.ExecChanged(ctx, x, `UPDATE rscripts_fetch_urls SET state = 'used', ended_at = ?, ip = ?, user_agent = ?, token = NULL, token_lookup = NULL
		WHERE id = ? AND state = 'waiting' AND expires_at > ?`, now, ip, ua, id, now)
}

func ExpiredFetchURLs(ctx context.Context, q sqlx.QueryerContext, now db.Time) ([]FetchURL, error) {
	return db.Select[FetchURL](ctx, q, fetchURLSelect+` WHERE state = 'waiting' AND expires_at <= ? ORDER BY id`, now)
}

func FetchURLs(ctx context.Context, q sqlx.QueryerContext, generationID int64) ([]FetchURL, error) {
	return db.Select[FetchURL](ctx, q, fetchURLSelect+` WHERE generation_id = ? ORDER BY id DESC`, generationID)
}
