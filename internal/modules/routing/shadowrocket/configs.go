// Package shadowrocket hosts per-device Shadowrocket configs by splicing a routing
// list's rules into a versioned base config on every fetch of GET /r/{token}/{name}.conf.
package shadowrocket

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jmoiron/sqlx"
	"github.com/labstack/echo/v5"
	"github.com/tikhonp/proxier/internal/modules/routing/domain"
	"github.com/tikhonp/proxier/internal/modules/routing/lists"
	"github.com/tikhonp/proxier/internal/modules/routing/selector"
	"github.com/tikhonp/proxier/internal/modules/routing/sources"
	"github.com/tikhonp/proxier/internal/modules/routing/store"
	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/vault"
)

const (
	MaxBase        = 256 << 10
	MaxPolicy      = 64
	MaxNote        = 200
	MaxUA          = 256
	DefaultPolicy  = "PROXY"
	NameShape      = `^[a-z0-9][a-z0-9._-]{0,62}$`
	Interactive    = 45 * time.Second
	fetchRetention = 90 * 24 * time.Hour

	configSelect = `SELECT c.id, c.owner_id, c.name, c.list_id, l.name AS list, c.policy, c.enabled, c.created_at, c.last_fetch_at, c.last_fetch_ua, coalesce((SELECT max(v.number) FROM routing_shadowrocket_versions v WHERE v.config_id = c.id), 0) AS version FROM routing_shadowrocket c JOIN routing_lists l ON l.id = c.list_id`
)

var (
	ErrNoRule      = errors.New("shadowrocket: no [Rule] section to add the services to")
	ErrTooBig      = errors.New("shadowrocket: the base config is over 256 KiB")
	ErrNotUTF8     = errors.New("shadowrocket: the base config is not UTF-8 text")
	ErrNotFound    = errors.New("shadowrocket: no such config")
	ErrNoVersion   = errors.New("shadowrocket: no such version")
	ErrBaseChanged = errors.New("shadowrocket: the base config changed")
	ErrBadURL      = errors.New("shadowrocket: only http:// and https:// addresses")
	header         = regexp.MustCompile(`^\[[^\]]+\]$`)
	nameShape      = regexp.MustCompile(NameShape)
	tokenShape     = regexp.MustCompile(`^[A-Za-z0-9_-]{20,64}$`)
)

type HTTPError struct{ Status int }

func (e *HTTPError) Error() string { return "shadowrocket: HTTP " + strconv.Itoa(e.Status) }

type Block struct {
	Tag   string
	Rules []Rule
}
type Rule struct {
	Name  string
	Exact bool
}
type Places struct{ Rule, Final, Before int }
type Config struct {
	ID                     int64
	OwnerID                int64 `db:"owner_id"`
	ListID                 int64 `db:"list_id"`
	Name, List, Policy     string
	LastFetchUA            string `db:"last_fetch_ua"`
	Enabled                bool
	Version, Rules         int
	CreatedAt, LastFetchAt time.Time `db:"-"`
}

func (c Config) File() string { return c.Name + ".conf" }

type configRow struct {
	Config
	CreatedAt   db.Time `db:"created_at"`
	LastFetchAt db.Time `db:"last_fetch_at"`
}
type Version struct {
	Number        int
	Content, Note string
	CreatedAt     time.Time `db:"-"`
}
type versionRow struct {
	Version
	CreatedAt db.Time `db:"created_at"`
}
type Fetch struct {
	ID        int64
	At        time.Time `db:"-"`
	IP        string
	UserAgent string `db:"user_agent"`
}
type fetchRow struct {
	Fetch
	At db.Time
}
type New struct {
	Owner, ListID            int64
	Name, Policy, Base, Note string
}
type Deps struct {
	DB      *db.DB
	Vault   *vault.Vault
	Events  *events.Catalog
	Lists   *lists.Service
	Fetch   *sources.Fetcher
	BaseURL *url.URL
	Now     func() time.Time
	Log     *slog.Logger
}
type Service struct{ d Deps }

