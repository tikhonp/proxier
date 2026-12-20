// Package templates manages template drafts, publishing, versions, and imports.
package templates

import (
	"archive/zip"
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"maps"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/aymanbagabas/go-udiff"
	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/config"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/filemode"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/plumbing/transport/client"
	githttp "github.com/go-git/go-git/v5/plumbing/transport/http"
	"github.com/go-git/go-git/v5/storage/memory"
	"github.com/jmoiron/sqlx"
	"github.com/tikhonp/proxier/internal/modules/servers/finding"
	"github.com/tikhonp/proxier/internal/modules/servers/manifest"
	"github.com/tikhonp/proxier/internal/modules/servers/render"
	"github.com/tikhonp/proxier/internal/modules/servers/store"
	"github.com/tikhonp/proxier/internal/modules/servers/validate"
	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/events"
)

const (
	MaxFileBytes       = 1 << 20
	MaxDraftBytes      = 10 << 20
	MaxImportFiles     = 500
	maxPathLen         = 200
	maxEventFiles      = 50
	ByMember           = "member"
	ByAgent            = "agent"
	Added              = "added"
	Removed            = "removed"
	Changed            = "changed"
	Unchanged          = "unchanged"
	defaultGitTransfer = 100 << 20
	defaultGitTimeout  = 60 * time.Second
	importRef          = plumbing.ReferenceName("refs/proxier/import")

	versionSelect = `SELECT id, template_id, number, notes, warnings, source, published_at, published_by FROM servers_template_versions`
	infoSelect    = `SELECT t.id, t.slug, t.name, t.description, COALESCE(t.default_version, 0) AS default_version, t.archived_at, t.created_at,
		(SELECT count(*) FROM servers_template_versions v WHERE v.template_id = t.id) AS versions,
		(SELECT COALESCE(MAX(number), 0) FROM servers_template_versions v WHERE v.template_id = t.id) AS latest,
		d.template_id IS NOT NULL AS has_draft, COALESCE(d.based_on, 0) AS based_on, COALESCE(d.revision, 0) AS revision,
		COALESCE(d.source, '') AS source, d.updated_at, COALESCE(d.updated_by, '') AS updated_by
		FROM servers_templates t LEFT JOIN servers_template_drafts d ON d.template_id = t.id`
)

var (
	ErrDraftChanged     = errors.New("the draft changed since you opened it")
	ErrNoDraft          = errors.New("no draft")
	ErrSlugTaken        = errors.New("slug taken")
	ErrSlugFrozen       = errors.New("the slug can't change after the first version")
	ErrInUse            = errors.New("a version of this template built a server")
	ErrNotFound         = store.ErrNotFound
	ErrNotZip           = errors.New("not a zip file")
	ErrManifestNotFound = errors.New("manifest.yaml not found at the root")
	ErrUnsafePath       = errors.New("the archive has an unsafe path or a symlink")
	ErrTooLarge         = errors.New("the files are over 10 MiB uncompressed")
	ErrTooManyFiles     = errors.New("too many files")
	ErrGitURL           = errors.New("use an https:// repository URL without credentials")
	ErrGitRefNotFound   = errors.New("the ref was not found in the repository")
	ErrGitPathNotFound  = errors.New("the path was not found in the repository")
	ErrGitTooLarge      = errors.New("the repository is over the 100 MiB transfer limit")

	slugPattern = regexp.MustCompile(`^[a-z][a-z0-9-]{1,39}$`)
	nonSlug     = regexp.MustCompile(`[^a-z0-9]+`)
	commitSHA   = regexp.MustCompile(`^[0-9a-f]{40}$`)
	installOnce sync.Once
)

