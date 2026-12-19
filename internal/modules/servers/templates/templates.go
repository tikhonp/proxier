// Package templates manages template drafts, publishing, versions, and imports.
package templates

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jmoiron/sqlx"
	"github.com/tikhonp/proxier/internal/modules/servers/finding"
	"github.com/tikhonp/proxier/internal/modules/servers/manifest"
	"github.com/tikhonp/proxier/internal/modules/servers/render"
	"github.com/tikhonp/proxier/internal/modules/servers/store"
	"github.com/tikhonp/proxier/internal/modules/servers/validate"
	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/events"
)

var (
	ErrDraftChanged = errors.New("the draft changed since you opened it")
	ErrNoDraft      = errors.New("no draft")
	ErrSlugTaken    = store.ErrSlugTaken
	ErrSlugFrozen   = errors.New("the slug can't change after the first version")
	ErrInUse        = errors.New("a version of this template built a server")
	ErrNotFound     = store.ErrNotFound
	slugPattern     = regexp.MustCompile(`^[a-z][a-z0-9-]{1,39}$`)
)

const (
	MaxFileBytes  = 1 << 20
	MaxDraftBytes = 10 << 20
	MaxPathLen    = 200
	maxEventFiles = 50
	ByMember      = "member"
	ByAgent       = "agent"
)

func ValidPath(p string) bool {
	if p == "" || len(p) > MaxPathLen || strings.HasPrefix(p, "/") || strings.HasSuffix(p, "/") || strings.ContainsAny(p, "\\\x00") {
		return false
	}
	return path.Clean(p) == p && utf8.ValidString(p) &&
		!slices.ContainsFunc(strings.Split(p, "/"), func(s string) bool { return s == "" || s == "." || s == ".." || s == ".git" })
}

type (
	ValidationError struct{ Report finding.Report }
	WarningsError   struct{ Report finding.Report }
	Source          struct {
		Kind    string `json:"kind,omitempty"` // "zip" "git" "version"
		Name    string `json:"name,omitempty"`
		URL     string `json:"url,omitempty"`
		Ref     string `json:"ref,omitempty"`
		Commit  string `json:"commit,omitempty"`
		Path    string `json:"path,omitempty"`
		Version int    `json:"version,omitempty"`
	}
	Draft struct {
		TemplateID        int64
		BasedOn, Revision int
		Files             map[string][]byte
		Source            Source
		UpdatedAt         db.Time
		UpdatedBy         string
	}
	Version struct {
		TemplateID  int64
		Number      int
		Notes       string
		Files       map[string][]byte
		Warnings    []finding.Finding
		Source      Source
		PublishedAt db.Time
		PublishedBy string
	}
	Preview struct {
		Server   render.Server
		Files    []render.RenderedFile
		Findings []finding.Finding
	}
	SeedSpec struct {
		Slug, Name, Description, Notes string
		Files                          map[string][]byte
		MarkerKey                      string
	}
	Summary struct {
		ID               int64
		Slug, Name       string
		Description      string
		DefaultVersion   int
		Versions         int
		HasDraft         bool
		DraftBasedOn     int
		DraftSource      Source
		Archived         bool
		ServersByVersion map[int]map[string]int
	}
	Info struct {
		Summary
		ArchivedAt, CreatedAt db.Time
		Latest, Servers       int
		DraftUpdatedAt        db.Time
		DraftUpdatedBy        string
		DraftRevision         int
	}
	VersionInfo struct {
		Number      int
		Notes       string
		PublishedAt db.Time
		PublishedBy string
		Warnings    int
		Source      Source
		Default     bool
		Servers     map[string]int
	}
	Service struct {
		Now        func() time.Time
		Git        GitFetcher
		DraftEnded func(ctx context.Context, tx *sqlx.Tx, templateID int64, reason, actor string) error
		d          *db.DB
		ev         *events.Catalog
		log        *slog.Logger
	}
)

