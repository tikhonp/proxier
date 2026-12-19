// Package mtvpn moves an mtvpn.yaml setup into Proxier once.
package mtvpn

import (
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
	MaxFile       = 64 << 10
	StatusNew     = "new"
	StatusExists  = "exists"
	StatusInvalid = "invalid"

	Created   = "created"
	Reused    = "reused"
	Converted = "converted"
	Skipped   = "skipped"
	Failed    = "failed"

	FromServices    = "services"
	JobImport       = "routing.import"
	Interactive     = 45 * time.Second
	importRetention = 30 * 24 * time.Hour
	importCols      = `id, owner_id, state, list_id, rows, ignored, base, base_url, shadowrocket, list_failures, job_id, created_at, finished_at`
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
	if e.NoKey {
		return fmt.Sprintf("line %d is a list item without a key", e.Line)
	}
	return fmt.Sprintf("line %d is not 'key: value'", e.Line)
}

type ListLineError struct{ Line int }

func (e *ListLineError) Error() string { return fmt.Sprintf("line %d has a space inside", e.Line) }

func unquote(v string) string {
	if len(v) >= 2 && (v[0] == '"' || v[0] == '\'') && v[len(v)-1] == v[0] {
		return v[1 : len(v)-1]
	}
	return v
}

func Parse(text string) (File, error) {
	if len(text) > MaxFile {
		return File{}, ErrTooBig
	}
	var f File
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
		key = strings.TrimSpace(k)
		if !kept[key] && !seen[key] {
			f.Ignored = append(f.Ignored, key)
		}
		seen[key] = true
		if v = unquote(strings.TrimSpace(v)); v != "" {
			add(key, v)
		}
	}
	return f, nil
}

func ReadServiceList(text string) ([]string, error) {
	var out []string
	i := 0
	for line := range strings.Lines(text) {
		i++
		for j := range len(line) {
			if line[j] == '#' && (j == 0 || line[j-1] == ' ' || line[j-1] == '\t') {
				line = line[:j]
				break
			}
		}
		line = strings.TrimSpace(line)
		if after, ok := strings.CutPrefix(line, "- "); ok {
			line = strings.TrimSpace(after)
		}
		if line == "" || strings.HasSuffix(line, ":") {
			continue
		}
		if strings.IndexFunc(line, unicode.IsSpace) >= 0 {
			return nil, &ListLineError{Line: i}
		}
		out = append(out, line)
	}
	if len(out) == 0 {
		return nil, ErrEmptyList
	}
	return out, nil
}

type importRow struct {
	ID           int64                  `db:"id"`
	OwnerID      int64                  `db:"owner_id"`
	State        string                 `db:"state"`
	ListID       db.NullInt64           `db:"list_id"`
	Rows         db.JSON[[]Row]         `db:"rows"`
	Ignored      db.CSV                 `db:"ignored"`
	Base         string                 `db:"base"`
	BaseURL      string                 `db:"base_url"`
	Shadowrocket db.JSON[Shadowrocket]  `db:"shadowrocket"`
	ListFailures db.JSON[[]ListFailure] `db:"list_failures"`
	JobID        db.NullInt64           `db:"job_id"`
	CreatedAt    db.Time                `db:"created_at"`
	FinishedAt   db.Time                `db:"finished_at"`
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
	ID, OwnerID, ListID, JobID int64
	State, BaseURL, base       string
	Rows                       []Row
	ListFailures               []ListFailure
	Ignored                    []string
	Shadowrocket               Shadowrocket
	CreatedAt, FinishedAt      time.Time
}