type (
	ValidationError struct{ Report finding.Report }
	WarningsError   struct{ Report finding.Report }
	Source          struct {
		Kind    string `json:"kind,omitempty"`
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
		TemplateID         int64
		Number             int
		Notes, PublishedBy string
		Files              map[string][]byte
		Warnings           []finding.Finding
		Source             Source
		PublishedAt        db.Time
	}
	Preview struct {
		Server   render.Server
		Files    []render.RenderedFile
		Findings []finding.Finding
	}
	SeedSpec struct {
		Slug, Name, Description, Notes, MarkerKey string
		Files                                     map[string][]byte
	}
	Summary struct {
		ID                                     int64
		Slug, Name, Description                string
		DefaultVersion, Versions, DraftBasedOn int
		HasDraft, Archived                     bool
		DraftSource                            Source
		ServersByVersion                       map[int]map[string]int
	}
	Info struct {
		Summary
		ArchivedAt, CreatedAt, DraftUpdatedAt db.Time
		Latest, Servers, DraftRevision        int
		DraftUpdatedBy                        string
	}
	VersionInfo struct {
		Number, Warnings   int
		Notes, PublishedBy string
		PublishedAt        db.Time
		Source             Source
		Default            bool
		Servers            map[string]int
	}
	ImportTarget struct {
		TemplateID              int64
		Name, Slug, Description string
	}
	FileDiff struct {
		Path, Change, Unified string
		Binary                bool
		OldSize, NewSize      int
	}
	GitSource  struct{ URL, Ref, Path string }
	GitFetcher struct {
		Client      *http.Client
		AllowHTTP   bool
		MaxTransfer int64
		Timeout     time.Duration
	}
	Service struct {
		Now        func() time.Time
		Git        GitFetcher
		DraftEnded func(ctx context.Context, tx *sqlx.Tx, templateID int64, reason, actor string) error
		d          *db.DB
		ev         *events.Catalog
		log        *slog.Logger
	}
	draftRow struct {
		BasedOn   int `db:"based_on"`
		Revision  int
		Source    string
		UpdatedAt db.Time `db:"updated_at"`
		UpdatedBy string  `db:"updated_by"`
	}
	versionRow struct {
		ID                      int64
		TemplateID              int64 `db:"template_id"`
		Number                  int
		Notes, Warnings, Source string
		PublishedAt             db.Time `db:"published_at"`
		PublishedBy             string  `db:"published_by"`
	}
	infoRow struct {
		ID                      int64
		Slug, Name, Description string
		DefaultVersion          int     `db:"default_version"`
		ArchivedAt              db.Time `db:"archived_at"`
		CreatedAt               db.Time `db:"created_at"`
		Versions, Latest        int
		HasDraft                bool `db:"has_draft"`
		draftRow
	}
	fileBag struct {
		files map[string][]byte
		left  int64
	}
	stateKey       struct{}
	stateTransport struct{}
	fetchState     struct {
		rt        http.RoundTripper
		max       int64
		allowHTTP bool
		read      atomic.Int64
		exceeded  atomic.Bool
	}
	capBody struct {
		io.ReadCloser
		st *fetchState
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
func parseSource(raw string) (s Source)               { _ = json.Unmarshal([]byte(raw), &s); return }
func decodeWarnings(raw string) (w []finding.Finding) { _ = json.Unmarshal([]byte(raw), &w); return }
func (s Summary) Servers() (n int) {
	for _, by := range s.ServersByVersion {
		for _, c := range by {
			n += c
		}
	}
	return
}

func ValidPath(p string) bool {
	return p != "" && len(p) <= maxPathLen && !strings.HasPrefix(p, "/") && !strings.HasSuffix(p, "/") && !strings.ContainsAny(p, "\\\x00") &&
		path.Clean(p) == p && utf8.ValidString(p) &&
		!slices.ContainsFunc(strings.Split(p, "/"), func(s string) bool { return s == "" || s == "." || s == ".." || s == ".git" })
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
func Slugify(name string) string {
	s := strings.Trim(nonSlug.ReplaceAllString(strings.ToLower(name), "-"), "-")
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
func ManifestName(files map[string][]byte) string {
	if m, _ := manifest.Parse(files[manifest.Name]); m != nil {
		return m.Name
	}
	return ""
}
func Skeleton(name, slug, description string) map[string][]byte {
	return map[string][]byte{
		"manifest.yaml": []byte(fmt.Sprintf("name: %s\ndescription: %s\n\nrequires:\n  os: [debian-12+, ubuntu-22.04+]\n  arch: [amd64, arm64]\ndir: /opt/proxier/%s\nports: [80/tcp]\n\nfiles:\n  - { path: compose.yaml, validate: compose }\n\nsteps:\n  install:\n    - base-bootstrap\n    - upload-files\n    - compose-up: { pull: true }\n  redeploy:\n    - upload-files\n    - compose-up\n  uninstall:\n    - compose-down: { volumes: true }\n\nchecks:\n  - compose-running\n  - disk-free\n", strconv.Quote(name), strconv.Quote(description), slug)),
		"compose.yaml":  []byte("services:\n  web:\n    image: nginx:stable-alpine\n    restart: unless-stopped\n    ports:\n      - \"80:80/tcp\"\n"),
	}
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
func (s *Service) execRec(ctx context.Context, tx sqlx.ExtContext, typ string, id int64, actor string, payload map[string]any, q string, args ...any) error {
	if err := db.Exec(ctx, tx, q, args...); err != nil {
		return err
	}
	return s.record(ctx, tx, typ, id, actor, payload)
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
	id, err := db.Insert(ctx, tx, `INSERT INTO servers_templates (slug, name, description, created_at) VALUES (?, ?, ?, ?)`, slug, name, desc, s.now())
	if db.Unique(err, "servers_templates.slug") {
		return 0, ErrSlugTaken
	}
	if err != nil {
		return 0, err
	}
	return id, s.record(ctx, tx, "template.created", id, actor, map[string]any{"slug": slug})
}

func putFiles(ctx context.Context, tx sqlx.ExtContext, table, col string, id int64, files map[string][]byte, clear bool) error {
	if clear {
		if err := db.Exec(ctx, tx, `DELETE FROM `+table+` WHERE `+col+` = ?`, id); err != nil {
			return err
		}
	}
	for _, p := range slices.Sorted(maps.Keys(files)) {
		if err := db.Exec(ctx, tx, `INSERT INTO `+table+` (`+col+`, path, content) VALUES (?, ?, ?)`, id, p, files[p]); err != nil {
			return err
		}
	}
	return nil
}
func upsertDraft(ctx context.Context, tx sqlx.ExtContext, id int64, basedOn int, source, by string, at db.Time, files map[string][]byte) (int, error) {
	rev, err := db.Get[int](ctx, tx, `INSERT INTO servers_template_drafts (template_id, based_on, revision, source, updated_at, updated_by) VALUES (?, ?, 1, ?, ?, ?)
		ON CONFLICT(template_id) DO UPDATE SET based_on = excluded.based_on, source = excluded.source, revision = servers_template_drafts.revision + 1, updated_at = excluded.updated_at, updated_by = excluded.updated_by
		RETURNING revision`, id, db.Nullable(basedOn), source, at, by)
	if err != nil {
		return 0, err
	}
	return rev, putFiles(ctx, tx, "servers_draft_files", "template_id", id, files, rev > 1)
}
func (s *Service) saveDraft(ctx context.Context, tx *sqlx.Tx, id int64, basedOn int, src Source, actor string, files map[string][]byte, payload map[string]any) (Draft, error) {
	now := s.now()
	rev, err := upsertDraft(ctx, tx, id, basedOn, src.json(), actor, now, files)
	if err != nil {
		return Draft{}, err
	}
	return Draft{id, basedOn, rev, files, src, now, actor}, s.record(ctx, tx, "template.draft_saved", id, actor, payload)
}
func draftMeta(ctx context.Context, q sqlx.QueryerContext, id int64) (draftRow, error) {
	m, err := db.Get[draftRow](ctx, q, `SELECT COALESCE(based_on, 0) AS based_on, revision, source, updated_at, updated_by FROM servers_template_drafts WHERE template_id = ?`, id)
	if errors.Is(err, store.ErrNotFound) {
		return draftRow{}, ErrNoDraft
	}
	return m, err
}
func readDraft(ctx context.Context, q sqlx.QueryerContext, id int64) (Draft, error) {
	m, err := draftMeta(ctx, q, id)
	if err != nil {
		return Draft{}, err
	}
	files, err := db.SelectMap[string, []byte](ctx, q, `SELECT path AS k, content AS v FROM servers_draft_files WHERE template_id = ?`, id)
	return Draft{id, m.BasedOn, m.Revision, files, parseSource(m.Source), m.UpdatedAt, m.UpdatedBy}, err
}
func latestVersion(ctx context.Context, q sqlx.QueryerContext, id int64) (int, error) {
	return db.Count(ctx, q, `SELECT COALESCE(MAX(number), 0) FROM servers_template_versions WHERE template_id = ?`, id)
}
func versionFiles(ctx context.Context, q sqlx.QueryerContext, id int64, number int) (versionRow, map[string][]byte, error) {
	row, err := db.Get[versionRow](ctx, q, versionSelect+` WHERE template_id = ? AND number = ?`, id, number)
	if err != nil {
		return row, nil, err
	}
	files, err := db.SelectMap[string, []byte](ctx, q, `SELECT path AS k, content AS v FROM servers_template_files WHERE version_id = ?`, row.ID)
	return row, files, err
}
func serverCounts(ctx context.Context, q sqlx.QueryerContext, templateID int64) (map[int64]map[int]map[string]int, error) {
	rows, err := db.Select[struct {
		TemplateID int64 `db:"template_id"`
		Version    int   `db:"template_version"`
		State      string
		N          int
	}](ctx, q, `SELECT template_id, template_version, state, count(*) AS n FROM servers_servers WHERE (?1 = 0 OR template_id = ?1) GROUP BY template_id, template_version, state`, templateID)
	out := map[int64]map[int]map[string]int{}
	for _, c := range rows {
		byV := out[c.TemplateID]
		if byV == nil {
			byV = map[int]map[string]int{}
			out[c.TemplateID] = byV
		}
		if byV[c.Version] == nil {
			byV[c.Version] = map[string]int{}
		}
		byV[c.Version][c.State] = c.N
	}
	return out, err
}
func allKeys(a, b map[string][]byte) []string {
	k := slices.Concat(slices.Collect(maps.Keys(a)), slices.Collect(maps.Keys(b)))
	slices.Sort(k)
	return slices.Compact(k)
}

func (s *Service) Create(ctx context.Context, name, slug, description, actor string) (id int64, err error) {
	if fe := ValidateNew(name, slug); fe != nil {
		return 0, fe
	}
	err = s.d.Write(ctx, func(tx *sqlx.Tx) error {
		if id, err = s.createTemplate(ctx, tx, slug, name, description, actor); err != nil {
			return err
		}
		_, err = upsertDraft(ctx, tx, id, 0, "{}", actor, s.now(), Skeleton(name, slug, description))
		return err
	})
	return id, err
}
func (s *Service) Draft(ctx context.Context, id int64) (Draft, error) {
	return readDraft(ctx, s.d.R, id)
}
func (s *Service) EditDraft(ctx context.Context, id int64, actor string) (out Draft, err error) {
	err = s.withTemplate(ctx, id, func(tx *sqlx.Tx, t store.Template) error {
		if d, err := readDraft(ctx, tx, id); err == nil || !errors.Is(err, ErrNoDraft) {
			out = d
			return err
		}
		latest, err := latestVersion(ctx, tx, id)
		if err != nil {
			return err
		}
		files, src := Skeleton(t.Name, t.Slug, t.Description), Source{}
		if latest > 0 {
			if _, files, err = versionFiles(ctx, tx, id, latest); err != nil {
				return err
			}
			src = Source{Kind: "version", Version: latest}
		}
		out, err = s.saveDraft(ctx, tx, id, latest, src, actor, files, map[string]any{"by": ByMember, "files": len(files), "from_version": latest})
		return err
	})
	return out, err
}
func (s *Service) DraftFromVersion(ctx context.Context, id int64, ver int, actor string) (rev int, err error) {
	err = s.withTemplate(ctx, id, func(tx *sqlx.Tx, _ store.Template) error {
		_, files, err := versionFiles(ctx, tx, id, ver)
		if err != nil {
			return err
		}
		d, err := s.saveDraft(ctx, tx, id, ver, Source{Kind: "version", Version: ver}, actor, files, map[string]any{"by": ByMember, "files": len(files), "from_version": ver})
		rev = d.Revision
		return err
	})
	return rev, err
}
func (s *Service) SaveDraft(ctx context.Context, id int64, rev int, files map[string][]byte, by, actor string) (int, error) {
	return s.SaveDraftIn(ctx, id, rev, files, by, actor, nil)
}
func (s *Service) SaveDraftIn(ctx context.Context, id int64, rev int, files map[string][]byte, by, actor string, inTx func(tx *sqlx.Tx, changed bool) error) (newRev int, err error) {
	err = s.d.Write(ctx, func(tx *sqlx.Tx) error {
		d, err := readDraft(ctx, tx, id)
		if err != nil || d.Revision != rev {
			return cmp.Or(err, ErrDraftChanged)
		}
		var changed []string
		for _, p := range allKeys(d.Files, files) {
			ac, inA := d.Files[p]
			bc, inB := files[p]
			if inA != inB || !bytes.Equal(ac, bc) {
				changed = append(changed, p)
			}
		}
		if newRev = d.Revision; len(changed) > 0 {
			nd, err := s.saveDraft(ctx, tx, id, d.BasedOn, d.Source, actor, files, map[string]any{"by": by, "files": changed[:min(len(changed), maxEventFiles)], "changed": len(changed)})
			if err != nil {
				return err
			}
			newRev = nd.Revision
		}
		if inTx != nil {
			return inTx(tx, len(changed) > 0)
		}
		return nil
	})
	return newRev, err
}

func (s *Service) ValidateDraft(ctx context.Context, id int64, by, actor string) (finding.Report, error) {
	return s.ValidateDraftIn(ctx, id, by, actor, nil)
}
func (s *Service) ValidateDraftIn(ctx context.Context, id int64, by, actor string, inTx func(tx *sqlx.Tx) error) (finding.Report, error) {
	report, err := s.Report(ctx, id)
	if err != nil {
		return finding.Report{}, err
	}
	return report, s.d.Write(ctx, func(tx *sqlx.Tx) error {
		if err := s.record(ctx, tx, "template.draft_validated", id, actor, map[string]any{"by": by, "errors": len(report.Errors()), "warnings": len(report.Warnings())}); err != nil || inTx == nil {
			return err
		}
		return inTx(tx)
	})
}
func (s *Service) Report(ctx context.Context, id int64) (finding.Report, error) {
	d, err := s.Draft(ctx, id)
	if err != nil {
		return finding.Report{}, err
	}
	return s.validate(ctx, id, d.Files)
}
func (s *Service) validate(ctx context.Context, id int64, files map[string][]byte) (finding.Report, error) {
	t, err := store.GetTemplate(ctx, s.d.R, id)
	if err != nil {
		return finding.Report{}, err
	}
	var prev *manifest.Manifest
	if raw, ok, err := db.GetOpt[[]byte](ctx, s.d.R, `SELECT f.content FROM servers_template_files f JOIN servers_template_versions v ON v.id = f.version_id WHERE v.template_id = ? AND f.path = ? ORDER BY v.number DESC LIMIT 1`, id, manifest.Name); err != nil {
		return finding.Report{}, err
	} else if ok {
		prev, _ = manifest.Parse(raw)
	}
	return validate.Validate(ctx, validate.Input{Slug: t.Slug, Files: files, Previous: prev}), nil
}

func (s *Service) PreviewFiles(ctx context.Context, id int64, files map[string][]byte) (Preview, error) {
	return s.PreviewFor(ctx, id, files, func(m *manifest.Manifest, slug string) (render.Context, error) {
		return render.SampleContext(m, slug, nil), nil
	})
}
func (s *Service) PreviewFor(ctx context.Context, id int64, files map[string][]byte, ctxFor func(*manifest.Manifest, string) (render.Context, error)) (Preview, error) {
	t, err := store.GetTemplate(ctx, s.d.R, id)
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

func (s *Service) Version(ctx context.Context, id int64, number int) (Version, error) {
	r, files, err := versionFiles(ctx, s.d.R, id, number)
	return Version{id, number, r.Notes, r.PublishedBy, files, decodeWarnings(r.Warnings), parseSource(r.Source), r.PublishedAt}, err
}
func (s *Service) Publish(ctx context.Context, id int64, rev int, notes string, confirmWarnings bool, actor string) (version int, err error) {
	d, err := s.Draft(ctx, id)
	if err != nil || d.Revision != rev {
		return 0, cmp.Or(err, ErrDraftChanged)
	}
	report, err := s.validate(ctx, id, d.Files)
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
		if m, err := draftMeta(ctx, tx, id); err != nil || m.Revision != rev {
			return cmp.Or(err, ErrDraftChanged)
		}
		if version, err = s.insertVersion(ctx, tx, id, d.Files, notes, report.Warnings(), d.Source, actor); err != nil {
			return err
		}
		if err := db.Exec(ctx, tx, `DELETE FROM servers_template_drafts WHERE template_id = ?`, id); err != nil {
			return err
		}
		return s.draftEnded(ctx, tx, id, "published", actor)
	})
	return version, err
}

func (s *Service) insertVersion(ctx context.Context, tx *sqlx.Tx, id int64, files map[string][]byte, notes string, warnings []finding.Finding, src Source, actor string) (int, error) {
	latest, err := latestVersion(ctx, tx, id)
	if err != nil {
		return 0, err
	}
	number := latest + 1
	if warnings == nil {
		warnings = []finding.Finding{}
	}
	wj, _ := json.Marshal(warnings)
	vid, err := db.Insert(ctx, tx, `INSERT INTO servers_template_versions (template_id, number, notes, warnings, source, published_at, published_by) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		id, number, notes, string(wj), src.json(), s.now(), actor)
	if err == nil {
		err = putFiles(ctx, tx, "servers_template_files", "version_id", vid, files, false)
	}
	if err != nil {
		return 0, err
	}
	msgs := make([]string, len(warnings))
	for i, w := range warnings {
		msgs[i] = w.Message
	}
	if err := s.record(ctx, tx, "template.version_published", id, actor, map[string]any{"version": number, "warnings": len(warnings), "messages": msgs}); err != nil {
		return 0, err
	}
	if latest == 0 {
		return number, s.execRec(ctx, tx, "template.default_version_changed", id, actor, map[string]any{"from": 0, "to": number}, `UPDATE servers_templates SET default_version = ? WHERE id = ?`, number, id)
	}
	return number, nil
}

func needsSeed(ctx context.Context, q sqlx.QueryerContext, marker string) (bool, error) {
	if _, ok, err := db.GetOpt[string](ctx, q, `SELECT value FROM servers_meta WHERE key = ?`, marker); err != nil || ok {
		return false, err
	}
	n, err := db.Count(ctx, q, `SELECT count(*) FROM servers_templates`)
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
		if err == nil {
			_, err = s.insertVersion(ctx, tx, id, spec.Files, spec.Notes, report.Warnings(), Source{}, actor)
		}
		if err != nil {
			return err
		}
		created = true
		return db.Exec(ctx, tx, `INSERT INTO servers_meta (key, value) VALUES (?, ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value`, spec.MarkerKey, s.now().Format(db.TimeLayout))
	})
	return created && err == nil, err
}

func (s *Service) loadInfos(ctx context.Context, id int64) ([]Info, error) {
	q, args := infoSelect+` ORDER BY t.name, t.id`, []any(nil)
	if id != 0 {
		q, args = infoSelect+` WHERE t.id = ?`, []any{id}
	}
	rows, err := db.Select[infoRow](ctx, s.d.R, q, args...)
	if err != nil {
		return nil, err
	}
	byTpl, err := serverCounts(ctx, s.d.R, id)
	out := make([]Info, len(rows))
	for i, r := range rows {
		byVer := byTpl[r.ID]
		if byVer == nil {
			byVer = map[int]map[string]int{}
		}
		sum := Summary{r.ID, r.Slug, r.Name, r.Description, r.DefaultVersion, r.Versions, r.BasedOn, r.HasDraft, !r.ArchivedAt.IsZero(), parseSource(r.Source), byVer}
		out[i] = Info{sum, r.ArchivedAt, r.CreatedAt, r.UpdatedAt, r.Latest, sum.Servers(), r.Revision, r.UpdatedBy}
	}
	return out, err
}
func (s *Service) List(ctx context.Context, showArchived bool) (out []Summary, err error) {
	infos, err := s.loadInfos(ctx, 0)
	for _, info := range infos {
		if !info.Archived || showArchived {
			out = append(out, info.Summary)
		}
	}
	return out, err
}
func (s *Service) ArchivedCount(ctx context.Context) (int, error) {
	return db.Count(ctx, s.d.R, `SELECT count(*) FROM servers_templates WHERE archived_at IS NOT NULL`)
}
func (s *Service) Get(ctx context.Context, id int64) (Info, error) {
	if id <= 0 {
		return Info{}, ErrNotFound
	}
	infos, err := s.loadInfos(ctx, id)
	if err != nil || len(infos) == 0 {
		return Info{}, cmp.Or(err, ErrNotFound)
	}
	return infos[0], nil
}
func (s *Service) Versions(ctx context.Context, id int64) ([]VersionInfo, error) {
	t, err := store.GetTemplate(ctx, s.d.R, id)
	if err != nil {
		return nil, err
	}
	rows, err := db.Select[versionRow](ctx, s.d.R, versionSelect+` WHERE template_id = ? ORDER BY number DESC`, id)
	if err != nil {
		return nil, err
	}
	byTpl, err := serverCounts(ctx, s.d.R, id)
	out := make([]VersionInfo, len(rows))
	for i, r := range rows {
		out[i] = VersionInfo{r.Number, len(decodeWarnings(r.Warnings)), r.Notes, r.PublishedBy, r.PublishedAt, parseSource(r.Source), r.Number == t.DefaultVersion, byTpl[id][r.Number]}
	}
	return out, err
}
func (s *Service) MakeDefault(ctx context.Context, id int64, ver int, actor string) error {
	return s.withTemplate(ctx, id, func(tx *sqlx.Tx, t store.Template) error {
		if _, err := db.Get[versionRow](ctx, tx, versionSelect+` WHERE template_id = ? AND number = ?`, id, ver); err != nil || t.DefaultVersion == ver {
			return err
		}
		return s.execRec(ctx, tx, "template.default_version_changed", id, actor, map[string]any{"from": t.DefaultVersion, "to": ver}, `UPDATE servers_templates SET default_version = ? WHERE id = ?`, ver, id)
	})
}
func (s *Service) DiscardDraft(ctx context.Context, id int64, actor string) error {
	return s.d.Write(ctx, func(tx *sqlx.Tx) error {
		meta, err := draftMeta(ctx, tx, id)
		if err != nil {
			return err
		}
		if err := s.execRec(ctx, tx, "template.draft_discarded", id, actor, map[string]any{"based_on": meta.BasedOn, "revision": meta.Revision}, `DELETE FROM servers_template_drafts WHERE template_id = ?`, id); err != nil {
			return err
		}
		return s.draftEnded(ctx, tx, id, "discarded", actor)
	})
}
func (s *Service) Archive(ctx context.Context, id int64, archived bool, actor string) error {
	return s.withTemplate(ctx, id, func(tx *sqlx.Tx, t store.Template) error {
		if archived == !t.ArchivedAt.IsZero() {
			return nil
		}
		typ, val := "template.unarchived", any(nil)
		if archived {
			typ, val = "template.archived", s.now()
		}
		return s.execRec(ctx, tx, typ, id, actor, map[string]any{"slug": t.Slug}, `UPDATE servers_templates SET archived_at = ? WHERE id = ?`, val, id)
	})
}
func (s *Service) Delete(ctx context.Context, id int64, actor string) error {
	return s.withTemplate(ctx, id, func(tx *sqlx.Tx, t store.Template) error {
		if used, err := db.Exists(ctx, tx, `SELECT count(*) FROM servers_servers WHERE template_id = ?`, id); err != nil || used {
			return cmp.Or(err, ErrInUse)
		}
		return s.execRec(ctx, tx, "template.deleted", id, actor, map[string]any{"slug": t.Slug, "name": t.Name}, `DELETE FROM servers_templates WHERE id = ?`, id)
	})
}
func (s *Service) Rename(ctx context.Context, id int64, name, slug, desc, actor string) error {
	if fe := ValidateNew(name, slug); fe != nil {
		return fe
	}
	return s.withTemplate(ctx, id, func(tx *sqlx.Tx, t store.Template) error {
		if name == t.Name && slug == t.Slug && desc == t.Description {
			return nil
		}
		var newSlug any
		if slug != t.Slug {
			if latest, err := latestVersion(ctx, tx, id); err != nil || latest > 0 {
				return cmp.Or(err, ErrSlugFrozen)
			}
			newSlug = slug
		}
		if err := db.Exec(ctx, tx, `UPDATE servers_templates SET name = ?, description = ?, slug = COALESCE(?, slug) WHERE id = ?`, name, desc, newSlug, id); db.Unique(err, "servers_templates.slug") {
			return ErrSlugTaken
		} else if err != nil {
			return err
		}
		var changed []string
		for _, f := range []struct {
			k    string
			diff bool
		}{{"description", desc != t.Description}, {"name", name != t.Name}, {"slug", slug != t.Slug}} {
			if f.diff {
				changed = append(changed, f.k)
			}
		}
		return s.record(ctx, tx, "template.changed", id, actor, map[string]any{"fields": strings.Join(changed, ", ")})
	})
}

// --- import, export, diff & git

func (s *Service) Import(ctx context.Context, into ImportTarget, files map[string][]byte, src Source, actor string) (int64, error) {
	if _, ok := files[manifest.Name]; !ok {
		return 0, ErrManifestNotFound
	}
	if len(files) > MaxImportFiles {
		return 0, ErrTooManyFiles
	}
	total := 0
	for _, c := range files {
		if total += len(c); total > MaxDraftBytes {
			return 0, ErrTooLarge
		}
	}
	if into.TemplateID == 0 {
		if fe := ValidateNew(into.Name, into.Slug); fe != nil {
			return 0, fe
		}
	}
	id := into.TemplateID
	err := s.d.Write(ctx, func(tx *sqlx.Tx) error {
		basedOn, err := 0, error(nil)
		if id == 0 {
			id, err = s.createTemplate(ctx, tx, into.Slug, into.Name, into.Description, actor)
		} else if _, err = store.GetTemplate(ctx, tx, id); err == nil {
			basedOn, err = latestVersion(ctx, tx, id)
		}
		if err != nil {
			return err
		}
		_, err = s.saveDraft(ctx, tx, id, basedOn, src, actor, files, map[string]any{"by": ByMember, "files": len(files), "source": src.Kind})
		return err
	})
	if err != nil && into.TemplateID == 0 {
		return 0, err
	}
	return id, err
}

func Export(v Version) ([]byte, error) {
	modes := map[string]fs.FileMode{}
	if m, _ := manifest.Parse(v.Files[manifest.Name]); m != nil {
		for _, f := range m.Files {
			modes[f.Path] = f.Mode
		}
	}
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, p := range slices.Sorted(maps.Keys(v.Files)) {
		h := &zip.FileHeader{Name: p, Method: zip.Deflate, Modified: v.PublishedAt.Time}
		h.SetMode(cmp.Or(modes[p], fs.FileMode(0o644)))
		if w, err := zw.CreateHeader(h); err != nil {
			return nil, err
		} else if _, err := w.Write(v.Files[p]); err != nil {
			return nil, err
		}
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func skipped(name string) bool {
	return slices.ContainsFunc(strings.Split(name, "/"), func(s string) bool { return s == "__MACOSX" || s == ".DS_Store" || s == ".git" })
}
func cleanName(name string) (string, error) {
	if name == "" || strings.ContainsAny(name, "\\\x00") || strings.HasPrefix(name, "/") || (len(name) > 1 && name[1] == ':') {
		return "", ErrUnsafePath
	}
	name = strings.TrimSuffix(strings.TrimPrefix(name, "./"), "/")
	if slices.ContainsFunc(strings.Split(name, "/"), func(s string) bool { return s == ".." || s == "" || s == "." }) {
		return "", ErrUnsafePath
	}
	return name, nil
}
func (b *fileBag) add(rawName string, symlink, dir bool, size int64, read func(limit int64) ([]byte, error)) error {
	if symlink {
		return ErrUnsafePath
	}
	name, err := cleanName(rawName)
	if err != nil || skipped(name) || dir {
		return err
	}
	if len(b.files) >= MaxImportFiles {
		return ErrTooManyFiles
	}
	if size >= 0 && b.left-size < 0 {
		return ErrTooLarge
	}
	data, err := read(b.left + 1)
	if err != nil {
		return err
	}
	if b.left -= int64(len(data)); b.left < 0 {
		return ErrTooLarge
	}
	b.files[name] = data
	return nil
}

func ReadZip(r io.ReaderAt, size int64) (map[string][]byte, error) {
	zr, err := zip.NewReader(r, size)
	if err != nil {
		return nil, ErrNotZip
	}
	if len(zr.File) > MaxImportFiles {
		return nil, ErrTooManyFiles
	}
	var declared uint64
	for _, f := range zr.File {
		if declared += f.UncompressedSize64; declared > MaxDraftBytes {
			return nil, ErrTooLarge
		}
	}
	bag := &fileBag{files: map[string][]byte{}, left: MaxDraftBytes}
	for _, f := range zr.File {
		if err := bag.add(f.Name, f.Mode()&fs.ModeSymlink != 0, f.FileInfo().IsDir(), -1, func(limit int64) ([]byte, error) {
			rc, err := f.Open()
			if err != nil {
				return nil, ErrNotZip
			}
			defer func() { _ = rc.Close() }()
			b, err := io.ReadAll(io.LimitReader(rc, limit))
			if err != nil {
				return nil, ErrNotZip
			}
			return b, nil
		}); err != nil {
			return nil, err
		}
	}
	return StripRoot(bag.files)
}

func StripRoot(files map[string][]byte) (map[string][]byte, error) {
	if _, ok := files[manifest.Name]; ok {
		return files, nil
	}
	top := ""
	for p := range files {
		first, rest, found := strings.Cut(p, "/")
		if !found || rest == "" || (top != "" && first != top) {
			return nil, ErrManifestNotFound
		}
		top = first
	}
	if _, ok := files[path.Join(top, manifest.Name)]; top == "" || !ok {
		return nil, ErrManifestNotFound
	}
	out := make(map[string][]byte, len(files))
	for p, c := range files {
		out[strings.TrimPrefix(p, top+"/")] = c
	}
	return out, nil
}

func Diff(a, b map[string][]byte) []FileDiff {
	keys := allKeys(a, b)
	out := make([]FileDiff, 0, len(keys))
	isBin := func(p []byte) bool { return !utf8.Valid(p) || bytes.IndexByte(p, 0) >= 0 }
	for _, p := range keys {
		old, inA := a[p]
		cur, inB := b[p]
		d := FileDiff{Path: p, OldSize: len(old), NewSize: len(cur), Change: Changed}
		if !inB {
			d.Change = Removed
		} else if !inA {
			d.Change = Added
		} else if bytes.Equal(old, cur) {
			d.Change = Unchanged
		}
		if d.Change != Unchanged {
			if d.Binary = isBin(old) || isBin(cur); !d.Binary {
				d.Unified = udiff.Unified("a/"+p, "b/"+p, string(old), string(cur))
			}
		}
		out = append(out, d)
	}
	return out
}

func (g GitFetcher) Fetch(ctx context.Context, src GitSource) (map[string][]byte, string, error) {
	u, err := url.Parse(strings.TrimSpace(src.URL))
	if err != nil || u.Host == "" || u.User != nil || (u.Scheme != "https" && (!g.AllowHTTP || u.Scheme != "http")) {
		return nil, "", ErrGitURL
	}
	sub := strings.Trim(strings.TrimSpace(src.Path), "/")
	if sub == "." {
		sub = ""
	} else if sub != "" {
		if sub, err = cleanName(sub); err != nil {
			return nil, "", err
		}
	}
	installGitTransport()
	ctx, cancel := context.WithTimeout(ctx, cmp.Or(g.Timeout, defaultGitTimeout))
	defer cancel()
	st := &fetchState{rt: http.DefaultTransport, max: cmp.Or(g.MaxTransfer, int64(defaultGitTransfer)), allowHTTP: g.AllowHTTP}
	if g.Client != nil && g.Client.Transport != nil {
		st.rt = g.Client.Transport
	}
	commit, err := fetchCommit(context.WithValue(ctx, stateKey{}, st), u.String(), strings.TrimSpace(src.Ref), st)
	if err != nil {
		if st.exceeded.Load() {
			return nil, "", ErrGitTooLarge
		}
		return nil, "", err
	}
	files, err := treeFiles(commit, sub)
	if err == nil {
		files, err = StripRoot(files)
	}
	if err != nil {
		return nil, "", err
	}
	return files, commit.Hash.String(), nil
}

func fetchCommit(ctx context.Context, repoURL, ref string, st *fetchState) (*object.Commit, error) {
	clone := func(o *git.CloneOptions) (*git.Repository, error) {
		o.URL, o.Tags = repoURL, git.NoTags
		return git.CloneContext(ctx, memory.NewStorage(), nil, o)
	}
	if commitSHA.MatchString(ref) {
		repo, _ := git.Init(memory.NewStorage(), nil)
		_, _ = repo.CreateRemote(&config.RemoteConfig{Name: "origin", URLs: []string{repoURL}})
		if err := repo.FetchContext(ctx, &git.FetchOptions{RemoteName: "origin", Depth: 1, Tags: git.NoTags, RefSpecs: []config.RefSpec{config.RefSpec("+" + ref + ":" + string(importRef))}}); err == nil {
			if r, err := repo.Reference(importRef, true); err == nil {
				return repo.CommitObject(r.Hash())
			}
		} else if st.exceeded.Load() || ctx.Err() != nil {
			return nil, err
		}
		repo, err := clone(&git.CloneOptions{})
		if err != nil {
			return nil, fmt.Errorf("cloning the repository: %w", err)
		}
		c, err := repo.CommitObject(plumbing.NewHash(ref))
		if err != nil {
			return nil, ErrGitRefNotFound
		}
		return c, nil
	}
	name := plumbing.HEAD
	if ref != "" {
		refs, err := git.NewRemote(memory.NewStorage(), &config.RemoteConfig{Name: "origin", URLs: []string{repoURL}}).ListContext(ctx, &git.ListOptions{})
		if err != nil {
			return nil, fmt.Errorf("listing the repository: %w", err)
		}
		want := []plumbing.ReferenceName{plumbing.ReferenceName(ref), plumbing.NewBranchReferenceName(ref), plumbing.NewTagReferenceName(ref)}
		i := slices.IndexFunc(want, func(w plumbing.ReferenceName) bool {
			return strings.HasPrefix(string(w), "refs/") && slices.ContainsFunc(refs, func(r *plumbing.Reference) bool { return r.Name() == w })
		})
		if i < 0 {
			return nil, ErrGitRefNotFound
		}
		name = want[i]
	}
	repo, err := clone(&git.CloneOptions{ReferenceName: name, SingleBranch: true, Depth: 1})
	if err != nil {
		return nil, fmt.Errorf("fetching %s: %w", name.Short(), err)
	}
	head, err := repo.Reference(name, true)
	if err != nil {
		return nil, ErrGitRefNotFound
	}
	return repo.CommitObject(head.Hash())
}

func treeFiles(c *object.Commit, dir string) (map[string][]byte, error) {
	tree, err := c.Tree()
	if err != nil {
		return nil, err
	}
	if dir != "" {
		if tree, err = tree.Tree(dir); err != nil {
			return nil, ErrGitPathNotFound
		}
	}
	bag := &fileBag{files: map[string][]byte{}, left: MaxDraftBytes}
	err = tree.Files().ForEach(func(f *object.File) error {
		return bag.add(f.Name, f.Mode == filemode.Symlink, false, f.Size, func(int64) ([]byte, error) {
			s, err := f.Contents()
			return []byte(s), err
		})
	})
	return bag.files, err
}

func installGitTransport() {
	installOnce.Do(func() {
		c := githttp.NewClient(&http.Client{Transport: stateTransport{}, CheckRedirect: func(req *http.Request, via []*http.Request) error {
			st, _ := req.Context().Value(stateKey{}).(*fetchState)
			if req.URL.Scheme != "https" && (st == nil || !st.allowHTTP) {
				return ErrGitURL
			}
			if len(via) >= 5 {
				return errors.New("too many redirects")
			}
			return nil
		}})
		client.InstallProtocol("https", c)
		client.InstallProtocol("http", c)
	})
}
func (stateTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	st, _ := req.Context().Value(stateKey{}).(*fetchState)
	rt := http.DefaultTransport
	if st != nil {
		rt = st.rt
	}
	resp, err := rt.RoundTrip(req)
	if err == nil && st != nil {
		resp.Body = &capBody{resp.Body, st}
	}
	return resp, err
}
func (b *capBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if b.st.read.Add(int64(n)) > b.st.max {
		b.st.exceeded.Store(true)
		return n, ErrGitTooLarge
	}
	return n, err
}