func (e *ValidationError) Error() string {
	return "the template has errors: " + firstMsg(e.Report.Errors())
}
func (e *WarningsError) Error() string {
	return "the template has warnings that need confirming: " + firstMsg(e.Report.Warnings())
}
func firstMsg(fs []finding.Finding) string {
	if len(fs) == 0 {
		return ""
	}
	return fs[0].Message
}
func (s Source) json() string                         { b, _ := json.Marshal(s); return string(b) }
func parseSource(raw string) (s Source)               { _ = json.Unmarshal([]byte(raw), &s); return s }
func decodeWarnings(raw string) (w []finding.Finding) { _ = json.Unmarshal([]byte(raw), &w); return w }

func (s Summary) Servers() (n int) {
	for _, by := range s.ServersByVersion {
		for _, c := range by {
			n += c
		}
	}
	return n
}

func New(d *db.DB, ev *events.Catalog, log *slog.Logger) *Service {
	return &Service{Now: time.Now, d: d, ev: ev, log: log}
}

func (s *Service) FetchGit(ctx context.Context, src GitSource) (map[string][]byte, string, error) {
	return s.Git.Fetch(ctx, src)
}
func (s *Service) now() db.Time { return db.At(s.Now()) }
func (s *Service) draftEnded(ctx context.Context, tx *sqlx.Tx, id int64, reason, actor string) error {
	if s.DraftEnded == nil {
		return nil
	}
	return s.DraftEnded(ctx, tx, id, reason, actor)
}
func (s *Service) record(ctx context.Context, tx sqlx.ExtContext, typ string, id int64, actor string, payload map[string]any) error {
	_, err := s.ev.Record(ctx, tx, events.Event{Type: typ, Subject: events.IntSubject("template", id), Actor: actor, Payload: payload})
	return err
}
func (s *Service) withTemplate(ctx context.Context, id int64, fn func(tx *sqlx.Tx, t store.Template) error) error {
	return s.d.Write(ctx, func(tx *sqlx.Tx) error {
		t, err := store.GetTemplate(ctx, tx, id)
		if err != nil {
			return err
		}
		return fn(tx, t)
	})
}
func (s *Service) createTemplate(ctx context.Context, tx *sqlx.Tx, slug, name, desc, actor string) (int64, error) {
	id, err := store.InsertTemplate(ctx, tx, slug, name, desc, s.now())
	if err != nil {
		return 0, err
	}
	return id, s.record(ctx, tx, "template.created", id, actor, map[string]any{"slug": slug})
}

func draftMeta(ctx context.Context, q sqlx.QueryerContext, id int64) (store.DraftMeta, error) {
	m, err := store.GetDraft(ctx, q, id)
	if errors.Is(err, store.ErrNotFound) {
		return store.DraftMeta{}, ErrNoDraft
	}
	return m, err
}
func checkDraftRev(ctx context.Context, q sqlx.QueryerContext, id int64, rev int) (store.DraftMeta, error) {
	m, err := draftMeta(ctx, q, id)
	if err == nil && m.Revision != rev {
		return m, ErrDraftChanged
	}
	return m, err
}
func versionFiles(ctx context.Context, q sqlx.QueryerContext, id int64, number int) (store.VersionRow, map[string][]byte, error) {
	row, err := store.GetVersion(ctx, q, id, number)
	if err != nil {
		return row, nil, err
	}
	files, err := store.VersionFiles(ctx, q, row.ID)
	return row, files, err
}
func groupCounts(rows []store.ServerCount) (map[int]map[string]int, int) {
	out, total := map[int]map[string]int{}, 0
	for _, c := range rows {
		if out[c.Version] == nil {
			out[c.Version] = map[string]int{}
		}
		out[c.Version][c.State] = c.N
		total += c.N
	}
	return out, total
}

func ValidateNew(name, slug string) store.FieldErrors {
	fe := store.FieldErrors{}
	if n := utf8.RuneCountInString(name); n < 1 || n > 80 {
		fe["name"] = "templates.err.name"
	}
	if !slugPattern.MatchString(slug) {
		fe["slug"] = "templates.err.slug"
	}
	if len(fe) == 0 {
		return nil
	}
	return fe
}

