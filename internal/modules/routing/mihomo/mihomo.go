// Package mihomo hosts Mihomo rule-providers (from routing lists' rules_token),
// shared versioned top-level config.yaml templates, and per-host Mihomo configs
// served under GET /r/{token}/{file}.
package mihomo

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/jmoiron/sqlx"
	"github.com/labstack/echo/v5"
	"github.com/tikhonp/proxier/internal/modules/routing/lists"
	"github.com/tikhonp/proxier/internal/modules/routing/own"
	"github.com/tikhonp/proxier/internal/modules/routing/selector"
	"github.com/tikhonp/proxier/internal/modules/routing/store"
	"github.com/tikhonp/proxier/internal/modules/subscriptions"
	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/agentapi"
	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/vault"
	"go.yaml.in/yaml/v3"
)

const (
	MaxTemplate = 256 << 10
	MaxName     = 60
	MaxNote     = 200
	MaxUA       = 256
	NameShape   = `^[a-z0-9][a-z0-9._-]{0,62}$`

	LinkExisting = "existing"
	LinkCreate   = "create"

	PlaceholderProxyURL     = "{{proxy_url}}"
	PlaceholderRulesURL     = "{{rules_url}}"
	PlaceholderRulesYAMLURL = "{{rules_yaml_url}}"
	PlaceholderProxierHost  = "{{proxier_host}}"

	StarterTemplate = `mixed-port: 7890
allow-lan: false
mode: rule
log-level: info

dns:
  enable: true
  enhanced-mode: fake-ip
  fake-ip-range: 198.18.0.1/16
  default-nameserver:
    - 1.1.1.1
    - 8.8.8.8
  proxy-server-nameserver:
    - 77.88.8.8
    - 1.1.1.1
  nameserver:
    - https://doh.dns.sb/dns-query
    - https://dns.google/dns-query

tun:
  enable: true
  stack: system
  auto-route: true
  auto-detect-interface: true
  dns-hijack:
    - any:53

proxy-providers:
  proxier:
    type: http
    url: "{{proxy_url}}"
    interval: 3600
    proxy: DIRECT
    health-check:
      enable: true
      url: https://www.gstatic.com/generate_204
      interval: 300

proxy-groups:
  - name: PROXY
    type: url-test
    use:
      - proxier
    url: https://www.gstatic.com/generate_204
    interval: 300
    tolerance: 50

rule-providers:
  proxier:
    type: http
    behavior: domain
    format: text
    url: "{{rules_url}}"
    interval: 1800
    proxy: DIRECT

rules:
  - DOMAIN,{{proxier_host}},DIRECT
  - RULE-SET,proxier,PROXY
  - MATCH,DIRECT
`

	templateSelect = `SELECT t.id, t.owner_id, t.name, t.created_at,
		coalesce((SELECT max(v.number) FROM routing_mihomo_template_versions v WHERE v.template_id = t.id), 0) AS version,
		(SELECT count(*) FROM routing_mihomo_configs c WHERE c.template_id = t.id) AS configs
		FROM routing_mihomo_templates t`

	configSelect = `SELECT c.id, c.owner_id, c.name, c.template_id, t.name AS template, c.list_id, l.name AS list,
		c.link_id, c.link_name, c.enabled, c.created_at, c.last_fetch_at, c.last_fetch_ua,
		coalesce((SELECT max(v.number) FROM routing_mihomo_template_versions v WHERE v.template_id = c.template_id), 0) AS template_version
		FROM routing_mihomo_configs c
		JOIN routing_mihomo_templates t ON t.id = c.template_id
		JOIN routing_lists l ON l.id = c.list_id`
)

var (
	ErrTemplateNotFound = errors.New("mihomo: no such template")
	ErrTemplateChanged  = errors.New("mihomo: the template changed")
	ErrTemplateInUse    = errors.New("mihomo: configs still use this template")
	ErrConfigNotFound   = errors.New("mihomo: no such config")
	ErrNoVersion        = errors.New("mihomo: no such version")
	ErrTooBig           = errors.New("mihomo: template is over 256 KiB")
	ErrNotUTF8          = errors.New("mihomo: template is not UTF-8 text")
	ErrBadYAML          = errors.New("mihomo: template must be a non-empty YAML mapping")
	ErrNoLinksPort      = errors.New("mihomo: subscriptions module is not available")
	ErrMissingUpstream  = errors.New("mihomo: linked subscription or rule-provider is unavailable")

	nameShape  = regexp.MustCompile(NameShape)
	tokenShape = regexp.MustCompile(`^[A-Za-z0-9_-]{20,64}$`)
)

