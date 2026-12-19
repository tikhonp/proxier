// Package mtvpn moves an mtvpn.yaml setup into Proxier once.
package mtvpn

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"path"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/jmoiron/sqlx"
	"github.com/tikhonp/proxier/internal/modules/routing/lists"
	"github.com/tikhonp/proxier/internal/modules/routing/selector"
	"github.com/tikhonp/proxier/internal/modules/routing/services"
	"github.com/tikhonp/proxier/internal/modules/routing/shadowrocket"
	"github.com/tikhonp/proxier/internal/modules/routing/sources"
	"github.com/tikhonp/proxier/internal/modules/routing/store"
	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/jobs"
)

const (
	MaxFile                                     = 64 << 10
	StatusNew, StatusExists, StatusInvalid      = "new", "exists", "invalid"
	Created, Reused, Converted, Skipped, Failed = "created", "reused", "converted", "skipped", "failed"
	FromServices                                = "services"
	JobImport                                   = "routing.import"
	Interactive                                 = 45 * time.Second
	importRetention                             = 30 * 24 * time.Hour
	importCols                                  = `id, owner_id, state, list_id, rows, ignored, base, base_url, shadowrocket, list_failures, job_id, created_at, finished_at`
)

var (
	ErrTooBig     = errors.New("mtvpn: the file is over 64 KiB")
	ErrEmptyList  = errors.New("the list has no entry")
	ErrNotFound   = errors.New("mtvpn: no such import")
	ErrNotPreview = errors.New("mtvpn: the import already ran")
	errLocalPath  = errors.New("mtvpn: a local path")
	kept          = map[string]bool{"services": true, "service_lists": true, "shadowrocket_base": true}
)

type File struct {
	Services, ServiceLists, Ignored []string
	Base                            string
}
type ParseError struct {
	Line   int
	NoKey  bool
	Reason string
}

func (e *ParseError) Error() string {
	return fmt.Sprintf(store.Pick(e.NoKey, "line %d is a list item without a key", "line %d is not 'key: value'"), e.Line)
}

type ListLineError struct{ Line int }

func (e *ListLineError) Error() string { return fmt.Sprintf("line %d has a space inside", e.Line) }

func unquote(v string) string {
	if len(v) >= 2 && (v[0] == '"' || v[0] == '\'') && v[len(v)-1] == v[0] {
		return v[1 : len(v)-1]
	}
	return v
}

func Parse(text string) (f File, err error) {
	if len(text) > MaxFile {
		return f, ErrTooBig
	}
	key, seen, i := "", map[string]bool{}, 0
	add := func(k, v string) {
		switch k {
		case "services":
			f.Services = append(f.Services, v)
		case "service_lists":
			f.ServiceLists = append(f.ServiceLists, v)
		case "shadowrocket_base":
			f.Base = v
		}
	}
	for raw := range strings.Lines(text) {
		i++
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if line == "-" || strings.HasPrefix(line, "- ") {
			if key == "" {
				return File{}, &ParseError{Line: i, NoKey: true}
			}
			if v := unquote(strings.TrimSpace(strings.TrimPrefix(line, "-"))); v != "" {
				add(key, v)
			}
			continue
		}
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			return File{}, &ParseError{Line: i}
		}
		if key = strings.TrimSpace(k); !kept[key] && !seen[key] {
			f.Ignored = append(f.Ignored, key)
		}
		seen[key] = true
		if v = unquote(strings.TrimSpace(v)); v != "" {
			add(key, v)
		}
	}
	return f, nil
}

func ReadServiceList(text string) (out []string, err error) {
	i := 0
	for line := range strings.Lines(text) {
		i++
		for j := range len(line) {
			if line[j] == '#' && (j == 0 || line[j-1] == ' ' || line[j-1] == '\t') {
				line = line[:j]
				break
			}
		}
		line = strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(line), "- "))
		if line == "" || strings.HasSuffix(line, ":") {
			continue
		}
		if strings.IndexFunc(line, unicode.IsSpace) >= 0 {
			return nil, &ListLineError{Line: i}
		}
		out = append(out, line)
	}
	return out, store.Pick[error](len(out) == 0, ErrEmptyList, nil)
}