func (s *Service) Create(ctx context.Context, name, slug, description, actor string) (id int64, err error) {
	if fe := ValidateNew(name, slug); fe != nil {
		return 0, fe
	}
	err = s.d.Write(ctx, func(tx *sqlx.Tx) error {
		if id, err = s.createTemplate(ctx, tx, slug, name, description, actor); err != nil {
			return err
		}
		return store.InsertDraft(ctx, tx, id, 0, "{}", actor, s.now(), Skeleton(name, slug, description))
	})
	return id, err
}

func (s *Service) Draft(ctx context.Context, templateID int64) (Draft, error) {
	return readDraft(ctx, s.d.R, templateID)
}
func readDraft(ctx context.Context, q sqlx.QueryerContext, id int64) (Draft, error) {
	m, err := draftMeta(ctx, q, id)
	if err != nil {
		return Draft{}, err
	}
	files, err := store.DraftFiles(ctx, q, id)
	if err != nil {
		return Draft{}, err
	}
	return Draft{id, m.BasedOn, m.Revision, files, parseSource(m.Source), m.UpdatedAt, m.UpdatedBy}, nil
}

func (s *Service) EditDraft(ctx context.Context, templateID int64, actor string) (out Draft, err error) {
	err = s.withTemplate(ctx, templateID, func(tx *sqlx.Tx, t store.Template) error {
		if d, err := readDraft(ctx, tx, templateID); err == nil || !errors.Is(err, ErrNoDraft) {
			out = d
			return err
		}
		latest, err := store.LatestVersion(ctx, tx, templateID)
		if err != nil {
			return err
		}
		files, src := Skeleton(t.Name, t.Slug, t.Description), Source{}
		if latest > 0 {
			if _, files, err = versionFiles(ctx, tx, templateID, latest); err != nil {
				return err
			}
			src = Source{Kind: "version", Version: latest}
		}
		if err := store.InsertDraft(ctx, tx, templateID, latest, src.json(), actor, s.now(), files); err != nil {
			return err
		}
		if err := s.record(ctx, tx, "template.draft_saved", templateID, actor, map[string]any{"by": ByMember, "files": len(files), "from_version": latest}); err != nil {
			return err
		}
		out, err = readDraft(ctx, tx, templateID)
		return err
	})
	return out, err
}

func (s *Service) SaveDraft(ctx context.Context, templateID int64, revision int, files map[string][]byte, by, actor string) (int, error) {
	return s.SaveDraftIn(ctx, templateID, revision, files, by, actor, nil)
}
func (s *Service) SaveDraftIn(ctx context.Context, templateID int64, revision int, files map[string][]byte, by, actor string, inTx func(tx *sqlx.Tx, changed bool) error) (newRevision int, err error) {
	err = s.d.Write(ctx, func(tx *sqlx.Tx) error {
		meta, err := checkDraftRev(ctx, tx, templateID, revision)
		if err != nil {
			return err
		}
		have, err := store.DraftFiles(ctx, tx, templateID)
		if err != nil {
			return err
		}
		changed := changedPaths(have, files)
		if len(changed) == 0 {
			newRevision = meta.Revision
		} else {
			newRevision = meta.Revision + 1
			if err := store.ReplaceDraft(ctx, tx, templateID, newRevision, actor, s.now(), files); err != nil {
				return err
			}
			if err := s.record(ctx, tx, "template.draft_saved", templateID, actor,
				map[string]any{"by": by, "files": changed[:min(len(changed), maxEventFiles)], "changed": len(changed)}); err != nil {
				return err
			}
		}
		if inTx != nil {
			return inTx(tx, len(changed) > 0)
		}
		return nil
	})
	return newRevision, err
}

func changedPaths(a, b map[string][]byte) (out []string) {
	for p, ac := range a {
		if bc, ok := b[p]; !ok || !bytes.Equal(ac, bc) {
			out = append(out, p)
		}
	}
	for p := range b {
		if _, ok := a[p]; !ok {
			out = append(out, p)
		}
	}
	slices.Sort(out)
	return out
}

