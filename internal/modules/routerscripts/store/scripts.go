// Package store holds every SQL statement of the router scripts module.
package store

import (
	"context"

	"github.com/jmoiron/sqlx"
	"github.com/tikhonp/proxier/internal/modules/routerscripts/params"
	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/db"
)

var ErrNotFound = db.ErrNotFound

type FieldErrors = db.FieldErrors

type Script struct {
	ID          int64   `db:"id"`
	Name        string  `db:"name"`
	Slug        string  `db:"slug"`
	Description string  `db:"description"`
	Current     int     `db:"current"`
	Archived    bool    `db:"archived"`
	CreatedAt   db.Time `db:"created_at"`
}

type ScriptRow struct {
	Script
	PublishedAt db.Time `db:"published_at"`
	Generations int     `db:"generations"`
	HasDraft    bool    `db:"has_draft"`
	DraftBody   string  `db:"draft_body"`
}

func GetScript(ctx context.Context, q sqlx.QueryerContext, id int64) (Script, error) {
	return db.Get[Script](ctx, q, `SELECT id, name, slug, description, coalesce(current_version, 0) AS current, archived, created_at FROM rscripts_scripts WHERE id = ?`, id)
}

func ListScripts(ctx context.Context, q sqlx.QueryerContext, scope access.Scope, archived bool) ([]ScriptRow, error) {
	return db.Select[ScriptRow](ctx, q, `
		SELECT s.id, s.name, s.slug, s.description, coalesce(s.current_version, 0) AS current, s.archived, s.created_at,
			v.published_at,
			(SELECT count(*) FROM rscripts_generations g WHERE g.script_id = s.id AND ? IN (0, g.owner_id)) AS generations,
			(d.script_id IS NOT NULL) AS has_draft, coalesce(d.body, '') AS draft_body
		FROM rscripts_scripts s
		LEFT JOIN rscripts_versions v ON v.script_id = s.id AND v.number = s.current_version
		LEFT JOIN rscripts_drafts d ON d.script_id = s.id
		WHERE s.archived = ? ORDER BY s.name`, scope, archived)
}

func ArchivedCount(ctx context.Context, q sqlx.QueryerContext) (int, error) {
	return db.Count(ctx, q, `SELECT count(*) FROM rscripts_scripts WHERE archived = 1`)
}

func Taken(ctx context.Context, q sqlx.QueryerContext, col, val string, except int64) (bool, error) {
	return db.Exists(ctx, q, `SELECT count(*) FROM rscripts_scripts WHERE `+col+` = ? AND id <> ?`, val, except)
}

func InsertScript(ctx context.Context, x sqlx.ExtContext, s Script) (int64, error) {
	return db.Insert(ctx, x, `INSERT INTO rscripts_scripts (name, slug, description, created_at) VALUES (?, ?, ?, ?)`, s.Name, s.Slug, s.Description, s.CreatedAt)
}

func UpdateScript(ctx context.Context, x sqlx.ExtContext, id int64, name, slug, desc string) error {
	return db.Exec(ctx, x, `UPDATE rscripts_scripts SET name = ?, slug = ?, description = ? WHERE id = ?`, name, slug, desc, id)
}

func SetCurrent(ctx context.Context, x sqlx.ExtContext, id int64, v int) error {
	return db.Exec(ctx, x, `UPDATE rscripts_scripts SET current_version = ? WHERE id = ?`, db.Nullable(v), id)
}

func SetArchived(ctx context.Context, x sqlx.ExtContext, id int64, archived bool) error {
	return db.Exec(ctx, x, `UPDATE rscripts_scripts SET archived = ? WHERE id = ?`, archived, id)
}

func DeleteScript(ctx context.Context, x sqlx.ExtContext, id int64) error {
	return db.Exec(ctx, x, `DELETE FROM rscripts_scripts WHERE id = ?`, id)
}