type GuardHit struct {
	Domain   string `json:"domain"`
	Server   string `json:"server"`
	Hostname string `json:"hostname"`
}
type Row struct {
	Selector   string    `json:"selector"`
	Tag        string    `json:"tag"`
	From       string    `json:"from"`
	Status     string    `json:"status"`
	Problem    string    `json:"problem,omitempty"`
	ExistingAs string    `json:"existing_as,omitempty"`
	URL        bool      `json:"url"`
	Include    bool      `json:"include"`
	Convert    bool      `json:"convert"`
	Outcome    string    `json:"outcome,omitempty"`
	Error      string    `json:"error,omitempty"`
	Guard      *GuardHit `json:"guard,omitempty"`
	ServiceID  int64     `json:"service_id,omitempty"`
}
type ListFailure struct {
	URL   string `json:"url"`
	Error string `json:"error"`
}
type Shadowrocket struct {
	Offered bool   `json:"offered"`
	Lines   int    `json:"lines"`
	Problem string `json:"problem,omitempty"`
	Create  bool   `json:"create"`
	Name    string `json:"name"`
	ListID  int64  `json:"list_id"`
	Outcome string `json:"outcome,omitempty"`
	Error   string `json:"error,omitempty"`
	ID      int64  `json:"id,omitempty"`
}
type Import struct {
	ID                    int64
	OwnerID               int64 `db:"owner_id"`
	State                 string
	BaseURL               string `db:"base_url"`
	ListID, JobID         int64  `db:"-"`
	base                  string
	Rows                  []Row         `db:"-"`
	ListFailures          []ListFailure `db:"-"`
	Ignored               []string      `db:"-"`
	Shadowrocket          Shadowrocket  `db:"-"`
	CreatedAt, FinishedAt time.Time     `db:"-"`
}

func (im Import) Importable() (n int) {
	for _, r := range im.Rows {
		if r.Status != StatusInvalid {
			n++
		}
	}
	return n
}

type importRow struct {
	Import
	ListID       db.NullInt64 `db:"list_id"`
	Rows         db.JSON[[]Row]
	Ignored      db.CSV
	Base         string
	Shadowrocket db.JSON[Shadowrocket]
	ListFailures db.JSON[[]ListFailure] `db:"list_failures"`
	JobID        db.NullInt64           `db:"job_id"`
	CreatedAt    db.Time                `db:"created_at"`
	FinishedAt   db.Time                `db:"finished_at"`
}
type Choices struct {
	Include, Convert map[int]bool
	ListID           int64
	CreateConfig     bool
	ConfigName       string
	ConfigList       int64
}
type Deps struct {
	DB           *db.DB
	Events       *events.Catalog
	Jobs         *jobs.System
	Services     *services.Service
	Lists        *lists.Service
	Shadowrocket *shadowrocket.Service
	Resolver     *sources.Resolver
	Fetch        *sources.Fetcher
	Now          func() time.Time
	Log          *slog.Logger
}
type Service struct{ d Deps }

func New(d Deps) *Service { store.InitDeps(&d.Now, &d.Log, nil); return &Service{d: d} }

func fromRow(r importRow) Import {
	out := r.Import
	out.ListID, out.JobID, out.base, out.Rows, out.ListFailures, out.Shadowrocket, out.Ignored, out.CreatedAt, out.FinishedAt = int64(r.ListID), int64(r.JobID), r.Base, r.Rows.V, r.ListFailures.V, r.Shadowrocket.V, r.Ignored, r.CreatedAt.Time, r.FinishedAt.Time
	return out
}

func getImportRow(ctx context.Context, q sqlx.QueryerContext, id int64, scope access.Scope) (importRow, error) {
	return store.Get[importRow](ctx, q, ErrNotFound, `SELECT `+importCols+` FROM routing_imports WHERE id = ? AND ? IN (0, owner_id)`, id, scope)
}