func (s *Service) ValidateDraft(ctx context.Context, templateID int64, by, actor string) (finding.Report, error) {
	return s.ValidateDraftIn(ctx, templateID, by, actor, nil)
}
func (s *Service) ValidateDraftIn(ctx context.Context, templateID int64, by, actor string, inTx func(tx *sqlx.Tx) error) (finding.Report, error) {
	report, err := s.Report(ctx, templateID)
	if err != nil {
		return finding.Report{}, err
	}
	err = s.d.Write(ctx, func(tx *sqlx.Tx) error {
		if err := s.record(ctx, tx, "template.draft_validated", templateID, actor,
			map[string]any{"by": by, "errors": len(report.Errors()), "warnings": len(report.Warnings())}); err != nil || inTx == nil {
			return err
		}
		return inTx(tx)
	})
	return report, err
}
func (s *Service) Report(ctx context.Context, templateID int64) (finding.Report, error) {
	d, err := s.Draft(ctx, templateID)
	if err != nil {
		return finding.Report{}, err
	}
	return s.validate(ctx, templateID, d.Files)
}
func (s *Service) validate(ctx context.Context, id int64, files map[string][]byte) (finding.Report, error) {
	t, err := store.GetTemplate(ctx, s.d.R, id)
	if err != nil {
		return finding.Report{}, err
	}
	var prev *manifest.Manifest
	if latest, err := store.LatestVersion(ctx, s.d.R, id); err != nil {
		return finding.Report{}, err
	} else if latest > 0 {
		if _, vf, err := versionFiles(ctx, s.d.R, id, latest); err != nil {
			return finding.Report{}, err
		} else {
			prev, _ = manifest.Parse(vf[manifest.Name])
		}
	}
	return validate.Validate(ctx, validate.Input{Slug: t.Slug, Files: files, Previous: prev}), nil
}

func (s *Service) PreviewFiles(ctx context.Context, templateID int64, files map[string][]byte) (Preview, error) {
	return s.PreviewFor(ctx, templateID, files, func(m *manifest.Manifest, slug string) (render.Context, error) {
		return render.SampleContext(m, slug, nil), nil
	})
}
func (s *Service) PreviewFor(ctx context.Context, templateID int64, files map[string][]byte, ctxFor func(m *manifest.Manifest, slug string) (render.Context, error)) (Preview, error) {
	t, err := store.GetTemplate(ctx, s.d.R, templateID)
	if err != nil {
		return Preview{}, err
	}
	m, fs := manifest.Parse(files[manifest.Name])
	if m == nil || !(finding.Report{Findings: fs}).OK() {
		if len(fs) == 0 {
			fs = append(fs, finding.Errorf("manifest", manifest.Name, 0, "%s is missing", manifest.Name))
		}
		return Preview{Findings: fs}, nil
	}
	c, err := ctxFor(m, t.Slug)
	if err != nil {
		return Preview{}, err
	}
	rendered, rf := render.Render(m, files, c)
	return Preview{c.Server, rendered.Files, append(fs, rf...)}, nil
}

func (s *Service) Version(ctx context.Context, templateID int64, number int) (Version, error) {
	row, files, err := versionFiles(ctx, s.d.R, templateID, number)
	if err != nil {
		return Version{}, err
	}
	return Version{templateID, number, row.Notes, files, decodeWarnings(row.Warnings), parseSource(row.Source), row.PublishedAt, row.PublishedBy}, nil
}

func (s *Service) Publish(ctx context.Context, templateID int64, revision int, notes string, confirmWarnings bool, actor string) (version int, err error) {
	d, err := s.Draft(ctx, templateID)
	if err != nil {
		return 0, err
	}
	if d.Revision != revision {
		return 0, ErrDraftChanged
	}
	report, err := s.validate(ctx, templateID, d.Files)
	if err != nil {
		return 0, err
	}
	if !report.OK() {
		return 0, &ValidationError{report}
	}
	if len(report.Warnings()) > 0 && !confirmWarnings {
		return 0, &WarningsError{report}
	}
	err = s.d.Write(ctx, func(tx *sqlx.Tx) error {
		if _, err := checkDraftRev(ctx, tx, templateID, revision); err != nil {
			return err
		}
		if version, err = s.insertVersion(ctx, tx, templateID, d.Files, notes, report.Warnings(), d.Source, actor); err != nil {
			return err
		}
		if err := store.DeleteDraft(ctx, tx, templateID); err != nil {
			return err
		}
		return s.draftEnded(ctx, tx, templateID, "published", actor)
	})
	return version, err
}

