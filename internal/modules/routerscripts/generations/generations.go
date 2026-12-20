// Package generations fills a router script's version in for one router
// (docs/processes/router-scripts/script-generation.md): form, check, atomic
// generation through LinkIssuer and RouterRegistrar, and one-time fetch URLs.
package generations

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/aymanbagabas/go-udiff"
	"github.com/jmoiron/sqlx"
	"github.com/labstack/echo/v5"
	"github.com/tikhonp/proxier/internal/modules/routerscripts/params"
	"github.com/tikhonp/proxier/internal/modules/routerscripts/scripts"
	"github.com/tikhonp/proxier/internal/modules/routing"
	"github.com/tikhonp/proxier/internal/modules/subscriptions"
	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/i18n"
	"github.com/tikhonp/proxier/internal/platform/jobs"
	"github.com/tikhonp/proxier/internal/platform/sshx"
	"github.com/tikhonp/proxier/internal/platform/tailnet"
	"github.com/tikhonp/proxier/internal/platform/vault"
	"github.com/tikhonp/proxier/internal/platform/web"
)

const (
	FetchURLLifetime, ScanEvery, maxUserAgent = time.Hour, 5 * time.Minute, 256
	JobFetchURLs                              = "routerscripts.fetch_urls"
	FetchWaiting, FetchUsed                   = "waiting", "used"
	FetchExpired, FetchReplaced               = "expired", "replaced"
	LinkCreate, LinkExisting, LinkType        = "create", "existing", "type"
	RouterNew, RouterExisting, RouterNone     = "new", "existing", "none"
	JumpOther, LanNet, pendingLink, MaxName   = "other", "lanNet", "\x00link", 60
	genSelect                                 = `SELECT id, owner_id, script_id, version, router_name, file_name, vals, secrets, changed, coalesce(link_id, 0) AS link_id, link_name, link_created, coalesce(router_id, 0) AS router_id, router_registered, key_fingerprint, created_at, created_by FROM rscripts_generations`
	genMetaSelect                             = `SELECT g.id, g.script_id, s.name AS script_name, g.router_name, coalesce(g.router_id, 0) AS router_id, g.version, g.created_at FROM rscripts_generations g JOIN rscripts_scripts s ON s.id = g.script_id`
	fetchCols                                 = `id, generation_id, state, created_at, created_by, expires_at, ended_at, ip, user_agent`
	fetchSelect                               = `SELECT ` + fetchCols + ` FROM rscripts_fetch_urls`
)