type Template struct {
	ID        int64
	OwnerID   int64 `db:"owner_id"`
	Name      string
	Version   int
	Configs   int
	CreatedAt time.Time `db:"-"`
}
type templateRow struct {
	Template
	CreatedAt db.Time `db:"created_at"`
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
type Config struct {
	ID                     int64
	OwnerID                int64 `db:"owner_id"`
	TemplateID             int64 `db:"template_id"`
	ListID                 int64 `db:"list_id"`
	LinkID                 int64 `db:"link_id"`
	Name, Template, List   string
	LinkName               string `db:"link_name"`
	LastFetchUA            string `db:"last_fetch_ua"`
	TemplateVersion        int    `db:"template_version"`
	Enabled                bool
	CreatedAt, LastFetchAt time.Time `db:"-"`
}

func (c Config) File() string { return c.Name + ".yaml" }

type configRow struct {
	Config
	CreatedAt   db.Time `db:"created_at"`
	LastFetchAt db.Time `db:"last_fetch_at"`
}
type NewConfig struct {
	Name, LinkMode, LinkName string
	TemplateID, ListID       int64
	LinkID, SubscriptionID   int64
}
type Deps struct {
	DB      *db.DB
	Vault   *vault.Vault
	Events  *events.Catalog
	Lists   *lists.Service
	Links   subscriptions.LinkIssuer
	BaseURL *url.URL
	Now     func() time.Time
	Log     *slog.Logger
}
type Service struct {
	d     Deps
	Agent *agentapi.Manager
}

func NewService(d Deps) *Service {
	store.InitDeps(&d.Now, &d.Log, nil)
	return &Service{d: d, Agent: newAgentManager(d)}
}
func TemplateSubject(id int64) events.Subject { return events.IntSubject("mihomo_template", id) }
func ConfigSubject(id int64) events.Subject   { return events.IntSubject("mihomo_config", id) }
func configTokenAAD(id int64) string          { return "mihomo:" + strconv.FormatInt(id, 10) + ":token" }
func (s *Service) HasLinks() bool             { return s.d.Links != nil }
func (s *Service) base() string {
	if s.d.BaseURL == nil {
		return ""
	}
	return strings.TrimSuffix(s.d.BaseURL.String(), "/")
}
func (s *Service) proxierHost() string {
	if s.d.BaseURL == nil {
		return ""
	}
	return s.d.BaseURL.Hostname()
}
func toTemplate(r templateRow) Template {
	out := r.Template
	out.CreatedAt = r.CreatedAt.Time
	return out
}
func toConfig(r configRow) Config {
	out := r.Config
	out.CreatedAt, out.LastFetchAt = r.CreatedAt.Time, r.LastFetchAt.Time
	return out
}
func (s *Service) rec(w *store.Tx, typ string, sub events.Subject, actor string, p map[string]any) {
	w.Record(s.d.Events, s.d.Now, typ, sub, actor, p)
}
func getTemplate(ctx context.Context, q sqlx.QueryerContext, id int64, scope access.Scope) (templateRow, error) {
	return store.Get[templateRow](ctx, q, ErrTemplateNotFound, templateSelect+` WHERE t.id = ? AND ? IN (0, t.owner_id)`, id, scope)
}
func getConfig(ctx context.Context, q sqlx.QueryerContext, id int64, scope access.Scope) (configRow, error) {
	return store.Get[configRow](ctx, q, ErrConfigNotFound, configSelect+` WHERE c.id = ? AND ? IN (0, c.owner_id)`, id, scope)
}
func getVersionRow(ctx context.Context, q sqlx.QueryerContext, templateID int64, number int) (versionRow, error) {
	const cols = `SELECT number, content, note, created_at FROM routing_mihomo_template_versions WHERE template_id = ? `
	if number == 0 {
		return db.Get[versionRow](ctx, q, cols+`ORDER BY number DESC LIMIT 1`, templateID)
	}
	return db.Get[versionRow](ctx, q, cols+`AND number = ?`, templateID, number)
}
func insertVersion(w *store.Tx, templateID int64, number int, content, note string, at db.Time) {
	w.Exec(`INSERT INTO routing_mihomo_template_versions (template_id, number, content, note, created_at) VALUES (?, ?, ?, ?, ?)`, templateID, number, content, note, at)
}
func CleanName(name string) string {
	n := strings.ToLower(strings.TrimSpace(name))
	return store.Pick(nameShape.MatchString(n), n, selector.Slug(n))
}
func checkNote(note string, fe store.FieldErrors) string {
	if note = strings.TrimSpace(note); utf8.RuneCountInString(note) > MaxNote {
		fe["note"] = "mihomo.err.note"
	}
	return note
}
func setContentErr(contentErr error, fe store.FieldErrors) {
	if k := store.ErrKey(contentErr, "",
		store.ErrMap{Err: ErrTooBig, Key: "mihomo.err.too_big"},
		store.ErrMap{Err: ErrNotUTF8, Key: "mihomo.err.utf8"},
		store.ErrMap{Err: ErrBadYAML, Key: "mihomo.err.yaml"}); k != "" {
		fe["content"] = k
	}
}
func checkConfigName(ctx context.Context, q sqlx.QueryerContext, name string, except int64, fe store.FieldErrors) error {
	if !nameShape.MatchString(name) {
		fe["name"] = "mihomo.err.config_name"
		return nil
	}
	if name == "rules" {
		fe["name"] = "mihomo.err.config_name_reserved"
		return nil
	}
	taken, err := store.Taken(ctx, q, "routing_mihomo_configs", "name", name, except)
	if taken {
		fe["name"] = "mihomo.err.config_name_taken"
	}
	return err
}

// ---- Templates --------------------------------------------------------------

func (s *Service) CreateTemplate(ctx context.Context, w access.Who, name, content, note, actor string) (id int64, err error) {
	name = strings.TrimSpace(name)
	contentErr := ValidateTemplate([]byte(content))
	err = store.Write(ctx, s.d.DB, func(tx *store.Tx) {
		fe := store.FieldErrors{}
		err := store.CheckName(ctx, tx.Tx, "routing_mihomo_templates", "name", name, 0, MaxName, fe, "name", "mihomo.err.template_name", "mihomo.err.template_name_taken")
		setContentErr(contentErr, fe)
		note = checkNote(note, fe)
		if tx.Fail(store.FieldErr(fe, err)) {
			return
		}
		now := db.At(s.d.Now())
		id = tx.Insert(`INSERT INTO routing_mihomo_templates (owner_id, name, created_at) VALUES (?, ?, ?)`, w.Member, name, now)
		if db.Unique(tx.Err, "routing_mihomo_templates.name") {
			tx.Err = store.FieldErrors{"name": "mihomo.err.template_name_taken"}
			return
		}
		insertVersion(tx, id, 1, content, note, now)
		s.rec(tx, "routing.mihomo_template_created", TemplateSubject(id), actor, map[string]any{"name": name})
	})
	return id, err
}

func (s *Service) GetTemplate(ctx context.Context, id int64, scope access.Scope) (Template, error) {
	r, err := getTemplate(ctx, s.d.DB.R, id, scope)
	return toTemplate(r), err
}

func (s *Service) ListTemplates(ctx context.Context, scope access.Scope) ([]Template, error) {
	rows, err := db.Select[templateRow](ctx, s.d.DB.R, templateSelect+` WHERE ? IN (0, t.owner_id) ORDER BY t.name`, scope)
	return store.Map(rows, toTemplate), err
}

func (s *Service) changeTemplate(ctx context.Context, id int64, scope access.Scope, fn func(w *store.Tx, t templateRow)) error {
	return store.WriteOwned(ctx, s.d.DB, scope, func(q sqlx.QueryerContext) (templateRow, int64, error) {
		t, err := getTemplate(ctx, q, id, scope)
		return t, t.OwnerID, err
	}, fn)
}

func (s *Service) SaveTemplate(ctx context.Context, id int64, scope access.Scope, name, content, note, actor string) (version int, changed bool, err error) {
	return s.SaveTemplateVersion(ctx, id, scope, 0, name, content, note, actor)
}

// SaveTemplateVersion checks the editor's version under the same lock as the save.
func (s *Service) SaveTemplateVersion(ctx context.Context, id int64, scope access.Scope, expected int, name, content, note, actor string) (int, bool, error) {
	return s.saveTemplate(ctx, id, scope, expected, name, content, note, actor, nil)
}

func (s *Service) saveTemplate(ctx context.Context, id int64, scope access.Scope, expected int, name, content, note, actor string, session *agentapi.Session) (version int, changed bool, err error) {
	name = strings.TrimSpace(name)
	contentErr := ValidateTemplate([]byte(content))
	err = s.changeTemplate(ctx, id, scope, func(w *store.Tx, t templateRow) {
		if session != nil {
			if w.Fail(s.Agent.StillOpen(ctx, w.Tx, *session)) {
				return
			}
			// A rename does not bump the YAML version. Keep even a concurrent rename.
			name = t.Name
		}
		if expected != 0 && t.Version != expected {
			w.Fail(ErrTemplateChanged)
			return
		}
		fe := store.FieldErrors{}
		err := store.CheckName(ctx, w.Tx, "routing_mihomo_templates", "name", name, id, MaxName, fe, "name", "mihomo.err.template_name", "mihomo.err.template_name_taken")
		setContentErr(contentErr, fe)
		note = checkNote(note, fe)
		cur := store.Load(&err, func() (versionRow, error) { return getVersionRow(ctx, w.Tx, id, 0) })
		if w.Fail(store.FieldErr(fe, err)) {
			return
		}
		version = cur.Number
		var changes []string
		payload := map[string]any{}
		if name != t.Name {
			w.SetCol("routing_mihomo_templates", "name", name, id)
			if db.Unique(w.Err, "routing_mihomo_templates.name") {
				w.Err = store.FieldErrors{"name": "mihomo.err.template_name_taken"}
				return
			}
			changes, payload["from"], payload["to"] = append(changes, "name"), t.Name, name
		}
		if content != cur.Content {
			version = cur.Number + 1
			insertVersion(w, id, version, content, note, db.At(s.d.Now()))
			changes, payload["version"] = append(changes, "content"), version
		}
		if len(changes) == 0 {
			return
		}
		changed = true
		if session != nil {
			w.Do(func() error { return s.Agent.AddSave(ctx, w.Tx, session.ID) })
		}
		payload["changes"] = strings.Join(changes, ", ")
		s.rec(w, "routing.mihomo_template_updated", TemplateSubject(id), actor, payload)
	})
	return version, changed, err
}

func (s *Service) RestoreTemplate(ctx context.Context, id int64, scope access.Scope, number int, actor string) (int, error) {
	var version int
	err := s.changeTemplate(ctx, id, scope, func(w *store.Tx, _ templateRow) {
		v, err := getVersionRow(ctx, w.Tx, id, number)
		if v, err = store.NotFound(v, err, ErrNoVersion); w.Fail(err) {
			return
		}
		cur, err := getVersionRow(ctx, w.Tx, id, 0)
		if w.Fail(err) {
			return
		}
		version = cur.Number
		if cur.Content == v.Content {
			return
		}
		version = cur.Number + 1
		insertVersion(w, id, version, v.Content, "restored from v"+strconv.Itoa(number), db.At(s.d.Now()))
		s.rec(w, "routing.mihomo_template_updated", TemplateSubject(id), actor, map[string]any{"changes": "content", "version": version})
	})
	return version, err
}

func (s *Service) DeleteTemplate(ctx context.Context, id int64, scope access.Scope, actor string) error {
	return s.changeTemplate(ctx, id, scope, func(w *store.Tx, t templateRow) {
		used, err := db.Exists(ctx, w.Tx, `SELECT count(*) FROM routing_mihomo_configs WHERE template_id = ?`, id)
		if w.Fail(err) || (used && w.Fail(ErrTemplateInUse)) {
			return
		}
		s.rec(w, "routing.mihomo_template_deleted", TemplateSubject(id), actor, map[string]any{"name": t.Name})
		w.DeleteByID("routing_mihomo_templates", id)
	})
}

func (s *Service) TemplateVersions(ctx context.Context, id int64) ([]Version, error) {
	rows, err := db.Select[versionRow](ctx, s.d.DB.R, `SELECT number, '' AS content, note, created_at FROM routing_mihomo_template_versions WHERE template_id = ? ORDER BY number DESC`, id)
	return store.Map(rows, func(r versionRow) Version { out := r.Version; out.CreatedAt = r.CreatedAt.Time; return out }), err
}

func (s *Service) TemplateVersion(ctx context.Context, id int64, number int) (Version, error) {
	r, err := getVersionRow(ctx, s.d.DB.R, id, number)
	r, err = store.NotFound(r, err, ErrNoVersion)
	out := r.Version
	out.CreatedAt = r.CreatedAt.Time
	return out, err
}

// ---- Per-host configs -------------------------------------------------------

func (s *Service) CreateConfig(ctx context.Context, w access.Who, n NewConfig, actor string) (id int64, err error) {
	if s.d.Links == nil {
		return 0, ErrNoLinksPort
	}
	err = store.Write(ctx, s.d.DB, func(tx *store.Tx) {
		scope := w.Scope(access.Routing)
		fe, name := store.FieldErrors{}, CleanName(n.Name)
		err := checkConfigName(ctx, tx.Tx, name, 0, fe)
		tpl, terr := getTemplate(ctx, tx.Tx, n.TemplateID, scope.Writable())
		if errors.Is(terr, ErrTemplateNotFound) {
			fe["template"] = "mihomo.err.template"
		} else if err == nil {
			err = terr
		}
		l := store.Load(&err, func() (store.List, error) {
			return store.CheckList(ctx, tx.Tx, n.ListID, scope, fe, "list", "mihomo.err.list")
		})
		canSubs := w.Grant.Can(access.Subscriptions, access.LevelOwn)
		var link subscriptions.IssuedLink
		if err == nil {
			switch cmp.Or(n.LinkMode, LinkExisting) {
			case LinkCreate:
				if !canSubs {
					fe["subscription"] = "mihomo.err.no_subs_access"
				} else if n.SubscriptionID <= 0 {
					fe["subscription"] = "mihomo.err.subscription"
				} else {
					subs, serr := s.d.Links.Subscriptions(ctx, w.Scope(access.Subscriptions).Writable())
					if serr != nil {
						err = serr
					} else {
						foundSub := false
						for _, sub := range subs {
							if sub.ID == n.SubscriptionID {
								foundSub = true
								if !sub.AllowsFormat("mihomo") {
									fe["subscription"] = "mihomo.err.format_disabled"
								}
								break
							}
						}
						if !foundSub {
							fe["subscription"] = "mihomo.err.subscription"
						}
					}
					if err == nil && len(fe) == 0 {
						link, err = s.d.Links.Issue(ctx, tx.Tx, w, cmp.Or(strings.TrimSpace(n.LinkName), name), n.SubscriptionID, actor)
						var sfe subscriptions.FieldErrors
						if errors.As(err, &sfe) {
							if k, ok := sfe["name"]; ok {
								fe["link_name"] = k
							}
							if k, ok := sfe["subscription"]; ok {
								fe["subscription"] = k
							}
							err = nil
						} else if err == nil && !link.AllowsFormat("mihomo") {
							fe["subscription"] = "mihomo.err.format_disabled"
						}
					}
				}
			default:
				if !canSubs {
					fe["link"] = "mihomo.err.no_subs_access"
				} else if n.LinkID <= 0 {
					fe["link"] = "mihomo.err.link"
				} else {
					link, err = s.d.Links.Link(ctx, n.LinkID, w.Scope(access.Subscriptions).Writable())
					if errors.Is(err, subscriptions.ErrLinkNotFound) || (err == nil && link.State == "deleted") {
						fe["link"], err = "mihomo.err.link", nil
					} else if err == nil && !link.AllowsFormat("mihomo") {
						fe["link"] = "mihomo.err.format_disabled"
					}
				}
			}
		}
		if tx.Fail(store.FieldErr(fe, err)) {
			return
		}
		tx.Do(func() error { _, _, err := s.d.Lists.EnsureRulesTokenTx(ctx, tx.Tx, l.ID, actor); return err })
		token := vault.NewToken()
		lookup, now := s.d.Vault.Lookup(token), db.At(s.d.Now())
		id = tx.Insert(`INSERT INTO routing_mihomo_configs (owner_id, name, template_id, list_id, link_id, link_name, token, token_lookup, enabled, created_at) VALUES (?, ?, ?, ?, ?, ?, X'', ?, 1, ?)`,
			w.Member, name, tpl.ID, l.ID, link.ID, link.Name, lookup, now)
		if db.Unique(tx.Err, "routing_mihomo_configs.name") {
			tx.Err = store.FieldErrors{"name": "mihomo.err.config_name_taken"}
			return
		}
		tx.Exec(`UPDATE routing_mihomo_configs SET token = ?, token_lookup = ? WHERE id = ?`, s.d.Vault.SealString(token, configTokenAAD(id)), lookup, id)
		s.rec(tx, "routing.mihomo_config_created", ConfigSubject(id), actor, map[string]any{"name": name, "template": tpl.Name, "list": l.Name, "link": link.Name})
	})
	return id, err
}

func (s *Service) GetConfig(ctx context.Context, id int64, scope access.Scope) (Config, error) {
	r, err := getConfig(ctx, s.d.DB.R, id, scope)
	return toConfig(r), err
}

func (s *Service) ListConfigs(ctx context.Context, scope access.Scope) ([]Config, error) {
	rows, err := db.Select[configRow](ctx, s.d.DB.R, configSelect+` WHERE ? IN (0, c.owner_id) ORDER BY c.name`, scope)
	return store.Map(rows, toConfig), err
}

func (s *Service) ConfigsOfTemplate(ctx context.Context, templateID int64, scope access.Scope) ([]Config, error) {
	rows, err := db.Select[configRow](ctx, s.d.DB.R, configSelect+` WHERE c.template_id = ? AND ? IN (0, c.owner_id) ORDER BY c.name`, templateID, scope)
	return store.Map(rows, toConfig), err
}

func (s *Service) ConfigURL(ctx context.Context, id int64, scope access.Scope) (string, error) {
	c, err := getConfig(ctx, s.d.DB.R, id, scope)
	blob := store.Load(&err, func() ([]byte, error) {
		return store.Get[[]byte](ctx, s.d.DB.R, ErrConfigNotFound, `SELECT token FROM routing_mihomo_configs WHERE id = ?`, id)
	})
	tok := store.Load(&err, func() (string, error) { return s.d.Vault.OpenString(blob, configTokenAAD(id)) })
	return s.base() + "/r/" + tok + "/" + c.Name + ".yaml", err
}

func (s *Service) MaskedConfigURL(name string) string {
	return s.base() + "/r/" + strings.Repeat("•", 16) + "/" + name + ".yaml"
}

func (s *Service) changeConfig(ctx context.Context, id int64, scope access.Scope, fn func(w *store.Tx, c configRow)) error {
	return store.WriteOwned(ctx, s.d.DB, scope, func(q sqlx.QueryerContext) (configRow, int64, error) {
		c, err := getConfig(ctx, q, id, scope)
		return c, c.OwnerID, err
	}, fn)
}

func (s *Service) EditConfig(ctx context.Context, id int64, w access.Who, templateID, listID, linkID int64, actor string) (changed bool, err error) {
	scope := w.Scope(access.Routing)
	err = s.changeConfig(ctx, id, scope, func(tx *store.Tx, c configRow) {
		fe := store.FieldErrors{}
		var tpl templateRow
		if templateID == c.TemplateID {
			tpl, err = getTemplate(ctx, tx.Tx, templateID, access.All)
		} else {
			tpl, err = getTemplate(ctx, tx.Tx, templateID, scope.Writable())
		}
		if errors.Is(err, ErrTemplateNotFound) {
			fe["template"], err = "mihomo.err.template", nil
		}
		var l store.List
		if err == nil && listID == c.ListID {
			l, err = store.GetList(ctx, tx.Tx, listID, access.All)
		} else if err == nil {
			l, err = store.CheckList(ctx, tx.Tx, listID, scope, fe, "list", "mihomo.err.list")
		}
		linkName := c.LinkName
		if err == nil && linkID != c.LinkID {
			if s.d.Links == nil || !w.Grant.Can(access.Subscriptions, access.LevelOwn) || linkID <= 0 {
				fe["link"] = "mihomo.err.link"
			} else if lnk, lerr := s.d.Links.Link(ctx, linkID, w.Scope(access.Subscriptions).Writable()); errors.Is(lerr, subscriptions.ErrLinkNotFound) || (lerr == nil && lnk.State == "deleted") {
				fe["link"] = "mihomo.err.link"
			} else if lerr != nil {
				err = lerr
			} else if !lnk.AllowsFormat("mihomo") {
				fe["link"] = "mihomo.err.format_disabled"
			} else {
				linkName = lnk.Name
			}
		}
		if tx.Fail(store.FieldErr(fe, err)) {
			return
		}
		var changes []string
		payload := map[string]any{}
		if tpl.ID != c.TemplateID {
			changes, payload["template_from"], payload["template"] = append(changes, "template"), c.Template, tpl.Name
		}
		if l.ID != c.ListID {
			changes, payload["from"], payload["to"] = append(changes, "list"), c.List, l.Name
			tx.Do(func() error { _, _, err := s.d.Lists.EnsureRulesTokenTx(ctx, tx.Tx, l.ID, actor); return err })
		}
		if linkID != c.LinkID {
			changes, payload["link"] = append(changes, "link"), linkName
		}
		if len(changes) == 0 {
			return
		}
		changed = true
		tx.Exec(`UPDATE routing_mihomo_configs SET template_id = ?, list_id = ?, link_id = ?, link_name = ? WHERE id = ?`, tpl.ID, l.ID, linkID, linkName, id)
		payload["changes"] = strings.Join(changes, ", ")
		s.rec(tx, "routing.mihomo_config_updated", ConfigSubject(id), actor, payload)
	})
	return changed, err
}

func (s *Service) RegenerateConfigToken(ctx context.Context, id int64, scope access.Scope, actor string) error {
	token := vault.NewToken()
	return s.changeConfig(ctx, id, scope, func(w *store.Tx, _ configRow) {
		w.Exec(`UPDATE routing_mihomo_configs SET token = ?, token_lookup = ? WHERE id = ?`, s.d.Vault.SealString(token, configTokenAAD(id)), s.d.Vault.Lookup(token), id)
		s.rec(w, "routing.mihomo_config_updated", ConfigSubject(id), actor, map[string]any{"changes": "token"})
	})
}

func (s *Service) SetConfigEnabled(ctx context.Context, id int64, scope access.Scope, enabled bool, actor string) error {
	return s.changeConfig(ctx, id, scope, func(w *store.Tx, c configRow) {
		if c.Enabled != enabled {
			w.SetCol("routing_mihomo_configs", "enabled", enabled, id)
			s.rec(w, "routing.mihomo_config_updated", ConfigSubject(id), actor, map[string]any{"changes": store.Pick(enabled, "enabled", "disabled")})
		}
	})
}

func (s *Service) DeleteConfig(ctx context.Context, id int64, scope access.Scope, actor string) error {
	return s.changeConfig(ctx, id, scope, func(w *store.Tx, c configRow) {
		s.rec(w, "routing.mihomo_config_deleted", ConfigSubject(id), actor, map[string]any{"name": c.Name, "list": c.List})
		w.DeleteByID("routing_mihomo_configs", id)
	})
}

func (s *Service) LinkInfo(ctx context.Context, linkID int64) (subscriptions.IssuedLink, bool, error) {
	if s.d.Links == nil || linkID <= 0 {
		return subscriptions.IssuedLink{}, false, nil
	}
	l, err := s.d.Links.Link(ctx, linkID, access.All)
	if errors.Is(err, subscriptions.ErrLinkNotFound) {
		return subscriptions.IssuedLink{}, false, nil
	}
	return l, err == nil, err
}

func (s *Service) OutputConfig(ctx context.Context, id int64, scope access.Scope, masked bool) ([]byte, error) {
	r, err := getConfig(ctx, s.d.DB.R, id, scope)
	if err != nil {
		return nil, err
	}
	return s.renderConfigRow(ctx, r, masked)
}

func (s *Service) renderConfigRow(ctx context.Context, r configRow, masked bool) ([]byte, error) {
	ver, err := getVersionRow(ctx, s.d.DB.R, r.TemplateID, 0)
	if err != nil {
		return nil, err
	}
	var proxyURL, rulesTxtURL, rulesYAMLURL string
	if masked {
		proxyURL = s.base() + "/s/" + strings.Repeat("•", 16) + "?format=mihomo"
		rulesTxtURL, rulesYAMLURL = s.d.Lists.MaskedRulesURLs()
	} else {
		if s.d.Links == nil {
			return nil, ErrMissingUpstream
		}
		lnk, err := s.d.Links.Link(ctx, r.LinkID, access.All)
		if errors.Is(err, subscriptions.ErrLinkNotFound) || (err == nil && (lnk.State == "deleted" || lnk.URL == "" || !lnk.AllowsFormat("mihomo"))) {
			return nil, ErrMissingUpstream
		}
		if err != nil {
			return nil, err
		}
		var ok bool
		rulesTxtURL, rulesYAMLURL, ok, err = s.d.Lists.RulesURLs(ctx, r.ListID, access.All)
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, ErrMissingUpstream
		}
		proxyURL = lnk.URL + "?format=mihomo"
	}
	return RenderConfig(ver.Content, proxyURL, rulesTxtURL, rulesYAMLURL, s.proxierHost()), nil
}