func (s *Service) insertVersion(ctx context.Context, tx *sqlx.Tx, templateID int64, files map[string][]byte, notes string, warnings []finding.Finding, src Source, actor string) (int, error) {
	latest, err := store.LatestVersion(ctx, tx, templateID)
	if err != nil {
		return 0, err
	}
	number := latest + 1
	if warnings == nil {
		warnings = []finding.Finding{}
	}
	wj, _ := json.Marshal(warnings)
	if _, err := store.InsertVersion(ctx, tx, store.VersionRow{
		TemplateID: templateID, Number: number, Notes: notes, Warnings: string(wj), Source: src.json(),
		PublishedAt: s.now(), PublishedBy: actor,
	}, files); err != nil {
		return 0, err
	}
	msgs := make([]string, len(warnings))
	for i, w := range warnings {
		msgs[i] = w.Message
	}
	if err := s.record(ctx, tx, "template.version_published", templateID, actor,
		map[string]any{"version": number, "warnings": len(warnings), "messages": msgs}); err != nil {
		return 0, err
	}
	if latest == 0 {
		if err := store.SetDefaultVersion(ctx, tx, templateID, number); err != nil {
			return 0, err
		}
		if err := s.record(ctx, tx, "template.default_version_changed", templateID, actor, map[string]any{"from": 0, "to": number}); err != nil {
			return 0, err
		}
	}
	return number, nil
}

func needsSeed(ctx context.Context, q sqlx.QueryerContext, marker string) (bool, error) {
	if _, ok, err := store.MetaGet(ctx, q, marker); err != nil || ok {
		return false, err
	}
	n, err := store.CountTemplates(ctx, q)
	return n == 0, err
}
func (s *Service) Seed(ctx context.Context, spec SeedSpec, actor string) (bool, error) {
	if ok, err := needsSeed(ctx, s.d.R, spec.MarkerKey); err != nil || !ok {
		return false, err
	}
	report := validate.Validate(ctx, validate.Input{Slug: spec.Slug, Files: spec.Files})
	if !report.OK() {
		return false, &ValidationError{report}
	}
	created := false
	err := s.d.Write(ctx, func(tx *sqlx.Tx) error {
		if ok, err := needsSeed(ctx, tx, spec.MarkerKey); err != nil || !ok {
			return err
		}
		id, err := s.createTemplate(ctx, tx, spec.Slug, spec.Name, spec.Description, actor)
		if err != nil {
			return err
		}
		if _, err := s.insertVersion(ctx, tx, id, spec.Files, spec.Notes, report.Warnings(), Source{}, actor); err != nil {
			return err
		}
		created = true
		return store.MetaSet(ctx, tx, spec.MarkerKey, s.now().Format("2006-01-02T15:04:05.000Z"))
	})
	return created && err == nil, err
}

