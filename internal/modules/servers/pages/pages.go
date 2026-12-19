// Package pages holds the servers module's admin pages. A page builds its
// layout data with web.Routes.Shell and renders with web.Render.
package pages

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/a-h/templ"
	"github.com/labstack/echo/v5"
	"github.com/tikhonp/proxier/internal/modules/servers/agent"
	"github.com/tikhonp/proxier/internal/modules/servers/aicheck"
	"github.com/tikhonp/proxier/internal/modules/servers/country"
	"github.com/tikhonp/proxier/internal/modules/servers/deploy"
	"github.com/tikhonp/proxier/internal/modules/servers/dns"
	"github.com/tikhonp/proxier/internal/modules/servers/dns/cloudflare"
	"github.com/tikhonp/proxier/internal/modules/servers/finding"
	"github.com/tikhonp/proxier/internal/modules/servers/health"
	"github.com/tikhonp/proxier/internal/modules/servers/ipchange"
	"github.com/tikhonp/proxier/internal/modules/servers/manifest"
	"github.com/tikhonp/proxier/internal/modules/servers/provision"
	"github.com/tikhonp/proxier/internal/modules/servers/retire"
	"github.com/tikhonp/proxier/internal/modules/servers/stats"
	"github.com/tikhonp/proxier/internal/modules/servers/store"
	"github.com/tikhonp/proxier/internal/modules/servers/templates"
	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/agentapi"
	"github.com/tikhonp/proxier/internal/platform/i18n"
	"github.com/tikhonp/proxier/internal/platform/jobs"
	"github.com/tikhonp/proxier/internal/platform/settings"
	"github.com/tikhonp/proxier/internal/platform/ui"
	"github.com/tikhonp/proxier/internal/platform/vault"
	"github.com/tikhonp/proxier/internal/platform/web"
)

// UsageReader names the subscriptions and links that serve a server.
type UsageReader interface {
	Usage(ctx context.Context, serverID int64) (subscriptions []string, links int, err error)
}

// DashboardView and its row types feed the servers area on the dashboard.
type (
	DashRow struct {
		ID                                   int64
		Name, Flag, Kind, Word, Reason, Note string
	}
	DashRank struct {
		ID          int64
		Name, Value string
	}
	DashCheck struct {
		Label, Href string
		Done        bool
	}
	DashboardView struct {
		Total                       int
		Counts, Health              map[string]int
		Home, HomeSince             string
		Failed, NotHealthy, Updates []DashRow
		TopDisk, TopTraffic         []DashRank
		Checklist                   []DashCheck
	}
)

// DashboardServers is the body of the servers area on the dashboard.
func DashboardServers(v DashboardView) templ.Component { return dashboardServers(v) }

// Deps is what the pages need.
type Deps struct {
	Store            *store.Store
	Templates        *templates.Service
	Log              *slog.Logger
	Settings         *settings.Store
	DNS              dns.Driver
	CloudflareClient func(token string) *cloudflare.Client
	Vault            *vault.Vault
	Jobs             *jobs.System
	Provision        *provision.Service
	Deploy           *deploy.Service
	Health           *health.Service
	AI               *aicheck.Service
	Stats            *stats.Service
	Retire           *retire.Service
	IPChange         *ipchange.Service
	Agent            *agent.Service
	Usage            func() UsageReader
}

type handler struct {
	Deps
	forms         agentapi.Forms
	shell         func(c *echo.Context, title, path string) ui.Shell
	SettingsPages func() []ui.SettingsPage
}