func NewService(d Deps) *Service      { store.InitDeps(&d.Now, &d.Log, nil); return &Service{d: d} }
func Subject(id int64) events.Subject { return events.IntSubject("shadowrocket", id) }
func tokenAAD(id int64) string        { return "shadowrocket:" + strconv.FormatInt(id, 10) + ":token" }
func toConfig(r configRow) Config {
	out := r.Config
	out.CreatedAt, out.LastFetchAt = r.CreatedAt.Time, r.LastFetchAt.Time
	return out
}
func (s *Service) rec(w *store.Tx, typ string, id int64, actor string, p map[string]any) {
	w.Record(s.d.Events, s.d.Now, typ, Subject(id), actor, p)
}
func getConfig(ctx context.Context, q sqlx.QueryerContext, id int64, scope access.Scope) (configRow, error) {
	return store.Get[configRow](ctx, q, ErrNotFound, configSelect+` WHERE c.id = ? AND ? IN (0, c.owner_id)`, id, scope)
}
func getVersionRow(ctx context.Context, q sqlx.QueryerContext, configID int64, number int) (versionRow, error) {
	const cols = `SELECT number, content, note, created_at FROM routing_shadowrocket_versions WHERE config_id = ? `
	if number == 0 {
		return db.Get[versionRow](ctx, q, cols+`ORDER BY number DESC LIMIT 1`, configID)
	}
	return db.Get[versionRow](ctx, q, cols+`AND number = ?`, configID, number)
}
func insertVersion(w *store.Tx, configID int64, number int, content, note string, at db.Time) {
	w.Exec(`INSERT INTO routing_shadowrocket_versions (config_id, number, content, note, created_at) VALUES (?, ?, ?, ?, ?)`, configID, number, content, note, at)
}
func CleanName(name string) string {
	n := strings.ToLower(strings.TrimSpace(name))
	return store.Pick(nameShape.MatchString(n), n, selector.Slug(n))
}
func CheckName(ctx context.Context, q sqlx.QueryerContext, name string, except int64, field string, fe store.FieldErrors) error {
	if !nameShape.MatchString(name) {
		fe[field] = "shadowrocket.err.name"
		return nil
	}
	taken, err := store.Taken(ctx, q, "routing_shadowrocket", "name", name, except)
	if taken {
		fe[field] = "shadowrocket.err.name_taken"
	}
	return err
}
func checkPolicy(policy string, fe store.FieldErrors) string {
	policy = strings.TrimSpace(policy)
	if n := utf8.RuneCountInString(policy); n < 1 || n > MaxPolicy || strings.ContainsAny(policy, ",\r\n") {
		fe["policy"] = "shadowrocket.err.policy"
	}
	return policy
}
func checkBase(base string, fe store.FieldErrors) {
	if k := store.ErrKey(Validate([]byte(base)), "", store.ErrMap{Err: ErrNoRule, Key: "shadowrocket.err.no_rule"}, store.ErrMap{Err: ErrTooBig, Key: "shadowrocket.err.too_big"}, store.ErrMap{Err: ErrNotUTF8, Key: "shadowrocket.err.utf8"}); k != "" {
		fe["base"] = k
	}
}
func checkNote(note string, fe store.FieldErrors) string {
	if note = strings.TrimSpace(note); utf8.RuneCountInString(note) > MaxNote {
		fe["note"] = "shadowrocket.err.note"
	}
	return note
}

func (s *Service) Create(ctx context.Context, w access.Who, n New, actor string) (id int64, err error) {
	n.Owner = w.Member
	err = s.d.DB.Write(ctx, func(tx *sqlx.Tx) error {
		var err error
		id, err = s.CreateTx(ctx, tx, w.Scope(access.Routing), n, actor)
		return err
	})
	return id, err
}

func (s *Service) CreateTx(ctx context.Context, tx *sqlx.Tx, scope access.Scope, n New, actor string) (int64, error) {
	fe, name := store.FieldErrors{}, CleanName(n.Name)
	err := CheckName(ctx, tx, name, 0, "name", fe)
	policy, note := checkPolicy(n.Policy, fe), checkNote(n.Note, fe)
	checkBase(n.Base, fe)
	l := store.Load(&err, func() (store.List, error) {
		return store.CheckList(ctx, tx, n.ListID, scope, fe, "list", "shadowrocket.err.list")
	})
	if err = store.FieldErr(fe, err); err != nil {
		return 0, err
	}
	token := vault.NewToken()
	lookup, now, w := s.d.Vault.Lookup(token), db.At(s.d.Now()), &store.Tx{Ctx: ctx, Tx: tx}
	id := w.Insert(`INSERT INTO routing_shadowrocket (owner_id, name, list_id, policy, token, token_lookup, enabled, created_at) VALUES (?, ?, ?, ?, X'', ?, 1, ?)`,
		n.Owner, name, l.ID, policy, lookup, now)
	if db.Unique(w.Err, "routing_shadowrocket.name") {
		return 0, store.FieldErrors{"name": "shadowrocket.err.name_taken"}
	}
	w.Exec(`UPDATE routing_shadowrocket SET token = ?, token_lookup = ? WHERE id = ?`, s.d.Vault.SealString(token, tokenAAD(id)), lookup, id)
	insertVersion(w, id, 1, n.Base, note, now)
	s.rec(w, "routing.shadowrocket_created", id, actor, map[string]any{"name": name, "list": l.Name, "policy": policy})
	return id, w.Err
}

