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
	"github.com/tikhonp/proxier/internal/modules/routerscripts/store"
	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/events"
)

const (
	MaxName        = 60
	MaxDescription = 500
	MaxNotes       = 500
	MaxBody        = 512 << 10
	DraftRef       = "draft"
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

type PublishError struct {
	Findings []params.Finding
	Blocked  bool
}

func (e *PublishError) Error() string {
	if e.Blocked {
		return "scripts: the draft has errors"
	}
	return "scripts: the draft's warnings weren't confirmed"
}

type (
	Script  = store.Script
	Draft   = store.Draft
	Version = store.Version
	New     struct{ Name, Slug, Description, Body string }
	Details struct{ Name, Slug, Description string }
)

type Summary struct {
	Script
	PublishedAt              time.Time
	Generations              int
	Draft                    bool
	DraftParams, DraftErrors int
}

type Deps struct {
	DB     *db.DB
	Events *events.Catalog
	Now    func() time.Time
	Log    *slog.Logger
}

type Service struct {
	DraftEnded func(ctx context.Context, tx *sqlx.Tx, scriptID int64, reason, actor string) error
	d          Deps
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
	if len(s) > 63 {
		s = strings.TrimRight(s[:63], "-")
	}
	return s
}

func Normalize(posted, stored string) string {
	lf := strings.ReplaceAll(posted, "\r\n", "\n")
	if first, _, found := strings.Cut(stored, "\n"); found && strings.HasSuffix(first, "\r") {
		return strings.ReplaceAll(lf, "\n", "\r\n")
	}
	return lf
}

func Unified(slug, from, to, a, b string) string {
	name := func(ref string) string {
		if ref == DraftRef {
			return slug + "-draft.rsc"
		}
		return slug + "-v" + ref + ".rsc"
	}
	return udiff.Unified(name(from), name(to), a, b)
}

func (s *Service) record(ctx context.Context, tx *sqlx.Tx, typ string, id int64, actor string, payload map[string]any) error {
	_, err := s.d.Events.Record(ctx, tx, events.Event{Time: db.At(s.d.Now()), Type: typ, Subject: Subject(id), Actor: actor, Payload: payload})
	return err
}

func scriptRow(ctx context.Context, q sqlx.QueryerContext, id int64) (Script, error) {
	sc, err := store.GetScript(ctx, q, id)
	if errors.Is(err, store.ErrNotFound) {
		return sc, ErrNotFound
	}
	return sc, err
}

func (s *Service) writeScript(ctx context.Context, id int64, fn func(*sqlx.Tx, Script) error) error {
	return s.d.DB.Write(ctx, func(tx *sqlx.Tx) error {
		sc, err := scriptRow(ctx, tx, id)
		if err != nil {
			return err
		}
		return fn(tx, sc)
	})
}

func (s *Service) writeDraft(ctx context.Context, id int64, revision int, fn func(*sqlx.Tx, Draft) error) error {
	return s.writeScript(ctx, id, func(tx *sqlx.Tx, _ Script) error {
		d, err := store.GetDraft(ctx, tx, id)
		if errors.Is(err, store.ErrNotFound) {
			return ErrNoDraft
		}
		if err != nil {
			return err
		}
		if d.Revision != revision {
			return ErrDraftChanged
		}
		return fn(tx, d)
	})
}

func checkDetails(ctx context.Context, q sqlx.QueryerContext, d Details, except int64, fe store.FieldErrors) (Details, error) {
	d.Name, d.Slug, d.Description = strings.TrimSpace(d.Name), strings.TrimSpace(d.Slug), strings.TrimSpace(d.Description)
	if d.Slug == "" {
		d.Slug = SuggestSlug(d.Name)
	}
	for _, c := range []struct {
		col, val string
		ok       bool
	}{
		{"name", d.Name, utf8.RuneCountInString(d.Name) >= 1 && utf8.RuneCountInString(d.Name) <= MaxName},
		{"slug", d.Slug, slugShape.MatchString(d.Slug)},
	} {
		if !c.ok {
			fe[c.col] = "scripts.err." + c.col
		} else if taken, err := store.Taken(ctx, q, c.col, c.val, except); err != nil {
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

func checkBody(body string, fe store.FieldErrors) {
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
func (s *Service) ArchivedCount(ctx context.Context) (int, error) {
	return store.ArchivedCount(ctx, s.d.DB.R)
}
func (s *Service) Generations(ctx context.Context, id int64) (int, error) {
	return store.Generations(ctx, s.d.DB.R, id)
}

func (s *Service) Create(ctx context.Context, n New, actor string) (int64, error) {
	var id int64
	err := s.d.DB.Write(ctx, func(tx *sqlx.Tx) error {
		fe := store.FieldErrors{}
		d, err := checkDetails(ctx, tx, Details{n.Name, n.Slug, n.Description}, 0, fe)
		if err != nil {
			return err
		}
		if checkBody(n.Body, fe); len(fe) > 0 {
			return fe
		}
		now := db.At(s.d.Now())
		if id, err = store.InsertScript(ctx, tx, Script{Name: d.Name, Slug: d.Slug, Description: d.Description, CreatedAt: now}); err != nil {
			return err
		}
		if err := store.InsertDraft(ctx, tx, Draft{ScriptID: id, Body: n.Body, Revision: 1, UpdatedAt: now, UpdatedBy: actor}); err != nil {
			return err
		}
		return s.record(ctx, tx, "routerscript.created", id, actor, map[string]any{"name": d.Name})
	})
	return id, err
}

func (s *Service) List(ctx context.Context, scope access.Scope, archived bool) ([]Summary, error) {
	rows, err := store.ListScripts(ctx, s.d.DB.R, scope, archived)
	if err != nil {
		return nil, err
	}
	out := make([]Summary, len(rows))
	for i, r := range rows {
		sum := Summary{Script: r.Script, PublishedAt: r.PublishedAt.Time, Generations: r.Generations}
		if r.HasDraft {
			p := params.Parse([]byte(r.DraftBody))
			sum.Draft, sum.DraftParams, sum.DraftErrors = true, len(p.Params), len(p.Errors())
		}
		out[i] = sum
	}
	return out, nil
}

func (s *Service) Edit(ctx context.Context, id int64, d Details, actor string) (bool, error) {
	changed := false
	err := s.writeScript(ctx, id, func(tx *sqlx.Tx, cur Script) error {
		fe := store.FieldErrors{}
		if cur.Current > 0 && strings.TrimSpace(d.Slug) == "" {
			d.Slug = cur.Slug
		}
		var err error
		if d, err = checkDetails(ctx, tx, d, id, fe); err != nil {
			return err
		}
		if cur.Current > 0 && d.Slug != cur.Slug && fe["slug"] == "" {
			fe["slug"] = "scripts.err.slug_fixed"
		}
		if len(fe) > 0 {
			return fe
		}
		var fields []string
		for _, pair := range [][3]string{{"name", d.Name, cur.Name}, {"slug", d.Slug, cur.Slug}, {"description", d.Description, cur.Description}} {
			if pair[1] != pair[2] {
				fields = append(fields, pair[0])
			}
		}
		if len(fields) == 0 {
			return nil
		}
		changed = true
		if err := store.UpdateScript(ctx, tx, id, d.Name, d.Slug, d.Description); err != nil {
			return err
		}
		return s.record(ctx, tx, "routerscript.changed", id, actor, map[string]any{"fields": strings.Join(fields, ", ")})
	})
	return changed, err
}

func (s *Service) Archive(ctx context.Context, id int64, archived bool, actor string) error {
	return s.writeScript(ctx, id, func(tx *sqlx.Tx, cur Script) error {
		if cur.Archived == archived {
			return nil
		}
		if err := store.SetArchived(ctx, tx, id, archived); err != nil {
			return err
		}
		return s.record(ctx, tx, "routerscript.archived", id, actor, map[string]any{"archived": archived})
	})
}

func (s *Service) Delete(ctx context.Context, id int64, actor string) error {
	return s.writeScript(ctx, id, func(tx *sqlx.Tx, cur Script) error {
		if n, err := store.Generations(ctx, tx, id); err != nil {
			return err
		} else if n > 0 {
			return ErrHasGenerations
		}
		if err := store.DeleteScript(ctx, tx, id); err != nil {
			return err
		}
		return s.record(ctx, tx, "routerscript.deleted", id, actor, map[string]any{"name": cur.Name})
	})
}

func (s *Service) Draft(ctx context.Context, id int64) (Draft, error) {
	d, err := store.GetDraft(ctx, s.d.DB.R, id)
	if errors.Is(err, store.ErrNotFound) {
		return Draft{}, ErrNoDraft
	}
	return d, err
}

func (s *Service) EditDraft(ctx context.Context, id int64, actor string) (Draft, error) {
	var out Draft
	err := s.writeScript(ctx, id, func(tx *sqlx.Tx, sc Script) error {
		if d, err := store.GetDraft(ctx, tx, id); err == nil {
			out = d
			return nil
		} else if !errors.Is(err, store.ErrNotFound) {
			return err
		}
		if sc.Current == 0 {
			return ErrNoVersion
		}
		v, err := store.GetVersion(ctx, tx, id, sc.Current)
		if err != nil {
			return err
		}
		out = Draft{ScriptID: id, Body: v.Body, BasedOn: sc.Current, Revision: 1, UpdatedAt: db.At(s.d.Now()), UpdatedBy: actor}
		if err := store.InsertDraft(ctx, tx, out); err != nil {
			return err
		}
		return s.record(ctx, tx, "routerscript.draft_saved", id, actor, map[string]any{"based_on": sc.Current})
	})
	return out, err
}

func (s *Service) SaveDraft(ctx context.Context, id int64, revision int, body, actor string) (int, error) {
	return s.SaveDraftIn(ctx, id, revision, body, actor, nil)
}

func (s *Service) SaveDraftIn(ctx context.Context, id int64, revision int, body, actor string, in func(*sqlx.Tx, bool) error) (int, error) {
	rev := revision
	err := s.writeDraft(ctx, id, revision, func(tx *sqlx.Tx, d Draft) error {
		fe := store.FieldErrors{}
		if checkBody(body, fe); len(fe) > 0 {
			return fe
		}
		changed := d.Body != body
		if in != nil {
			if err := in(tx, changed); err != nil {
				return err
			}
		}
		if !changed {
			return nil
		}
		d.Body, d.Revision, d.UpdatedAt, d.UpdatedBy = body, d.Revision+1, db.At(s.d.Now()), actor
		if err := store.UpdateDraft(ctx, tx, d); err != nil {
			return err
		}
		rev = d.Revision
		return s.record(ctx, tx, "routerscript.draft_saved", id, actor, map[string]any{"based_on": d.BasedOn})
	})
	return rev, err
}

func (s *Service) DiscardDraft(ctx context.Context, id int64, actor string) error {
	return s.writeScript(ctx, id, func(tx *sqlx.Tx, sc Script) error {
		if sc.Current == 0 {
			return ErrNoVersion
		}
		d, err := store.GetDraft(ctx, tx, id)
		if errors.Is(err, store.ErrNotFound) {
			return ErrNoDraft
		}
		if err != nil {
			return err
		}
		if err := store.DeleteDraft(ctx, tx, id); err != nil {
			return err
		}
		if s.DraftEnded != nil {
			if err := s.DraftEnded(ctx, tx, id, "discarded", actor); err != nil {
				return err
			}
		}
		return s.record(ctx, tx, "routerscript.draft_discarded", id, actor, map[string]any{"based_on": d.BasedOn})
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
		v, err := store.GetVersion(ctx, q, id, basedOn)
		if err != nil {
			return p, nil, err
		}
		fs = append(fs, params.Gone(params.Parse([]byte(v.Body)), basedOn, p)...)
	}
	return p, fs, nil
}

func (s *Service) Publish(ctx context.Context, id int64, revision int, notes string, confirm bool, actor string) (int, error) {
	var number int
	err := s.writeDraft(ctx, id, revision, func(tx *sqlx.Tx, d Draft) error {
		if notes = strings.TrimSpace(notes); utf8.RuneCountInString(notes) > MaxNotes {
			return store.FieldErrors{"notes": "scripts.err.notes"}
		}
		p, fs, err := s.report(ctx, tx, id, d.Body, d.BasedOn)
		if err != nil {
			return err
		}
		errs, warns := params.SplitFindings(fs)
		if len(errs) > 0 {
			return &PublishError{Findings: fs, Blocked: true}
		}
		if len(warns) > 0 && !confirm {
			return &PublishError{Findings: warns}
		}
		last, err := store.LastVersion(ctx, tx, id)
		if err != nil {
			return err
		}
		number = last + 1
		if warns == nil {
			warns = []params.Finding{}
		}
		sum := sha256.Sum256([]byte(d.Body))
		v := Version{
			Number: number, Body: d.Body, SHA256: hex.EncodeToString(sum[:]),
			Warnings: db.JSON[[]params.Finding]{V: warns}, Notes: notes, PublishedAt: db.At(s.d.Now()), PublishedBy: actor,
		}
		for _, fn := range []func() error{
			func() error { return store.InsertVersion(ctx, tx, id, v) },
			func() error { return store.SetCurrent(ctx, tx, id, number) },
			func() error { return store.DeleteDraft(ctx, tx, id) },
			func() error {
				if s.DraftEnded == nil {
					return nil
				}
				return s.DraftEnded(ctx, tx, id, "published", actor)
			},
			func() error {
				return s.record(ctx, tx, "routerscript.version_published", id, actor, map[string]any{"version": number, "parameters": len(p.Params), "warnings": len(warns)})
			},
		} {
			if err := fn(); err != nil {
				return err
			}
		}
		return nil
	})
	return number, err
}

func (s *Service) Versions(ctx context.Context, id int64) ([]Version, error) {
	if _, err := s.Get(ctx, id); err != nil {
		return nil, err
	}
	return store.Versions(ctx, s.d.DB.R, id)
}

func (s *Service) Version(ctx context.Context, id int64, n int) (Version, error) {
	sc, err := s.Get(ctx, id)
	if err != nil {
		return Version{}, err
	}
	if n == 0 {
		n = sc.Current
	}
	v, err := store.GetVersion(ctx, s.d.DB.R, id, n)
	if errors.Is(err, store.ErrNotFound) {
		return Version{}, ErrNoVersion
	}
	return v, err
}

func (s *Service) MakeCurrent(ctx context.Context, id int64, n int, actor string) error {
	return s.writeScript(ctx, id, func(tx *sqlx.Tx, sc Script) error {
		if _, err := store.GetVersion(ctx, tx, id, n); errors.Is(err, store.ErrNotFound) {
			return ErrNoVersion
		} else if err != nil {
			return err
		}
		if sc.Current == n {
			return nil
		}
		if err := store.SetCurrent(ctx, tx, id, n); err != nil {
			return err
		}
		return s.record(ctx, tx, "routerscript.current_changed", id, actor, map[string]any{"from": sc.Current, "to": n})
	})
}

func (s *Service) Body(ctx context.Context, id int64, ref string) (string, error) {
	if ref == DraftRef {
		d, err := s.Draft(ctx, id)
		return d.Body, err
	}
	if n, err := strconv.Atoi(ref); err != nil || n < 1 {
		return "", ErrNoVersion
	} else {
		v, err := s.Version(ctx, id, n)
		return v.Body, err
	}
}

func (s *Service) Diff(ctx context.Context, id int64, from, to string) (string, error) {
	sc, err := s.Get(ctx, id)
	if err != nil {
		return "", err
	}
	a, err := s.Body(ctx, id, from)
	if err != nil {
		return "", err
	}
	b, err := s.Body(ctx, id, to)
	if err != nil || a == b {
		return "", err
	}
	return Unified(sc.Slug, from, to, a, b), nil
}