// Register adds the module's routes.
func Register(r web.Routes, d Deps) {
	h := &handler{Deps: d, shell: r.Shell, SettingsPages: r.SettingsPages}

	set := r.Area(access.Settings).Manage
	set.GET("/settings/servers", func(c *echo.Context) error { return h.renderServersSettings(c, http.StatusOK, nil, nil) })
	set.POST("/settings/servers", h.saveServersSettings)
	cf := set.Group("/settings/integrations/cloudflare")
	cf.GET("", h.cloudflarePage)
	cf.POST("/token", h.cloudflareToken)
	cf.POST("/zones", h.cloudflareZones)
	cf.POST("/test", h.cloudflareTest)

	srv := r.Area(access.Servers)
	srv.View.GET("/servers", h.serversList)
	m := srv.Manage

	tpl := m.Group("/templates")
	tpl.GET("", h.templatesList)
	tpl.GET("/new", func(c *echo.Context) error { return h.renderNewTpl(c, http.StatusOK, newTemplateView{}) })
	tpl.POST("", h.templateCreate)
	tpl.GET("/import", func(c *echo.Context) error {
		return h.renderImport(c, http.StatusOK, importView{Into: c.QueryParam("into"), Source: c.QueryParam("source")})
	})
	tpl.POST("/import", h.importDo)
	tpl.GET("/:id", h.tpl(func(c *echo.Context, id int64) error {
		return h.renderTemplate(c, http.StatusOK, id, templateView{Saved: c.QueryParam("saved"), Version: web.QueryInt(c, "v")})
	}))
	tpl.POST("/:id", h.tpl(h.templateUpdate))
	tpl.POST("/:id/archive", h.tpl(func(c *echo.Context, id int64) error { return h.archive(c, id, true) }))
	tpl.POST("/:id/unarchive", h.tpl(func(c *echo.Context, id int64) error { return h.archive(c, id, false) }))
	tpl.POST("/:id/delete", h.tpl(h.templateDelete))
	tpl.GET("/:id/versions/:n", h.tplVer(h.versionView))
	tpl.POST("/:id/versions/:n/default", h.tplVer(h.versionDefault))
	tpl.POST("/:id/versions/:n/draft", h.tplVer(h.versionDraft))
	tpl.GET("/:id/versions/:n/export", h.tplVer(h.versionExport))
	tpl.GET("/:id/diff", h.tpl(h.diffPage))
	tpl.GET("/:id/edit", h.tpl(h.editor))
	tpl.POST("/:id/draft", h.tpl(h.draftSave))
	tpl.POST("/:id/draft/upload", h.tpl(h.draftUpload))
	tpl.POST("/:id/draft/validate", h.tpl(h.draftValidate))
	tpl.POST("/:id/draft/preview", h.tpl(h.draftPreview))
	tpl.POST("/:id/draft/discard", h.tpl(h.draftDiscard))
	tpl.GET("/:id/publish", h.tpl(h.publishPage))
	tpl.POST("/:id/publish", h.tpl(h.publishDo))
	tpl.GET("/:id/agent", h.tpl(h.agentForm))
	tpl.POST("/:id/agent", h.tpl(h.agentOpen))
	tpl.POST("/:id/agent/:sid/revoke", h.tpl(h.agentRevoke))
	tpl.GET("/:id/draft/revision", h.tpl(h.draftRevision))

	srvs := m.Group("/servers")
	srvs.GET("/new", h.newServer)
	srvs.POST("/new/summary", h.newSummary)
	srvs.POST("", h.createServer)
	srvs.POST("/bulk/checks", h.bulkChecks)
	srvs.POST("/bulk/pause", h.bulkPause)
	srvs.GET("/ai", h.aiRanking)
	srvs.POST("/rollout/plan", func(c *echo.Context) error { return h.renderRolloutPlan(c, http.StatusOK, nil) })
	srvs.POST("/rollout", h.rolloutStart)
	srvs.GET("/rollouts/:id", h.rolloutPage)
	srvs.POST("/rollouts/:id/stop", h.rolloutStop)

	sid := srvs.Group("/:id")
	sid.GET("", h.srv(srvAny, h.serverPage))
	sid.GET("/endpoints/:key/uri", h.srv(srvAny, h.endpointURI))
	sid.GET("/endpoints/:key/qr", h.srv(srvAny, h.endpointQR))
	sid.GET("/stack", h.srv(srvAny, h.stackTab))
	sid.GET("/stack/files/:deployment/*", h.srv(srvNotRetired, h.stackFile))
	sid.GET("/stack/diff/:deployment", h.srv(srvNotRetired, h.stackDiff))
	sid.GET("/health", h.srv(srvAny, h.healthTab))
	sid.GET("/stats", h.srv(srvAny, h.statsTab))
	sid.GET("/retire", h.srv(srvAny, h.retirePage))
	sid.POST("/retire", h.srv(srvAny, h.retirePost))
	sid.POST("/retire/retry", h.srv(srvAny, h.retireRetry))
	sid.GET("/retry", h.srv(srvOperable, h.retryForm))
	sid.POST("/retry", h.srv(srvOperable, h.retry))
	sid.POST("/activate", h.srv(srvOperable, h.activate))
	sid.POST("/cancel", h.srv(srvOperable, h.cancelProvisioning))
	sid.POST("/notes", h.srv(srvOperable, h.saveNotes))
	sid.GET("/redeploy", h.srv(srvActive, func(c *echo.Context, s store.Server) error {
		return h.renderPlan(c, http.StatusOK, s, "redeploy", deploy.Target{Kind: deploy.KindRedeploy, Force: c.QueryParam("force") == "1"}, nil)
	}))
	sid.GET("/upgrade", h.srv(srvActive, h.upgradePlan))
	sid.GET("/params", h.srv(srvActive, func(c *echo.Context, s store.Server) error {
		return h.renderPlan(c, http.StatusOK, s, "params", deploy.Target{Kind: deploy.KindParams}, nil)
	}))
	sid.POST("/plan", h.srv(srvActive, h.planPost))
	sid.POST("/apply", h.srv(srvActive, h.applyPost))
	sid.GET("/rollback", h.srv(srvActive, h.rollbackPlan))
	sid.POST("/restart", h.srv(srvOperable, h.opHandler(h.Deploy.Restart)))
	sid.POST("/images", h.srv(srvOperable, h.opHandler(h.Deploy.UpdateImages)))
	sid.POST("/reboot", h.srv(srvOperable, h.opHandler(h.Deploy.Reboot)))
	sid.POST("/logs", h.srv(srvOperable, h.opLogs))
	sid.GET("/rotate", h.srv(srvActive, h.rotatePage))
	sid.POST("/rotate", h.srv(srvActive, h.rotatePost))
	sid.POST("/checks/run", h.srv(srvOperable, h.runChecks))
	sid.GET("/pause", h.srv(srvActive, h.pauseForm))
	sid.POST("/pause", h.srv(srvActive, h.pause))
	sid.POST("/resume", h.srv(srvOperable, h.resume))
	sid.POST("/ai/run", h.srv(srvActive, h.runAI))
	sid.GET("/ip", h.srv(srvActive, h.ipPage))
	sid.POST("/ip", h.srv(srvActive, h.ipPost))
	sid.POST("/previous/:pid/forget", h.srv(srvOperable, h.forgetPrevious))
	sid.GET("/addresses", h.srv(srvActive, h.addressesPage))
	sid.POST("/addresses", h.srv(srvActive, h.addressesPost))
	sid.POST("/addresses/:aid/delete", h.srv(srvActive, h.addressDelete))
}