// ---- Public endpoints -------------------------------------------------------

// ServeRules handles GET/HEAD /r/:token/rules.txt and /r/:token/rules.yaml.
// Pure read with strong ETag + 304 Not Modified and zero database writes.
func (s *Service) ServeRules(c *echo.Context) error {
	ctx, token, file := c.Request().Context(), c.Param("token"), c.Param("file")
	if !tokenShape.MatchString(token) || (file != "rules.txt" && file != "rules.yaml") {
		return echo.ErrNotFound
	}
	l, err := s.d.Lists.ByRulesToken(ctx, token)
	if errors.Is(err, lists.ErrNotFound) {
		return echo.ErrNotFound
	}
	if err != nil {
		return err
	}
	v, err := s.d.Lists.View(ctx, l.ID, nil)
	if err != nil {
		return err
	}
	pruned := own.Prune(v.Result)
	var body []byte
	var ct string
	if file == "rules.yaml" {
		body, ct = RenderRulesYAML(v.List.Name, pruned), "text/yaml; charset=utf-8"
	} else {
		body, ct = RenderRulesText(v.List.Name, pruned), "text/plain; charset=utf-8"
	}
	etag := ETag(body)
	c.Response().Header().Set("ETag", etag)
	if matchesETag(c.Request().Header.Get("If-None-Match"), etag) {
		return c.NoContent(http.StatusNotModified)
	}
	if c.Request().Method == http.MethodHead {
		c.Response().Header().Set("Content-Type", ct)
		return c.NoContent(http.StatusOK)
	}
	return c.Blob(http.StatusOK, ct, body)
}