func (s *Service) Preview(ctx context.Context, owner int64, text, actor string) (id int64, err error) {
	if strings.TrimSpace(text) == "" {
		return 0, store.FieldErrors{"file": "mtvpn.err.empty"}
	}
	f, err := Parse(text)
	if errors.Is(err, ErrTooBig) {
		return 0, store.FieldErrors{"file": "mtvpn.err.too_big"}
	}
	if err != nil {
		return 0, err
	}
	ctx, cancel := context.WithTimeout(ctx, Interactive)
	defer cancel()

	var rows []Row
	var failures []ListFailure
	seen := map[string]bool{}
	addRows := func(entries []string, from string) error {
		for _, entry := range entries {
			r, key := parseRow(entry, from)
			if seen[key] {
				continue
			}
			seen[key] = true
			if r.Status == StatusNew {
				if ex, err := store.ServiceByTag(ctx, s.d.DB.R, r.Tag, access.All); err == nil {
					r.Status, r.ExistingAs = StatusExists, ex.Selector
				} else if !errors.Is(err, store.ErrNotFound) {
					return err
				}
			}
			rows = append(rows, r)
		}
		return nil
	}
	if err := addRows(f.Services, FromServices); err != nil {
		return 0, err
	}
	for _, raw := range f.ServiceLists {
		entries, from, err := s.readList(ctx, raw)
		if err != nil {
			if ctx.Err() != nil && !errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return 0, ctx.Err()
			}
			failures = append(failures, ListFailure{URL: raw, Error: listError(err)})
		} else if err := addRows(entries, from); err != nil {
			return 0, err
		}
	}
	def, err := store.DefaultList(ctx, s.d.DB.R)
	if err != nil {
		return 0, err
	}
	sr, base, err := s.base(ctx, f.Base, def.ID)
	if err != nil {
		return 0, err
	}
	err = store.Write(ctx, s.d.DB, func(w *store.Tx) {
		id = w.Insert(`INSERT INTO routing_imports (owner_id, state, list_id, rows, ignored, base, base_url, shadowrocket, list_failures, created_at) VALUES (?, 'preview', ?, ?, ?, ?, ?, ?, ?, ?)`,
			owner, db.NullInt64(def.ID), store.JSON(rows, "[]"), db.CSV(f.Ignored), base, store.Pick(store.IsHTTPURL(f.Base), f.Base, ""), store.JSON(sr, "{}"), store.JSON(failures, "[]"), db.At(s.d.Now()))
	})
	if err == nil {
		s.d.Log.Info("routing: mtvpn import previewed", "import", id, "rows", len(rows), "actor", actor)
	}
	return id, err
}

func parseRow(entry, from string) (Row, string) {
	r := Row{Selector: entry, From: from}
	sel, err := selector.Parse(entry)
	if err == nil {
		r.Tag, err = sel.Tag()
	}
	if err != nil {
		r.Status, r.Problem = StatusInvalid, selectorProblem(err)
		return r, "\x00" + entry
	}
	r.Selector, r.Status, r.URL, r.Include = sel.String(), StatusNew, sel.Source == selector.URL, true
	return r, r.Tag
}

func selectorProblem(err error) string {
	return store.ErrKey(err, "mtvpn.err.selector", store.ErrMap{Err: selector.ErrBadURL, Key: "services.err.bad_url"}, store.ErrMap{Err: selector.ErrBadName, Key: "services.err.bad_name"}, store.ErrMap{Err: selector.ErrBadTag, Key: "services.err.bad_tag"})
}

func (s *Service) readList(ctx context.Context, raw string) ([]string, string, error) {
	if !store.IsHTTPURL(raw) {
		return nil, "", errLocalPath
	}
	u, _ := url.Parse(raw)
	from := path.Base(u.Path)
	if from == "." || from == "/" {
		from = u.Host
	}
	status, body, err := s.d.Fetch.Get(ctx, raw, sources.MaxListBytes)
	if err != nil || status != 200 {
		return nil, from, cmp.Or[error](err, &sources.HTTPError{URL: raw, Status: status})
	}
	entries, err := ReadServiceList(string(body))
	return entries, from, err
}

func listError(err error) string {
	if le, ok := errors.AsType[*ListLineError](err); ok {
		return "mtvpn.err.list_space:" + strconv.Itoa(le.Line)
	}
	return store.ErrKey(err, sources.ErrorText(err), store.ErrMap{Err: errLocalPath, Key: "mtvpn.err.list_path"}, store.ErrMap{Err: ErrEmptyList, Key: "mtvpn.err.list_empty"})
}