// ---- route wrappers & guards ------------------------------------------------

type srvMode uint8

const (
	srvAny srvMode = iota
	srvNotRetired
	srvOperable
	srvActive
)

func notFound(err error) error { return web.NotFound(err, store.ErrNotFound) }

func (h *handler) srv(mode srvMode, fn func(*echo.Context, store.Server) error) echo.HandlerFunc {
	return func(c *echo.Context) error {
		id, err := web.ParamID(c, "id")
		if err != nil {
			return err
		}
		s, err := store.GetServer(c.Request().Context(), h.Store.DB.R, id)
		if err != nil {
			return notFound(err)
		}
		switch {
		case mode == srvNotRetired && s.State == "retired":
			return echo.NewHTTPError(http.StatusConflict, "the server is retired")
		case mode == srvOperable && (s.State == "retired" || s.Retiring()):
			return echo.NewHTTPError(http.StatusConflict, "the server is retired or being retired")
		case mode == srvActive && (s.State != "active" || s.Retiring()):
			return echo.NewHTTPError(http.StatusConflict, "the server is not active")
		}
		return fn(c, s)
	}
}

func (h *handler) tpl(fn func(*echo.Context, int64) error) echo.HandlerFunc {
	return func(c *echo.Context) error {
		id, err := web.ParamID(c, "id")
		if err != nil {
			return err
		}
		return fn(c, id)
	}
}