func (s *Service) blocks(ctx context.Context, listID int64) ([]Block, error) {
	v, err := s.d.Lists.View(ctx, listID, nil)
	return Rules(v), err
}

func (s *Service) Get(ctx context.Context, id int64, scope access.Scope) (Config, error) {
	r, err := getConfig(ctx, s.d.DB.R, id, scope)
	blocks := store.Load(&err, func() ([]Block, error) { return s.blocks(ctx, r.ListID) })
	c := toConfig(r)
	c.Rules = Count(blocks)
	return c, err
}

func (s *Service) List(ctx context.Context, scope access.Scope) ([]Config, error) {
	rows, err := db.Select[configRow](ctx, s.d.DB.R, configSelect+` WHERE ? IN (0, c.owner_id) ORDER BY c.name`, scope)
	if err != nil {
		return nil, err
	}
	counts := map[int64]int{}
	return store.MapErr(rows, func(r configRow) (Config, error) {
		c := toConfig(r)
		if _, ok := counts[c.ListID]; !ok {
			blocks, err := s.blocks(ctx, c.ListID)
			if err != nil {
				return Config{}, err
			}
			counts[c.ListID] = Count(blocks)
		}
		c.Rules = counts[c.ListID]
		return c, nil
	})
}

func (s *Service) URL(ctx context.Context, id int64, scope access.Scope) (string, error) {
	c, err := getConfig(ctx, s.d.DB.R, id, scope)
	blob := store.Load(&err, func() ([]byte, error) {
		return store.Get[[]byte](ctx, s.d.DB.R, ErrNotFound, `SELECT token FROM routing_shadowrocket WHERE id = ?`, id)
	})
	tok := store.Load(&err, func() (string, error) { return s.d.Vault.OpenString(blob, tokenAAD(id)) })
	return s.base() + "/r/" + tok + "/" + c.Name + ".conf", err
}

func (s *Service) MaskedURL(name string) string {
	return s.base() + "/r/" + strings.Repeat("•", 16) + "/" + name + ".conf"
}
func (s *Service) base() string {
	if s.d.BaseURL == nil {
		return ""
	}
	return strings.TrimSuffix(s.d.BaseURL.String(), "/")
}

func (s *Service) change(ctx context.Context, id int64, scope access.Scope, fn func(w *store.Tx, c configRow)) error {
	return store.WriteOwned(ctx, s.d.DB, scope, func(q sqlx.QueryerContext) (configRow, int64, error) {
		c, err := getConfig(ctx, q, id, scope)
		return c, c.OwnerID, err
	}, fn)
}

func (s *Service) Edit(ctx context.Context, id int64, scope access.Scope, listID int64, policy, actor string) (changed bool, err error) {
	err = s.change(ctx, id, scope, func(w *store.Tx, c configRow) {
		fe := store.FieldErrors{}
		policy = checkPolicy(policy, fe)
		l, err := store.CheckList(ctx, w.Tx, listID, scope, fe, "list", "shadowrocket.err.list")
		if w.Fail(store.FieldErr(fe, err)) {
			return
		}
		changes, payload := []string(nil), map[string]any{}
		if l.ID != c.ListID {
			changes, payload["from"], payload["to"] = append(changes, "list"), c.List, l.Name
		}
		if policy != c.Policy {
			changes, payload["policy_from"], payload["policy"] = append(changes, "policy"), c.Policy, policy
		}
		if len(changes) == 0 {
			return
		}
		changed = true
		w.Exec(`UPDATE routing_shadowrocket SET list_id = ?, policy = ? WHERE id = ?`, l.ID, policy, id)
		payload["changes"] = strings.Join(changes, ", ")
		s.rec(w, "routing.shadowrocket_updated", id, actor, payload)
	})
	return changed, err
}