// ServeConfig handles GET/HEAD /r/:token/{name}.yaml for per-host Mihomo configs.
func (s *Service) ServeConfig(c *echo.Context) error {
	ctx, token := c.Request().Context(), c.Param("token")
	if !tokenShape.MatchString(token) {
		return echo.ErrNotFound
	}
	r, err := db.Get[configRow](ctx, s.d.DB.R, configSelect+` WHERE c.token_lookup = ?`, s.d.Vault.Lookup(token))
	if errors.Is(err, store.ErrNotFound) || (err == nil && (!r.Enabled || c.Param("file") != r.Name+".yaml")) {
		return echo.ErrNotFound
	}
	if err != nil {
		return err
	}
	body, err := s.renderConfigRow(ctx, r, false)
	if errors.Is(err, ErrMissingUpstream) {
		return echo.ErrNotFound
	}
	if err != nil {
		return err
	}
	const ct = "text/yaml; charset=utf-8"
	if c.Request().Method == http.MethodHead {
		c.Response().Header().Set("Content-Type", ct)
		return c.NoContent(http.StatusOK)
	}
	ua := []rune(c.Request().UserAgent())
	at, uas := db.At(s.d.Now()), string(ua[:min(len(ua), MaxUA)])
	if err := store.Write(ctx, s.d.DB, func(w *store.Tx) {
		w.Exec(`UPDATE routing_mihomo_configs SET last_fetch_at = ?, last_fetch_ua = ? WHERE id = ?`, at, uas, r.ID)
	}); err != nil {
		s.d.Log.Error("routing: record a Mihomo config fetch", "config", r.ID, "error", err)
	}
	return c.Blob(http.StatusOK, ct, body)
}