func (h *handler) tplVer(fn func(*echo.Context, int64, int) error) echo.HandlerFunc {
	return h.tpl(func(c *echo.Context, id int64) error {
		n, err := web.ParamInt(c, "n")
		if err != nil {
			return err
		}
		return fn(c, id, n)
	})
}

// ---- shared helpers ---------------------------------------------------------

func pick[T any](cond bool, a, b T) T {
	if cond {
		return a
	}
	return b
}

func (h *handler) settingsPages() []ui.SettingsPage {
	if h.SettingsPages == nil {
		return nil
	}
	return h.SettingsPages()
}

func (h *handler) usage(ctx context.Context, serverID int64) ([]string, int, bool, error) {
	if h.Usage == nil || h.Usage() == nil {
		return nil, 0, false, nil
	}
	subs, links, err := h.Usage().Usage(ctx, serverID)
	return subs, links, true, err
}

func (h *handler) serverMap(ctx context.Context) (map[int64]store.Server, error) {
	all, err := store.ListServers(ctx, h.Store.DB.R)
	if err != nil {
		return nil, err
	}
	m := make(map[int64]store.Server, len(all))
	for _, s := range all {
		m[s.ID] = s
	}
	return m, nil
}

func storeFieldErrors(c *echo.Context, err error) (map[string]string, bool) {
	var fe store.FieldErrors
	if !errors.As(err, &fe) {
		return nil, false
	}
	return web.TranslateErrors(c.Request().Context(), fe), true
}

func translateMsgs(ctx context.Context, fe provision.FieldErrors) map[string]string {
	out := make(map[string]string, len(fe))
	for k, m := range fe {
		out[k] = i18n.T(ctx, m.Key, m.Args)
	}
	return out
}

func unmarshalJSON[T any](raw string) (v T) { _ = json.Unmarshal([]byte(raw), &v); return v }

func firstFile(rows []ui.TreeRow) string {
	for _, r := range rows {
		if !r.Dir {
			return r.Path
		}
	}
	return ""
}

var (
	healthKinds  = map[string]string{"healthy": "ok", "degraded": "look", "blocked": "blocked", "down": "broken", "unknown": "unknown", "paused": "paused"}
	stateKinds   = map[string]string{"provisioning": "running", "failed": "broken", "retired": "gone"}
	stateOrder   = []string{"active", "provisioning", "failed", "retired"}
	chartRanges  = []string{"24h", "7d", "30d"}
	pauseChoices = []struct{ val, key string }{
		{"1h", "health.pause.1h"}, {"6h", "health.pause.6h"},
		{"24h", "health.pause.24h"}, {"resume", "health.pause.until_resumed"},
	}
)

func healthKind(state string) string { return healthKinds[state] }
func overviewBandKind(k string) string {
	return cmp.Or(map[string]string{"broken": "love", "blocked": "iris", "look": "gold"}[k], "pine")
}
func countryName(ctx context.Context, cc string) string {
	return country.Name(cc, string(i18n.From(ctx).Lang))
}