func (s *Service) RegenerateToken(ctx context.Context, id int64, scope access.Scope, actor string) error {
	token := vault.NewToken()
	return s.change(ctx, id, scope, func(w *store.Tx, _ configRow) {
		w.Exec(`UPDATE routing_shadowrocket SET token = ?, token_lookup = ? WHERE id = ?`, s.d.Vault.SealString(token, tokenAAD(id)), s.d.Vault.Lookup(token), id)
		s.rec(w, "routing.shadowrocket_updated", id, actor, map[string]any{"changes": "token"})
	})
}

func (s *Service) SetEnabled(ctx context.Context, id int64, scope access.Scope, enabled bool, actor string) error {
	return s.change(ctx, id, scope, func(w *store.Tx, c configRow) {
		if c.Enabled != enabled {
			w.SetCol("routing_shadowrocket", "enabled", enabled, id)
			s.rec(w, "routing.shadowrocket_updated", id, actor, map[string]any{"changes": store.Pick(enabled, "enabled", "disabled")})
		}
	})
}

func (s *Service) Delete(ctx context.Context, id int64, scope access.Scope, actor string) error {
	return s.change(ctx, id, scope, func(w *store.Tx, c configRow) {
		s.rec(w, "routing.shadowrocket_deleted", id, actor, map[string]any{"name": c.Name, "list": c.List})
		w.DeleteByID("routing_shadowrocket", id)
	})
}

func (s *Service) Output(ctx context.Context, id int64, scope access.Scope) ([]byte, error) {
	return s.renderConfig(ctx, id, scope, nil)
}
func (s *Service) OutputOf(ctx context.Context, id int64, base string) ([]byte, error) {
	return s.renderConfig(ctx, id, access.All, &base)
}
func (s *Service) renderConfig(ctx context.Context, id int64, scope access.Scope, base *string) ([]byte, error) {
	r, err := getConfig(ctx, s.d.DB.R, id, scope)
	if err != nil {
		return nil, err
	}
	return s.renderRow(ctx, r, base)
}
func (s *Service) renderRow(ctx context.Context, r configRow, base *string) ([]byte, error) {
	var err error
	var text string
	if base != nil {
		text = *base
	} else {
		text = store.Load(&err, func() (versionRow, error) { return getVersionRow(ctx, s.d.DB.R, r.ID, 0) }).Content
	}
	blocks := store.Load(&err, func() ([]Block, error) { return s.blocks(ctx, r.ListID) })
	if err != nil {
		return nil, err
	}
	return Render([]byte(text), r.List, blocks, r.Policy, s.d.Now())
}

func (s *Service) ImportBase(ctx context.Context, rawURL string) (string, error) {
	if rawURL = strings.TrimSpace(rawURL); !store.IsHTTPURL(rawURL) {
		return "", ErrBadURL
	}
	ctx, cancel := context.WithTimeout(ctx, Interactive)
	defer cancel()
	status, body, err := s.d.Fetch.Get(ctx, rawURL, MaxBase)
	switch {
	case errors.Is(err, sources.ErrTooBig):
		return "", ErrTooBig
	case err != nil:
		return "", err
	case status != 200:
		return "", &HTTPError{Status: status}
	case !utf8.Valid(body):
		return "", ErrNotUTF8
	}
	return string(body), nil
}

func (s *Service) SaveBase(ctx context.Context, id int64, scope access.Scope, basedOn int, content, note, actor string) (int, bool, error) {
	return s.SaveBaseIn(ctx, id, scope, basedOn, content, note, actor, nil)
}

func (s *Service) SaveBaseIn(ctx context.Context, id int64, scope access.Scope, basedOn int, content, note, actor string, in func(tx *sqlx.Tx, changed bool) error) (int, bool, error) {
	fe := store.FieldErrors{}
	checkBase(content, fe)
	note = checkNote(note, fe)
	if len(fe) > 0 {
		return 0, false, fe
	}
	return s.newVersion(ctx, id, scope, basedOn, content, note, actor, in)
}