func (s *Service) base(ctx context.Context, raw string, listID int64) (sr Shadowrocket, _ string, err error) {
	if raw == "" {
		return sr, "", nil
	}
	if !store.IsHTTPURL(raw) {
		sr.Problem = "mtvpn.base.path"
		return sr, "", nil
	}
	text, err := s.d.Shadowrocket.ImportBase(ctx, raw)
	if err == nil {
		err = shadowrocket.Validate([]byte(text))
	}
	if err != nil {
		if he, ok := errors.AsType[*shadowrocket.HTTPError](err); ok {
			sr.Problem = "HTTP " + strconv.Itoa(he.Status)
		} else {
			sr.Problem = store.ErrKey(err, sources.ErrorText(err), store.ErrMap{Err: shadowrocket.ErrNoRule, Key: "mtvpn.base.no_rule"}, store.ErrMap{Err: shadowrocket.ErrTooBig, Key: "mtvpn.base.too_big"}, store.ErrMap{Err: shadowrocket.ErrNotUTF8, Key: "mtvpn.base.utf8"})
		}
		return sr, "", nil
	}
	sr.Offered, sr.Lines, sr.ListID = true, store.LineCount(text), listID
	hasSame, err := db.Exists(ctx, s.d.DB.R, `SELECT count(*) FROM routing_shadowrocket_versions v WHERE v.number = (SELECT max(number) FROM routing_shadowrocket_versions w WHERE w.config_id = v.config_id) AND v.content = ?`, text)
	if err != nil {
		return sr, "", err
	}
	sr.Create = !hasSame
	for n := 1; ; n++ {
		name := "iphone" + store.Pick(n > 1, "-"+strconv.Itoa(n), "")
		if taken, err := store.Taken(ctx, s.d.DB.R, "routing_shadowrocket", "name", name, 0); err != nil || !taken {
			sr.Name = name
			return sr, text, err
		}
	}
}

func (s *Service) Get(ctx context.Context, id int64, scope access.Scope) (Import, error) {
	r, err := getImportRow(ctx, s.d.DB.R, id, scope)
	return fromRow(r), err
}

func (s *Service) Run(ctx context.Context, id int64, scope access.Scope, c Choices, actor string) (jobID int64, err error) {
	err = store.WriteOwned(ctx, s.d.DB, scope, func(q sqlx.QueryerContext) (importRow, int64, error) {
		r, err := getImportRow(ctx, q, id, scope)
		return r, r.OwnerID, err
	}, func(w *store.Tx, r importRow) {
		if r.State != "preview" && w.Fail(ErrNotPreview) {
			return
		}
		im, fe := fromRow(r), store.FieldErrors{}
		if _, err := store.CheckList(ctx, w.Tx, c.ListID, scope, fe, "list", "mtvpn.err.list"); w.Fail(err) {
			return
		}
		for i := range im.Rows {
			im.Rows[i].Include, im.Rows[i].Convert = im.Rows[i].Status != StatusInvalid && c.Include[i], im.Rows[i].URL && c.Convert[i]
		}
		sr := &im.Shadowrocket
		sr.Create = sr.Offered && c.CreateConfig
		if sr.Create {
			sr.Name, sr.ListID = shadowrocket.CleanName(c.ConfigName), c.ConfigList
			_, lerr := store.CheckList(ctx, w.Tx, c.ConfigList, scope, fe, "config_list", "mtvpn.err.list")
			if w.Fail(errors.Join(shadowrocket.CheckName(ctx, w.Tx, sr.Name, 0, "config_name", fe), lerr)) {
				return
			}
		}
		if w.Fail(store.FieldErr(fe, nil)) {
			return
		}
		jobID = w.Enq(s.d.Jobs, jobs.Request{Type: JobImport, Payload: payload{ImportID: id}, CreatedBy: actor}).ID
		w.Exec(`UPDATE routing_imports SET state = 'running', list_id = ?, rows = ?, shadowrocket = ?, job_id = ? WHERE id = ?`,
			c.ListID, store.JSON(im.Rows, "[]"), store.JSON(sr, "{}"), jobID, id)
	})
	if err == nil {
		s.d.Jobs.Kick()
	}
	return jobID, err
}