func (s *Service) List(ctx context.Context, showArchived bool) (out []Summary, err error) {
	ts, err := store.ListTemplates(ctx, s.d.R)
	if err != nil {
		return nil, err
	}
	counts, err := store.VersionCounts(ctx, s.d.R)
	if err != nil {
		return nil, err
	}
	drafts, err := store.DraftMetas(ctx, s.d.R)
	if err != nil {
		return nil, err
	}
	servers, err := store.ServerCounts(ctx, s.d.R, 0)
	if err != nil {
		return nil, err
	}
	byTpl := map[int64][]store.ServerCount{}
	for _, c := range servers {
		byTpl[c.TemplateID] = append(byTpl[c.TemplateID], c)
	}
	for _, t := range ts {
		if archived := !t.ArchivedAt.IsZero(); !archived || showArchived {
			byVer, _ := groupCounts(byTpl[t.ID])
			sum := Summary{ID: t.ID, Slug: t.Slug, Name: t.Name, Description: t.Description, DefaultVersion: t.DefaultVersion,
				Versions: counts[t.ID], Archived: archived, ServersByVersion: byVer}
			if d, ok := drafts[t.ID]; ok {
				sum.HasDraft, sum.DraftBasedOn, sum.DraftSource = true, d.BasedOn, parseSource(d.Source)
			}
			out = append(out, sum)
		}
	}
	return out, nil
}
func (s *Service) ArchivedCount(ctx context.Context) (int, error) {
	return store.CountArchivedTemplates(ctx, s.d.R)
}
func (s *Service) Get(ctx context.Context, id int64) (Info, error) {
	t, err := store.GetTemplate(ctx, s.d.R, id)
	if err != nil {
		return Info{}, err
	}
	latest, err := store.LatestVersion(ctx, s.d.R, id)
	if err != nil {
		return Info{}, err
	}
	counts, err := store.ServerCounts(ctx, s.d.R, id)
	if err != nil {
		return Info{}, err
	}
	byVer, total := groupCounts(counts)
	info := Info{
		Summary: Summary{ID: t.ID, Slug: t.Slug, Name: t.Name, Description: t.Description, DefaultVersion: t.DefaultVersion,
			Archived: !t.ArchivedAt.IsZero(), ServersByVersion: byVer},
		ArchivedAt: t.ArchivedAt, CreatedAt: t.CreatedAt, Latest: latest, Servers: total,
	}
	switch d, err := store.GetDraft(ctx, s.d.R, id); {
	case err == nil:
		info.HasDraft, info.DraftBasedOn, info.DraftRevision = true, d.BasedOn, d.Revision
		info.DraftUpdatedAt, info.DraftUpdatedBy, info.DraftSource = d.UpdatedAt, d.UpdatedBy, parseSource(d.Source)
	case !errors.Is(err, store.ErrNotFound):
		return Info{}, err
	}
	return info, nil
}
func (s *Service) Versions(ctx context.Context, templateID int64) ([]VersionInfo, error) {
	t, err := store.GetTemplate(ctx, s.d.R, templateID)
	if err != nil {
		return nil, err
	}
	rows, err := store.ListVersions(ctx, s.d.R, templateID)
	if err != nil {
		return nil, err
	}
	counts, err := store.ServerCounts(ctx, s.d.R, templateID)
	if err != nil {
		return nil, err
	}
	servers, _ := groupCounts(counts)
	out := make([]VersionInfo, len(rows))
	for i, r := range rows {
		out[i] = VersionInfo{r.Number, r.Notes, r.PublishedAt, r.PublishedBy, len(decodeWarnings(r.Warnings)), parseSource(r.Source), r.Number == t.DefaultVersion, servers[r.Number]}
	}
	return out, nil
}
func (s *Service) MakeDefault(ctx context.Context, templateID int64, version int, actor string) error {
	return s.withTemplate(ctx, templateID, func(tx *sqlx.Tx, t store.Template) error {
		if _, err := store.GetVersion(ctx, tx, templateID, version); err != nil || t.DefaultVersion == version {
			return err
		}
		if err := store.SetDefaultVersion(ctx, tx, templateID, version); err != nil {
			return err
		}
		return s.record(ctx, tx, "template.default_version_changed", templateID, actor, map[string]any{"from": t.DefaultVersion, "to": version})
	})
}
func (s *Service) DraftFromVersion(ctx context.Context, templateID int64, version int, actor string) (revision int, err error) {
	err = s.withTemplate(ctx, templateID, func(tx *sqlx.Tx, _ store.Template) error {
		_, files, err := versionFiles(ctx, tx, templateID, version)
		if err != nil {
			return err
		}
		src := Source{Kind: "version", Version: version}
		if revision, err = store.ResetDraft(ctx, tx, templateID, version, src.json(), actor, s.now(), files); err != nil {
			return err
		}
		return s.record(ctx, tx, "template.draft_saved", templateID, actor, map[string]any{"by": ByMember, "files": len(files), "from_version": version})
	})
	return revision, err
}
func (s *Service) DiscardDraft(ctx context.Context, templateID int64, actor string) error {
	return s.d.Write(ctx, func(tx *sqlx.Tx) error {
		meta, err := draftMeta(ctx, tx, templateID)
		if err != nil {
			return err
		}
		if err := store.DeleteDraft(ctx, tx, templateID); err != nil {
			return err
		}
		if err := s.record(ctx, tx, "template.draft_discarded", templateID, actor, map[string]any{"based_on": meta.BasedOn, "revision": meta.Revision}); err != nil {
			return err
		}
		return s.draftEnded(ctx, tx, templateID, "discarded", actor)
	})
}
func (s *Service) Archive(ctx context.Context, templateID int64, archived bool, actor string) error {
	return s.withTemplate(ctx, templateID, func(tx *sqlx.Tx, t store.Template) error {
		if archived == !t.ArchivedAt.IsZero() {
			return nil
		}
		typ, at := "template.unarchived", (*db.Time)(nil)
		if archived {
			n := s.now()
			typ, at = "template.archived", &n
		}
		if err := store.SetArchived(ctx, tx, templateID, at); err != nil {
			return err
		}
		return s.record(ctx, tx, typ, templateID, actor, map[string]any{"slug": t.Slug})
	})
}
func (s *Service) Delete(ctx context.Context, templateID int64, actor string) error {
	return s.withTemplate(ctx, templateID, func(tx *sqlx.Tx, t store.Template) error {
		if used, err := store.TemplateUsed(ctx, tx, templateID); err != nil {
			return err
		} else if used {
			return ErrInUse
		}
		if err := store.DeleteTemplate(ctx, tx, templateID); err != nil {
			return err
		}
		return s.record(ctx, tx, "template.deleted", templateID, actor, map[string]any{"slug": t.Slug, "name": t.Name})
	})
}
func (s *Service) Rename(ctx context.Context, templateID int64, name, slug, description, actor string) error {
	if fe := ValidateNew(name, slug); fe != nil {
		return fe
	}
	return s.withTemplate(ctx, templateID, func(tx *sqlx.Tx, t store.Template) error {
		if name == t.Name && slug == t.Slug && description == t.Description {
			return nil
		}
		var newSlug *string
		if slug != t.Slug {
			if latest, err := store.LatestVersion(ctx, tx, templateID); err != nil {
				return err
			} else if latest > 0 {
				return ErrSlugFrozen
			}
			newSlug = &slug
		}
		if err := store.UpdateTemplate(ctx, tx, templateID, name, description, newSlug); err != nil {
			return err
		}
		var changed []string
		for k, diff := range map[string]bool{"name": name != t.Name, "slug": slug != t.Slug, "description": description != t.Description} {
			if diff {
				changed = append(changed, k)
			}
		}
		slices.Sort(changed)
		return s.record(ctx, tx, "template.changed", templateID, actor, map[string]any{"fields": strings.Join(changed, ", ")})
	})
}