func (im Import) Importable() int {
	n := 0
	for _, r := range im.Rows {
		if r.Status != StatusInvalid {
			n++
		}
	}
	return n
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

func New(d Deps) *Service {
	if d.Now == nil {
		d.Now = time.Now
	}
	if d.Log == nil {
		d.Log = slog.Default()
	}
	return &Service{d: d}
}

func getImportRow(ctx context.Context, q sqlx.QueryerContext, id int64, scope access.Scope) (importRow, error) {
	r, err := db.Get[importRow](ctx, q, `SELECT `+importCols+` FROM routing_imports WHERE id = ? AND ? IN (0, owner_id)`, id, scope)
	return store.NotFound(r, err, ErrNotFound)
}

func fromRow(r importRow) Import {
	return Import{
		ID: r.ID, OwnerID: r.OwnerID, State: r.State, ListID: int64(r.ListID), BaseURL: r.BaseURL, JobID: int64(r.JobID),
		Rows: r.Rows.V, ListFailures: r.ListFailures.V, Shadowrocket: r.Shadowrocket.V, Ignored: r.Ignored,
		CreatedAt: r.CreatedAt.Time, FinishedAt: r.FinishedAt.Time, base: r.Base,
	}
}

func (s *Service) Preview(ctx context.Context, owner int64, text, actor string) (int64, error) {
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
	seen := map[string]bool{}
	addRow := func(entry, from string) error {
		r, key := parseRow(entry, from)
		if seen[key] {
			return nil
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
		return nil
	}
	for _, e := range f.Services {
		if err := addRow(e, FromServices); err != nil {
			return 0, err
		}
	}
	var failures []ListFailure
	for _, raw := range f.ServiceLists {
		entries, from, err := s.readList(ctx, raw)
		if err != nil {
			if ctx.Err() != nil && !errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return 0, ctx.Err()
			}
			failures = append(failures, ListFailure{URL: raw, Error: listError(err)})
			continue
		}
		for _, e := range entries {
			if err := addRow(e, from); err != nil {
				return 0, err
			}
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
	baseURL := ""
	if isURL(f.Base) {
		baseURL = f.Base
	}
	var id int64
	err = s.d.DB.Write(ctx, func(tx *sqlx.Tx) error {
		id, err = db.Insert(ctx, tx, `INSERT INTO routing_imports (owner_id, state, list_id, rows, ignored, base, base_url, shadowrocket, list_failures, created_at) VALUES (?, 'preview', ?, ?, ?, ?, ?, ?, ?, ?)`,
			owner, db.NullInt64(def.ID), store.JSON(rows, "[]"), db.CSV(f.Ignored), base, baseURL, store.JSON(sr, "{}"), store.JSON(failures, "[]"), db.At(s.d.Now()))
		return err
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
	switch {
	case errors.Is(err, selector.ErrBadURL):
		return "services.err.bad_url"
	case errors.Is(err, selector.ErrBadName):
		return "services.err.bad_name"
	case errors.Is(err, selector.ErrBadTag):
		return "services.err.bad_tag"
	}
	return "mtvpn.err.selector"
}

func isURL(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != ""
}

func (s *Service) readList(ctx context.Context, raw string) ([]string, string, error) {
	if !isURL(raw) {
		return nil, "", errLocalPath
	}
	u, _ := url.Parse(raw)
	from := path.Base(u.Path)
	if from == "." || from == "/" {
		from = u.Host
	}
	status, body, err := s.d.Fetch.Get(ctx, raw, sources.MaxListBytes)
	if err != nil {
		return nil, from, err
	}
	if status != 200 {
		return nil, from, &sources.HTTPError{URL: raw, Status: status}
	}
	entries, err := ReadServiceList(string(body))
	return entries, from, err
}

func listError(err error) string {
	if le, ok := errors.AsType[*ListLineError](err); ok {
		return "mtvpn.err.list_space:" + strconv.Itoa(le.Line)
	}
	switch {
	case errors.Is(err, errLocalPath):
		return "mtvpn.err.list_path"
	case errors.Is(err, ErrEmptyList):
		return "mtvpn.err.list_empty"
	}
	return sources.ErrorText(err)
}

func (s *Service) base(ctx context.Context, raw string, listID int64) (Shadowrocket, string, error) {
	var sr Shadowrocket
	if raw == "" {
		return sr, "", nil
	}
	if !isURL(raw) {
		sr.Problem = "mtvpn.base.path"
		return sr, "", nil
	}
	text, err := s.d.Shadowrocket.ImportBase(ctx, raw)
	if err == nil {
		err = shadowrocket.Validate([]byte(text))
	}
	if err != nil {
		switch {
		case errors.Is(err, shadowrocket.ErrNoRule):
			sr.Problem = "mtvpn.base.no_rule"
		case errors.Is(err, shadowrocket.ErrTooBig):
			sr.Problem = "mtvpn.base.too_big"
		case errors.Is(err, shadowrocket.ErrNotUTF8):
			sr.Problem = "mtvpn.base.utf8"
		default:
			if he, ok := errors.AsType[*shadowrocket.HTTPError](err); ok {
				sr.Problem = "HTTP " + strconv.Itoa(he.Status)
			} else {
				sr.Problem = sources.ErrorText(err)
			}
		}
		return sr, "", nil
	}
	lines := strings.Count(text, "\n")
	if text != "" && !strings.HasSuffix(text, "\n") {
		lines++
	}
	sr.Offered, sr.Lines, sr.ListID = true, lines, listID
	hasSame, err := db.Exists(ctx, s.d.DB.R, `SELECT count(*) FROM routing_shadowrocket_versions v WHERE v.number = (SELECT max(number) FROM routing_shadowrocket_versions w WHERE w.config_id = v.config_id) AND v.content = ?`, text)
	if err != nil {
		return sr, "", err
	}
	sr.Create = !hasSame
	for n := 1; ; n++ {
		name := "iphone"
		if n > 1 {
			name += "-" + strconv.Itoa(n)
		}
		if taken, err := store.Taken(ctx, s.d.DB.R, "routing_shadowrocket", "name", name, 0); err != nil {
			return sr, "", err
		} else if !taken {
			sr.Name = name
			return sr, text, nil
		}
	}
}

func (s *Service) Get(ctx context.Context, id int64, scope access.Scope) (Import, error) {
	r, err := getImportRow(ctx, s.d.DB.R, id, scope)
	return fromRow(r), err
}

func (s *Service) Run(ctx context.Context, id int64, scope access.Scope, c Choices, actor string) (int64, error) {
	var jobID int64
	if err := s.d.DB.Write(ctx, func(tx *sqlx.Tx) error {
		r, err := getImportRow(ctx, tx, id, scope)
		if err != nil {
			return err
		}
		if !scope.Writes(r.OwnerID) {
			return access.Forbidden(access.Routing)
		}
		if r.State != "preview" {
			return ErrNotPreview
		}
		im, fe := fromRow(r), store.FieldErrors{}
		if _, err := store.GetList(ctx, tx, c.ListID, scope.Writable()); errors.Is(err, store.ErrNotFound) {
			fe["list"] = "mtvpn.err.list"
		} else if err != nil {
			return err
		}
		for i := range im.Rows {
			im.Rows[i].Include = im.Rows[i].Status != StatusInvalid && c.Include[i]
			im.Rows[i].Convert = im.Rows[i].URL && c.Convert[i]
		}
		sr := &im.Shadowrocket
		sr.Create = sr.Offered && c.CreateConfig
		if sr.Create {
			sr.Name, sr.ListID = shadowrocket.CleanName(c.ConfigName), c.ConfigList
			if err := shadowrocket.CheckName(ctx, tx, sr.Name, 0, "config_name", fe); err != nil {
				return err
			}
			if _, err := store.GetList(ctx, tx, c.ConfigList, scope.Writable()); errors.Is(err, store.ErrNotFound) {
				fe["config_list"] = "mtvpn.err.list"
			} else if err != nil {
				return err
			}
		}
		if len(fe) > 0 {
			return fe
		}
		e, err := s.d.Jobs.Enqueue(ctx, tx, jobs.Request{Type: JobImport, Payload: payload{ImportID: id}, CreatedBy: actor})
		if err != nil {
			return err
		}
		jobID = e.ID
		return db.Exec(ctx, tx, `UPDATE routing_imports SET state = 'running', list_id = ?, rows = ?, shadowrocket = ?, job_id = ? WHERE id = ?`,
			c.ListID, store.JSON(im.Rows, "[]"), store.JSON(sr, "{}"), jobID, id)
	}); err != nil {
		return 0, err
	}
	s.d.Jobs.Kick()
	return jobID, nil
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
	return []jobs.Type{{
		Name: JobImport, Queue: jobs.Refresh, MaxAttempts: 1,
		Steps: []jobs.Step{{Name: "services", Run: s.stepServices}, {Name: "lists", Run: s.stepLists}, {Name: "shadowrocket", Run: s.stepShadowrocket}},
		OnFailed: func(ctx context.Context, tx *sqlx.Tx, j jobs.Info, cause error) error {
			if err := s.failJob(ctx, tx, j.ID); err != nil {
				return err
			}
			return jobs.RecordFailed(ctx, tx, s.d.Events, j, cause)
		},
		OnCancelled: func(ctx context.Context, tx *sqlx.Tx, j jobs.Info, _ string) error { return s.failJob(ctx, tx, j.ID) },
	}}
}

func (s *Service) load(ctx context.Context, r *jobs.Run) (Import, error) {
	var p payload
	if err := r.Payload(&p); err != nil {
		return Import{}, jobs.Permanent(err)
	}
	row, err := getImportRow(ctx, s.d.DB.R, p.ImportID, access.All)
	if errors.Is(err, ErrNotFound) {
		return Import{}, jobs.Permanent(err)
	}
	return fromRow(row), err
}

func (s *Service) saveRows(ctx context.Context, im Import) error {
	return store.WriteExec(ctx, s.d.DB, `UPDATE routing_imports SET rows = ? WHERE id = ?`, store.JSON(im.Rows, "[]"), im.ID)
}

func (s *Service) stepServices(ctx context.Context, r *jobs.Run) error {
	im, err := s.load(ctx, r)
	if err != nil {
		return err
	}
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
	if ex, err := store.ServiceByTag(ctx, s.d.DB.R, row.Tag, access.All); err == nil {
		row.Outcome, row.ServiceID = Reused, ex.ID
		return s.saveRows(ctx, im)
	} else if !errors.Is(err, store.ErrNotFound) {
		return err
	}
	sel, err := selector.Parse(row.Selector)
	if err != nil {
		row.Outcome, row.Error = Failed, selectorProblem(err)
		return s.saveRows(ctx, im)
	}
	res, err := s.d.Resolver.Resolve(ctx, sel)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err == nil && res.Set.Count() == 0 {
		err = services.ErrEmptyResolve
	}
	if err != nil {
		row.Outcome, row.Error = Failed, sources.ErrorText(err)
		if errors.Is(err, services.ErrEmptyResolve) {
			row.Error = "mtvpn.err.empty_resolve"
		}
		return s.saveRows(ctx, im)
	}
	err = s.d.DB.Write(ctx, func(tx *sqlx.Tx) error {
		var id int64
		var err error
		if row.Convert {
			id, err = s.d.Services.CreateCustomTx(ctx, tx, services.Custom{Name: row.Tag, Tag: row.Tag, Origin: "import", Owner: im.OwnerID}, res.Set, actor)
			row.Outcome = Converted
		} else {
			pinned, perr := selector.Parse(sel.Pin(res.Portal).String())
			if perr != nil {
				return perr
			}
			id, err = s.d.Services.CreateTx(ctx, tx, services.Prepared{Selector: pinned, Tag: row.Tag, Resolved: res}, actor)
			row.Outcome = Created
		}
		if err != nil {
			return err
		}
		row.ServiceID = id
		return store.SetCol(ctx, tx, "routing_imports", "rows", store.JSON(im.Rows, "[]"), im.ID)
	})
	if tt, ok := errors.AsType[*services.TagTakenError](err); ok {
		row.Outcome, row.ServiceID, row.Error = Reused, tt.Existing.ID, ""
		return s.saveRows(ctx, im)
	}
	if fe, ok := errors.AsType[store.FieldErrors](err); ok {
		row.Outcome, row.ServiceID = Failed, 0
		for _, v := range fe {
			row.Error = v
			break
		}
		return s.saveRows(ctx, im)
	}
	if err != nil {
		row.Outcome, row.ServiceID = "", 0
	}
	return err
}

func (s *Service) stepLists(ctx context.Context, r *jobs.Run) error {
	im, err := s.load(ctx, r)
	if err != nil {
		return err
	}
	if im.ListID == 0 {
		r.Log().Warn("the routing list was deleted: nothing added")
		return nil
	}
	actor := r.Info().Actor()
	var ids []int64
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
		err = s.d.Lists.CheckSet(ctx, row.Tag, snap.Set, []int64{im.ListID})
		if ge, ok := errors.AsType[*lists.GuardError](err); ok {
			row.Outcome, row.Guard = Skipped, &GuardHit{Domain: ge.Domain, Server: ge.Server, Hostname: ge.Hostname}
			if rerr := s.d.Lists.RecordRefusal(ctx, ge, ge.ListIDs, actor); rerr != nil {
				return rerr
			}
			r.Log().Warn("%s: skipped, %s covers %s (%s)", row.Tag, ge.Domain, ge.Hostname, ge.Server)
			continue
		}
		if err != nil {
			return err
		}
		ids = append(ids, row.ServiceID)
	}
	err = s.d.DB.Write(ctx, func(tx *sqlx.Tx) error {
		if err := s.d.Lists.AppendTx(ctx, tx, im.ListID, access.All, ids, actor); err != nil {
			return err
		}
		return store.SetCol(ctx, tx, "routing_imports", "rows", store.JSON(im.Rows, "[]"), im.ID)
	})
	if errors.Is(err, lists.ErrNotFound) || errors.Is(err, store.ErrNotFound) {
		r.Log().Warn("the routing list was deleted: nothing added")
		return nil
	}
	if err != nil {
		s.d.Lists.Refused(ctx, err, actor)
	}
	return err
}

func (s *Service) stepShadowrocket(ctx context.Context, r *jobs.Run) error {
	im, err := s.load(ctx, r)
	if err != nil {
		return err
	}
	sr := &im.Shadowrocket
	finish := func(tx *sqlx.Tx) error {
		return db.Exec(ctx, tx, `UPDATE routing_imports SET shadowrocket = ?, state = 'done', finished_at = ? WHERE id = ? AND state = 'running'`, store.JSON(sr, "{}"), db.At(s.d.Now()), im.ID)
	}
	if !sr.Create || sr.Outcome != "" {
		return s.d.DB.Write(ctx, finish)
	}
	err = s.d.DB.Write(ctx, func(tx *sqlx.Tx) error {
		id, err := s.d.Shadowrocket.CreateTx(ctx, tx, access.All, shadowrocket.New{
			Owner: im.OwnerID, Name: sr.Name, ListID: sr.ListID, Policy: shadowrocket.DefaultPolicy, Base: im.base, Note: "imported from mtvpn",
		}, r.Info().Actor())
		if err != nil {
			return err
		}
		sr.Outcome, sr.ID = Created, id
		return finish(tx)
	})
	fe, ok := errors.AsType[store.FieldErrors](err)
	if !ok {
		return err
	}
	sr.Outcome, sr.ID = Failed, 0
	for _, k := range []string{"name", "list", "base", "policy", "note"} {
		if fe[k] != "" {
			sr.Error = fe[k]
			break
		}
	}
	r.Log().Warn("the Shadowrocket config wasn't created: %s", sr.Error)
	return s.d.DB.Write(ctx, finish)
}