func (s *Service) Prune(ctx context.Context) (int64, error) {
	return db.PruneBatches(ctx, s.d.DB, store.PruneBatch, `DELETE FROM routing_imports WHERE id IN (SELECT id FROM routing_imports WHERE created_at < ? AND state <> 'running' LIMIT ?)`, db.At(s.d.Now().Add(-importRetention)))
}

// ---- Import job -------------------------------------------------------------

type payload struct {
	ImportID int64 `json:"import_id"`
}

func (s *Service) failJob(ctx context.Context, tx *sqlx.Tx, jobID int64) error {
	return db.Exec(ctx, tx, `UPDATE routing_imports SET state = 'failed', finished_at = ? WHERE job_id = ? AND state = 'running'`, db.At(s.d.Now()), jobID)
}

func (s *Service) JobTypes() []jobs.Type {
	load := func(ctx context.Context, p payload) (Import, error) {
		r, err := getImportRow(ctx, s.d.DB.R, p.ImportID, access.All)
		return fromRow(r), err
	}
	step := func(name string, fn func(context.Context, *jobs.Run, Import) error) jobs.Step {
		return jobs.Step{Name: name, Run: store.JobStep(load, ErrNotFound, fn)}
	}
	return []jobs.Type{{
		Name: JobImport, Queue: jobs.Refresh, MaxAttempts: 1,
		Steps: []jobs.Step{step("services", s.stepServices), step("lists", s.stepLists), step("shadowrocket", s.stepShadowrocket)},
		OnFailed: func(ctx context.Context, tx *sqlx.Tx, j jobs.Info, cause error) error {
			if err := s.failJob(ctx, tx, j.ID); err != nil {
				return err
			}
			return jobs.RecordFailed(ctx, tx, s.d.Events, j, cause)
		},
		OnCancelled: func(ctx context.Context, tx *sqlx.Tx, j jobs.Info, _ string) error { return s.failJob(ctx, tx, j.ID) },
	}}
}

func (s *Service) saveRows(ctx context.Context, im Import) error {
	return store.WriteExec(ctx, s.d.DB, `UPDATE routing_imports SET rows = ? WHERE id = ?`, store.JSON(im.Rows, "[]"), im.ID)
}

func (s *Service) stepServices(ctx context.Context, r *jobs.Run, im Import) error {
	for i := range im.Rows {
		row := &im.Rows[i]
		if !row.Include || row.Outcome != "" {
			continue
		}
		if err := s.importRow(ctx, im, row, r.Info().Actor()); err != nil {
			return err
		}
		if row.Outcome == Failed {
			r.Log().Warn("%s: %s", row.Tag, row.Error)
		} else {
			r.Log().Info("%s: %s", row.Tag, row.Outcome)
		}
	}
	return nil
}

func (s *Service) importRow(ctx context.Context, im Import, row *Row, actor string) error {
	saveFail := func(msg string) error {
		row.Outcome, row.ServiceID, row.Error = Failed, 0, msg
		return s.saveRows(ctx, im)
	}
	if ex, err := store.ServiceByTag(ctx, s.d.DB.R, row.Tag, access.All); err == nil {
		row.Outcome, row.ServiceID = Reused, ex.ID
		return s.saveRows(ctx, im)
	} else if !errors.Is(err, store.ErrNotFound) {
		return err
	}
	sel, err := selector.Parse(row.Selector)
	if err != nil {
		return saveFail(selectorProblem(err))
	}
	res, err := s.d.Resolver.Resolve(ctx, sel)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err == nil && res.Set.Count() == 0 {
		err = services.ErrEmptyResolve
	}
	if err != nil {
		return saveFail(store.Pick(errors.Is(err, services.ErrEmptyResolve), "mtvpn.err.empty_resolve", sources.ErrorText(err)))
	}
	err = store.Write(ctx, s.d.DB, func(w *store.Tx) {
		if row.Convert {
			row.ServiceID, w.Err = s.d.Services.CreateCustomTx(ctx, w.Tx, services.Custom{Name: row.Tag, Tag: row.Tag, Origin: "import", Owner: im.OwnerID}, res.Set, actor)
			row.Outcome = Converted
		} else if pinned, perr := selector.Parse(sel.Pin(res.Portal).String()); !w.Fail(perr) {
			row.ServiceID, w.Err = s.d.Services.CreateTx(ctx, w.Tx, services.Prepared{Selector: pinned, Tag: row.Tag, Resolved: res}, actor)
			row.Outcome = Created
		}
		w.SetCol("routing_imports", "rows", store.JSON(im.Rows, "[]"), im.ID)
	})
	if tt, ok := errors.AsType[*services.TagTakenError](err); ok {
		row.Outcome, row.ServiceID, row.Error = Reused, tt.Existing.ID, ""
		return s.saveRows(ctx, im)
	}
	if fe, ok := errors.AsType[store.FieldErrors](err); ok {
		for _, v := range fe {
			return saveFail(v)
		}
	}
	if err != nil {
		row.Outcome, row.ServiceID = "", 0
	}
	return err
}