func stateKind(ctx context.Context, s store.Server) (string, string) {
	if s.Retiring() {
		return "running", i18n.T(ctx, "servers.state.retiring")
	}
	if s.State == "active" {
		st := cmp.Or(s.Health, "unknown")
		return healthKind(st), i18n.T(ctx, "servers.health."+st)
	}
	return stateKinds[s.State], i18n.T(ctx, "servers.state."+s.State)
}

func parsePause(v string) (time.Duration, bool, bool) {
	if d, ok := map[string]time.Duration{"1h": time.Hour, "6h": 6 * time.Hour, "24h": 24 * time.Hour}[v]; ok {
		return d, false, true
	}
	return 0, v == "resume", v == "resume"
}

func buildDiffView(ctx context.Context, a, b map[string][]byte, split bool) (ui.DiffView, int) {
	dv, unchanged := ui.DiffView{Split: split}, 0
	for _, d := range templates.Diff(a, b) {
		if d.Change == templates.Unchanged {
			unchanged++
			continue
		}
		f := ui.DiffFile{Path: d.Path, Change: d.Change, Hunks: ui.ParseUnified(d.Unified)}
		if d.Binary {
			f.Note = i18n.T(ctx, "templates.diff.binary", i18n.Args{"old": d.OldSize, "new": d.NewSize})
		}
		dv.Files = append(dv.Files, f)
	}
	return dv, unchanged
}

func rangeChips(ctx context.Context, base, current string) []ui.Chip {
	chips := make([]ui.Chip, 0, len(chartRanges))
	for _, r := range chartRanges {
		chips = append(chips, ui.Chip{Label: i18n.T(ctx, "health.range."+r), Href: base + "?range=" + r, On: r == current})
	}
	return chips
}

func timeAxis(loc *i18n.Localizer, from, to time.Time, short bool) []string {
	layout, axis := pick(short, "15:04", "2 Jan"), make([]string, 5)
	for i := range axis {
		axis[i] = from.Add(to.Sub(from) * time.Duration(i) / 4).In(loc.TZ).Format(layout)
	}
	return axis
}

func (h *handler) loadManifest(ctx context.Context, tplID int64, ver int) (*manifest.Manifest, error) {
	v, err := h.Templates.Version(ctx, tplID, ver)
	if err != nil {
		return nil, notFound(err)
	}
	m, fs := manifest.Parse(v.Files[manifest.Name])
	if m == nil || !(finding.Report{Findings: fs}).OK() {
		return nil, nil
	}
	return m, nil
}

func paramFieldFrom(name string, p manifest.Parameter) paramField {
	return paramField{Name: name, Label: p.Label, Type: p.Type, Help: p.Help, Required: p.Required, Secret: p.Secret, Options: p.Options}
}

func versionOptions(ctx context.Context, vers []templates.VersionInfo, current int) []ui.FilterOption {
	out := make([]ui.FilterOption, 0, len(vers))
	for _, ver := range vers {
		label := vlabel(ver.Number)
		if ver.Default {
			label += " · " + i18n.T(ctx, "servers.new.default")
		}
		if current > 0 && ver.Number == current {
			label += " · " + i18n.T(ctx, "servers.plan.current")
		}
		out = append(out, ui.FilterOption{Value: itoa(ver.Number), Label: label})
	}
	return out
}

func serverStates(ctx context.Context, by map[string]int) string {
	var parts []string
	for _, st := range stateOrder {
		if n := by[st]; n > 0 {
			parts = append(parts, itoa(n)+" "+i18n.T(ctx, "templates.state."+st))
		}
	}
	return strings.Join(parts, ", ")
}

func serversByVersion(ctx context.Context, by map[int]map[string]int) string {
	if len(by) == 0 {
		return i18n.T(ctx, "templates.servers.none")
	}
	nums := make([]int, 0, len(by))
	for n := range by {
		nums = append(nums, n)
	}
	sort.Sort(sort.Reverse(sort.IntSlice(nums)))
	parts := make([]string, 0, len(nums))
	for _, n := range nums {
		parts = append(parts, fmt.Sprintf("v%d · %s", n, serverStates(ctx, by[n])))
	}
	return strings.Join(parts, "   ")
}