var (
	ErrNotFound     = errors.New("generations: no such generation")
	ErrCantGenerate = errors.New("generations: the script is archived or has no version")
	errGone         = errors.New("generations: fetch URL already used")
	fileUnsafe      = regexp.MustCompile(`[^A-Za-z0-9._-]+`)
	dashes          = regexp.MustCompile(`-{2,}`)
	tokenShape      = regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`)
	threeOctets     = regexp.MustCompile(`^\d{1,3}\.\d{1,3}\.\d{1,3}$`)
	linkFields      = map[string]string{"name": "link.name", "subscription": "link.subscription"}
	routerFields    = map[string]string{
		"name": "router_name", "list": "router.list", "host": "router.host", "port": "router.port", "user": "router.user",
		"jump_host": "router.jump_host", "jump_port": "router.jump_port", "jump_user": "router.jump_user",
	}
)

type (
	genRow struct {
		ID               int64                      `db:"id"`
		OwnerID          int64                      `db:"owner_id"`
		ScriptID         int64                      `db:"script_id"`
		Version          int                        `db:"version"`
		RouterName       string                     `db:"router_name"`
		FileName         string                     `db:"file_name"`
		Vals             db.JSON[map[string]string] `db:"vals"`
		Secrets          []byte                     `db:"secrets"`
		Changed          db.CSV                     `db:"changed"`
		LinkID           int64                      `db:"link_id"`
		LinkName         string                     `db:"link_name"`
		LinkCreated      bool                       `db:"link_created"`
		RouterID         int64                      `db:"router_id"`
		RouterRegistered bool                       `db:"router_registered"`
		KeyFingerprint   string                     `db:"key_fingerprint"`
		CreatedAt        db.Time                    `db:"created_at"`
		CreatedBy        string                     `db:"created_by"`
	}
	genMeta struct {
		ID         int64   `db:"id"`
		ScriptID   int64   `db:"script_id"`
		ScriptName string  `db:"script_name"`
		RouterName string  `db:"router_name"`
		RouterID   int64   `db:"router_id"`
		Version    int     `db:"version"`
		CreatedAt  db.Time `db:"created_at"`
	}
	FetchURL struct {
		ID           int64   `db:"id"`
		GenerationID int64   `db:"generation_id"`
		State        string  `db:"state"` // waiting, used, expired, replaced
		CreatedAt    db.Time `db:"created_at"`
		CreatedBy    string  `db:"created_by"`
		ExpiresAt    db.Time `db:"expires_at"`
		EndedAt      db.Time `db:"ended_at"`
		IP           string  `db:"ip"`
		UserAgent    string  `db:"user_agent"`
	}
	Value struct {
		Name, Value, Source string
		Secret, Changed     bool
	}
	Generation struct {
		ID, OwnerID, ScriptID, LinkID, RouterID                                                        int64
		Script, Slug, RouterName, FileName, LinkName, CreatedBy                                        string
		Version, Current                                                                               int
		Values                                                                                         []Value
		Changed                                                                                        []string
		LinkCreated, RouterRegistered, HasKey, LinkGone, LinkChanged, Archived, RouterGone, KeyChanged bool
		CreatedAt                                                                                      time.Time
		Link                                                                                           *subscriptions.IssuedLink
		Router                                                                                         *routing.RegisteredRouter
	}
	Row struct {
		ID, ScriptID                    int64
		Script, RouterName, RouterState string
		Version                         int
		CreatedAt                       time.Time
	}
	LinkChoice struct {
		Mode, Name             string
		SubscriptionID, LinkID int64
	}
	RouterChoice struct {
		Mode, Host, User, Jump, JumpHost, JumpUser string
		RouterID, ListID                           int64
		Port, JumpPort                             int
		Tailnet                                    bool
	}
	Form struct {
		Version    int
		RouterName string
		Values     map[string]string
		Link       LinkChoice
		Router     RouterChoice
		From       int64
	}
	Step struct {
		Key  string
		Args map[string]any
	}
	Plan struct {
		Steps, Warnings          []Step
		FileName, Host, HostAuto string
		Changed                  []string
		Computed                 map[string]string
		Errors                   db.FieldErrors
	}
	View struct {
		Script                       scripts.Script
		Versions                     []int
		Parsed                       params.Script
		Form                         Form
		Locked, LockedValues, values map[string]string
		Kept                         map[string]bool
		Subscriptions                []subscriptions.IssuerSubscription
		Links                        []subscriptions.IssuedLink
		Lists                        []routing.RegistrarList
		Routers                      []routing.RegisteredRouter
		JumpHosts                    []routing.JumpHost
		TailnetUp, HasLinkParam      bool
		Plan                         Plan
		who                          access.Who
		link                         *subscriptions.IssuedLink
		router                       *routing.RegisteredRouter
		reg                          routing.RouterRegistration
		linkSub                      *subscriptions.IssuerSubscription
		linkNm, keyLine, keyFP       string
	}
	Deps struct {
		DB      *db.DB
		Vault   *vault.Vault
		Events  *events.Catalog
		SSH     *sshx.SSH
		Tailnet *tailnet.Node
		Scripts *scripts.Service
		Links   subscriptions.LinkIssuer
		Routers routing.RouterRegistrar
		I18n    *i18n.Catalog
		BaseURL *url.URL
		Now     func() time.Time
		Log     *slog.Logger
	}
	Service struct{ d Deps }
)

func pick[T any](cond bool, a, b T) T {
	if cond {
		return a
	}
	return b
}
func grab[T any](errp *error, fn func() (T, error)) (v T) {
	if *errp == nil {
		v, *errp = fn()
	}
	return v
}
func do(errp *error, fn func() error) {
	if *errp == nil {
		*errp = fn()
	}
}
func find[T any](xs []T, ok func(T) bool) *T {
	if i := slices.IndexFunc(xs, ok); i >= 0 {
		return &xs[i]
	}
	return nil
}
func (u FetchURL) Live(now time.Time) bool {
	return u.State == FetchWaiting && now.Before(u.ExpiresAt.Time)
}
func (s *Service) HasLinks() bool           { return s.d.Links != nil }
func (s *Service) HasRouters() bool         { return s.d.Routers != nil }
func Subject(id int64) events.Subject       { return events.IntSubject("generation", id) }
func DefaultLinkName(router string) string  { return "Router — " + router }
func linkScope(w access.Who) access.Scope   { return w.Scope(access.Subscriptions).Writable() }
func routerScope(w access.Who) access.Scope { return w.Scope(access.Routing).Writable() }
func nameLen(s string) bool                 { n := utf8.RuneCountInString(s); return n >= 1 && n <= MaxName }
func secretsAAD(id int64) string            { return "generation:" + strconv.FormatInt(id, 10) + ":secrets" }
func tokenAAD(id int64) string              { return "fetch_url:" + strconv.FormatInt(id, 10) + ":token" }
func timeText(t db.Time) string             { return t.UTC().Format(db.TimeLayout) }
func (s *Service) URL(token string) string  { return s.base() + "/f/" + token }
func (s *Service) MaskedURL() string        { return s.base() + "/f/••••••••" }
func (s *Service) Register(g *echo.Group)   { g.Any("/f/:token", s.serve) }
func (s *Service) tailnetUp(ctx context.Context) bool {
	return s.d.Tailnet != nil && s.d.Tailnet.Status(ctx).State == tailnet.Running
}
func (s *Service) base() string {
	if s.d.BaseURL == nil {
		return ""
	}
	return s.d.BaseURL.String()
}
func NewService(d Deps) *Service {
	if d.Now == nil {
		d.Now = time.Now
	}
	return &Service{d: d}
}
func FileName(slug, router string, version int) string {
	r := strings.Trim(dashes.ReplaceAllString(fileUnsafe.ReplaceAllString(router, "-"), "-"), "-")
	return slug + "-" + pick(r == "", "router", r) + "-v" + strconv.Itoa(version) + ".rsc"
}
func Commands(fetchURL, slug string) (string, string) {
	return `/tool fetch url="` + fetchURL + `" dst-path=` + slug + `.rsc`, "/import " + slug + ".rsc"
}
func lock(p params.Param, f Form) string {
	switch p.Annotations.Fill {
	case params.FillKey:
		return "key"
	case params.FillLink:
		return pick(f.Link.Mode == LinkCreate || f.Link.Mode == LinkExisting, "link", "")
	case params.FillList, params.FillForwarder:
		return pick(f.Router.Mode == RouterNew || f.Router.Mode == RouterExisting, "router", "")
	}
	return ""
}
func routerVal(p params.Param, r *routing.RegisteredRouter) string {
	list, fwd := routing.DefaultAddressList, routing.DefaultForwarder
	if r != nil {
		list, fwd = r.AddressList, r.Forwarder
	}
	return pick(p.Annotations.Fill == params.FillForwarder, fwd, list)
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
func (s *Service) rec(ep *error, ctx context.Context, tx *sqlx.Tx, at db.Time, typ string, gid int64, actor string, payload map[string]any) {
	if *ep == nil {
		_, *ep = s.d.Events.Record(ctx, tx, events.Event{Time: at, Type: typ, Subject: Subject(gid), Actor: actor, Payload: payload})
	}
}
func (s *Service) getLink(ctx context.Context, id int64, sc access.Scope) (*subscriptions.IssuedLink, bool, error) {
	l, err := s.d.Links.Link(ctx, id, sc)
	if errors.Is(err, subscriptions.ErrLinkNotFound) || err == nil && l.State == "deleted" {
		return nil, true, nil
	}
	return pick(err == nil, &l, nil), false, err
}
func (s *Service) getRouter(ctx context.Context, id int64, sc access.Scope) (*routing.RegisteredRouter, bool, error) {
	r, err := s.d.Routers.Router(ctx, id, sc)
	if errors.Is(err, routing.ErrRouterNotFound) {
		return nil, true, nil
	}
	return pick(err == nil, &r, nil), false, err
}
func (s *Service) row(ctx context.Context, id int64, sc access.Scope) (genRow, error) {
	g, err := db.Get[genRow](ctx, s.d.DB.R, genSelect+` WHERE id = ? AND ? IN (0, owner_id)`, id, sc)
	return g, pick(errors.Is(err, db.ErrNotFound), ErrNotFound, err)
}
func (s *Service) toChange(ctx context.Context, id int64, sc access.Scope) (genRow, error) {
	g, err := s.row(ctx, id, sc)
	if err == nil && !sc.Writes(g.OwnerID) {
		err = access.Forbidden(access.RouterScripts)
	}
	return g, err
}
func (s *Service) values(g genRow) (plain, secrets map[string]string, err error) {
	plain, secrets = maps.Clone(g.Vals.V), map[string]string{}
	if plain == nil {
		plain = map[string]string{}
	}
	if len(g.Secrets) > 0 {
		b := grab(&err, func() ([]byte, error) { return s.d.Vault.Open(g.Secrets, secretsAAD(g.ID)) })
		do(&err, func() error { return json.Unmarshal(b, &secrets) })
		if err != nil {
			return nil, nil, fmt.Errorf("generations: secrets of %d: %w", g.ID, err)
		}
	}
	return plain, secrets, nil
}

func (s *Service) Get(ctx context.Context, id int64, scope access.Scope) (Generation, error) {
	var err error
	g := grab(&err, func() (genRow, error) { return s.row(ctx, id, scope) })
	sc := grab(&err, func() (scripts.Script, error) { return s.d.Scripts.Get(ctx, g.ScriptID) })
	ver := grab(&err, func() (scripts.Version, error) { return s.d.Scripts.Version(ctx, g.ScriptID, g.Version) })
	var plain, secrets map[string]string
	do(&err, func() (e error) { plain, secrets, e = s.values(g); return e })
	if err != nil {
		return Generation{}, err
	}
	out, fileURL := Generation{
		ID: g.ID, OwnerID: g.OwnerID, ScriptID: g.ScriptID, Script: sc.Name, Slug: sc.Slug, Version: g.Version, Current: sc.Current, Archived: sc.Archived,
		RouterName: g.RouterName, FileName: g.FileName, Changed: g.Changed, LinkID: g.LinkID, LinkName: g.LinkName,
		LinkCreated: g.LinkCreated, RouterID: g.RouterID, RouterRegistered: g.RouterRegistered, CreatedAt: g.CreatedAt.Time, CreatedBy: g.CreatedBy,
	}, ""
	changed := make(map[string]bool, len(out.Changed))
	for _, c := range out.Changed {
		changed[c] = true
	}
	for _, p := range params.Parse([]byte(ver.Body)).Params {
		v := Value{Name: p.Name, Secret: p.IsSecret(), Changed: changed[p.Name], Value: pick(p.IsSecret(), "", plain[p.Name])}
		switch p.Annotations.Fill {
		case params.FillKey:
			v.Source, out.HasKey = "key", true
		case params.FillLink:
			if g.LinkID != 0 {
				v.Source, fileURL = "link", secrets[p.Name]
			}
		case params.FillList, params.FillForwarder:
			v.Source = pick(g.RouterID != 0, "router", "")
		}
		out.Values = append(out.Values, v)
	}
	if g.LinkID != 0 && s.d.Links != nil {
		do(&err, func() (e error) { out.Link, out.LinkGone, e = s.getLink(ctx, g.LinkID, access.All); return e })
		out.LinkChanged = err == nil && fileURL != "" && (out.LinkGone || fileURL != out.Link.URL)
	}
	if g.RouterID != 0 && s.d.Routers != nil {
		do(&err, func() (e error) { out.Router, out.RouterGone, e = s.getRouter(ctx, g.RouterID, access.All); return e })
	}
	if err == nil && g.KeyFingerprint != "" {
		if _, fp, e := s.d.SSH.PublicKey(ctx); e == nil && fp != g.KeyFingerprint {
			out.KeyChanged = true
		}
	}
	return pick(err != nil, Generation{}, out), err
}
func (s *Service) routerState(ctx context.Context, routerID int64) (string, error) {
	if routerID == 0 || s.d.Routers == nil {
		return "", nil
	}
	r, gone, err := s.getRouter(ctx, routerID, access.All)
	if err != nil || r == nil {
		return pick(gone, "removed", ""), err
	}
	return r.State, nil
}
func (s *Service) rows(ctx context.Context, gens []genMeta) ([]Row, error) {
	out := make([]Row, 0, len(gens))
	for _, g := range gens {
		st, err := s.routerState(ctx, g.RouterID)
		if err != nil {
			return nil, err
		}
		out = append(out, Row{g.ID, g.ScriptID, g.ScriptName, g.RouterName, st, g.Version, g.CreatedAt.Time})
	}
	return out, nil
}
func (s *Service) OfScript(ctx context.Context, scriptID int64, scope access.Scope) ([]Row, error) {
	gens, err := db.Select[genMeta](ctx, s.d.DB.R, genMetaSelect+` WHERE g.script_id = ? AND ? IN (0, g.owner_id) ORDER BY g.id DESC`, scriptID, scope)
	rows := grab(&err, func() ([]Row, error) { return s.rows(ctx, gens) })
	return rows, err
}
func (s *Service) AwaitingCount(ctx context.Context, scriptID int64, scope access.Scope) (n int, err error) {
	if s.d.Routers == nil {
		return 0, nil
	}
	ids, err := db.Select[int64](ctx, s.d.DB.R, `SELECT router_id FROM rscripts_generations WHERE script_id = ? AND ? IN (0, owner_id) AND router_id IS NOT NULL`, scriptID, scope)
	for _, rid := range ids {
		if st := grab(&err, func() (string, error) { return s.routerState(ctx, rid) }); st == "awaiting" {
			n++
		}
	}
	return pick(err != nil, 0, n), err
}
func (s *Service) Search(ctx context.Context, scope access.Scope, q string, limit int) ([]Row, error) {
	all, err := db.Select[genMeta](ctx, s.d.DB.R, genMetaSelect+` WHERE ? IN (0, g.owner_id) ORDER BY g.id DESC`, scope)
	q = strings.ToLower(strings.TrimSpace(q))
	var keep []genMeta
	for _, g := range all {
		if len(keep) >= limit {
			break
		}
		if strings.Contains(strings.ToLower(g.RouterName), q) {
			keep = append(keep, g)
		}
	}
	rows := grab(&err, func() ([]Row, error) { return s.rows(ctx, keep) })
	return rows, err
}
func (s *Service) Names(ctx context.Context, ids []int64) (map[int64]string, error) {
	if len(ids) == 0 {
		return map[int64]string{}, nil
	}
	rows, err := db.SelectIn[struct {
		ID         int64  `db:"id"`
		RouterName string `db:"router_name"`
		Version    int    `db:"version"`
		Script     string `db:"script"`
	}](ctx, s.d.DB.R, `SELECT g.id, g.router_name, g.version, s.name AS script FROM rscripts_generations g JOIN rscripts_scripts s ON s.id = g.script_id WHERE g.id IN (?)`, ids)
	out := make(map[int64]string, len(rows))
	for _, r := range rows {
		out[r.ID] = r.RouterName + " · " + r.Script + " v" + strconv.Itoa(r.Version)
	}
	return out, err
}
func (s *Service) file(ctx context.Context, id int64, scope access.Scope) (body string, file []byte, parsed params.Script, g genRow, err error) {
	g = grab(&err, func() (genRow, error) { return s.row(ctx, id, scope) })
	ver := grab(&err, func() (scripts.Version, error) { return s.d.Scripts.Version(ctx, g.ScriptID, g.Version) })
	var plain, secrets map[string]string
	do(&err, func() (e error) { plain, secrets, e = s.values(g); return e })
	if err != nil {
		return
	}
	maps.Copy(plain, secrets)
	raw := []byte(ver.Body)
	parsed = params.Parse(raw)
	file, err = params.FillParsed(raw, parsed, plain)
	return ver.Body, file, parsed, g, err
}
func (s *Service) Body(ctx context.Context, id int64, scope access.Scope) ([]byte, error) {
	_, file, _, _, err := s.file(ctx, id, scope)
	return file, err
}
func (s *Service) Changes(ctx context.Context, id int64, scope access.Scope) (string, error) {
	body, file, parsed, g, err := s.file(ctx, id, scope)
	if err != nil || body == string(file) {
		return "", err
	}
	sc, err := s.d.Scripts.Get(ctx, g.ScriptID)
	if err != nil {
		return "", err
	}
	unified, names := udiff.Unified(fmt.Sprintf("%s-v%d.rsc", sc.Slug, g.Version), g.FileName, body, string(file)), []string(nil)
	for _, p := range parsed.Params {
		if p.IsSecret() {
			names = append(names, regexp.QuoteMeta(p.Name))
		}
	}
	if len(names) == 0 {
		return unified, nil
	}
	return regexp.MustCompile(`(?m)^([ +-][ \t]*:local[ \t]+(?:`+strings.Join(names, "|")+`)[ \t]+)[^\r\n]*`).ReplaceAllString(unified, `${1}"•••"`), nil
}

func endFetchURL(ctx context.Context, x sqlx.ExtContext, id int64, state string, at db.Time) error {
	return db.Exec(ctx, x, `UPDATE rscripts_fetch_urls SET state = ?, ended_at = ?, token = NULL, token_lookup = NULL WHERE id = ? AND state = 'waiting'`, state, at, id)
}
func (s *Service) expire(ctx context.Context, tx *sqlx.Tx, u FetchURL, now db.Time, actor string) (err error) {
	err = endFetchURL(ctx, tx, u.ID, FetchExpired, now)
	s.rec(&err, ctx, tx, now, "routerscript.fetch_url_expired", u.GenerationID, actor, map[string]any{"expired": timeText(u.ExpiresAt)})
	return err
}
func (s *Service) CreateFetchURL(ctx context.Context, generationID int64, scope access.Scope, actor string) (FetchURL, string, error) {
	if _, err := s.toChange(ctx, generationID, scope); err != nil {
		return FetchURL{}, "", err
	}
	now, token := db.At(s.d.Now()), vault.NewToken()
	out := FetchURL{GenerationID: generationID, State: FetchWaiting, CreatedAt: now, CreatedBy: actor, ExpiresAt: db.At(now.Add(FetchURLLifetime))}
	err := s.d.DB.Write(ctx, func(tx *sqlx.Tx) error {
		replaced, err := false, error(nil)
		if old, e := db.Get[FetchURL](ctx, tx, fetchSelect+` WHERE generation_id = ? AND state = 'waiting'`, generationID); e == nil {
			if now.Before(old.ExpiresAt.Time) {
				replaced, err = true, endFetchURL(ctx, tx, old.ID, FetchReplaced, now)
			} else {
				err = s.expire(ctx, tx, old, now, actor)
			}
		} else if !errors.Is(e, db.ErrNotFound) {
			err = e
		}
		out.ID = ins(&err, ctx, tx, `INSERT INTO rscripts_fetch_urls (generation_id, token, token_lookup, state, created_at, created_by, expires_at) VALUES (?, X'', ?, 'waiting', ?, ?, ?)`, out.GenerationID, s.d.Vault.Lookup(token), out.CreatedAt, out.CreatedBy, out.ExpiresAt)
		exec(&err, ctx, tx, `UPDATE rscripts_fetch_urls SET token = ? WHERE id = ? AND state = 'waiting'`, s.d.Vault.SealString(token, tokenAAD(out.ID)), out.ID)
		s.rec(&err, ctx, tx, now, "routerscript.fetch_url_created", generationID, actor, map[string]any{"expires": timeText(out.ExpiresAt), "replaced": replaced})
		return err
	})
	return pick(err != nil, FetchURL{}, out), pick(err != nil, "", s.URL(token)), err
}
func (s *Service) Live(ctx context.Context, generationID int64) (FetchURL, string, bool, error) {
	row, err := db.Get[struct {
		FetchURL
		Token []byte `db:"token"`
	}](ctx, s.d.DB.R, `SELECT `+fetchCols+`, token FROM rscripts_fetch_urls WHERE generation_id = ? AND state = 'waiting'`, generationID)
	if errors.Is(err, db.ErrNotFound) || (err == nil && !row.Live(s.d.Now())) {
		return FetchURL{}, "", false, nil
	}
	token := grab(&err, func() (string, error) { return s.d.Vault.OpenString(row.Token, tokenAAD(row.ID)) })
	return row.FetchURL, s.URL(token), err == nil, err
}
func (s *Service) FetchURLs(ctx context.Context, generationID int64) ([]FetchURL, error) {
	return db.Select[FetchURL](ctx, s.d.DB.R, fetchSelect+` WHERE generation_id = ? ORDER BY id DESC`, generationID)
}
func (s *Service) serve(c *echo.Context) error {
	ctx, token := c.Request().Context(), c.Param("token")
	if c.Request().Method != http.MethodGet || !tokenShape.MatchString(token) {
		return echo.ErrNotFound
	}
	u, err := db.Get[FetchURL](ctx, s.d.DB.R, fetchSelect+` WHERE token_lookup = ? AND state = 'waiting' AND expires_at > ?`, s.d.Vault.Lookup(token), db.At(s.d.Now()))
	if err != nil {
		return web.NotFound(err, db.ErrNotFound)
	}
	_, body, _, g, err := s.file(ctx, u.GenerationID, access.All)
	ip, ua, now := c.RealIP(), i18n.Truncate(c.Request().UserAgent(), maxUserAgent, ""), db.At(s.d.Now())
	do(&err, func() error {
		return s.d.DB.Write(ctx, func(tx *sqlx.Tx) error {
			if ok, err := db.ExecChanged(ctx, tx, `UPDATE rscripts_fetch_urls SET state = 'used', ended_at = ?, ip = ?, user_agent = ?, token = NULL, token_lookup = NULL WHERE id = ? AND state = 'waiting' AND expires_at > ?`, now, ip, ua, u.ID, now); err != nil || !ok {
				return pick(err != nil, err, errGone)
			}
			var err error
			s.rec(&err, ctx, tx, now, "routerscript.fetched", u.GenerationID, events.ActorSystem, map[string]any{"ip": ip, "user_agent": ua})
			return err
		})
	})
	if err != nil {
		return web.NotFound(err, errGone)
	}
	return web.Download(c, g.FileName, "text/plain; charset=utf-8", body)
}
func (s *Service) Expire(ctx context.Context, actor string) (n int, err error) {
	now := db.At(s.d.Now())
	err = s.d.DB.Write(ctx, func(tx *sqlx.Tx) error {
		n = 0
		list, err := db.Select[FetchURL](ctx, tx, fetchSelect+` WHERE state = 'waiting' AND expires_at <= ? ORDER BY id`, now)
		for _, u := range list {
			if err != nil {
				break
			}
			if err = s.expire(ctx, tx, u, now, actor); err == nil {
				n++
			}
		}
		return err
	})
	return pick(err != nil, 0, n), err
}
func (s *Service) JobTypes() []jobs.Type {
	return []jobs.Type{jobs.MaintenanceJob(JobFetchURLs, jobs.Step{Name: "expire", Run: func(ctx context.Context, r *jobs.Run) error { _, err := s.Expire(ctx, r.Info().Actor()); return err }})}
}
func (s *Service) Schedules() []jobs.Schedule {
	return []jobs.Schedule{jobs.Periodic(JobFetchURLs, ScanEvery, 0, "fetch_urls")}
}

func (s *Service) script(ctx context.Context, scriptID int64, version int) (scripts.Script, scripts.Version, error) {
	sc, err := s.d.Scripts.Get(ctx, scriptID)
	if err == nil && sc.Archived {
		err = fmt.Errorf("%w: %w", ErrCantGenerate, scripts.ErrArchived)
	} else if err == nil && sc.Current == 0 {
		err = ErrCantGenerate
	}
	ver := grab(&err, func() (scripts.Version, error) { return s.d.Scripts.Version(ctx, scriptID, version) })
	return sc, ver, err
}
func (s *Service) loadPrev(ctx context.Context, w access.Who, scriptID, from int64, strict bool) (*genRow, map[string]string, map[string]string, error) {
	if from == 0 {
		return nil, nil, nil, nil
	}
	g, err := s.toChange(ctx, from, w.Scope(access.RouterScripts))
	if err == nil && g.ScriptID == scriptID {
		plain, keep, err := s.values(g)
		return &g, plain, keep, err
	}
	if strict {
		return nil, nil, nil, pick(err != nil, err, ErrNotFound)
	}
	var forbidden *access.ForbiddenError
	return nil, nil, nil, pick(err != nil && !errors.Is(err, ErrNotFound) && !errors.As(err, &forbidden), err, nil)
}

func (s *Service) Form(ctx context.Context, w access.Who, scriptID int64, version int, from int64) (View, error) {
	prev, plain, keep, err := s.loadPrev(ctx, w, scriptID, from, true)
	if prev != nil {
		version = prev.Version
	}
	var sc scripts.Script
	var ver scripts.Version
	do(&err, func() (e error) { sc, ver, e = s.script(ctx, scriptID, version); return e })
	if err != nil {
		return View{}, err
	}
	parsed := params.Parse([]byte(ver.Body))
	f := Form{
		Version: ver.Number, Values: map[string]string{}, From: from,
		Link: LinkChoice{Mode: LinkCreate}, Router: RouterChoice{Mode: RouterNew, Port: 22, User: "proxier", Tailnet: s.tailnetUp(ctx)},
	}
	for _, p := range parsed.Params {
		if !p.IsSecret() {
			val, ok := plain[p.Name]
			f.Values[p.Name] = pick(ok, val, p.Default)
		}
	}
	if prev != nil {
		f.RouterName, f.Link.Mode, f.Router.Mode = prev.RouterName, pick(prev.LinkID == 0, LinkType, f.Link.Mode), pick(prev.RouterID == 0, RouterNone, f.Router.Mode)
		if prev.LinkID != 0 && s.d.Links != nil {
			if l, gone, e := s.getLink(ctx, prev.LinkID, linkScope(w)); e != nil {
				return View{}, e
			} else if !gone {
				f.Link = LinkChoice{Mode: LinkExisting, LinkID: l.ID}
			}
		}
		if prev.RouterID != 0 && s.d.Routers != nil {
			if _, gone, e := s.getRouter(ctx, prev.RouterID, routerScope(w)); e != nil {
				return View{}, e
			} else if !gone {
				f.Router = RouterChoice{Mode: RouterExisting, RouterID: prev.RouterID}
			}
		}
	}
	return s.view(ctx, w, sc, ver, parsed, f, keep)
}
func (s *Service) Check(ctx context.Context, w access.Who, scriptID int64, f Form) (View, error) {
	sc, ver, err := s.script(ctx, scriptID, f.Version)
	var prev *genRow
	var keep map[string]string
	do(&err, func() (e error) { prev, _, keep, e = s.loadPrev(ctx, w, scriptID, f.From, false); return e })
	if err != nil {
		return View{}, err
	}
	if prev == nil {
		f.From = 0
	}
	return s.view(ctx, w, sc, ver, params.Parse([]byte(ver.Body)), f, keep)
}
func (s *Service) view(ctx context.Context, w access.Who, sc scripts.Script, ver scripts.Version, parsed params.Script, f Form, keep map[string]string) (View, error) {
	v, err := View{Script: sc, Parsed: parsed, Form: f, TailnetUp: s.tailnetUp(ctx), who: w}, error(nil)
	if v.Form.Values == nil {
		v.Form.Values = map[string]string{}
	}
	for _, x := range grab(&err, func() ([]scripts.Version, error) { return s.d.Scripts.Versions(ctx, sc.ID) }) {
		v.Versions = append(v.Versions, x.Number)
	}
	v.HasLinkParam = slices.ContainsFunc(parsed.Params, func(p params.Param) bool { return p.Annotations.Fill == params.FillLink })
	if s.d.Links != nil && v.HasLinkParam {
		v.Subscriptions = grab(&err, func() ([]subscriptions.IssuerSubscription, error) { return s.d.Links.Subscriptions(ctx, linkScope(w)) })
		v.Links = grab(&err, func() ([]subscriptions.IssuedLink, error) { return s.d.Links.Links(ctx, linkScope(w)) })
		v.Form.Link.Mode = pick(slices.Contains([]string{LinkCreate, LinkExisting, LinkType}, v.Form.Link.Mode), v.Form.Link.Mode, LinkCreate)
	} else {
		v.Form.Link = LinkChoice{}
	}
	if s.d.Routers != nil {
		v.Lists = grab(&err, func() ([]routing.RegistrarList, error) { return s.d.Routers.Lists(ctx, routerScope(w)) })
		v.Routers = grab(&err, func() ([]routing.RegisteredRouter, error) { return s.d.Routers.Routers(ctx, routerScope(w)) })
		v.JumpHosts = grab(&err, func() ([]routing.JumpHost, error) { return s.d.Routers.JumpHosts(ctx, routerScope(w)) })
		v.Form.Router.Mode = pick(slices.Contains([]string{RouterNew, RouterExisting, RouterNone}, v.Form.Router.Mode), v.Form.Router.Mode, RouterNew)
	} else {
		v.Form.Router = RouterChoice{}
	}
	do(&err, func() (e error) { v.keyLine, v.keyFP, e = s.d.SSH.PublicKey(ctx); return e })
	do(&err, func() error { return s.plan(ctx, &v, ver.Number, keep) })
	return pick(err != nil, View{}, v), err
}

func (s *Service) plan(ctx context.Context, v *View, version int, keep map[string]string) error {
	f, fe, pl := v.Form, db.FieldErrors{}, Plan{Computed: map[string]string{}}
	v.Locked, v.LockedValues, v.Kept, v.values = map[string]string{}, map[string]string{}, map[string]bool{}, map[string]string{}
	step := func(k string, a map[string]any) { pl.Steps = append(pl.Steps, Step{k, a}) }
	warn := func(on bool, k string) {
		if on {
			pl.Warnings = append(pl.Warnings, Step{Key: k})
		}
	}
	fail := func(bad bool, k, msg string) {
		if bad {
			fe[k] = msg
		}
	}

	rn := strings.TrimSpace(f.RouterName)
	if f.Router.Mode == RouterExisting {
		if r := find(v.Routers, func(r routing.RegisteredRouter) bool { return r.ID == f.Router.RouterID }); r != nil {
			v.router, rn = r, r.Name
		} else {
			fe["router.id"] = "generations.err.router"
		}
	}
	v.Form.RouterName = rn
	fail(!nameLen(rn), "router_name", "generations.err.router_name")
	fail(nameLen(rn) && f.Router.Mode == RouterNew && find(v.Routers, func(r routing.RegisteredRouter) bool { return r.Name == rn }) != nil, "router_name", "generations.err.router_taken")
	if f.Link.Mode == LinkExisting {
		if find(v.Links, func(l subscriptions.IssuedLink) bool { return l.ID == f.Link.LinkID }) != nil {
			if l, gone, err := s.getLink(ctx, f.Link.LinkID, linkScope(v.who)); err != nil {
				return err
			} else if !gone {
				v.link = l
			}
		}
		fail(v.link == nil, "link.id", "generations.err.link")
	}

	for _, p := range v.Parsed.Params {
		src, val := lock(p, f), ""
		switch src {
		case "key", "router":
			val = pick(src == "key", v.keyLine, routerVal(p, v.router))
			v.LockedValues[p.Name] = val
		case "link":
			val = pendingLink
			if v.link != nil {
				val = v.link.URL
			}
		default:
			posted, ok := f.Values[p.Name]
			val = strings.TrimSpace(posted)
			if p.IsSecret() && val == "" {
				kept, has := keep[p.Name]
				val, v.Kept[p.Name] = pick(has, kept, p.Default), has
			} else if !ok {
				val = p.Default
			}
			if k := params.Check(p, val); k != "" {
				fe["param."+p.Name] = k
			}
		}
		if src != "" {
			v.Locked[p.Name] = src
		}
		v.values[p.Name] = val
	}
	pl.Computed, pl.Changed = params.Eval(v.Parsed, v.values), params.Changed(v.Parsed, v.values)
	maps.DeleteFunc(pl.Computed, func(_, val string) bool { return strings.Contains(val, pendingLink) })

	if f.Link.Mode == LinkCreate {
		nm := strings.TrimSpace(f.Link.Name)
		v.linkNm = pick(nm != "", nm, DefaultLinkName(rn))
		fail(!nameLen(v.linkNm), "link.name", "generations.err.link_name")
		fail(find(v.Links, func(l subscriptions.IssuedLink) bool { return l.Name == v.linkNm }) != nil, "link.name", "generations.err.link_taken")
		subName := ""
		if sub := find(v.Subscriptions, func(s subscriptions.IssuerSubscription) bool { return s.ID == f.Link.SubscriptionID }); sub != nil {
			v.linkSub, subName = sub, sub.Name
		} else {
			fe["link.subscription"] = "generations.err.link_subscription"
		}
		step("generations.sum.create_link", map[string]any{"name": v.linkNm, "subscription": subName})
	} else if f.Link.Mode == LinkExisting && v.link != nil {
		step("generations.sum.use_link", map[string]any{"name": v.link.Name})
		warn(v.link.State == "disabled" || v.link.State == "expired", "generations.warn.link_"+v.link.State)
	}

	switch f.Router.Mode {
	case RouterNew:
		rc := v.Form.Router
		if _, ok := v.Parsed.Param(LanNet); ok && threeOctets.MatchString(v.values[LanNet]) && net.ParseIP(v.values[LanNet]+".1") != nil {
			pl.HostAuto = v.values[LanNet] + ".1"
		}
		h, port := strings.TrimSpace(rc.Host), pick(rc.Port == 0, 22, rc.Port)
		pl.Host = pick(h != "", h, pl.HostAuto)
		fail(pl.Host == "", "router.host", "generations.err.host")
		fail(port < 1 || port > 65535, "router.port", "generations.err.port")
		reg, listName, jumpWord := routing.RouterRegistration{Name: rn, Host: pl.Host, Port: port, User: strings.TrimSpace(rc.User), Tailnet: rc.Tailnet}, "", ""
		if l := find(v.Lists, func(l routing.RegistrarList) bool { return rc.ListID == 0 && l.Default || l.ID == rc.ListID }); l != nil {
			reg.ListID, listName = l.ID, l.Name
		} else {
			fe["router.list"] = "generations.err.list"
		}
		if rc.Jump == JumpOther {
			reg.JumpHost, reg.JumpPort, reg.JumpUser = strings.TrimSpace(rc.JumpHost), pick(rc.JumpPort == 0, 22, rc.JumpPort), strings.TrimSpace(rc.JumpUser)
			fail(reg.JumpHost == "", "router.jump_host", "generations.err.jump_host")
			jumpWord = reg.JumpHost
			warn(true, "generations.warn.jump_unpinned")
		} else if rc.Jump != "" {
			if j := find(v.JumpHosts, func(j routing.JumpHost) bool { return net.JoinHostPort(j.Host, strconv.Itoa(j.Port)) == rc.Jump }); j == nil {
				fe["router.jump_host"] = "generations.err.jump_host"
			} else {
				reg.JumpHost, reg.JumpPort, reg.JumpUser, reg.Tailnet, jumpWord = j.Host, j.Port, j.User, j.Tailnet, j.Host
				warn(!j.Pinned, "generations.warn.jump_unpinned")
			}
		}
		v.reg = reg
		step(pick(jumpWord != "", "generations.sum.register_jump", "generations.sum.register"), map[string]any{"name": rn, "list": listName, "host": pl.Host, "jump": jumpWord})
	case RouterExisting:
		if v.router != nil {
			step("generations.sum.use_router", map[string]any{"name": v.router.Name, "list": v.router.AddressList, "forwarder": v.router.Forwarder})
		}
	case RouterNone:
		step("generations.sum.not_registered", nil)
	}

	pl.FileName = FileName(v.Script.Slug, rn, version)
	step("generations.sum.write", map[string]any{"file": pl.FileName, "version": version, "n": len(pl.Changed), "names": strings.Join(pl.Changed, ", ")})
	if len(fe) > 0 {
		pl.Errors = fe
	}
	v.Plan = pl
	return nil
}

func mergeErrs(fe db.FieldErrors, err error, names map[string]string, fallback string) error {
	var pe db.FieldErrors
	if !errors.As(err, &pe) {
		return err
	}
	for k, v := range pe {
		if k = pick(names[k] != "", names[k], fallback); fe[k] == "" {
			fe[k] = v
		}
	}
	return nil
}

func (s *Service) Generate(ctx context.Context, w access.Who, scriptID int64, f Form, actor string) (int64, error) {
	v, err := s.Check(ctx, w, scriptID, f)
	if err != nil {
		return 0, err
	}
	fe, values, gid := db.FieldErrors{}, maps.Clone(v.values), int64(0)
	maps.Copy(fe, v.Plan.Errors)
	err = s.d.DB.Write(ctx, func(tx *sqlx.Tx) error {
		now, err := db.At(s.d.Now()), error(nil)
		gid = ins(&err, ctx, tx, `INSERT INTO rscripts_generations (owner_id, script_id, version, router_name, file_name, created_at, created_by) VALUES (?, ?, ?, ?, ?, ?, ?)`, w.Member, scriptID, v.Form.Version, v.Form.RouterName, v.Plan.FileName, now, actor)
		link, router, linkCreated, routerReg, keyFP := v.link, v.router, false, false, ""
		if err == nil && v.Form.Link.Mode == LinkCreate && v.linkSub != nil {
			if l, e := s.d.Links.Issue(ctx, tx, w, v.linkNm, v.linkSub.ID, actor); e != nil {
				err = mergeErrs(fe, e, linkFields, "link.name")
			} else {
				link, linkCreated = &l, true
			}
		}
		if err == nil && v.Form.Router.Mode == RouterNew && v.reg.Host != "" {
			if r, e := s.d.Routers.Register(ctx, tx, w, v.reg, actor); e != nil {
				err = mergeErrs(fe, e, routerFields, "router.host")
			} else {
				router, routerReg = &r, true
			}
		}
		if err != nil || len(fe) > 0 {
			return pick(err != nil, err, error(fe))
		}
		plain, secrets := map[string]string{}, map[string]string{}
		for _, p := range v.Parsed.Params {
			switch lock(p, v.Form) {
			case "link":
				values[p.Name] = link.URL
			case "router":
				values[p.Name] = routerVal(p, router)
			case "key":
				keyFP = v.keyFP
			}
			val := values[p.Name]
			if val != p.Default {
				if _, e := params.Literal(p, val); e != nil {
					fe["param."+p.Name] = e.Error()
				}
			}
			pick(p.IsSecret(), secrets, plain)[p.Name] = val
		}
		if len(fe) > 0 {
			return fe
		}
		var sec any
		if len(secrets) > 0 {
			sb, _ := json.Marshal(secrets)
			sec = s.d.Vault.Seal(sb, secretsAAD(gid))
		}
		linkID, linkName, routerID := int64(0), "", int64(0)
		if link != nil {
			linkID, linkName = link.ID, link.Name
		}
		if router != nil {
			routerID = router.ID
		}
		exec(&err, ctx, tx, `UPDATE rscripts_generations SET vals = ?, secrets = ?, changed = ?, link_id = ?, link_name = ?, link_created = ?, router_id = ?, router_registered = ?, key_fingerprint = ? WHERE id = ?`,
			db.JSON[map[string]string]{V: plain}, sec, db.CSV(params.Changed(v.Parsed, values)), db.Nullable(linkID), linkName, linkCreated, db.Nullable(routerID), routerReg, keyFP, gid)
		s.rec(&err, ctx, tx, now, "routerscript.generated", gid, actor, map[string]any{"script": v.Script.Name, "version": v.Form.Version, "router": v.Form.RouterName, "link": linkName, "registered": routerReg, "link_created": linkCreated})
		return err
	})
	return pick(err != nil, 0, gid), err
}