func Slugify(name string) string {
	var b strings.Builder
	dash := false
	for _, r := range strings.ToLower(name) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
			dash = false
		case !dash && b.Len() > 0:
			b.WriteByte('-')
			dash = true
		}
	}
	s := strings.Trim(b.String(), "-")
	if s != "" && (s[0] < 'a' || s[0] > 'z') {
		s = "t-" + s
	}
	if len(s) > 40 {
		s = strings.TrimRight(s[:40], "-")
	}
	if len(s) < 2 {
		return ""
	}
	return s
}

func Skeleton(name, slug, description string) map[string][]byte {
	m := fmt.Sprintf("name: %s\ndescription: %s\n\nrequires:\n  os: [debian-12+, ubuntu-22.04+]\n  arch: [amd64, arm64]\ndir: /opt/proxier/%s\nports: [80/tcp]\n\nfiles:\n  - { path: compose.yaml, validate: compose }\n\nsteps:\n  install:\n    - base-bootstrap\n    - upload-files\n    - compose-up: { pull: true }\n  redeploy:\n    - upload-files\n    - compose-up\n  uninstall:\n    - compose-down: { volumes: true }\n\nchecks:\n  - compose-running\n  - disk-free\n",
		strconv.Quote(name), strconv.Quote(description), slug)
	return map[string][]byte{
		"manifest.yaml": []byte(m),
		"compose.yaml":  []byte("services:\n  web:\n    image: nginx:stable-alpine\n    restart: unless-stopped\n    ports:\n      - \"80:80/tcp\"\n"),
	}
}