func (s *Service) stepLists(ctx context.Context, r *jobs.Run, im Import) error {
	if im.ListID == 0 {
		r.Log().Warn("the routing list was deleted: nothing added")
		return nil
	}
	actor, ids := r.Info().Actor(), []int64(nil)
	for i := range im.Rows {
		row := &im.Rows[i]
		if row.ServiceID == 0 || (row.Outcome != Created && row.Outcome != Reused && row.Outcome != Converted) {
			continue
		}
		snap, err := s.d.Services.Accepted(ctx, row.ServiceID)
		if errors.Is(err, services.ErrNotFound) {
			continue
		}
		if err != nil {
			return err
		}
		if err = s.d.Lists.CheckSet(ctx, row.Tag, snap.Set, []int64{im.ListID}); err != nil {
			if ge, ok := errors.AsType[*lists.GuardError](err); ok {
				row.Outcome, row.Guard = Skipped, &GuardHit{Domain: ge.Domain, Server: ge.Server, Hostname: ge.Hostname}
				if rerr := s.d.Lists.RecordRefusal(ctx, ge, ge.ListIDs, actor); rerr != nil {
					return rerr
				}
				r.Log().Warn("%s: skipped, %s covers %s (%s)", row.Tag, ge.Domain, ge.Hostname, ge.Server)
				continue
			}
			return err
		}
		ids = append(ids, row.ServiceID)
	}
	err := store.Write(ctx, s.d.DB, func(w *store.Tx) {
		w.Do(func() error { return s.d.Lists.AppendTx(ctx, w.Tx, im.ListID, access.All, ids, actor) })
		w.SetCol("routing_imports", "rows", store.JSON(im.Rows, "[]"), im.ID)
	})
	if errors.Is(err, lists.ErrNotFound) || errors.Is(err, store.ErrNotFound) {
		r.Log().Warn("the routing list was deleted: nothing added")
		return nil
	}
	s.d.Lists.Refused(ctx, err, actor)
	return err
}

func (s *Service) stepShadowrocket(ctx context.Context, r *jobs.Run, im Import) error {
	sr := &im.Shadowrocket
	finish := func(w *store.Tx) {
		w.Exec(`UPDATE routing_imports SET shadowrocket = ?, state = 'done', finished_at = ? WHERE id = ? AND state = 'running'`, store.JSON(sr, "{}"), db.At(s.d.Now()), im.ID)
	}
	if !sr.Create || sr.Outcome != "" {
		return store.Write(ctx, s.d.DB, finish)
	}
	err := store.Write(ctx, s.d.DB, func(w *store.Tx) {
		sr.ID, w.Err = s.d.Shadowrocket.CreateTx(ctx, w.Tx, access.All, shadowrocket.New{
			Owner: im.OwnerID, Name: sr.Name, ListID: sr.ListID, Policy: shadowrocket.DefaultPolicy, Base: im.base, Note: "imported from mtvpn",
		}, r.Info().Actor())
		if w.Err == nil {
			sr.Outcome = Created
		}
		finish(w)
	})
	fe, ok := errors.AsType[store.FieldErrors](err)
	if !ok {
		return err
	}
	sr.Outcome, sr.ID = Failed, 0
	for _, k := range []string{"name", "list", "base", "policy", "note"} {
		if sr.Error = fe[k]; sr.Error != "" {
			break
		}
	}
	r.Log().Warn("the Shadowrocket config wasn't created: %s", sr.Error)
	return store.Write(ctx, s.d.DB, finish)
}