// ---- Pure validation and rendering ------------------------------------------

func ValidateTemplate(content []byte) error {
	switch {
	case len(content) > MaxTemplate:
		return ErrTooBig
	case !utf8.Valid(content):
		return ErrNotUTF8
	case strings.TrimSpace(string(content)) == "":
		return ErrBadYAML
	}
	dec := yaml.NewDecoder(bytes.NewReader(content))
	var doc map[string]any
	if err := dec.Decode(&doc); err != nil || len(doc) == 0 {
		return ErrBadYAML
	}
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return ErrBadYAML
	}
	return nil
}

func cleanComment(s string) string {
	return strings.TrimSpace(strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || r == '\u2028' || r == '\u2029' {
			return ' '
		}
		return r
	}, s))
}

func RenderRulesText(listName string, pruned own.Result) []byte {
	var b strings.Builder
	b.Grow(64 + 32*pruned.Count())
	b.WriteString(`# Services from routing list "` + cleanComment(listName) + `", by Proxier` + "\n")
	for _, o := range pruned.Services {
		if o.Count() == 0 {
			continue
		}
		b.WriteString("# " + cleanComment(o.Tag) + "\n")
		for _, n := range o.Suffix {
			b.WriteString("+." + n + "\n")
		}
		for _, n := range o.Exact {
			b.WriteString(n + "\n")
		}
	}
	return []byte(b.String())
}

