// Package scripts holds router scripts: their drafts, publishing, versions,
// the current version, diffs, archive and delete.
package scripts

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"log/slog"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/aymanbagabas/go-udiff"
	"github.com/jmoiron/sqlx"
	"github.com/tikhonp/proxier/internal/modules/routerscripts/params"
	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/events"
)

const (
	MaxName, MaxDescription, MaxNotes, MaxBody = 60, 500, 500, 512 << 10
	DraftRef                                   = "draft"
	versionTail                                = `, v.sha256, v.warnings, v.notes, v.published_at, v.published_by,
	coalesce(s.current_version = v.number, 0) AS current
	FROM rscripts_versions v JOIN rscripts_scripts s ON s.id = v.script_id`
)

var (
	ErrNotFound       = errors.New("scripts: no such router script")
	ErrNoVersion      = errors.New("scripts: no such version")
	ErrNoDraft        = errors.New("scripts: the script has no draft")
	ErrDraftChanged   = errors.New("scripts: the draft changed meanwhile")
	ErrHasGenerations = errors.New("scripts: generations were made from the script")
	ErrArchived       = errors.New("scripts: the script is archived")
	slugShape         = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)
	slugRun           = regexp.MustCompile(`[^a-z0-9]+`)
)

type (
	PublishError struct {
		Findings []params.Finding
		Blocked  bool
	}
	Script struct {
		ID          int64   `db:"id"`
		Name        string  `db:"name"`
		Slug        string  `db:"slug"`
		Description string  `db:"description"`
		Current     int     `db:"current"`
		Archived    bool    `db:"archived"`
		CreatedAt   db.Time `db:"created_at"`
	}
	Version struct {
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
	Draft struct {
		ScriptID  int64   `db:"script_id"`
		Body      string  `db:"body"`
		BasedOn   int     `db:"based_on"`
		Revision  int     `db:"revision"`
		UpdatedAt db.Time `db:"updated_at"`
		UpdatedBy string  `db:"updated_by"`
	}
	New     struct{ Name, Slug, Description, Body string }
	Details struct{ Name, Slug, Description string }
	Summary struct {
		Script
		PublishedAt              time.Time
		Generations              int
		Draft                    bool
		DraftParams, DraftErrors int
	}
	Deps struct {
		DB     *db.DB
		Events *events.Catalog
		Now    func() time.Time
		Log    *slog.Logger
	}
	Service struct {
		DraftEnded func(ctx context.Context, tx *sqlx.Tx, scriptID int64, reason, actor string) error
		d          Deps
	}
)

func pick[T any](cond bool, a, b T) T {
	if cond {
		return a
	}
	return b
}
func grab[T any](ep *error, fn func() (T, error)) (v T) {
	if *ep == nil {
		v, *ep = fn()
	}
	return v
}
func do(ep *error, fn func() error) {
	if *ep == nil {
		*ep = fn()
	}
}
func (e *PublishError) Error() string {
	return pick(e.Blocked, "scripts: the draft has errors", "scripts: the draft's warnings weren't confirmed")
}
func NewService(d Deps) *Service {
	if d.Now == nil {
		d.Now = time.Now
	}
	if d.Log == nil {
		d.Log = slog.Default()
	}
	return &Service{d: d}
}
func Subject(id int64) events.Subject { return events.IntSubject("router_script", id) }
func SuggestSlug(name string) string {
	s := strings.Trim(slugRun.ReplaceAllString(strings.TrimSuffix(strings.ToLower(strings.TrimSpace(name)), ".rsc"), "-"), "-")
	return pick(len(s) > 63, strings.TrimRight(s[:min(len(s), 63)], "-"), s)
}
func Normalize(posted, stored string) string {
	lf := strings.ReplaceAll(posted, "\r\n", "\n")
	if first, _, found := strings.Cut(stored, "\n"); found && strings.HasSuffix(first, "\r") {
		return strings.ReplaceAll(lf, "\n", "\r\n")
	}
	return lf
}
func Unified(slug, from, to, a, b string) string {
	ref := func(r string) string { return pick(r == DraftRef, slug+"-draft.rsc", slug+"-v"+r+".rsc") }
	return udiff.Unified(ref(from), ref(to), a, b)
}
func scriptRow(ctx context.Context, q sqlx.QueryerContext, id int64) (Script, error) {
	v, err := db.Get[Script](ctx, q, `SELECT id, name, slug, description, coalesce(current_version, 0) AS current, archived, created_at FROM rscripts_scripts WHERE id = ?`, id)
	return v, pick(errors.Is(err, db.ErrNotFound), ErrNotFound, err)
}
func draftRow(ctx context.Context, q sqlx.QueryerContext, id int64) (Draft, error) {
	v, err := db.Get[Draft](ctx, q, `SELECT script_id, body, coalesce(based_on, 0) AS based_on, revision, updated_at, updated_by FROM rscripts_drafts WHERE script_id = ?`, id)
	return v, pick(errors.Is(err, db.ErrNotFound), ErrNoDraft, err)
}
func versionRow(ctx context.Context, q sqlx.QueryerContext, id int64, n int) (Version, error) {
	v, err := db.Get[Version](ctx, q, `SELECT v.number, v.body`+versionTail+` WHERE v.script_id = ? AND v.number = ?`, id, n)
	return v, pick(errors.Is(err, db.ErrNotFound), ErrNoVersion, err)
}
func exec(ep *error, ctx context.Context, x sqlx.ExtContext, q string, args ...any) {
	if *ep == nil {
		*ep = db.Exec(ctx, x, q, args...)
	}
}
func ins(ep *error, ctx context.Context, x sqlx.ExtContext, q string, args ...any) (id int64) {
	if *ep == nil {
		id, *ep = db.Insert(ctx, x, q, args...)
	}
	return id
}
func (s *Service) rec(ep *error, ctx context.Context, tx *sqlx.Tx, typ string, id int64, actor string, payload map[string]any) {
	if *ep == nil {
		_, *ep = s.d.Events.Record(ctx, tx, events.Event{Time: db.At(s.d.Now()), Type: typ, Subject: Subject(id), Actor: actor, Payload: payload})
	}
}
func (s *Service) execRec(ctx context.Context, tx *sqlx.Tx, q string, args []any, typ string, id int64, actor string, payload map[string]any) (err error) {
	exec(&err, ctx, tx, q, args...)
	s.rec(&err, ctx, tx, typ, id, actor, payload)
	return err
}
func (s *Service) writeScript(ctx context.Context, id int64, fn func(*sqlx.Tx, Script) error) error {
	return s.d.DB.Write(ctx, func(tx *sqlx.Tx) error {
		sc, err := scriptRow(ctx, tx, id)
		do(&err, func() error { return fn(tx, sc) })
		return err
	})
}
func (s *Service) writeDraft(ctx context.Context, id int64, revision int, fn func(*sqlx.Tx, Draft) error) error {
	return s.writeScript(ctx, id, func(tx *sqlx.Tx, _ Script) error {
		d, err := draftRow(ctx, tx, id)
		if err == nil && d.Revision != revision {
			err = ErrDraftChanged
		}
		do(&err, func() error { return fn(tx, d) })
		return err
	})
}
func (s *Service) endDraft(ctx context.Context, tx *sqlx.Tx, id int64, reason, actor string) error {
	if s.DraftEnded != nil {
		return s.DraftEnded(ctx, tx, id, reason, actor)
	}
	return nil
}
func checkDetails(ctx context.Context, q sqlx.QueryerContext, d Details, except int64, fe db.FieldErrors) (Details, error) {
	d.Name, d.Slug, d.Description = strings.TrimSpace(d.Name), strings.TrimSpace(d.Slug), strings.TrimSpace(d.Description)
	d.Slug = pick(d.Slug == "", SuggestSlug(d.Name), d.Slug)
	for _, c := range []struct {
		col, val string
		ok       bool
	}{
		{"name", d.Name, utf8.RuneCountInString(d.Name) >= 1 && utf8.RuneCountInString(d.Name) <= MaxName},
		{"slug", d.Slug, slugShape.MatchString(d.Slug)},
	} {
		if !c.ok {
			fe[c.col] = "scripts.err." + c.col
		} else if taken, err := db.Exists(ctx, q, `SELECT count(*) FROM rscripts_scripts WHERE `+c.col+` = ? AND id <> ?`, c.val, except); err != nil {
			return d, err
		} else if taken {
			fe[c.col] = "scripts.err." + c.col + "_taken"
		}
	}
	if utf8.RuneCountInString(d.Description) > MaxDescription {
		fe["description"] = "scripts.err.description"
	}
	return d, nil
}
func checkBody(body string, fe db.FieldErrors) {
	switch {
	case body == "":
		fe["body"] = "scripts.err.body_empty"
	case len(body) > MaxBody:
		fe["body"] = "scripts.err.body_large"
	case !utf8.ValidString(body) || strings.ContainsRune(body, 0):
		fe["body"] = "scripts.err.body_binary"
	}
}

func (s *Service) Get(ctx context.Context, id int64) (Script, error) {
	return scriptRow(ctx, s.d.DB.R, id)
}
func (s *Service) Names(ctx context.Context, ids []int64) (map[int64]string, error) {
	if len(ids) == 0 {
		return map[int64]string{}, nil
	}
	rows, err := db.SelectIn[struct {
		ID   int64  `db:"id"`
		Name string `db:"name"`
	}](ctx, s.d.DB.R, `SELECT id, name FROM rscripts_scripts WHERE id IN (?)`, ids)
	out := make(map[int64]string, len(rows))
	for _, r := range rows {
		out[r.ID] = r.Name
	}
	return out, err
}
func (s *Service) Draft(ctx context.Context, id int64) (Draft, error) {
	return draftRow(ctx, s.d.DB.R, id)
}
func (s *Service) ArchivedCount(ctx context.Context) (int, error) {
	return db.Count(ctx, s.d.DB.R, `SELECT count(*) FROM rscripts_scripts WHERE archived = 1`)
}
func (s *Service) Generations(ctx context.Context, id int64) (int, error) {
	return db.Count(ctx, s.d.DB.R, `SELECT count(*) FROM rscripts_generations WHERE script_id = ?`, id)
}
func (s *Service) Create(ctx context.Context, n New, actor string) (id int64, err error) {
	err = s.d.DB.Write(ctx, func(tx *sqlx.Tx) error {
		fe := db.FieldErrors{}
		d, err := checkDetails(ctx, tx, Details{n.Name, n.Slug, n.Description}, 0, fe)
		if checkBody(n.Body, fe); err != nil || len(fe) > 0 {
			return pick(err != nil, err, error(fe))
		}
		now := db.At(s.d.Now())
		id = ins(&err, ctx, tx, `INSERT INTO rscripts_scripts (name, slug, description, created_at) VALUES (?, ?, ?, ?)`, d.Name, d.Slug, d.Description, now)
		exec(&err, ctx, tx, `INSERT INTO rscripts_drafts (script_id, body, based_on, revision, updated_at, updated_by) VALUES (?, ?, NULL, 1, ?, ?)`, id, n.Body, now, actor)
		s.rec(&err, ctx, tx, "routerscript.created", id, actor, map[string]any{"name": d.Name})
		return err
	})
	return pick(err != nil, 0, id), err
}
func (s *Service) List(ctx context.Context, scope access.Scope, archived bool) ([]Summary, error) {
	rows, err := db.Select[struct {
		Script
		PublishedAt db.Time `db:"published_at"`
		Generations int     `db:"generations"`
		HasDraft    bool    `db:"has_draft"`
		DraftBody   string  `db:"draft_body"`
	}](ctx, s.d.DB.R, `SELECT s.id, s.name, s.slug, s.description, coalesce(s.current_version, 0) AS current, s.archived, s.created_at,
		v.published_at, (SELECT count(*) FROM rscripts_generations g WHERE g.script_id = s.id AND ? IN (0, g.owner_id)) AS generations,
		(d.script_id IS NOT NULL) AS has_draft, coalesce(d.body, '') AS draft_body
		FROM rscripts_scripts s LEFT JOIN rscripts_versions v ON v.script_id = s.id AND v.number = s.current_version
		LEFT JOIN rscripts_drafts d ON d.script_id = s.id WHERE s.archived = ? ORDER BY s.name`, scope, archived)
	out := make([]Summary, len(rows))
	for i, r := range rows {
		out[i] = Summary{Script: r.Script, PublishedAt: r.PublishedAt.Time, Generations: r.Generations}
		if r.HasDraft {
			p := params.Parse([]byte(r.DraftBody))
			out[i].Draft, out[i].DraftParams, out[i].DraftErrors = true, len(p.Params), len(p.Errors())
		}
	}
	return out, err
}
func (s *Service) Edit(ctx context.Context, id int64, d Details, actor string) (changed bool, err error) {
	err = s.writeScript(ctx, id, func(tx *sqlx.Tx, cur Script) error {
		changed = false
		fe, det := db.FieldErrors{}, d
		if cur.Current > 0 && strings.TrimSpace(det.Slug) == "" {
			det.Slug = cur.Slug
		}
		det, err := checkDetails(ctx, tx, det, id, fe)
		if cur.Current > 0 && det.Slug != cur.Slug && fe["slug"] == "" {
			fe["slug"] = "scripts.err.slug_fixed"
		}
		if err != nil || len(fe) > 0 {
			return pick(err != nil, err, error(fe))
		}
		var fields []string
		for _, p := range [][3]string{{"name", det.Name, cur.Name}, {"slug", det.Slug, cur.Slug}, {"description", det.Description, cur.Description}} {
			if p[1] != p[2] {
				fields = append(fields, p[0])
			}
		}
		if changed = len(fields) > 0; !changed {
			return nil
		}
		return s.execRec(ctx, tx, `UPDATE rscripts_scripts SET name = ?, slug = ?, description = ? WHERE id = ?`,
			[]any{det.Name, det.Slug, det.Description, id}, "routerscript.changed", id, actor, map[string]any{"fields": strings.Join(fields, ", ")})
	})
	return changed && err == nil, err
}
func (s *Service) Archive(ctx context.Context, id int64, archived bool, actor string) error {
	return s.writeScript(ctx, id, func(tx *sqlx.Tx, cur Script) error {
		if cur.Archived == archived {
			return nil
		}
		return s.execRec(ctx, tx, `UPDATE rscripts_scripts SET archived = ? WHERE id = ?`, []any{archived, id}, "routerscript.archived", id, actor, map[string]any{"archived": archived})
	})
}
func (s *Service) Delete(ctx context.Context, id int64, actor string) error {
	return s.writeScript(ctx, id, func(tx *sqlx.Tx, cur Script) error {
		if n, err := db.Count(ctx, tx, `SELECT count(*) FROM rscripts_generations WHERE script_id = ?`, id); err != nil || n > 0 {
			return pick(err != nil, err, ErrHasGenerations)
		}
		return s.execRec(ctx, tx, `DELETE FROM rscripts_scripts WHERE id = ?`, []any{id}, "routerscript.deleted", id, actor, map[string]any{"name": cur.Name})
	})
}
func (s *Service) EditDraft(ctx context.Context, id int64, actor string) (out Draft, err error) {
	err = s.writeScript(ctx, id, func(tx *sqlx.Tx, sc Script) error {
		if d, err := draftRow(ctx, tx, id); !errors.Is(err, ErrNoDraft) {
			out = d
			return err
		}
		if sc.Current == 0 {
			return ErrNoVersion
		}
		v, err := versionRow(ctx, tx, id, sc.Current)
		do(&err, func() error {
			out = Draft{id, v.Body, sc.Current, 1, db.At(s.d.Now()), actor}
			return s.execRec(ctx, tx, `INSERT INTO rscripts_drafts (script_id, body, based_on, revision, updated_at, updated_by) VALUES (?, ?, ?, ?, ?, ?)`,
				[]any{out.ScriptID, out.Body, db.Nullable(out.BasedOn), out.Revision, out.UpdatedAt, out.UpdatedBy}, "routerscript.draft_saved", id, actor, map[string]any{"based_on": sc.Current})
		})
		return err
	})
	return pick(err != nil, Draft{}, out), err
}
func (s *Service) SaveDraft(ctx context.Context, id int64, revision int, body, actor string) (int, error) {
	return s.SaveDraftIn(ctx, id, revision, body, actor, nil)
}
func (s *Service) SaveDraftIn(ctx context.Context, id int64, revision int, body, actor string, in func(*sqlx.Tx, bool) error) (rev int, err error) {
	err = s.writeDraft(ctx, id, revision, func(tx *sqlx.Tx, d Draft) error {
		rev = d.Revision
		fe := db.FieldErrors{}
		if checkBody(body, fe); len(fe) > 0 {
			return fe
		}
		changed, err := d.Body != body, error(nil)
		if in != nil {
			err = in(tx, changed)
		}
		if err != nil || !changed {
			return err
		}
		rev = d.Revision + 1
		return s.execRec(ctx, tx, `UPDATE rscripts_drafts SET body = ?, revision = ?, updated_at = ?, updated_by = ? WHERE script_id = ?`,
			[]any{body, rev, db.At(s.d.Now()), actor, id}, "routerscript.draft_saved", id, actor, map[string]any{"based_on": d.BasedOn})
	})
	return pick(err != nil, 0, rev), err
}
func (s *Service) DiscardDraft(ctx context.Context, id int64, actor string) error {
	return s.writeScript(ctx, id, func(tx *sqlx.Tx, sc Script) error {
		if sc.Current == 0 {
			return ErrNoVersion
		}
		var err error
		d := grab(&err, func() (Draft, error) { return draftRow(ctx, tx, id) })
		do(&err, func() error { return s.endDraft(ctx, tx, id, "discarded", actor) })
		exec(&err, ctx, tx, `DELETE FROM rscripts_drafts WHERE script_id = ?`, id)
		s.rec(&err, ctx, tx, "routerscript.draft_discarded", id, actor, map[string]any{"based_on": d.BasedOn})
		return err
	})
}
func (s *Service) Report(ctx context.Context, id int64) (params.Script, []params.Finding, error) {
	d, err := s.Draft(ctx, id)
	if err != nil {
		return params.Script{}, nil, err
	}
	return s.report(ctx, s.d.DB.R, id, d.Body, d.BasedOn)
}
func (s *Service) ReportFor(ctx context.Context, id int64, body string, basedOn int) (params.Script, []params.Finding, error) {
	return s.report(ctx, s.d.DB.R, id, body, basedOn)
}
func (s *Service) report(ctx context.Context, q sqlx.QueryerContext, id int64, body string, basedOn int) (params.Script, []params.Finding, error) {
	p := params.Parse([]byte(body))
	fs := append([]params.Finding(nil), p.Findings...)
	if basedOn > 0 {
		v, err := versionRow(ctx, q, id, basedOn)
		if err != nil {
			return p, nil, err
		}
		fs = append(fs, params.Gone(params.Parse([]byte(v.Body)), basedOn, p)...)
	}
	return p, fs, nil
}
func (s *Service) Publish(ctx context.Context, id int64, revision int, notes string, confirm bool, actor string) (number int, err error) {
	err = s.writeDraft(ctx, id, revision, func(tx *sqlx.Tx, d Draft) error {
		if notes = strings.TrimSpace(notes); utf8.RuneCountInString(notes) > MaxNotes {
			return db.FieldErrors{"notes": "scripts.err.notes"}
		}
		p, fs, err := s.report(ctx, tx, id, d.Body, d.BasedOn)
		if err != nil {
			return err
		}
		errs, warns := params.SplitFindings(fs)
		if len(errs) > 0 || len(warns) > 0 && !confirm {
			return &PublishError{Findings: pick(len(errs) > 0, fs, warns), Blocked: len(errs) > 0}
		}
		last, err := db.Count(ctx, tx, `SELECT coalesce(max(number), 0) FROM rscripts_versions WHERE script_id = ?`, id)
		if number = last + 1; warns == nil {
			warns = []params.Finding{}
		}
		sum := sha256.Sum256([]byte(d.Body))
		exec(&err, ctx, tx, `INSERT INTO rscripts_versions (script_id, number, body, sha256, warnings, notes, published_at, published_by) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`, id, number, d.Body, hex.EncodeToString(sum[:]), db.JSON[[]params.Finding]{V: warns}, notes, db.At(s.d.Now()), actor)
		exec(&err, ctx, tx, `UPDATE rscripts_scripts SET current_version = ? WHERE id = ?`, number, id)
		do(&err, func() error { return s.endDraft(ctx, tx, id, "published", actor) })
		exec(&err, ctx, tx, `DELETE FROM rscripts_drafts WHERE script_id = ?`, id)
		s.rec(&err, ctx, tx, "routerscript.version_published", id, actor, map[string]any{"version": number, "parameters": len(p.Params), "warnings": len(warns)})
		return err
	})
	return pick(err != nil, 0, number), err
}
func (s *Service) Versions(ctx context.Context, id int64) ([]Version, error) {
	if _, err := s.Get(ctx, id); err != nil {
		return nil, err
	}
	vs, err := db.Select[Version](ctx, s.d.DB.R, `SELECT v.number, '' AS body`+versionTail+` WHERE v.script_id = ? ORDER BY v.number DESC`, id)
	counts := grab(&err, func() (map[int]int, error) {
		return db.SelectMap[int, int](ctx, s.d.DB.R, `SELECT version AS k, count(*) AS v FROM rscripts_generations WHERE script_id = ? GROUP BY version`, id)
	})
	for i := range vs {
		vs[i].Generations = counts[vs[i].Number]
	}
	return pick(err != nil, nil, vs), err
}
func (s *Service) Version(ctx context.Context, id int64, n int) (Version, error) {
	sc, err := s.Get(ctx, id)
	v := grab(&err, func() (Version, error) { return versionRow(ctx, s.d.DB.R, id, pick(n == 0, sc.Current, n)) })
	v.Generations = grab(&err, func() (int, error) {
		return db.Count(ctx, s.d.DB.R, `SELECT count(*) FROM rscripts_generations WHERE script_id = ? AND version = ?`, id, v.Number)
	})
	return pick(err != nil, Version{}, v), err
}
func (s *Service) MakeCurrent(ctx context.Context, id int64, n int, actor string) error {
	return s.writeScript(ctx, id, func(tx *sqlx.Tx, sc Script) error {
		if _, err := versionRow(ctx, tx, id, n); err != nil || sc.Current == n {
			return err
		}
		return s.execRec(ctx, tx, `UPDATE rscripts_scripts SET current_version = ? WHERE id = ?`, []any{n, id}, "routerscript.current_changed", id, actor, map[string]any{"from": sc.Current, "to": n})
	})
}
func (s *Service) Body(ctx context.Context, id int64, ref string) (string, error) {
	if ref == DraftRef {
		d, err := s.Draft(ctx, id)
		return d.Body, err
	}
	if n, err := strconv.Atoi(ref); err == nil && n >= 1 {
		v, err := s.Version(ctx, id, n)
		return v.Body, err
	}
	return "", ErrNoVersion
}
func (s *Service) Diff(ctx context.Context, id int64, from, to string) (string, error) {
	var err error
	sc := grab(&err, func() (Script, error) { return s.Get(ctx, id) })
	a := grab(&err, func() (string, error) { return s.Body(ctx, id, from) })
	b := grab(&err, func() (string, error) { return s.Body(ctx, id, to) })
	if err != nil || a == b {
		return "", err
	}
	return Unified(sc.Slug, from, to, a, b), nil
}
