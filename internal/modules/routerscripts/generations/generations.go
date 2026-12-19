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
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/aymanbagabas/go-udiff"
	"github.com/tikhonp/proxier/internal/modules/routerscripts/params"
	"github.com/tikhonp/proxier/internal/modules/routerscripts/scripts"
	"github.com/tikhonp/proxier/internal/modules/routerscripts/store"
	"github.com/tikhonp/proxier/internal/modules/routing"
	"github.com/tikhonp/proxier/internal/modules/subscriptions"
	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/i18n"
	"github.com/tikhonp/proxier/internal/platform/sshx"
	"github.com/tikhonp/proxier/internal/platform/tailnet"
	"github.com/tikhonp/proxier/internal/platform/vault"
)

var (
	ErrNotFound     = errors.New("generations: no such generation")
	ErrCantGenerate = errors.New("generations: the script is archived or has no version")
	fileUnsafe      = regexp.MustCompile(`[^A-Za-z0-9._-]+`)
	dashes          = regexp.MustCompile(`-{2,}`)
)

type Value struct {
	Name, Value, Source string
	Secret, Changed     bool
}

type Generation struct {
	ID, OwnerID, ScriptID, LinkID, RouterID int64
	Script, Slug, RouterName, FileName      string
	LinkName, CreatedBy                     string
	Version, Current                        int
	Values                                  []Value
	Changed                                 []string
	LinkCreated, RouterRegistered, HasKey   bool
	LinkGone, LinkChanged, Archived         bool
	RouterGone, KeyChanged                  bool
	CreatedAt                               time.Time
	Link                                    *subscriptions.IssuedLink
	Router                                  *routing.RegisteredRouter
}

type Row struct {
	ID, ScriptID                    int64
	Script, RouterName, RouterState string
	Version                         int
	CreatedAt                       time.Time
}