func RenderRulesYAML(listName string, pruned own.Result) []byte {
	var b strings.Builder
	b.Grow(64 + 36*pruned.Count())
	b.WriteString(`# Services from routing list "` + cleanComment(listName) + `", by Proxier` + "\n")
	if pruned.Count() == 0 {
		b.WriteString("payload: []\n")
		return []byte(b.String())
	}
	b.WriteString("payload:\n")
	for _, o := range pruned.Services {
		for _, n := range o.Suffix {
			b.WriteString("  - '+." + n + "'\n")
		}
		for _, n := range o.Exact {
			b.WriteString("  - '" + n + "'\n")
		}
	}
	return []byte(b.String())
}

func RenderConfig(template, proxyURL, rulesTextURL, rulesYAMLURL, proxierHost string) []byte {
	r := strings.NewReplacer(
		PlaceholderProxyURL, proxyURL,
		PlaceholderRulesURL, rulesTextURL,
		PlaceholderRulesYAMLURL, rulesYAMLURL,
		PlaceholderProxierHost, proxierHost,
	)
	return []byte(r.Replace(template))
}

func ETag(body []byte) string {
	sum := sha256.Sum256(body)
	return `"` + hex.EncodeToString(sum[:16]) + `"`
}

func matchesETag(header, etag string) bool {
	if header = strings.TrimSpace(header); header == "" {
		return false
	}
	if header == "*" {
		return true
	}
	for _, part := range strings.Split(header, ",") {
		tag := strings.TrimPrefix(strings.TrimSpace(part), "W/")
		if tag == etag {
			return true
		}
	}
	return false
}