func draftBasedOn(ctx context.Context, basedOn int) string {
	return pick(basedOn == 0, i18n.T(ctx, "templates.draft.new"), i18n.T(ctx, "templates.draft.based", i18n.Args{"v": basedOn}))
}

func sourceText(ctx context.Context, s templates.Source) string {
	switch s.Kind {
	case "zip":
		return i18n.T(ctx, "templates.source.zip", i18n.Args{"name": s.Name})
	case "git":
		p := s.URL + pick(s.Path != "", " ("+s.Path+")", "")
		return i18n.T(ctx, "templates.source.git", i18n.Args{"url": p, "ref": s.Ref, "commit": s.Commit[:min(len(s.Commit), 8)]})
	case "version":
		return i18n.T(ctx, "templates.source.version", i18n.Args{"v": s.Version})
	}
	return ""
}

func sortedPaths(files map[string][]byte) []string {
	out := make([]string, 0, len(files))
	for p := range files {
		out = append(out, p)
	}
	sort.Slice(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if (a == manifest.Name) != (b == manifest.Name) {
			return a == manifest.Name
		}
		return cmp.Or(cmp.Compare(strings.ToLower(a), strings.ToLower(b)), cmp.Compare(a, b)) < 0
	})
	return out
}

func isBinary(b []byte) bool               { return !utf8.Valid(b) || bytes.IndexByte(b, 0) >= 0 }
func itoa(n int) string                    { return strconv.Itoa(n) }
func i64(n int64) string                   { return strconv.FormatInt(n, 10) }
func vlabel(n int) string                  { return "v" + strconv.Itoa(n) }
func tplHref(id int64) string              { return "/templates/" + i64(id) }
func actionHref(id int64, r string) string { return "/templates/" + i64(id) + r }
func serverHref(id int64) string           { return "/servers/" + i64(id) }
func depthClass(d int) string              { return "d" + itoa(min(d, 8)) }
func sevClass(sev string) string           { return pick(sev == "error", "st-broken", "st-look") }
func findingWhere(p string, line int) string {
	return pick(p != "" && line > 0, p+":"+itoa(line), p)
}

func crumbsOf(rootLabel, rootHref, midLabel, midHref, last string) []ui.Crumb {
	c := []ui.Crumb{{Label: rootLabel, Href: rootHref}}
	if last == "" {
		return append(c, ui.Crumb{Label: midLabel})
	}
	return append(c, ui.Crumb{Label: midLabel, Href: midHref}, ui.Crumb{Label: last})
}

func tplCrumbs(ctx context.Context, id int64, name, last string) []ui.Crumb {
	return crumbsOf(i18n.T(ctx, "templates.title"), "/templates", name, tplHref(id), last)
}

func serverCrumbs(ctx context.Context, s store.Server, last string) []ui.Crumb {
	return crumbsOf(i18n.T(ctx, "servers.title"), "/servers", s.Name, serverHref(s.ID), last)
}

func redraftAction(ctx context.Context, t templates.Info, ver int, id string, kind ui.ActionKind, small bool) ui.Action {
	a := ui.Action{ID: id, Label: "templates.redraft", Method: "POST", Href: actionHref(t.ID, "/versions/"+itoa(ver)+"/draft"), Kind: kind, Small: small}
	if t.HasDraft {
		a.Confirm = &ui.Confirm{
			Strength: 2, Title: i18n.T(ctx, "templates.redraft.title", i18n.Args{"v": ver}), Body: i18n.T(ctx, "templates.redraft.body"),
			Consequences: []string{i18n.T(ctx, "templates.redraft.lose"), i18n.T(ctx, "templates.redraft.next", i18n.Args{"n": t.Latest + 1})},
		}
	}
	return a
}
