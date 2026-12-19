package store

import (
	"context"
	"errors"
	"maps"
	"slices"

	"github.com/jmoiron/sqlx"
	"github.com/tikhonp/proxier/internal/platform/db"
)

var ErrSlugTaken = errors.New("slug taken")

type Template struct {
	ID             int64   `db:"id"`
	Slug           string  `db:"slug"`
	Name           string  `db:"name"`
	Description    string  `db:"description"`
	DefaultVersion int     `db:"default_version"`
	ArchivedAt     db.Time `db:"archived_at"`
	CreatedAt      db.Time `db:"created_at"`
}

type DraftMeta struct {
	BasedOn   int     `db:"based_on"`
	Revision  int     `db:"revision"`
	Source    string  `db:"source"`
	UpdatedAt db.Time `db:"updated_at"`
	UpdatedBy string  `db:"updated_by"`
}

type VersionRow struct {
	ID          int64   `db:"id"`
	TemplateID  int64   `db:"template_id"`
	Number      int     `db:"number"`
	Notes       string  `db:"notes"`
	Warnings    string  `db:"warnings"`
	Source      string  `db:"source"`
	PublishedAt db.Time `db:"published_at"`
	PublishedBy string  `db:"published_by"`
}

type ServerCount struct {
	TemplateID int64  `db:"template_id"`
	Version    int    `db:"template_version"`
	State      string `db:"state"`
	N          int    `db:"n"`
}

type ServerRef struct {
	ID   int64  `db:"id"`
	Name string `db:"name"`
}

const (
	templateSelect = `SELECT id, slug, name, description, COALESCE(default_version, 0) AS default_version, archived_at, created_at FROM servers_templates`
	versionSelect  = `SELECT id, template_id, number, notes, warnings, source, published_at, published_by FROM servers_template_versions`
)