func (s *Service) newVersion(ctx context.Context, id int64, scope access.Scope, basedOn int, content, note, actor string, in func(tx *sqlx.Tx, changed bool) error) (version int, changed bool, err error) {
	err = s.change(ctx, id, scope, func(w *store.Tx, _ configRow) {
		cur, err := getVersionRow(ctx, w.Tx, id, 0)
		if w.Fail(err) || (basedOn > 0 && cur.Number != basedOn && w.Fail(ErrBaseChanged)) {
			return
		}
		version = cur.Number
		if cur.Content != content {
			version, changed = cur.Number+1, true
			insertVersion(w, id, version, content, note, db.At(s.d.Now()))
			s.rec(w, "routing.shadowrocket_updated", id, actor, map[string]any{"changes": "base", "version": version})
		}
		if in != nil {
			w.Do(func() error { return in(w.Tx, changed) })
		}
	})
	if err != nil {
		return 0, false, err
	}
	return version, changed, nil
}

func (s *Service) Restore(ctx context.Context, id int64, scope access.Scope, number int, actor string) (int, error) {
	v, err := s.Version(ctx, id, number)
	if err != nil {
		return 0, err
	}
	n, _, err := s.newVersion(ctx, id, scope, 0, v.Content, "restored from v"+strconv.Itoa(number), actor, nil)
	return n, err
}

func (s *Service) Versions(ctx context.Context, id int64) ([]Version, error) {
	rows, err := db.Select[versionRow](ctx, s.d.DB.R, `SELECT number, '' AS content, note, created_at FROM routing_shadowrocket_versions WHERE config_id = ? ORDER BY number DESC`, id)
	return store.Map(rows, func(r versionRow) Version { out := r.Version; out.CreatedAt = r.CreatedAt.Time; return out }), err
}

func (s *Service) Version(ctx context.Context, id int64, number int) (Version, error) {
	r, err := getVersionRow(ctx, s.d.DB.R, id, number)
	r, err = store.NotFound(r, err, ErrNoVersion)
	out := r.Version
	out.CreatedAt = r.CreatedAt.Time
	return out, err
}

func (s *Service) Fetches(ctx context.Context, id, before int64, limit int) ([]Fetch, error) {
	rows, err := db.Select[fetchRow](ctx, s.d.DB.R, `SELECT id, at, ip, user_agent FROM routing_shadowrocket_fetches WHERE config_id = ? AND id < ? ORDER BY id DESC LIMIT ?`, id, store.Pick(before <= 0, int64(1<<62), before), limit)
	return store.Map(rows, func(r fetchRow) Fetch { out := r.Fetch; out.At = r.At.Time; return out }), err
}

func (s *Service) Prune(ctx context.Context) (int64, error) {
	return db.PruneBatches(ctx, s.d.DB, store.PruneBatch, `DELETE FROM routing_shadowrocket_fetches WHERE id IN (SELECT id FROM routing_shadowrocket_fetches WHERE at < ? LIMIT ?)`, db.At(s.d.Now().Add(-fetchRetention)))
}

// ---- Public fetch endpoint --------------------------------------------------

func (s *Service) Register(g *echo.Group) {
	g.GET("/r/:token/:file", s.serve)
	g.HEAD("/r/:token/:file", s.serve)
}

func (s *Service) serve(c *echo.Context) error {
	ctx, token := c.Request().Context(), c.Param("token")
	if !tokenShape.MatchString(token) {
		return echo.ErrNotFound
	}
	r, err := db.Get[configRow](ctx, s.d.DB.R, configSelect+` WHERE c.token_lookup = ?`, s.d.Vault.Lookup(token))
	if errors.Is(err, store.ErrNotFound) || (err == nil && (!r.Enabled || c.Param("file") != r.Name+".conf")) {
		return echo.ErrNotFound
	}
	if err != nil {
		return err
	}
	body, err := s.renderRow(ctx, r, nil)
	if err != nil {
		return err
	}
	if c.Request().Method == http.MethodHead {
		c.Response().Header().Set("Content-Type", "text/plain; charset=utf-8")
		return c.NoContent(http.StatusOK)
	}
	ua := []rune(c.Request().UserAgent())
	at, uas := db.At(s.d.Now()), string(ua[:min(len(ua), MaxUA)])
	if err := store.Write(ctx, s.d.DB, func(w *store.Tx) {
		w.Exec(`INSERT INTO routing_shadowrocket_fetches (config_id, at, ip, user_agent) VALUES (?, ?, ?, ?)`, r.ID, at, c.RealIP(), uas)
		w.Exec(`UPDATE routing_shadowrocket SET last_fetch_at = ?, last_fetch_ua = ? WHERE id = ?`, at, uas, r.ID)
	}); err != nil {
		s.d.Log.Error("routing: record a Shadowrocket fetch", "config", r.ID, "error", err)
	}
	return c.Blob(http.StatusOK, "text/plain; charset=utf-8", body)
}