type Version struct {
	Number      int                       `db:"number"`
	Body        string                    `db:"body"`
	SHA256      string                    `db:"sha256"`
	Warnings    db.JSON[[]params.Finding] `db:"warnings"`
	Notes       string                    `db:"notes"`
	PublishedAt db.Time                   `db:"published_at"`
	PublishedBy string                    `db:"published_by"`
	Generations int                       `db:"generations"`
	Current     bool                      `db:"current"`
}

const versionTail = `, v.sha256, v.warnings, v.notes, v.published_at, v.published_by,
	(SELECT count(*) FROM rscripts_generations g WHERE g.script_id = v.script_id AND g.version = v.number) AS generations,
	coalesce(s.current_version = v.number, 0) AS current
	FROM rscripts_versions v JOIN rscripts_scripts s ON s.id = v.script_id`

func InsertVersion(ctx context.Context, x sqlx.ExtContext, scriptID int64, v Version) error {
	return db.Exec(ctx, x, `INSERT INTO rscripts_versions (script_id, number, body, sha256, warnings, notes, published_at, published_by)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)`, scriptID, v.Number, v.Body, v.SHA256, v.Warnings, v.Notes, v.PublishedAt, v.PublishedBy)
}

func Versions(ctx context.Context, q sqlx.QueryerContext, scriptID int64) ([]Version, error) {
	return db.Select[Version](ctx, q, `SELECT v.number, '' AS body`+versionTail+` WHERE v.script_id = ? ORDER BY v.number DESC`, scriptID)
}

func GetVersion(ctx context.Context, q sqlx.QueryerContext, scriptID int64, n int) (Version, error) {
	return db.Get[Version](ctx, q, `SELECT v.number, v.body`+versionTail+` WHERE v.script_id = ? AND v.number = ?`, scriptID, n)
}

func LastVersion(ctx context.Context, q sqlx.QueryerContext, scriptID int64) (int, error) {
	return db.Count(ctx, q, `SELECT coalesce(max(number), 0) FROM rscripts_versions WHERE script_id = ?`, scriptID)
}

type Draft struct {
	ScriptID  int64   `db:"script_id"`
	Body      string  `db:"body"`
	BasedOn   int     `db:"based_on"`
	Revision  int     `db:"revision"`
	UpdatedAt db.Time `db:"updated_at"`
	UpdatedBy string  `db:"updated_by"`
}

func GetDraft(ctx context.Context, q sqlx.QueryerContext, scriptID int64) (Draft, error) {
	return db.Get[Draft](ctx, q, `SELECT script_id, body, coalesce(based_on, 0) AS based_on, revision, updated_at, updated_by FROM rscripts_drafts WHERE script_id = ?`, scriptID)
}

func InsertDraft(ctx context.Context, x sqlx.ExtContext, d Draft) error {
	return db.Exec(ctx, x, `INSERT INTO rscripts_drafts (script_id, body, based_on, revision, updated_at, updated_by) VALUES (?, ?, ?, ?, ?, ?)`,
		d.ScriptID, d.Body, db.Nullable(d.BasedOn), d.Revision, d.UpdatedAt, d.UpdatedBy)
}

func UpdateDraft(ctx context.Context, x sqlx.ExtContext, d Draft) error {
	return db.Exec(ctx, x, `UPDATE rscripts_drafts SET body = ?, revision = ?, updated_at = ?, updated_by = ? WHERE script_id = ?`,
		d.Body, d.Revision, d.UpdatedAt, d.UpdatedBy, d.ScriptID)
}

func DeleteDraft(ctx context.Context, x sqlx.ExtContext, scriptID int64) error {
	return db.Exec(ctx, x, `DELETE FROM rscripts_drafts WHERE script_id = ?`, scriptID)
}

func Generations(ctx context.Context, q sqlx.QueryerContext, scriptID int64) (int, error) {
	return db.Count(ctx, q, `SELECT count(*) FROM rscripts_generations WHERE script_id = ?`, scriptID)
}
