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

type configRow struct {
	ID          int64   `db:"id"`
	OwnerID     int64   `db:"owner_id"`
	Name        string  `db:"name"`
	ListID      int64   `db:"list_id"`
	List        string  `db:"list"`
	Policy      string  `db:"policy"`
	Enabled     bool    `db:"enabled"`
	CreatedAt   db.Time `db:"created_at"`
	LastFetchAt db.Time `db:"last_fetch_at"`
	LastFetchUA string  `db:"last_fetch_ua"`
	Version     int     `db:"version"`
}
type versionRow struct {
	Number    int     `db:"number"`
	Content   string  `db:"content"`
	Note      string  `db:"note"`
	CreatedAt db.Time `db:"created_at"`
}
type fetchRow struct {
	ID        int64   `db:"id"`
	At        db.Time `db:"at"`
	IP        string  `db:"ip"`
	UserAgent string  `db:"user_agent"`
}

type Config struct {
	ID, OwnerID, ListID    int64
	Name, List, Policy     string
	Enabled                bool
	Version, Rules         int
	CreatedAt, LastFetchAt time.Time
	LastFetchUA            string
}

func (c Config) File() string { return c.Name + ".conf" }

type Version struct {
	Number        int
	Content, Note string
	CreatedAt     time.Time
}
type New struct {
	Owner, ListID            int64
	Name, Policy, Base, Note string
}
type Fetch struct {
	ID            int64
	At            time.Time
	IP, UserAgent string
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

func NewService(d Deps) *Service {
	if d.Now == nil {
		d.Now = time.Now
	}
	if d.Log == nil {
		d.Log = slog.Default()
	}
	return &Service{d: d}
}

func Subject(id int64) events.Subject { return events.IntSubject("shadowrocket", id) }
func tokenAAD(id int64) string        { return "shadowrocket:" + strconv.FormatInt(id, 10) + ":token" }

func (s *Service) record(ctx context.Context, tx *sqlx.Tx, typ string, id int64, actor string, p map[string]any) error {
	return store.Record(ctx, tx, s.d.Events, s.d.Now, typ, Subject(id), actor, p)
}

func toConfig(r configRow) Config {
	return Config{
		ID: r.ID, OwnerID: r.OwnerID, Name: r.Name, ListID: r.ListID, List: r.List, Policy: r.Policy, Enabled: r.Enabled, Version: r.Version,
		CreatedAt: r.CreatedAt.Time, LastFetchAt: r.LastFetchAt.Time, LastFetchUA: r.LastFetchUA,
	}
}

func getConfig(ctx context.Context, q sqlx.QueryerContext, id int64, scope access.Scope) (configRow, error) {
	r, err := db.Get[configRow](ctx, q, configSelect+` WHERE c.id = ? AND ? IN (0, c.owner_id)`, id, scope)
	return store.NotFound(r, err, ErrNotFound)
}

func getVersionRow(ctx context.Context, q sqlx.QueryerContext, configID int64, number int) (versionRow, error) {
	if number == 0 {
		return db.Get[versionRow](ctx, q, `SELECT number, content, note, created_at FROM routing_shadowrocket_versions WHERE config_id = ? ORDER BY number DESC LIMIT 1`, configID)
	}
	return db.Get[versionRow](ctx, q, `SELECT number, content, note, created_at FROM routing_shadowrocket_versions WHERE config_id = ? AND number = ?`, configID, number)
}

func insertVersion(ctx context.Context, tx *sqlx.Tx, configID int64, number int, content, note string, at db.Time) error {
	return db.Exec(ctx, tx, `INSERT INTO routing_shadowrocket_versions (config_id, number, content, note, created_at) VALUES (?, ?, ?, ?, ?)`, configID, number, content, note, at)
}

func CleanName(name string) string {
	n := strings.ToLower(strings.TrimSpace(name))
	if nameShape.MatchString(n) {
		return n
	}
	return selector.Slug(n)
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
	switch err := Validate([]byte(base)); {
	case errors.Is(err, ErrNoRule):
		fe["base"] = "shadowrocket.err.no_rule"
	case errors.Is(err, ErrTooBig):
		fe["base"] = "shadowrocket.err.too_big"
	case errors.Is(err, ErrNotUTF8):
		fe["base"] = "shadowrocket.err.utf8"
	}
}

func checkNote(note string, fe store.FieldErrors) string {
	if note = strings.TrimSpace(note); utf8.RuneCountInString(note) > MaxNote {
		fe["note"] = "shadowrocket.err.note"
	}
	return note
}

func checkList(ctx context.Context, q sqlx.QueryerContext, listID int64, scope access.Scope, fe store.FieldErrors) (store.List, error) {
	l, err := store.GetList(ctx, q, listID, scope.Writable())
	if errors.Is(err, store.ErrNotFound) {
		fe["list"] = "shadowrocket.err.list"
		return l, nil
	}
	return l, err
}

func (s *Service) Create(ctx context.Context, w access.Who, n New, actor string) (int64, error) {
	n.Owner = w.Member
	var id int64
	return id, s.d.DB.Write(ctx, func(tx *sqlx.Tx) error {
		var err error
		id, err = s.CreateTx(ctx, tx, w.Scope(access.Routing), n, actor)
		return err
	})
}

func (s *Service) CreateTx(ctx context.Context, tx *sqlx.Tx, scope access.Scope, n New, actor string) (int64, error) {
	fe, name := store.FieldErrors{}, CleanName(n.Name)
	if err := CheckName(ctx, tx, name, 0, "name", fe); err != nil {
		return 0, err
	}
	policy, note := checkPolicy(n.Policy, fe), checkNote(n.Note, fe)
	checkBase(n.Base, fe)
	l, err := checkList(ctx, tx, n.ListID, scope, fe)
	if err != nil {
		return 0, err
	}
	if len(fe) > 0 {
		return 0, fe
	}
	token := vault.NewToken()
	lookup, now := s.d.Vault.Lookup(token), db.At(s.d.Now())
	id, err := db.Insert(ctx, tx, `INSERT INTO routing_shadowrocket (owner_id, name, list_id, policy, token, token_lookup, enabled, created_at) VALUES (?, ?, ?, ?, X'', ?, 1, ?)`,
		n.Owner, name, l.ID, policy, lookup, now)
	if err != nil {
		if db.Unique(err, "routing_shadowrocket.name") {
			return 0, store.FieldErrors{"name": "shadowrocket.err.name_taken"}
		}
		return 0, err
	}
	if err := db.Exec(ctx, tx, `UPDATE routing_shadowrocket SET token = ?, token_lookup = ? WHERE id = ?`, s.d.Vault.SealString(token, tokenAAD(id)), lookup, id); err != nil {
		return 0, err
	}
	if err := insertVersion(ctx, tx, id, 1, n.Base, note, now); err != nil {
		return 0, err
	}
	return id, s.record(ctx, tx, "routing.shadowrocket_created", id, actor, map[string]any{"name": name, "list": l.Name, "policy": policy})
}

func (s *Service) Get(ctx context.Context, id int64, scope access.Scope) (Config, error) {
	r, err := getConfig(ctx, s.d.DB.R, id, scope)
	if err != nil {
		return Config{}, err
	}
	c := toConfig(r)
	blocks, err := s.blocks(ctx, c.ListID)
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
		n, ok := counts[c.ListID]
		if !ok {
			blocks, err := s.blocks(ctx, c.ListID)
			if err != nil {
				return Config{}, err
			}
			n, counts[c.ListID] = Count(blocks), Count(blocks)
		}
		c.Rules = n
		return c, nil
	})
}