func InsertTemplate(ctx context.Context, tx sqlx.ExtContext, slug, name, description string, at db.Time) (int64, error) {
	id, err := db.Insert(ctx, tx, `INSERT INTO servers_templates (slug, name, description, created_at) VALUES (?, ?, ?, ?)`, slug, name, description, at)
	if db.Unique(err, "servers_templates.slug") {
		return 0, ErrSlugTaken
	}
	return id, err
}
func GetTemplate(ctx context.Context, q sqlx.QueryerContext, id int64) (Template, error) {
	return db.Get[Template](ctx, q, templateSelect+` WHERE id = ?`, id)
}
func ListTemplates(ctx context.Context, q sqlx.QueryerContext) ([]Template, error) {
	return db.Select[Template](ctx, q, templateSelect+` ORDER BY name, id`)
}
func CountTemplates(ctx context.Context, q sqlx.QueryerContext) (int, error) {
	return db.Count(ctx, q, `SELECT count(*) FROM servers_templates`)
}
func CountArchivedTemplates(ctx context.Context, q sqlx.QueryerContext) (int, error) {
	return db.Count(ctx, q, `SELECT count(*) FROM servers_templates WHERE archived_at IS NOT NULL`)
}
func SetDefaultVersion(ctx context.Context, tx sqlx.ExtContext, id int64, number int) error {
	return db.Exec(ctx, tx, `UPDATE servers_templates SET default_version = ? WHERE id = ?`, number, id)
}
func GetDraft(ctx context.Context, q sqlx.QueryerContext, id int64) (DraftMeta, error) {
	return db.Get[DraftMeta](ctx, q, `SELECT COALESCE(based_on, 0) AS based_on, revision, source, updated_at, updated_by FROM servers_template_drafts WHERE template_id = ?`, id)
}
func DraftFiles(ctx context.Context, q sqlx.QueryerContext, id int64) (map[string][]byte, error) {
	return db.SelectMap[string, []byte](ctx, q, `SELECT path AS k, content AS v FROM servers_draft_files WHERE template_id = ?`, id)
}
func putFiles(ctx context.Context, tx sqlx.ExtContext, query string, id int64, files map[string][]byte) error {
	for _, p := range slices.Sorted(maps.Keys(files)) {
		if err := db.Exec(ctx, tx, query, id, p, files[p]); err != nil {
			return err
		}
	}
	return nil
}
func InsertDraft(ctx context.Context, tx sqlx.ExtContext, id int64, basedOn int, source, by string, at db.Time, files map[string][]byte) error {
	if err := db.Exec(ctx, tx, `INSERT INTO servers_template_drafts (template_id, based_on, revision, source, updated_at, updated_by) VALUES (?, ?, 1, ?, ?, ?)`, id, db.Nullable(basedOn), source, at, by); err != nil {
		return err
	}
	return putFiles(ctx, tx, `INSERT INTO servers_draft_files (template_id, path, content) VALUES (?, ?, ?)`, id, files)
}
func replaceDraftFiles(ctx context.Context, tx sqlx.ExtContext, id int64, files map[string][]byte) error {
	if err := db.Exec(ctx, tx, `DELETE FROM servers_draft_files WHERE template_id = ?`, id); err != nil {
		return err
	}
	return putFiles(ctx, tx, `INSERT INTO servers_draft_files (template_id, path, content) VALUES (?, ?, ?)`, id, files)
}
func ReplaceDraft(ctx context.Context, tx sqlx.ExtContext, id int64, revision int, by string, at db.Time, files map[string][]byte) error {
	if err := db.Exec(ctx, tx, `UPDATE servers_template_drafts SET revision = ?, updated_at = ?, updated_by = ? WHERE template_id = ?`, revision, at, by, id); err != nil {
		return err
	}
	return replaceDraftFiles(ctx, tx, id, files)
}
func DeleteDraft(ctx context.Context, tx sqlx.ExtContext, id int64) error {
	return db.Exec(ctx, tx, `DELETE FROM servers_template_drafts WHERE template_id = ?`, id)
}
func LatestVersion(ctx context.Context, q sqlx.QueryerContext, id int64) (int, error) {
	return db.Count(ctx, q, `SELECT COALESCE(MAX(number), 0) FROM servers_template_versions WHERE template_id = ?`, id)
}
func GetVersion(ctx context.Context, q sqlx.QueryerContext, id int64, number int) (VersionRow, error) {
	return db.Get[VersionRow](ctx, q, versionSelect+` WHERE template_id = ? AND number = ?`, id, number)
}
func ListVersions(ctx context.Context, q sqlx.QueryerContext, id int64) ([]VersionRow, error) {
	return db.Select[VersionRow](ctx, q, versionSelect+` WHERE template_id = ? ORDER BY number DESC`, id)
}
func VersionFiles(ctx context.Context, q sqlx.QueryerContext, versionID int64) (map[string][]byte, error) {
	return db.SelectMap[string, []byte](ctx, q, `SELECT path AS k, content AS v FROM servers_template_files WHERE version_id = ?`, versionID)
}
func InsertVersion(ctx context.Context, tx sqlx.ExtContext, v VersionRow, files map[string][]byte) (int64, error) {
	id, err := db.Insert(ctx, tx, `INSERT INTO servers_template_versions (template_id, number, notes, warnings, source, published_at, published_by) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		v.TemplateID, v.Number, v.Notes, v.Warnings, v.Source, v.PublishedAt, v.PublishedBy)
	if err != nil {
		return 0, err
	}
	return id, putFiles(ctx, tx, `INSERT INTO servers_template_files (version_id, path, content) VALUES (?, ?, ?)`, id, files)
}
func UpdateTemplate(ctx context.Context, tx sqlx.ExtContext, id int64, name, description string, slug *string) error {
	err := db.Exec(ctx, tx, `UPDATE servers_templates SET name = ?, description = ?, slug = COALESCE(?, slug) WHERE id = ?`, name, description, slug, id)
	if db.Unique(err, "servers_templates.slug") {
		return ErrSlugTaken
	}
	return err
}
func SetArchived(ctx context.Context, tx sqlx.ExtContext, id int64, at *db.Time) error {
	var v any
	if at != nil {
		v = *at
	}
	return db.Exec(ctx, tx, `UPDATE servers_templates SET archived_at = ? WHERE id = ?`, v, id)
}
func DeleteTemplate(ctx context.Context, tx sqlx.ExtContext, id int64) error {
	return db.Exec(ctx, tx, `DELETE FROM servers_templates WHERE id = ?`, id)
}
func TemplateUsed(ctx context.Context, q sqlx.QueryerContext, id int64) (bool, error) {
	return db.Exists(ctx, q, `SELECT count(*) FROM servers_servers WHERE template_id = ?`, id)
}
func VersionCounts(ctx context.Context, q sqlx.QueryerContext) (map[int64]int, error) {
	return db.SelectMap[int64, int](ctx, q, `SELECT template_id AS k, count(*) AS v FROM servers_template_versions GROUP BY template_id`)
}
func DraftMetas(ctx context.Context, q sqlx.QueryerContext) (map[int64]DraftMeta, error) {
	rows, err := db.Select[struct {
		ID int64 `db:"template_id"`
		DraftMeta
	}](ctx, q, `SELECT template_id, COALESCE(based_on, 0) AS based_on, revision, source, updated_at, updated_by FROM servers_template_drafts`)
	if err != nil {
		return nil, err
	}
	out := make(map[int64]DraftMeta, len(rows))
	for _, r := range rows {
		out[r.ID] = r.DraftMeta
	}
	return out, nil
}
func ServerCounts(ctx context.Context, q sqlx.QueryerContext, templateID int64) ([]ServerCount, error) {
	return db.Select[ServerCount](ctx, q, `SELECT template_id, template_version, state, count(*) AS n FROM servers_servers WHERE (? = 0 OR template_id = ?) GROUP BY template_id, template_version, state`, templateID, templateID)
}
func ActiveServersOf(ctx context.Context, q sqlx.QueryerContext, templateID int64) ([]ServerRef, error) {
	return db.Select[ServerRef](ctx, q, `SELECT id, name FROM servers_servers WHERE state = 'active' AND template_id = ? ORDER BY name`, templateID)
}
func ResetDraft(ctx context.Context, tx sqlx.ExtContext, id int64, basedOn int, source, by string, at db.Time, files map[string][]byte) (int, error) {
	meta, err := GetDraft(ctx, tx, id)
	if errors.Is(err, ErrNotFound) {
		return 1, InsertDraft(ctx, tx, id, basedOn, source, by, at, files)
	}
	if err != nil {
		return 0, err
	}
	rev := meta.Revision + 1
	if err := db.Exec(ctx, tx, `UPDATE servers_template_drafts SET based_on = ?, source = ?, revision = ?, updated_at = ?, updated_by = ? WHERE template_id = ?`, db.Nullable(basedOn), source, rev, at, by, id); err != nil {
		return 0, err
	}
	return rev, replaceDraftFiles(ctx, tx, id, files)
}