// ---- Pure Shadowrocket rendering --------------------------------------------

func Validate(base []byte) error {
	switch {
	case len(base) > MaxBase:
		return ErrTooBig
	case !utf8.Valid(base):
		return ErrNotUTF8
	case ruleStart(slices.Collect(strings.Lines(string(base)))) < 0:
		return ErrNoRule
	}
	return nil
}

func ruleStart(lines []string) int {
	return slices.IndexFunc(lines, func(l string) bool { return strings.EqualFold(strings.TrimSpace(l), "[rule]") })
}

func places(lines []string) (start, end, final, at int) {
	if start = ruleStart(lines); start < 0 {
		return -1, 0, -1, 0
	}
	end, final = len(lines), -1
	for i := start + 1; i < len(lines); i++ {
		if header.MatchString(strings.TrimSpace(lines[i])) {
			end = i
			break
		}
	}
	for i := start + 1; i < end; i++ {
		if strings.HasPrefix(strings.ToUpper(strings.TrimSpace(lines[i])), "FINAL,") {
			final = i
			break
		}
	}
	at = store.Pick(final >= 0, final, end)
	for at > start+1 && strings.TrimSpace(lines[at-1]) == "" {
		at--
	}
	return start, end, final, at
}

func Where(base []byte) Places {
	lines := slices.Collect(strings.Lines(string(base)))
	start, _, final, at := places(lines)
	if start < 0 {
		return Places{}
	}
	return Places{Rule: start + 1, Final: final + 1, Before: store.Pick(at < len(lines), at+1, 0)}
}

func Render(base []byte, list string, blocks []Block, policy string, at time.Time) ([]byte, error) {
	lines := slices.Collect(strings.Lines(string(base)))
	start, end, final, at0 := places(lines)
	if start < 0 {
		return nil, ErrNoRule
	}
	nl := store.Pick(strings.HasSuffix(lines[0], "\r\n"), "\r\n", "\n")
	var b strings.Builder
	b.Grow(len(base) + 64*len(blocks))
	for _, l := range lines[:at0] {
		b.WriteString(l)
	}
	if at0 == len(lines) && at0 > 0 && !strings.HasSuffix(lines[at0-1], "\n") {
		b.WriteString(nl)
	}
	b.WriteString(nl + `# Services from routing list "` + list + `", by Proxier (` + at.UTC().Format("2006-01-02 15:04") + " UTC)" + nl)
	for _, bl := range blocks {
		b.WriteString(nl + "# " + bl.Tag + nl)
		for _, r := range bl.Rules {
			b.WriteString(store.Pick(r.Exact, "DOMAIN,", "DOMAIN-SUFFIX,") + r.Name + "," + policy + nl)
		}
	}
	if final < 0 {
		b.WriteString("FINAL,DIRECT" + nl + store.Pick(at0 == end && end < len(lines), nl, ""))
	}
	for _, l := range lines[at0:] {
		b.WriteString(l)
	}
	return []byte(b.String()), nil
}

func Rules(v lists.View) (out []Block) {
	suffixes := map[string]bool{}
	for _, o := range v.Result.Services {
		for _, n := range o.Suffix {
			suffixes[n] = true
		}
	}
	under := func(n string) bool {
		return slices.ContainsFunc(domain.Parents(n), func(p string) bool { return suffixes[p] })
	}
	for _, o := range v.Result.Services {
		b := Block{Tag: o.Tag}
		for _, n := range o.Suffix {
			if !under(n) {
				b.Rules = append(b.Rules, Rule{Name: n})
			}
		}
		for _, n := range o.Exact {
			if !suffixes[n] && !under(n) {
				b.Rules = append(b.Rules, Rule{Name: n, Exact: true})
			}
		}
		if len(b.Rules) > 0 {
			out = append(out, b)
		}
	}
	return out
}

func Count(blocks []Block) (n int) {
	for _, b := range blocks {
		n += len(b.Rules)
	}
	return n
}