func (s *Service) blocks(ctx context.Context, listID int64) ([]Block, error) {
	v, err := s.d.Lists.View(ctx, listID, nil)
	return Rules(v), err
}

func (s *Service) URL(ctx context.Context, id int64, scope access.Scope) (string, error) {
	c, err := getConfig(ctx, s.d.DB.R, id, scope)
	if err != nil {
		return "", err
	}
	blob, err := db.Get[[]byte](ctx, s.d.DB.R, `SELECT token FROM routing_shadowrocket WHERE id = ?`, id)
	if blob, err = store.NotFound(blob, err, ErrNotFound); err != nil {
		return "", err
	}
	token, err := s.d.Vault.OpenString(blob, tokenAAD(id))
	return s.base() + "/r/" + token + "/" + c.Name + ".conf", err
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

func (s *Service) change(ctx context.Context, id int64, scope access.Scope, fn func(tx *sqlx.Tx, c configRow) error) error {
	return s.d.DB.Write(ctx, func(tx *sqlx.Tx) error {
		c, err := getConfig(ctx, tx, id, scope)
		if err != nil {
			return err
		}
		if !scope.Writes(c.OwnerID) {
			return access.Forbidden(access.Routing)
		}
		return fn(tx, c)
	})
}

func (s *Service) Edit(ctx context.Context, id int64, scope access.Scope, listID int64, policy, actor string) (bool, error) {
	changed := false
	return changed, s.change(ctx, id, scope, func(tx *sqlx.Tx, c configRow) error {
		fe := store.FieldErrors{}
		policy = checkPolicy(policy, fe)
		l, err := checkList(ctx, tx, listID, scope, fe)
		if err != nil {
			return err
		}
		if len(fe) > 0 {
			return fe
		}
		var changes []string
		payload := map[string]any{}
		if l.ID != c.ListID {
			changes = append(changes, "list")
			payload["from"], payload["to"] = c.List, l.Name
		}
		if policy != c.Policy {
			changes = append(changes, "policy")
			payload["policy_from"], payload["policy"] = c.Policy, policy
		}
		if len(changes) == 0 {
			return nil
		}
		changed = true
		if err := db.Exec(ctx, tx, `UPDATE routing_shadowrocket SET list_id = ?, policy = ? WHERE id = ?`, l.ID, policy, id); err != nil {
			return err
		}
		payload["changes"] = strings.Join(changes, ", ")
		return s.record(ctx, tx, "routing.shadowrocket_updated", id, actor, payload)
	})
}

func (s *Service) RegenerateToken(ctx context.Context, id int64, scope access.Scope, actor string) error {
	token := vault.NewToken()
	return s.change(ctx, id, scope, func(tx *sqlx.Tx, _ configRow) error {
		if err := db.Exec(ctx, tx, `UPDATE routing_shadowrocket SET token = ?, token_lookup = ? WHERE id = ?`, s.d.Vault.SealString(token, tokenAAD(id)), s.d.Vault.Lookup(token), id); err != nil {
			return err
		}
		return s.record(ctx, tx, "routing.shadowrocket_updated", id, actor, map[string]any{"changes": "token"})
	})
}

func (s *Service) SetEnabled(ctx context.Context, id int64, scope access.Scope, enabled bool, actor string) error {
	return s.change(ctx, id, scope, func(tx *sqlx.Tx, c configRow) error {
		if c.Enabled == enabled {
			return nil
		}
		if err := store.SetCol(ctx, tx, "routing_shadowrocket", "enabled", enabled, id); err != nil {
			return err
		}
		word := "disabled"
		if enabled {
			word = "enabled"
		}
		return s.record(ctx, tx, "routing.shadowrocket_updated", id, actor, map[string]any{"changes": word})
	})
}

func (s *Service) Delete(ctx context.Context, id int64, scope access.Scope, actor string) error {
	return s.change(ctx, id, scope, func(tx *sqlx.Tx, c configRow) error {
		if err := s.record(ctx, tx, "routing.shadowrocket_deleted", id, actor, map[string]any{"name": c.Name, "list": c.List}); err != nil {
			return err
		}
		return store.DeleteByID(ctx, tx, "routing_shadowrocket", id)
	})
}

func (s *Service) Output(ctx context.Context, id int64, scope access.Scope) ([]byte, error) {
	r, err := getConfig(ctx, s.d.DB.R, id, scope)
	if err != nil {
		return nil, err
	}
	return s.render(ctx, r)
}

func (s *Service) OutputOf(ctx context.Context, id int64, base string) ([]byte, error) {
	r, err := getConfig(ctx, s.d.DB.R, id, access.All)
	if err != nil {
		return nil, err
	}
	return s.renderBase(ctx, r, base)
}

func (s *Service) render(ctx context.Context, r configRow) ([]byte, error) {
	v, err := getVersionRow(ctx, s.d.DB.R, r.ID, 0)
	if err != nil {
		return nil, err
	}
	return s.renderBase(ctx, r, v.Content)
}

func (s *Service) renderBase(ctx context.Context, r configRow, base string) ([]byte, error) {
	blocks, err := s.blocks(ctx, r.ListID)
	if err != nil {
		return nil, err
	}
	return Render([]byte(base), r.List, blocks, r.Policy, s.d.Now())
}

func (s *Service) ImportBase(ctx context.Context, rawURL string) (string, error) {
	rawURL = strings.TrimSpace(rawURL)
	u, err := url.Parse(rawURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", ErrBadURL
	}
	ctx, cancel := context.WithTimeout(ctx, Interactive)
	defer cancel()
	status, body, err := s.d.Fetch.Get(ctx, rawURL, MaxBase)
	if errors.Is(err, sources.ErrTooBig) {
		return "", ErrTooBig
	}
	if err != nil {
		return "", err
	}
	if status != 200 {
		return "", &HTTPError{Status: status}
	}
	if !utf8.Valid(body) {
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

func (s *Service) newVersion(ctx context.Context, id int64, scope access.Scope, basedOn int, content, note, actor string, in func(tx *sqlx.Tx, changed bool) error) (int, bool, error) {
	var version int
	changed := false
	err := s.change(ctx, id, scope, func(tx *sqlx.Tx, _ configRow) error {
		cur, err := getVersionRow(ctx, tx, id, 0)
		if err != nil {
			return err
		}
		if basedOn > 0 && cur.Number != basedOn {
			return ErrBaseChanged
		}
		version = cur.Number
		if cur.Content != content {
			version, changed = cur.Number+1, true
			if err := insertVersion(ctx, tx, id, version, content, note, db.At(s.d.Now())); err != nil {
				return err
			}
			if err := s.record(ctx, tx, "routing.shadowrocket_updated", id, actor, map[string]any{"changes": "base", "version": version}); err != nil {
				return err
			}
		}
		if in != nil {
			return in(tx, changed)
		}
		return nil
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
	return store.Map(rows, func(r versionRow) Version {
		return Version{Number: r.Number, Note: r.Note, CreatedAt: r.CreatedAt.Time}
	}), err
}

func (s *Service) Version(ctx context.Context, id int64, number int) (Version, error) {
	r, err := getVersionRow(ctx, s.d.DB.R, id, number)
	r, err = store.NotFound(r, err, ErrNoVersion)
	return Version{Number: r.Number, Content: r.Content, Note: r.Note, CreatedAt: r.CreatedAt.Time}, err
}

func (s *Service) Fetches(ctx context.Context, id, before int64, limit int) ([]Fetch, error) {
	if before <= 0 {
		before = 1 << 62
	}
	rows, err := db.Select[fetchRow](ctx, s.d.DB.R, `SELECT id, at, ip, user_agent FROM routing_shadowrocket_fetches WHERE config_id = ? AND id < ? ORDER BY id DESC LIMIT ?`, id, before, limit)
	return store.Map(rows, func(r fetchRow) Fetch { return Fetch{ID: r.ID, At: r.At.Time, IP: r.IP, UserAgent: r.UserAgent} }), err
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
	body, err := s.render(ctx, r)
	if err != nil {
		return err
	}
	if c.Request().Method == http.MethodHead {
		c.Response().Header().Set("Content-Type", "text/plain; charset=utf-8")
		return c.NoContent(http.StatusOK)
	}
	ua := []rune(c.Request().UserAgent())
	if len(ua) > MaxUA {
		ua = ua[:MaxUA]
	}
	at, uas := db.At(s.d.Now()), string(ua)
	if err := s.d.DB.Write(ctx, func(tx *sqlx.Tx) error {
		if err := db.Exec(ctx, tx, `INSERT INTO routing_shadowrocket_fetches (config_id, at, ip, user_agent) VALUES (?, ?, ?, ?)`, r.ID, at, c.RealIP(), uas); err != nil {
			return err
		}
		return db.Exec(ctx, tx, `UPDATE routing_shadowrocket SET last_fetch_at = ?, last_fetch_ua = ? WHERE id = ?`, at, uas, r.ID)
	}); err != nil {
		s.d.Log.Error("routing: record a Shadowrocket fetch", "config", r.ID, "error", err)
	}
	return c.Blob(http.StatusOK, "text/plain; charset=utf-8", body)
}

// ---- Pure Shadowrocket rendering --------------------------------------------

func Validate(base []byte) error {
	if len(base) > MaxBase {
		return ErrTooBig
	}
	if !utf8.Valid(base) {
		return ErrNotUTF8
	}
	if ruleStart(slices.Collect(strings.Lines(string(base)))) < 0 {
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
	at = end
	if final >= 0 {
		at = final
	}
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
	p := Places{Rule: start + 1, Final: final + 1}
	if at < len(lines) {
		p.Before = at + 1
	}
	return p
}

func Render(base []byte, list string, blocks []Block, policy string, at time.Time) ([]byte, error) {
	lines := slices.Collect(strings.Lines(string(base)))
	start, end, final, at0 := places(lines)
	if start < 0 {
		return nil, ErrNoRule
	}
	nl := "\n"
	if strings.HasSuffix(lines[0], "\r\n") {
		nl = "\r\n"
	}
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
			kind := "DOMAIN-SUFFIX,"
			if r.Exact {
				kind = "DOMAIN,"
			}
			b.WriteString(kind + r.Name + "," + policy + nl)
		}
	}
	if final < 0 {
		b.WriteString("FINAL,DIRECT" + nl)
		if at0 == end && end < len(lines) {
			b.WriteString(nl)
		}
	}
	for _, l := range lines[at0:] {
		b.WriteString(l)
	}
	return []byte(b.String()), nil
}

func Rules(v lists.View) []Block {
	suffixes := map[string]bool{}
	for _, o := range v.Result.Services {
		for _, n := range o.Suffix {
			suffixes[n] = true
		}
	}
	under := func(n string) bool {
		return slices.ContainsFunc(domain.Parents(n), func(p string) bool { return suffixes[p] })
	}
	var out []Block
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

func Count(blocks []Block) int {
	n := 0
	for _, b := range blocks {
		n += len(b.Rules)
	}
	return n
}