type Deps struct {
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

type Service struct{ d Deps }

func NewService(d Deps) *Service {
	if d.Now == nil {
		d.Now = time.Now
	}
	return &Service{d: d}
}

func (s *Service) HasLinks() bool     { return s.d.Links != nil }
func (s *Service) HasRouters() bool   { return s.d.Routers != nil }
func Subject(id int64) events.Subject { return events.IntSubject("generation", id) }
func secretsAAD(id int64) string      { return "generation:" + strconv.FormatInt(id, 10) + ":secrets" }

func FileName(slug, router string, version int) string {
	r := strings.Trim(dashes.ReplaceAllString(fileUnsafe.ReplaceAllString(router, "-"), "-"), "-")
	if r == "" {
		r = "router"
	}
	return slug + "-" + r + "-v" + strconv.Itoa(version) + ".rsc"
}

func Commands(fetchURL, slug string) (fetch, imp string) {
	file := slug + ".rsc"
	return `/tool fetch url="` + fetchURL + `" dst-path=` + file, "/import " + file
}

func (s *Service) row(ctx context.Context, id int64, scope access.Scope) (store.Generation, error) {
	g, err := store.GetGeneration(ctx, s.d.DB.R, id, scope)
	if errors.Is(err, store.ErrNotFound) {
		return g, ErrNotFound
	}
	return g, err
}

func (s *Service) toChange(ctx context.Context, id int64, scope access.Scope) (store.Generation, error) {
	g, err := s.row(ctx, id, scope)
	if err == nil && !scope.Writes(g.OwnerID) {
		err = access.Forbidden(access.RouterScripts)
	}
	return g, err
}

func (s *Service) values(g store.Generation) (plain, secrets map[string]string, err error) {
	plain, secrets = maps.Clone(g.Vals.V), map[string]string{}
	if plain == nil {
		plain = map[string]string{}
	}
	if len(g.Secrets) > 0 {
		b, err := s.d.Vault.Open(g.Secrets, secretsAAD(g.ID))
		if err == nil {
			err = json.Unmarshal(b, &secrets)
		}
		if err != nil {
			return nil, nil, fmt.Errorf("generations: secrets of %d: %w", g.ID, err)
		}
	}
	return plain, secrets, nil
}

func (s *Service) Get(ctx context.Context, id int64, scope access.Scope) (Generation, error) {
	g, err := s.row(ctx, id, scope)
	if err != nil {
		return Generation{}, err
	}
	sc, err := s.d.Scripts.Get(ctx, g.ScriptID)
	if err != nil {
		return Generation{}, err
	}
	ver, err := s.d.Scripts.Version(ctx, g.ScriptID, g.Version)
	if err != nil {
		return Generation{}, err
	}
	plain, secrets, err := s.values(g)
	if err != nil {
		return Generation{}, err
	}
	out := Generation{
		ID: g.ID, OwnerID: g.OwnerID, ScriptID: g.ScriptID, Script: sc.Name, Slug: sc.Slug, Version: g.Version, Current: sc.Current, Archived: sc.Archived,
		RouterName: g.RouterName, FileName: g.FileName, Changed: g.Changed, LinkID: g.LinkID, LinkName: g.LinkName,
		LinkCreated: g.LinkCreated, RouterID: g.RouterID, RouterRegistered: g.RouterRegistered, CreatedAt: g.CreatedAt.Time, CreatedBy: g.CreatedBy,
	}
	fileURL := ""
	for _, p := range params.Parse([]byte(ver.Body)).Params {
		v := Value{Name: p.Name, Secret: p.IsSecret(), Changed: slices.Contains(out.Changed, p.Name)}
		if !v.Secret {
			v.Value = plain[p.Name]
		}
		switch p.Annotations.Fill {
		case params.FillKey:
			v.Source, out.HasKey = "key", true
		case params.FillLink:
			if g.LinkID != 0 {
				v.Source, fileURL = "link", secrets[p.Name]
			}
		case params.FillList, params.FillForwarder:
			if g.RouterID != 0 {
				v.Source = "router"
			}
		}
		out.Values = append(out.Values, v)
	}
	if g.LinkID != 0 && s.d.Links != nil {
		switch l, err := s.d.Links.Link(ctx, g.LinkID, access.All); {
		case errors.Is(err, subscriptions.ErrLinkNotFound) || err == nil && l.State == "deleted":
			out.LinkGone, out.LinkChanged = true, fileURL != ""
		case err != nil:
			return Generation{}, err
		default:
			out.Link, out.LinkChanged = &l, fileURL != "" && fileURL != l.URL
		}
	}
	if g.RouterID != 0 && s.d.Routers != nil {
		switch r, err := s.d.Routers.Router(ctx, g.RouterID, access.All); {
		case errors.Is(err, routing.ErrRouterNotFound):
			out.RouterGone = true
		case err != nil:
			return Generation{}, err
		default:
			out.Router = &r
		}
	}
	if g.KeyFingerprint != "" {
		if _, fp, err := s.d.SSH.PublicKey(ctx); err == nil && fp != g.KeyFingerprint {
			out.KeyChanged = true
		}
	}
	return out, nil
}

func (s *Service) routerState(ctx context.Context, g store.Generation) (string, error) {
	if g.RouterID == 0 || s.d.Routers == nil {
		return "", nil
	}
	r, err := s.d.Routers.Router(ctx, g.RouterID, access.All)
	if errors.Is(err, routing.ErrRouterNotFound) {
		return "removed", nil
	}
	return r.State, err
}

func (s *Service) rows(ctx context.Context, gens []store.Generation) ([]Row, error) {
	names, out := map[int64]string{}, make([]Row, 0, len(gens))
	for _, g := range gens {
		st, err := s.routerState(ctx, g)
		if err != nil {
			return nil, err
		}
		if _, ok := names[g.ScriptID]; !ok {
			if sc, err := s.d.Scripts.Get(ctx, g.ScriptID); err == nil {
				names[g.ScriptID] = sc.Name
			}
		}
		out = append(out, Row{g.ID, g.ScriptID, names[g.ScriptID], g.RouterName, st, g.Version, g.CreatedAt.Time})
	}
	return out, nil
}

func (s *Service) OfScript(ctx context.Context, scriptID int64, scope access.Scope) ([]Row, error) {
	gens, err := store.ScriptGenerations(ctx, s.d.DB.R, scriptID, scope)
	if err != nil {
		return nil, err
	}
	return s.rows(ctx, gens)
}

func (s *Service) AwaitingCount(ctx context.Context, scriptID int64, scope access.Scope) (int, error) {
	rows, err := s.OfScript(ctx, scriptID, scope)
	n := 0
	for _, r := range rows {
		if r.RouterState == "awaiting" {
			n++
		}
	}
	return n, err
}

func (s *Service) Search(ctx context.Context, scope access.Scope, q string, limit int) ([]Row, error) {
	all, err := store.AllGenerations(ctx, s.d.DB.R, scope)
	if err != nil {
		return nil, err
	}
	q = strings.ToLower(strings.TrimSpace(q))
	var keep []store.Generation
	for _, g := range all {
		if strings.Contains(strings.ToLower(g.RouterName), q) {
			if keep = append(keep, g); len(keep) == limit {
				break
			}
		}
	}
	return s.rows(ctx, keep)
}

func (s *Service) file(ctx context.Context, id int64, scope access.Scope) (body string, file []byte, parsed params.Script, g store.Generation, err error) {
	if g, err = s.row(ctx, id, scope); err != nil {
		return
	}
	ver, err := s.d.Scripts.Version(ctx, g.ScriptID, g.Version)
	if err != nil {
		return
	}
	plain, secrets, err := s.values(g)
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
	unified := udiff.Unified(fmt.Sprintf("%s-v%d.rsc", sc.Slug, g.Version), g.FileName, body, string(file))
	var names []string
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
