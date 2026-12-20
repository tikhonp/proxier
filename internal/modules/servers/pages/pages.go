// Package pages holds the servers module's admin pages.
package pages

import (
	"bytes"
	"cmp"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"mime/multipart"
	"net/http"
	"net/url"
	"path"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/a-h/templ"
	"github.com/labstack/echo/v5"
	"github.com/tikhonp/proxier/internal/modules/servers/agent"
	"github.com/tikhonp/proxier/internal/modules/servers/aicheck"
	"github.com/tikhonp/proxier/internal/modules/servers/conf"
	"github.com/tikhonp/proxier/internal/modules/servers/country"
	"github.com/tikhonp/proxier/internal/modules/servers/deploy"
	"github.com/tikhonp/proxier/internal/modules/servers/dns"
	"github.com/tikhonp/proxier/internal/modules/servers/dns/cloudflare"
	"github.com/tikhonp/proxier/internal/modules/servers/finding"
	"github.com/tikhonp/proxier/internal/modules/servers/health"
	"github.com/tikhonp/proxier/internal/modules/servers/ipchange"
	"github.com/tikhonp/proxier/internal/modules/servers/manifest"
	"github.com/tikhonp/proxier/internal/modules/servers/provision"
	"github.com/tikhonp/proxier/internal/modules/servers/render"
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

type (
	A   = i18n.Args
	cx  = context.Context
	ec  = *echo.Context
	srv = store.Server
)

var (
	T, TN        = i18n.T, i18n.N
	healthKinds  = map[string]string{"healthy": "ok", "degraded": "look", "blocked": "blocked", "down": "broken", "unknown": "unknown", "paused": "paused"}
	stateKinds   = map[string]string{"provisioning": "running", "failed": "broken", "retired": "gone"}
	stateOrder   = []string{"active", "provisioning", "failed", "retired"}
	pauseChoices = [][2]string{{"1h", "health.pause.1h"}, {"6h", "health.pause.6h"}, {"24h", "health.pause.24h"}, {"resume", "health.pause.until_resumed"}}
	importErrs   = []errKeyPair{
		{templates.ErrNotZip, "templates.err.not_zip"}, {templates.ErrManifestNotFound, "templates.err.no_manifest"},
		{templates.ErrUnsafePath, "templates.err.unsafe"}, {templates.ErrTooLarge, "templates.err.zip_large"},
		{templates.ErrTooManyFiles, "templates.err.too_many"}, {templates.ErrGitURL, "templates.err.git_url"},
		{templates.ErrGitRefNotFound, "templates.err.git_ref"}, {templates.ErrGitPathNotFound, "templates.err.git_path"},
		{templates.ErrGitTooLarge, "templates.err.git_large"},
	}
	agentErrs = []errKeyPair{
		{agent.ErrNoProblem, "agent.err.problem"}, {agent.ErrBadAgent, "agent.err.agent"},
		{agent.ErrBadJob, "agent.err.job"}, {agent.ErrBadServer, "agent.err.server"},
	}
)

// UsageReader names the subscriptions and links that serve a server.
type UsageReader interface {
	Usage(ctx context.Context, serverID int64) (subscriptions []string, links int, err error)
}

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
	Deps struct {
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
	handler struct {
		Deps
		forms         agentapi.Forms
		shell         func(c ec, title, path string) ui.Shell
		SettingsPages func() []ui.SettingsPage
	}
	errKeyPair struct {
		err error
		key string
	}
	errBail struct{ err error }
	srvMode uint8
	cfView  struct {
		TokenSet                 bool
		Allowed                  []string
		Listed                   []cloudflare.Zone
		ListErr, TokenErr, Saved string
	}
	newTemplateView struct {
		Name, Slug, Description string
		Errs                    map[string]string
	}
	templateView struct {
		T                        templates.Info
		Versions                 []templates.VersionInfo
		DraftFiles, DraftChanged int
		HasDraftSummary          bool
		Saved, Error             string
		InUse, Submitted         bool
		Details                  newTemplateView
		Outdated                 []srv
		Agent                    *ui.AgentBandView
	}
	versionView struct {
		T        templates.Info
		V        templates.Version
		Previous int
		File     string
		Paths    []string
		Lines    []ui.CodeLine
		Binary   bool
	}
	diffPageView struct {
		T               templates.Info
		Versions        []templates.VersionInfo
		A, B, Unchanged int
		Split           bool
		Diff            ui.DiffView
	}
	importView struct {
		Targets                                         []templates.Summary
		Source, Into, Name, Slug, URL, Ref, Path, Error string
		Confirm                                         bool
		Errs                                            map[string]string
	}
	edFile struct {
		Path, Text, B64 string
		Binary          bool
		Size            int
	}
	editorView struct {
		templates.Draft
		T                      templates.Info
		EdFiles                []edFile
		Rows                   []ui.TreeRow
		Active, Error, Message string
		Saved, Stale           bool
		Servers                []store.ServerRef
		Agent                  *ui.AgentBandView
	}
	agentCtxView struct {
		Servers      []store.ServerRef
		Failed       []agent.FailedJob
		Report, Diff bool
		Job          int64
		Picked       map[int64]bool
	}
)

const (
	srvAny srvMode = iota
	srvNotRetired
	srvOperable
	srvActive
)

// DashboardServers is the body of the servers area on the dashboard.
func DashboardServers(v DashboardView) templ.Component { return dashboardServers(v) }

// HumanBytes writes a size with a binary unit.
func HumanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit && exp < 4; m /= unit {
		div, exp = div*unit, exp+1
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTP"[exp])
}

// Register adds the module's routes.
func Register(r web.Routes, d Deps) {
	h := &handler{Deps: d, shell: r.Shell, SettingsPages: r.SettingsPages}
	set := r.Area(access.Settings).Manage
	web.RegisterSettingsSection(set, web.SettingsSectionConfig{Store: h.Settings, Routes: r, Section: "servers", Slug: "servers", TitleKey: "settings.servers", NoteKey: "servers.settings.note", Alert: h.patternAlert})
	cf := set.Group("/settings/integrations/cloudflare", catchBail)
	cf.GET("", h.cloudflarePage)
	cf.POST("/token", h.cloudflareToken)
	cf.POST("/zones", h.cloudflareZones)
	cf.POST("/test", h.cloudflareTest)

	sArea := r.Area(access.Servers)
	sArea.View.GET("/servers", catchBail(h.serversList))
	m := sArea.Manage

	tpl := m.Group("/templates", catchBail)
	tpl.GET("", h.templatesList)
	tpl.GET("/new", func(c ec) error { return h.renderNewTpl(c, 200, nil) })
	tpl.POST("", h.templateCreate)
	tpl.GET("/import", func(c ec) error { return h.renderImport(c, 200, nil) })
	tpl.POST("/import", h.importDo)
	for _, rt := range []struct {
		m, p string
		fn   func(ec, int64) error
	}{
		{"GET", "/:id", func(c ec, id int64) error { return h.renderTemplate(c, 200, id, nil) }},
		{"POST", "/:id", h.templateUpdate}, {"POST", "/:id/delete", h.templateDelete}, {"GET", "/:id/diff", h.diffPage},
		{"GET", "/:id/edit", h.editor}, {"POST", "/:id/draft", h.draftSave}, {"POST", "/:id/draft/upload", h.draftUpload},
		{"POST", "/:id/draft/validate", h.draftValidate}, {"POST", "/:id/draft/preview", h.draftPreview},
		{"GET", "/:id/publish", h.publishPage}, {"POST", "/:id/publish", h.publishDo},
		{"GET", "/:id/agent", func(c ec, id int64) error { return h.renderAgentForm(c, 200, id, nil, nil) }},
		{"POST", "/:id/agent", h.agentOpen}, {"POST", "/:id/agent/:sid/revoke", h.agentRevoke}, {"GET", "/:id/draft/revision", h.draftRevision},
	} {
		tpl.Add(rt.m, rt.p, h.tpl(rt.fn))
	}
	tpl.POST("/:id/archive", h.tplAct(func(x cx, id int64, a string) error { return h.Templates.Archive(x, id, true, a) }, "/templates?saved=archived"))
	tpl.POST("/:id/unarchive", h.tplAct(func(x cx, id int64, a string) error { return h.Templates.Archive(x, id, false, a) }, "/templates?saved=unarchived"))
	tpl.POST("/:id/draft/discard", h.tplAct(func(x cx, id int64, a string) error {
		return ignoreErr(h.Templates.DiscardDraft(x, id, a), templates.ErrNoDraft)
	}, "/templates/%d?saved=discarded"))
	tpl.GET("/:id/versions/:n", h.tplVer(h.versionView))
	tpl.GET("/:id/versions/:n/export", h.tplVer(h.versionExport))
	tpl.POST("/:id/versions/:n/default", h.verAct(func(x cx, id int64, n int, a string) error { return h.Templates.MakeDefault(x, id, n, a) }, "/templates/%d?saved=default&v=%d"))
	tpl.POST("/:id/versions/:n/draft", h.verAct(func(x cx, id int64, n int, a string) error { return drop1(h.Templates.DraftFromVersion(x, id, n, a)) }, "/templates/%d/edit"))

	srvs := m.Group("/servers", catchBail)
	for _, rt := range []struct {
		m, p string
		fn   echo.HandlerFunc
	}{
		{"GET", "/new", func(c ec) error { return h.renderNewServer(c, 200, nil, "", nil) }},
		{"POST", "/new/summary", h.newSummary}, {"POST", "", h.createServer},
		{"POST", "/bulk/checks", h.bulkChecks}, {"POST", "/bulk/pause", h.bulkPause}, {"GET", "/ai", h.aiRanking},
		{"POST", "/rollout/plan", func(c ec) error { return h.renderRolloutPlan(c, 200, nil) }},
		{"POST", "/rollout", h.rolloutStart}, {"GET", "/rollouts/:id", h.rolloutPage},
		{"POST", "/rollouts/:id/stop", h.tplAct(func(x cx, id int64, a string) error {
			return ignoreErr(h.Deploy.StopRollout(x, id, a), deploy.ErrNotAllowed)
		}, "/servers/rollouts/%d")},
	} {
		srvs.Add(rt.m, rt.p, rt.fn)
	}

	sid := srvs.Group("/:id")
	for _, rt := range []struct {
		m, p string
		mode srvMode
		fn   func(ec, srv) error
	}{
		{"GET", "", srvAny, h.serverPage}, {"GET", "/stack", srvAny, h.stackTab},
		{"GET", "/endpoints/:key/uri", srvAny, func(c ec, s srv) error { return h.endpointFrag(c, s, false) }},
		{"GET", "/endpoints/:key/qr", srvAny, func(c ec, s srv) error { return h.endpointFrag(c, s, true) }},
		{"GET", "/stack/files/:deployment/*", srvNotRetired, h.stackFile}, {"GET", "/stack/diff/:deployment", srvNotRetired, h.stackDiff},
		{"GET", "/health", srvAny, h.healthTab}, {"GET", "/stats", srvAny, h.statsTab},
		{"GET", "/retire", srvAny, h.retirePage}, {"POST", "/retire", srvAny, h.retirePost},
		{"GET", "/retry", srvOperable, h.retryForm}, {"POST", "/retry", srvOperable, h.retry},
		{"POST", "/notes", srvOperable, h.saveNotes}, {"POST", "/plan", srvActive, h.planPost}, {"POST", "/apply", srvActive, h.applyPost},
		{"GET", "/rotate", srvActive, h.rotatePage}, {"POST", "/checks/run", srvOperable, h.runChecks},
		{"GET", "/pause", srvActive, func(c ec, s srv) error { return h.renderPause(c, 200, s, "", web.HTMX(c)) }},
		{"POST", "/pause", srvActive, h.pause}, {"GET", "/ip", srvActive, h.ipPage}, {"POST", "/ip", srvActive, h.ipPost},
		{"GET", "/addresses", srvActive, func(c ec, s srv) error { return h.renderAddresses(c, 200, s, nil) }},
		{"POST", "/addresses", srvActive, h.addressesPost}, {"POST", "/addresses/:aid/delete", srvActive, h.addressDelete},
	} {
		sid.Add(rt.m, rt.p, h.srv(rt.mode, rt.fn))
	}
	for _, k := range []string{"redeploy", "upgrade", "params", "rollback"} {
		kind := k
		sid.GET("/"+kind, h.srv(srvActive, func(c ec, s srv) error { return h.planGet(c, s, kind) }))
	}
	for _, rt := range []struct {
		p    string
		mode srvMode
		fn   func(ec, srv) (string, error)
	}{
		{"/retire/retry", srvAny, h.retireRetry}, {"/activate", srvOperable, h.activateSrv}, {"/cancel", srvOperable, h.cancelProvisioning},
		{"/resume", srvOperable, h.resumeChecks}, {"/ai/run", srvActive, h.runAI}, {"/previous/:pid/forget", srvOperable, h.forgetPrevious},
	} {
		sid.POST(rt.p, h.srvAct(rt.mode, rt.fn))
	}
	sid.POST("/restart", h.srvJob(srvOperable, h.Deploy.Restart, false))
	sid.POST("/images", h.srvJob(srvOperable, h.Deploy.UpdateImages, false))
	sid.POST("/reboot", h.srvJob(srvOperable, h.Deploy.Reboot, false))
	sid.POST("/logs", h.srvJob(srvOperable, h.Deploy.ContainerLogs, true))
	sid.POST("/rotate", h.srvJob(srvActive, h.Deploy.Rotate, false, deploy.ErrNothingToRotate))
}

// ---- error guard, route wrappers & helpers ----------------------------------

func chk(err error) {
	if err != nil {
		panic(errBail{err})
	}
}
func ok1[T any](v T, err error) T              { chk(err); return v }
func ok2[X, Y any](a X, b Y, err error) (X, Y) { chk(err); return a, b }
func okNF[T any](v T, err error) T             { chk(notFound(err)); return v }
func catchBail(next echo.HandlerFunc) echo.HandlerFunc {
	return func(c ec) (err error) {
		defer func() {
			if r := recover(); r != nil {
				if b, ok := r.(errBail); ok {
					err = b.err
				} else {
					panic(r)
				}
			}
		}()
		return next(c)
	}
}
func notFound(err error) error                    { return web.NotFound(err, store.ErrNotFound) }
func ignoreErr(err, target error) error           { return pick(errors.Is(err, target), error(nil), err) }
func drop1[T any](_ T, err error) error           { return err }
func (h *handler) sShell(c ec, t string) ui.Shell { return h.shell(c, t, "/servers") }
func (h *handler) tShell(c ec, t string) ui.Shell { return h.shell(c, t, "/templates") }
func (h *handler) tpl(fn func(ec, int64) error) echo.HandlerFunc {
	return web.WithID("id", func(_ cx, id int64) (int64, error) { return id, nil }, fn)
}
func (h *handler) srv(mode srvMode, fn func(ec, srv) error) echo.HandlerFunc {
	return web.WithID("id", func(x cx, id int64) (srv, error) {
		s := okNF(store.GetServer(x, h.Store.DB.R, id))
		if mode == srvNotRetired && s.State == "retired" || mode == srvOperable && (s.State == "retired" || s.Retiring()) || mode == srvActive && (s.State != "active" || s.Retiring()) {
			return s, echo.NewHTTPError(409, "server state conflict")
		}
		return s, nil
	}, fn)
}
func (h *handler) srvAct(mode srvMode, fn func(ec, srv) (string, error)) echo.HandlerFunc {
	return h.srv(mode, func(c ec, s srv) error { return web.Redirect(c, ok1(fn(c, s))) })
}
func (h *handler) srvJob(mode srvMode, run func(cx, int64, string) (int64, error), toJob bool, extra ...error) echo.HandlerFunc {
	conflicts := append([]error{deploy.ErrNotActive, deploy.ErrNotAllowed}, extra...)
	return h.srvAct(mode, func(c ec, s srv) (string, error) {
		job, err := run(c.Request().Context(), s.ID, web.ActorOf(c))
		return pick(toJob, "/jobs/"+i64(job), serverHref(s.ID)+"?job="+i64(job)), notFound(web.StatusError(err, 409, conflicts...))
	})
}
func (h *handler) tplAct(fn func(cx, int64, string) error, redir string) echo.HandlerFunc {
	return h.tpl(func(c ec, id int64) error {
		chk(notFound(fn(c.Request().Context(), id, web.ActorOf(c))))
		if strings.Contains(redir, "%d") {
			return web.Redirect(c, fmt.Sprintf(redir, id))
		}
		return web.Redirect(c, redir)
	})
}
func (h *handler) tplVer(fn func(ec, int64, int) error) echo.HandlerFunc {
	return h.tpl(func(c ec, id int64) error { return fn(c, id, ok1(web.ParamInt(c, "n"))) })
}
func (h *handler) verAct(fn func(cx, int64, int, string) error, redir string) echo.HandlerFunc {
	return h.tplVer(func(c ec, id int64, n int) error {
		chk(notFound(fn(c.Request().Context(), id, n, web.ActorOf(c))))
		if strings.Count(redir, "%d") == 2 {
			return web.Redirect(c, fmt.Sprintf(redir, id, n))
		}
		return web.Redirect(c, fmt.Sprintf(redir, id))
	})
}

func pick[T any](cond bool, a, b T) T {
	if cond {
		return a
	}
	return b
}
func tIf(x cx, cond bool, key string, args ...A) string {
	if !cond {
		return ""
	}
	return T(x, key, args...)
}
func at(s []string, i int) string {
	if i < len(s) {
		return s[i]
	}
	return ""
}
func matchErrKey(err error, pairs []errKeyPair) string {
	for _, p := range pairs {
		if errors.Is(err, p.err) {
			return p.key
		}
	}
	return ""
}
func ts(x cx, keys ...string) []string {
	out := make([]string, len(keys))
	for i, k := range keys {
		if k != "" {
			out[i] = T(x, k)
		}
	}
	return out
}
func act(id, label, method, href string) ui.Action {
	return ui.Action{ID: id, Label: label, Method: method, Href: href}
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
func isBinary(b []byte) bool                 { return !utf8.Valid(b) || bytes.IndexByte(b, 0) >= 0 }
func itoa(n int) string                      { return strconv.Itoa(n) }
func i64(n int64) string                     { return strconv.FormatInt(n, 10) }
func vlabel(n int) string                    { return "v" + strconv.Itoa(n) }
func tplHref(id int64) string                { return "/templates/" + i64(id) }
func actionHref(id int64, r string) string   { return "/templates/" + i64(id) + r }
func serverHref(id int64) string             { return "/servers/" + i64(id) }
func depthClass(d int) string                { return "d" + itoa(min(d, 8)) }
func sevClass(sev string) string             { return pick(sev == "error", "st-broken", "st-look") }
func healthKind(s string) string             { return healthKinds[s] }
func findingWhere(p string, line int) string { return pick(p != "" && line > 0, p+":"+itoa(line), p) }
func countryName(x cx, cc string) string     { return country.Name(cc, string(i18n.From(x).Lang)) }
func flag(cc string) string                  { return country.Flag(cc) }
func fmtTime(x cx, t time.Time) string       { return i18n.From(x).Time(t) }
func confirm1(title, body string) *ui.Confirm {
	return &ui.Confirm{Strength: 1, Title: title, Body: body}
}
func confirm2(title, body string, cons ...string) *ui.Confirm {
	return &ui.Confirm{Strength: 2, Title: title, Body: body, Consequences: cons}
}
func (h *handler) usage(x cx, id int64) ([]string, int, bool, error) {
	if h.Usage == nil || h.Usage() == nil {
		return nil, 0, false, nil
	}
	subs, links, err := h.Usage().Usage(x, id)
	return subs, links, true, err
}
func (h *handler) serverMap(x cx) map[int64]srv {
	all := ok1(store.ListServers(x, h.Store.DB.R))
	m := make(map[int64]srv, len(all))
	for _, s := range all {
		m[s.ID] = s
	}
	return m
}
func storeFieldErrors(c ec, err error) (map[string]string, bool) {
	var fe store.FieldErrors
	if errors.As(err, &fe) {
		return web.TranslateErrors(c.Request().Context(), fe), true
	}
	return nil, false
}
func translateMsgs(x cx, fe provision.FieldErrors) map[string]string {
	out := make(map[string]string, len(fe))
	for k, m := range fe {
		out[k] = T(x, m.Key, m.Args)
	}
	return out
}
func stateKind(x cx, s srv) (string, string) {
	if s.Retiring() {
		return "running", T(x, "servers.state.retiring")
	}
	if s.State == "active" {
		st := cmp.Or(s.Health, "unknown")
		return healthKinds[st], T(x, "servers.health."+st)
	}
	return stateKinds[s.State], T(x, "servers.state."+s.State)
}
func parsePause(v string) (time.Duration, bool, bool) {
	if d, ok := map[string]time.Duration{"1h": time.Hour, "6h": 6 * time.Hour, "24h": 24 * time.Hour}[v]; ok {
		return d, false, true
	}
	return 0, v == "resume", v == "resume"
}
func buildDiffView(x cx, a, b map[string][]byte, split bool) (dv ui.DiffView, unchanged int) {
	dv.Split = split
	for _, d := range templates.Diff(a, b) {
		if d.Change == templates.Unchanged {
			unchanged++
			continue
		}
		dv.Files = append(dv.Files, ui.DiffFile{Path: d.Path, Change: d.Change, Hunks: ui.ParseUnified(d.Unified), Note: pick(d.Binary, T(x, "templates.diff.binary", A{"old": d.OldSize, "new": d.NewSize}), "")})
	}
	return dv, unchanged
}
func rangeChips(x cx, base, current string) (out []ui.Chip) {
	for _, r := range []string{"24h", "7d", "30d"} {
		out = append(out, ui.Chip{Label: T(x, "health.range."+r), Href: base + "?range=" + r, On: r == current})
	}
	return out
}
func timeAxis(loc *i18n.Localizer, from, to time.Time, short bool) []string {
	layout, axis := pick(short, "15:04", "2 Jan"), make([]string, 5)
	for i := range axis {
		axis[i] = from.Add(to.Sub(from) * time.Duration(i) / 4).In(loc.TZ).Format(layout)
	}
	return axis
}
func (h *handler) loadManifest(x cx, tplID int64, ver int) *manifest.Manifest {
	if ver <= 0 {
		return nil
	}
	v, err := h.Templates.Version(x, tplID, ver)
	if errors.Is(err, templates.ErrNotFound) {
		return nil
	}
	chk(err)
	m, fs := manifest.Parse(v.Files[manifest.Name])
	return pick(m != nil && (finding.Report{Findings: fs}).OK(), m, nil)
}
func versionOptions(x cx, vers []templates.VersionInfo, current int) (out []ui.FilterOption) {
	for _, ver := range vers {
		out = append(out, ui.FilterOption{Value: itoa(ver.Number), Label: vlabel(ver.Number) + pick(ver.Default, " · "+T(x, "servers.new.default"), "") + pick(current > 0 && ver.Number == current, " · "+T(x, "servers.plan.current"), "")})
	}
	return out
}
func serverStates(x cx, by map[string]int) string {
	var parts []string
	for _, st := range stateOrder {
		if n := by[st]; n > 0 {
			parts = append(parts, itoa(n)+" "+T(x, "templates.state."+st))
		}
	}
	return strings.Join(parts, ", ")
}
func serversByVersion(x cx, by map[int]map[string]int) string {
	if len(by) == 0 {
		return T(x, "templates.servers.none")
	}
	nums := make([]int, 0, len(by))
	for n := range by {
		nums = append(nums, n)
	}
	sort.Sort(sort.Reverse(sort.IntSlice(nums)))
	parts := make([]string, len(nums))
	for i, n := range nums {
		parts[i] = fmt.Sprintf("v%d · %s", n, serverStates(x, by[n]))
	}
	return strings.Join(parts, "   ")
}
func draftBasedOn(x cx, basedOn int) string {
	return pick(basedOn == 0, T(x, "templates.draft.new"), T(x, "templates.draft.based", A{"v": basedOn}))
}
func sourceText(x cx, s templates.Source) string {
	switch s.Kind {
	case "zip":
		return T(x, "templates.source.zip", A{"name": s.Name})
	case "git":
		return T(x, "templates.source.git", A{"url": s.URL + pick(s.Path != "", " ("+s.Path+")", ""), "ref": s.Ref, "commit": s.Commit[:min(len(s.Commit), 8)]})
	case "version":
		return T(x, "templates.source.version", A{"v": s.Version})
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
		return pick((a == manifest.Name) != (b == manifest.Name), a == manifest.Name, cmp.Or(cmp.Compare(strings.ToLower(a), strings.ToLower(b)), cmp.Compare(a, b)) < 0)
	})
	return out
}
func crumbsOf(rootLabel, rootHref, midLabel, midHref, last string) []ui.Crumb {
	return pick(last == "", []ui.Crumb{{Label: rootLabel, Href: rootHref}, {Label: midLabel}}, []ui.Crumb{{Label: rootLabel, Href: rootHref}, {Label: midLabel, Href: midHref}, {Label: last}})
}
func tplCrumbs(x cx, id int64, name, last string) []ui.Crumb {
	return crumbsOf(T(x, "templates.title"), "/templates", name, tplHref(id), last)
}
func serverCrumbs(x cx, s srv, last string) []ui.Crumb {
	return crumbsOf(T(x, "servers.title"), "/servers", s.Name, serverHref(s.ID), last)
}
func redraftAction(x cx, t templates.Info, ver int, id string, kind ui.ActionKind, small bool) ui.Action {
	a := ui.Action{ID: id, Label: "templates.redraft", Method: "POST", Href: actionHref(t.ID, "/versions/"+itoa(ver)+"/draft"), Kind: kind, Small: small}
	if t.HasDraft {
		a.Confirm = confirm2(T(x, "templates.redraft.title", A{"v": ver}), T(x, "templates.redraft.body"), T(x, "templates.redraft.lose"), T(x, "templates.redraft.next", A{"n": t.Latest + 1}))
	}
	return a
}

// ---- settings & cloudflare --------------------------------------------------

func (h *handler) patternAlert(x cx, _ []settings.Value) templ.Component {
	pattern, err := h.Settings.Get(x, conf.HostnamePatternKey)
	if err != nil {
		return nil
	}
	if pattern == "" {
		return patternWarningAlert(T(x, "servers.settings.pattern_warning"), false)
	}
	if host, err := render.Hostname(pattern, "xx", 1); err == nil {
		if _, ok, err := h.DNS.Covers(x, host); err == nil && !ok {
			return patternWarningAlert(T(x, "servers.settings.zone_warning", A{"host": host}), true)
		}
	}
	return nil
}
func cfErr(x cx, err error) string {
	return T(x, pick(errors.Is(err, cloudflare.ErrTokenRejected), "servers.cloudflare.refused", "servers.cloudflare.unreachable"))
}
func (h *handler) cfZones(x cx, tok string, d time.Duration) ([]cloudflare.Zone, error) {
	tctx, cancel := context.WithTimeout(x, d)
	defer cancel()
	return h.CloudflareClient(tok).Zones(tctx)
}
func (h *handler) cfState(x cx) cfView {
	zones, tok := ok1(h.Settings.Get(x, cloudflare.ZonesKey)), ok1(h.Settings.Get(x, cloudflare.TokenKey))
	v := cfView{Allowed: dns.SplitZones(zones), TokenSet: tok != ""}
	if tok != "" {
		if zs, err := h.cfZones(x, tok, 20*time.Second); err != nil {
			h.Log.Warn("pages: cloudflare zones", "error", err)
			v.ListErr = cfErr(x, err)
		} else {
			v.Listed = zs
		}
	}
	return v
}
func (h *handler) renderCF(c ec, st int, v cfView) error {
	var sp []ui.SettingsPage
	if h.SettingsPages != nil {
		sp = h.SettingsPages()
	}
	return web.Render(c, st, cloudflarePage(h.shell(c, "Cloudflare", "/settings"), sp, v))
}
func (h *handler) cfSave(c ec, key, val, saved string) error {
	chk(h.Settings.Set(c.Request().Context(), web.ActorOf(c), "cloudflare", map[string]string{key: val}))
	return web.Redirect(c, "/settings/integrations/cloudflare?saved="+saved)
}
func (h *handler) cloudflarePage(c ec) error {
	v := h.cfState(c.Request().Context())
	v.Saved = c.QueryParam("saved")
	return h.renderCF(c, 200, v)
}
func (h *handler) cloudflareToken(c ec) error {
	x, token := c.Request().Context(), strings.TrimSpace(c.FormValue("token"))
	fail := func(st int, msg string) error { v := h.cfState(x); v.TokenErr = msg; return h.renderCF(c, st, v) }
	if token == "" {
		return fail(422, T(x, "servers.cloudflare.token_empty"))
	}
	vctx, cancel := context.WithTimeout(x, 30*time.Second)
	defer cancel()
	cl := h.CloudflareClient(token)
	err := cl.VerifyToken(vctx)
	if err == nil {
		_, err = cl.Zones(vctx)
	}
	if err != nil {
		h.Log.Warn("pages: cloudflare token check", "error", err)
		return fail(pick(errors.Is(err, cloudflare.ErrTokenRejected), 422, 502), cfErr(x, err))
	}
	return h.cfSave(c, cloudflare.TokenKey, token, "token")
}
func (h *handler) cloudflareZones(c ec) error {
	x, v := c.Request().Context(), h.cfState(c.Request().Context())
	if !v.TokenSet {
		v.TokenErr = T(x, "servers.cloudflare.no_token")
		return h.renderCF(c, 422, v)
	}
	if v.Listed == nil {
		return h.renderCF(c, 502, v)
	}
	form, _ := c.FormValues()
	var ticked []string
	for _, z := range v.Listed {
		if slices.Contains(form["zone"], z.Name) {
			ticked = append(ticked, z.Name)
		}
	}
	return h.cfSave(c, cloudflare.ZonesKey, strings.Join(ticked, ","), "zones")
}
func (h *handler) cloudflareTest(c ec) error {
	x, tok := c.Request().Context(), ok1(h.Settings.Get(c.Request().Context(), cloudflare.TokenKey))
	if tok == "" {
		return web.Render(c, 200, cloudflareTestFragment(0, T(x, "servers.cloudflare.no_token")))
	}
	if zs, err := h.cfZones(x, tok, 30*time.Second); err != nil {
		h.Log.Warn("pages: cloudflare test", "error", err)
		return web.Render(c, 200, cloudflareTestFragment(0, cfErr(x, err)))
	} else {
		return web.Render(c, 200, cloudflareTestFragment(len(zs), ""))
	}
}

// ---- templates, versions, diff, import, editor, publish, agent --------------

func (h *handler) slugOrFieldErrs(c ec, err error) (map[string]string, bool) {
	if errors.Is(err, templates.ErrSlugTaken) {
		return map[string]string{"slug": T(c.Request().Context(), "templates.err.slug_taken")}, true
	}
	return storeFieldErrors(c, err)
}
func redirectGone(c ec, id int64, err error) error {
	if errors.Is(err, templates.ErrNoDraft) {
		return web.Redirect(c, tplHref(id))
	}
	return notFound(err)
}
func (h *handler) templatesList(c ec) error {
	x, archived, archivedCount := c.Request().Context(), c.QueryParam("archived") == "1", 0
	var items []templates.Summary
	for _, t := range ok1(h.Templates.List(x, true)) {
		archivedCount += pick(t.Archived, 1, 0)
		if t.Archived == archived {
			items = append(items, t)
		}
	}
	s := h.tShell(c, T(x, "templates.title"))
	s.PageKeys = "templates.hints.list"
	return web.Render(c, 200, templatesPage(s, items, archived, archivedCount, c.QueryParam("saved")))
}
func (h *handler) renderNewTpl(c ec, status int, v *newTemplateView) error {
	return web.Render(c, status, newTemplatePage(h.tShell(c, T(c.Request().Context(), "templates.new")), *cmp.Or(v, &newTemplateView{})))
}
func (h *handler) templateCreate(c ec) error {
	v := newTemplateView{Name: c.FormValue("name"), Slug: c.FormValue("slug"), Description: c.FormValue("description")}
	id, err := h.Templates.Create(c.Request().Context(), v.Name, cmp.Or(v.Slug, templates.Slugify(v.Name)), v.Description, web.ActorOf(c))
	if errs, ok := h.slugOrFieldErrs(c, err); ok {
		v.Errs = errs
		return h.renderNewTpl(c, 422, &v)
	}
	chk(err)
	return web.Redirect(c, actionHref(id, "/edit"))
}
func templateHeadActions(t templates.Info) (acts []ui.Action) {
	if t.HasDraft {
		acts = append(acts, act("tpl.handoff", "agent.handoff", "GET", actionHref(t.ID, "/agent")))
	}
	return append(acts, ui.Action{ID: "tpl.edit", Label: pick(t.HasDraft, "templates.edit_draft", "templates.start_draft"), Method: "GET", Href: actionHref(t.ID, "/edit"), Key: "e", Kind: ui.Primary})
}
func versionPageActions(x cx, v versionView) (acts []ui.Action) {
	vn := itoa(v.V.Number)
	if v.Previous > 0 {
		acts = append(acts, ui.Action{ID: "tpl.diff", Label: "templates.diff", Method: "GET", Href: actionHref(v.T.ID, "/diff?a="+itoa(v.Previous)+"&b="+vn), Key: "d"})
	}
	acts = append(acts, act("tpl.export", "templates.export", "GET", actionHref(v.T.ID, "/versions/"+vn+"/export")))
	if v.T.DefaultVersion != v.V.Number {
		acts = append(acts, act("tpl.make_default", "templates.make_default", "POST", actionHref(v.T.ID, "/versions/"+vn+"/default")))
	}
	return append(acts, redraftAction(x, v.T, v.V.Number, "tpl.redraft", ui.Primary, false))
}
func versionRowActions(x cx, t templates.Info, vers []templates.VersionInfo, i int) (acts []ui.Action) {
	ver, vn := vers[i], itoa(vers[i].Number)
	if !ver.Default {
		acts = append(acts, ui.Action{ID: "tpl.default." + vn, Label: "templates.make_default", Method: "POST", Href: actionHref(t.ID, "/versions/"+vn+"/default"), Small: true})
	}
	if i+1 < len(vers) {
		acts = append(acts, ui.Action{ID: "tpl.diff." + vn, Label: "templates.diff", Method: "GET", Href: actionHref(t.ID, "/diff?a="+itoa(vers[i+1].Number)+"&b="+vn), Small: true})
	}
	return append(acts, ui.Action{ID: "tpl.export." + vn, Label: "templates.export", Method: "GET", Href: actionHref(t.ID, "/versions/"+vn+"/export"), Small: true}, redraftAction(x, t, ver.Number, "tpl.redraft."+vn, ui.Ordinary, true))
}
func (h *handler) renderTemplate(c ec, status int, id int64, v *templateView) error {
	x := c.Request().Context()
	if v == nil {
		v = &templateView{}
		if sv := c.QueryParam("saved"); sv != "" {
			if sv == "published" || sv == "default" {
				v.Saved = T(x, "templates.saved."+sv, A{"v": web.QueryInt(c, "v")})
			} else {
				v.Saved = T(x, "templates.saved."+sv)
			}
		}
	}
	info := okNF(h.Templates.Get(x, id))
	v.T, v.Versions = info, ok1(h.Templates.Versions(x, id))
	if !v.Submitted {
		v.Details.Name, v.Details.Slug, v.Details.Description = info.Name, info.Slug, info.Description
	} else if info.Latest > 0 {
		v.Details.Slug = info.Slug
	}
	if info.HasDraft {
		if d, err := h.Templates.Draft(x, id); err == nil {
			v.HasDraftSummary, v.DraftFiles, v.DraftChanged = true, len(d.Files), len(d.Files)
			if d.BasedOn > 0 {
				if base, err := h.Templates.Version(x, id, d.BasedOn); err == nil {
					v.DraftChanged = 0
					for _, f := range templates.Diff(base.Files, d.Files) {
						v.DraftChanged += pick(f.Change != templates.Unchanged, 1, 0)
					}
				}
			}
		} else {
			chk(ignoreErr(err, templates.ErrNoDraft))
		}
		v.Agent = h.agentBand(c, id)
	}
	if info.DefaultVersion > 0 {
		for _, s := range ok1(store.ListServers(x, h.Store.DB.R)) {
			if s.TemplateID == id && s.State == "active" && !s.Retiring() && s.TemplateVersion < info.DefaultVersion {
				v.Outdated = append(v.Outdated, s)
			}
		}
		sort.Slice(v.Outdated, func(i, j int) bool { return v.Outdated[i].Name < v.Outdated[j].Name })
	}
	s := h.tShell(c, info.Name)
	s.PageKeys = "templates.hints.template"
	return web.Render(c, status, templatePage(s, *v))
}
func (h *handler) templateUpdate(c ec, id int64) error {
	x, info := c.Request().Context(), okNF(h.Templates.Get(c.Request().Context(), id))
	f := newTemplateView{Name: c.FormValue("name"), Slug: pick(info.Latest == 0, c.FormValue("slug"), info.Slug), Description: c.FormValue("description")}
	err := h.Templates.Rename(x, id, f.Name, f.Slug, f.Description, web.ActorOf(c))
	if err == nil {
		return web.Redirect(c, actionHref(id, "?saved=updated"))
	}
	if errors.Is(err, templates.ErrSlugFrozen) {
		return h.renderTemplate(c, 409, id, &templateView{Details: f, Submitted: true, Error: T(x, "templates.err.slug_frozen")})
	}
	if errs, ok := h.slugOrFieldErrs(c, err); ok {
		f.Errs = errs
		return h.renderTemplate(c, 422, id, &templateView{Details: f, Submitted: true})
	}
	return notFound(err)
}
func (h *handler) templateDelete(c ec, id int64) error {
	if err := h.Templates.Delete(c.Request().Context(), id, web.ActorOf(c)); errors.Is(err, templates.ErrInUse) {
		return h.renderTemplate(c, 409, id, &templateView{Error: T(c.Request().Context(), "templates.err.in_use"), InUse: true})
	} else {
		chk(notFound(err))
	}
	return web.Redirect(c, "/templates?saved=deleted")
}
func (h *handler) versionExport(c ec, id int64, n int) error {
	x := c.Request().Context()
	info, ver := okNF(h.Templates.Get(x, id)), okNF(h.Templates.Version(x, id, n))
	return web.Download(c, fmt.Sprintf("%s-v%d.zip", info.Slug, n), "application/zip", ok1(templates.Export(ver)))
}
func (h *handler) versionView(c ec, id int64, n int) error {
	x := c.Request().Context()
	info, vs, ver := okNF(h.Templates.Get(x, id)), ok1(h.Templates.Versions(x, id)), okNF(h.Templates.Version(x, id, n))
	v := versionView{T: info, V: ver, Paths: sortedPaths(ver.Files), File: c.QueryParam("file")}
	for _, item := range vs {
		if item.Number < n && item.Number > v.Previous {
			v.Previous = item.Number
		}
	}
	if _, ok := ver.Files[v.File]; !ok {
		v.File = pick(ver.Files[manifest.Name] != nil, manifest.Name, at(v.Paths, 0))
	}
	if body, ok := ver.Files[v.File]; ok {
		if v.Binary = isBinary(body); !v.Binary {
			v.Lines = ui.Highlight(v.File, body)
			for _, f := range ver.Warnings {
				if f.Path == v.File && f.Line >= 1 && f.Line <= len(v.Lines) {
					v.Lines[f.Line-1].Marks = append(v.Lines[f.Line-1].Marks, ui.CodeMark{Severity: string(f.Severity), Text: f.Message})
				}
			}
		}
	}
	s := h.tShell(c, fmt.Sprintf("%s v%d", info.Name, n))
	s.PageKeys = "templates.hints.version_page"
	return web.Render(c, 200, versionPage(s, v))
}
func versionFileHref(id int64, version int, p string, line int) string {
	return actionHref(id, "/versions/"+itoa(version)+"?file="+url.QueryEscape(p)) + pick(line > 0, "#code-L"+itoa(line), "")
}
func diffHref(v diffPageView, split bool) string {
	return actionHref(v.T.ID, "/diff?a="+itoa(v.A)+"&b="+itoa(v.B)) + pick(split, "&view=split", "")
}
func (h *handler) diffPage(c ec, id int64) error {
	x := c.Request().Context()
	info, vs := okNF(h.Templates.Get(x, id)), ok1(h.Templates.Versions(x, id))
	v := diffPageView{T: info, Versions: vs, Split: c.QueryParam("view") == "split"}
	if len(vs) > 0 {
		v.B = vs[0].Number
		if len(vs) > 1 {
			v.A = vs[1].Number
		}
	}
	v.B, v.A = cmp.Or(web.QueryInt(c, "b"), v.B), cmp.Or(web.QueryInt(c, "a"), v.A)
	if v.A > 0 && v.B > 0 {
		v.Diff, v.Unchanged = buildDiffView(x, okNF(h.Templates.Version(x, id, v.A)).Files, okNF(h.Templates.Version(x, id, v.B)).Files, v.Split)
	}
	s := h.tShell(c, T(x, "templates.diff.title", A{"name": info.Name}))
	s.PageKeys = "templates.hints.template"
	return web.Render(c, 200, diffTemplatePage(s, v))
}
func (h *handler) renderImport(c ec, status int, v *importView) error {
	x := c.Request().Context()
	v = cmp.Or(v, &importView{Into: c.QueryParam("into"), Source: c.QueryParam("source")})
	v.Targets, v.Source, v.Into = ok1(h.Templates.List(x, false)), cmp.Or(v.Source, "zip"), cmp.Or(v.Into, "new")
	return web.Render(c, status, importPage(h.tShell(c, T(x, "templates.import.title")), *v))
}
func (h *handler) importDo(c ec) error {
	x, req := c.Request().Context(), c.Request()
	if err := req.ParseMultipartForm(32 << 20); err != nil && !errors.Is(err, http.ErrNotMultipart) {
		return h.renderImport(c, 413, &importView{Error: T(x, "templates.err.too_large")})
	}
	v := importView{
		Source: req.PostFormValue("source"), Into: req.PostFormValue("into"),
		Name: strings.TrimSpace(req.PostFormValue("name")), Slug: strings.TrimSpace(req.PostFormValue("slug")),
		URL: strings.TrimSpace(req.PostFormValue("url")), Ref: strings.TrimSpace(req.PostFormValue("ref")),
		Path: strings.TrimSpace(req.PostFormValue("path")), Confirm: req.PostFormValue("confirm") == "1",
	}
	fail := func(st int, field, msg string) error {
		if field != "" {
			v.Errs = map[string]string{field: msg}
		} else {
			v.Error = msg
		}
		return h.renderImport(c, st, &v)
	}
	var intoID int64
	if v.Into != "" && v.Into != "new" {
		id, err := strconv.ParseInt(v.Into, 10, 64)
		if err != nil {
			return echo.ErrBadRequest
		}
		if info := okNF(h.Templates.Get(x, id)); info.HasDraft && !v.Confirm {
			return fail(409, "", T(x, "templates.import.confirm_needed", A{"name": info.Name}))
		}
		intoID = id
	}
	var files map[string][]byte
	var src templates.Source
	if v.Source == "git" {
		if v.URL == "" {
			return fail(422, "url", T(x, "templates.err.git_url"))
		}
		f, commit, err := h.Templates.FetchGit(x, templates.GitSource{URL: v.URL, Ref: v.Ref, Path: v.Path})
		if err != nil {
			if k := matchErrKey(err, importErrs); k != "" {
				return fail(422, "url", T(x, k))
			}
			return fail(502, "url", T(x, "templates.err.git_fetch")+" "+err.Error())
		}
		files, src = f, templates.Source{Kind: "git", URL: v.URL, Ref: v.Ref, Commit: commit, Path: strings.Trim(v.Path, "/")}
	} else {
		v.Source = "zip"
		f, hdr, err := req.FormFile("zip")
		if err != nil {
			return fail(422, "zip", T(x, "templates.err.no_file"))
		}
		defer func() { _ = f.Close() }()
		if files, err = templates.ReadZip(f, hdr.Size); err != nil {
			return fail(422, "zip", T(x, matchErrKey(err, importErrs)))
		}
		src = templates.Source{Kind: "zip", Name: hdr.Filename}
	}
	target := templates.ImportTarget{TemplateID: intoID}
	if intoID == 0 {
		target.Name, target.Slug = v.Name, v.Slug
		if target.Name == "" {
			target.Name = templates.ManifestName(files)
		}
		if target.Slug == "" {
			target.Slug = templates.Slugify(target.Name)
		}
		v.Name, v.Slug = target.Name, target.Slug
	}
	id, err := h.Templates.Import(x, target, files, src, web.ActorOf(c))
	if err == nil {
		return web.Redirect(c, actionHref(id, "/edit"))
	}
	if errs, ok := h.slugOrFieldErrs(c, err); ok {
		v.Errs = errs
		return h.renderImport(c, 422, &v)
	}
	if k := matchErrKey(err, importErrs); k != "" {
		return fail(422, "", T(x, k))
	}
	return notFound(err)
}
func newEditorFiles(files map[string][]byte) ([]edFile, []ui.TreeRow) {
	paths := sortedPaths(files)
	out := make([]edFile, len(paths))
	for i, p := range paths {
		b, bin := files[p], isBinary(files[p])
		ef := edFile{Path: p, Size: len(b), Binary: bin}
		if bin {
			ef.B64 = base64.StdEncoding.EncodeToString(b)
		} else {
			ef.Text = string(b)
		}
		out[i] = ef
	}
	return out, ui.TreeRows(paths)
}
func readPosted(c ec) (files map[string][]byte, rev int, active, errKey string) {
	req := c.Request()
	if err := req.ParseMultipartForm(32 << 20); err != nil && !errors.Is(err, http.ErrNotMultipart) {
		return nil, 0, "", "templates.err.too_large"
	}
	files, active = map[string][]byte{}, req.PostFormValue("active")
	rev, _ = strconv.Atoi(req.PostFormValue("revision"))
	for k, vs := range req.PostForm {
		if len(vs) == 0 || !strings.HasSuffix(k, "]") {
			continue
		}
		var name string
		var content []byte
		if n, ok := strings.CutPrefix(k, "file["); ok {
			name, content = n[:len(n)-1], []byte(strings.ReplaceAll(vs[0], "\r\n", "\n"))
		} else if n, ok := strings.CutPrefix(k, "bin["); ok {
			b, err := base64.StdEncoding.DecodeString(vs[0])
			if err != nil {
				return nil, 0, "", "templates.err.bad_file"
			}
			name, content = n[:len(n)-1], b
		} else {
			continue
		}
		if _, dup := files[name]; !templates.ValidPath(name) || dup {
			return nil, 0, "", "templates.err.bad_path"
		}
		files[name] = content
	}
	return files, rev, active, pick(len(files) > templates.MaxImportFiles, "templates.err.too_many", "")
}
func (h *handler) renderEditor(c ec, status int, id int64, files map[string][]byte, v editorView) error {
	x, info := c.Request().Context(), okNF(h.Templates.Get(c.Request().Context(), id))
	v.T, v.Servers, v.Agent = info, ok1(store.ActiveServersOf(x, h.Store.DB.R, id)), h.agentBand(c, id)
	v.EdFiles, v.Rows = newEditorFiles(files)
	if _, ok := files[v.Active]; !ok {
		if _, hasManifest := files[manifest.Name]; hasManifest {
			v.Active = manifest.Name
		} else {
			v.Active = firstFile(v.Rows)
		}
	}
	s := h.tShell(c, info.Name)
	s.Scripts, s.PageKeys, s.Keys = []string{"js/editor.bundle.js"}, "templates.hints.editor", append(s.Keys, ui.CodeKeys)
	return web.Render(c, status, editorPage(s, v))
}
func (h *handler) editor(c ec, id int64) error {
	d := okNF(h.Templates.EditDraft(c.Request().Context(), id, web.ActorOf(c)))
	return h.renderEditor(c, 200, id, d.Files, editorView{Draft: d, Active: c.QueryParam("file"), Saved: c.QueryParam("saved") == "1"})
}
func (h *handler) draftSave(c ec, id int64) error {
	x := c.Request().Context()
	files, rev, active, bad := readPosted(c)
	if bad != "" {
		d, err := h.Templates.Draft(x, id)
		if err != nil {
			return redirectGone(c, id, err)
		}
		return h.renderEditor(c, 422, id, d.Files, editorView{Draft: d, Error: T(x, bad)})
	}
	if _, err := h.Templates.SaveDraft(x, id, rev, files, templates.ByMember, web.ActorOf(c)); errors.Is(err, templates.ErrDraftChanged) {
		d, derr := h.Templates.Draft(x, id)
		if derr != nil {
			return redirectGone(c, id, derr)
		}
		d.Revision = rev
		return h.renderEditor(c, 409, id, files, editorView{Draft: d, Active: active, Stale: true})
	} else if err != nil {
		return redirectGone(c, id, err)
	}
	return web.Redirect(c, actionHref(id, pick(c.FormValue("next") == "publish", "/publish", "/edit?saved=1&file="+url.QueryEscape(active))))
}
func (h *handler) draftValidate(c ec, id int64) error {
	x := c.Request().Context()
	files, rev, _, bad := readPosted(c)
	if bad != "" {
		return web.Render(c, 200, messageFragment(T(x, bad)))
	}
	newRev, err := h.Templates.SaveDraft(x, id, rev, files, templates.ByMember, web.ActorOf(c))
	if errors.Is(err, templates.ErrDraftChanged) {
		return web.Render(c, 200, staleFragment())
	}
	chk(notFound(err))
	report := okNF(h.Templates.ValidateDraft(x, id, templates.ByMember, web.ActorOf(c)))
	report.Findings = append([]finding.Finding(nil), report.Findings...)
	sort.SliceStable(report.Findings, func(i, j int) bool {
		return report.Findings[i].Severity == finding.Error && report.Findings[j].Severity != finding.Error
	})
	return web.Render(c, 200, reportFragment(report, newRev))
}
func (h *handler) draftPreview(c ec, id int64) error {
	x := c.Request().Context()
	files, _, _, bad := readPosted(c)
	if bad != "" {
		return web.Render(c, 200, messageFragment(T(x, bad)))
	}
	if raw := c.FormValue("server"); raw != "" {
		serverID, perr := strconv.ParseInt(raw, 10, 64)
		s, serr := store.GetServer(x, h.Store.DB.R, serverID)
		if perr != nil || serr != nil || s.State != "active" || s.TemplateID != id {
			return web.Render(c, 200, messageFragment(T(x, "templates.preview.no_server")))
		}
		reveal := c.FormValue("reveal") == "1"
		web.NoStore(c)
		return web.Render(c, 200, previewFragment(id, okNF(h.Templates.PreviewFor(x, id, files, ok1(h.Provision.PreviewContext(x, s.ID, reveal)))), true, reveal))
	}
	return web.Render(c, 200, previewFragment(id, okNF(h.Templates.PreviewFiles(x, id, files)), false, false))
}
func (h *handler) draftUpload(c ec, id int64) error {
	x, msg := c.Request().Context(), ""
	files, rev, active, bad := readPosted(c)
	if bad != "" {
		msg = T(x, bad)
	} else if f, hdr, ferr := c.Request().FormFile("upload"); ferr != nil {
		msg = T(x, "templates.err.no_file")
	} else {
		defer func() { _ = f.Close() }()
		active, msg = addUpload(x, files, active, f, hdr.Filename, hdr.Size, c.Request().FormValue("dir"))
	}
	v := editorView{Draft: templates.Draft{Revision: rev}, T: okNF(h.Templates.Get(x, id)), Active: active, Message: msg}
	v.EdFiles, v.Rows = newEditorFiles(files)
	if _, ok := files[v.Active]; !ok {
		v.Active = manifest.Name
	}
	return web.Render(c, 200, editorFilesResponse(v))
}
func addUpload(x cx, dst map[string][]byte, active string, f multipart.File, name string, size int64, dir string) (string, string) {
	name = path.Base(strings.ReplaceAll(name, "\\", "/"))
	if strings.HasSuffix(strings.ToLower(name), ".zip") {
		files, err := templates.ReadZip(f, size)
		if err != nil {
			return active, T(x, matchErrKey(err, importErrs))
		}
		if len(dst)+len(files) > templates.MaxImportFiles {
			return active, T(x, "templates.err.too_many")
		}
		for k, v := range files {
			dst[k] = v
		}
		return manifest.Name, ""
	}
	body, err := io.ReadAll(f)
	if err != nil {
		return active, T(x, "templates.err.bad_file")
	}
	full := pick(strings.Trim(dir, "/") != "", strings.Trim(dir, "/")+"/"+name, name)
	if !templates.ValidPath(full) {
		return active, T(x, "templates.err.bad_path")
	}
	if _, exists := dst[full]; !exists && len(dst) >= templates.MaxImportFiles {
		return active, T(x, "templates.err.too_many")
	}
	dst[full] = body
	return full, ""
}
func (h *handler) renderPublish(c ec, status int, id int64, rep finding.Report, rev int, notes string, stale bool) error {
	x, info := c.Request().Context(), okNF(h.Templates.Get(c.Request().Context(), id))
	return web.Render(c, status, publishPage(h.tShell(c, T(x, "templates.publish.title", A{"n": info.Latest + 1})), info, rep, rev, notes, stale))
}
func (h *handler) publishPage(c ec, id int64) error {
	x := c.Request().Context()
	d, err := h.Templates.Draft(x, id)
	if err != nil {
		return redirectGone(c, id, err)
	}
	return h.renderPublish(c, 200, id, okNF(h.Templates.Report(x, id)), d.Revision, "", false)
}
func (h *handler) publishDo(c ec, id int64) error {
	rev, notes := int(web.FormID(c, "revision")), strings.TrimSpace(c.FormValue("notes"))
	n, err := h.Templates.Publish(c.Request().Context(), id, rev, notes, c.FormValue("confirm_warnings") == "1", web.ActorOf(c))
	var ve *templates.ValidationError
	var we *templates.WarningsError
	switch {
	case err == nil:
		return web.Redirect(c, actionHref(id, "?saved=published&v="+itoa(n)))
	case errors.As(err, &ve):
		return h.renderPublish(c, 422, id, ve.Report, rev, notes, false)
	case errors.As(err, &we):
		return h.renderPublish(c, 422, id, we.Report, rev, notes, false)
	case errors.Is(err, templates.ErrDraftChanged):
		return h.renderPublish(c, 409, id, finding.Report{}, rev, notes, true)
	}
	return redirectGone(c, id, err)
}
func (h *handler) agentBand(c ec, templateID int64) *ui.AgentBandView {
	x := c.Request().Context()
	sess, err := h.Agent.Current(x, templateID)
	if err != nil {
		chk(ignoreErr(err, store.ErrNotFound))
		return nil
	}
	return &ui.AgentBandView{
		ID: sess.ID, Agent: sess.Agent, Problem: agentapi.FirstLine(sess.Problem, 120),
		CountsText:    T(x, "agent.band.counts", A{"saves": sess.Saves, "validations": sess.Validations}),
		ActivityHref:  "/activity?module=servers&actor=agent:" + i64(sess.ID),
		ChangesAction: "tpl.agent_changes", RevokeAction: "tpl.agent_revoke",
		RevokeHref: actionHref(templateID, "/agent/"+i64(sess.ID)+"/revoke"),
		RevokeBody: T(x, "agent.revoke.body"), ExpiresAt: sess.ExpiresAt.Time, CanRevoke: true,
	}
}
func (h *handler) renderAgentForm(c ec, status int, id int64, form *ui.AgentFormView, ac *agentCtxView) error {
	x := c.Request().Context()
	if form == nil {
		form, ac = &ui.AgentFormView{Agent: "claude-code", For: "120"}, &agentCtxView{Report: true, Diff: true}
	}
	info := okNF(h.Templates.Get(x, id))
	d, err := h.Templates.Draft(x, id)
	if err != nil {
		return redirectGone(c, id, err)
	}
	ac.Servers, ac.Failed = ok1(store.ActiveServersOf(x, h.Store.DB.R, id)), ok1(h.Agent.FailedJobs(x, id))
	form.Crumbs, form.Title = tplCrumbs(x, id, info.Name, T(x, "agent.handoff.short")), T(x, "agent.title")
	form.Subtitle = info.Name + " · " + pick(d.BasedOn > 0, T(x, "agent.based_on", A{"v": d.BasedOn}), T(x, "agent.no_base")) + " · " + T(x, "agent.for_whom")
	form.Action, form.FormID, form.ProblemHelp = actionHref(id, "/agent"), agentapi.NewFormID(), T(x, "agent.problem.help")
	form.Can, form.Cant = ts(x, "agent.can.1", "agent.can.2", "agent.can.3", "agent.can.4"), ts(x, "agent.cant.1", "agent.cant.2", "agent.cant.3", "agent.cant.4")
	form.SubmitAction, form.CancelHref = "tpl.agent_create", tplHref(id)
	return web.Render(c, status, tplAgentFormPage(h.tShell(c, form.Title), *form, *ac))
}
func (h *handler) agentOpen(c ec, id int64) error {
	x, info := c.Request().Context(), okNF(h.Templates.Get(c.Request().Context(), id))
	res := ui.AgentResultView{Crumbs: tplCrumbs(x, id, info.Name, T(x, "agent.handoff.short")), Title: T(x, "agent.title"), AgainHref: actionHref(id, "/agent"), AgainAction: "tpl.agent_again"}
	if fid := c.FormValue("form_id"); fid != "" && !h.forms.Take(fid) {
		res.Repeated = true
		return web.Render(c, 200, ui.AgentResultPage(h.tShell(c, res.Title), res))
	}
	form, sids := ui.AgentFormView{Problem: c.FormValue("problem"), Agent: c.FormValue("agent"), For: c.FormValue("for")}, web.FormIDs(c, "server")
	ac := agentCtxView{Report: c.FormValue("report") == "1", Diff: c.FormValue("diff") == "1", Job: web.FormID(c, "job"), Picked: make(map[int64]bool, len(sids))}
	for _, sid := range sids {
		ac.Picked[sid] = true
	}
	opened, err := h.Agent.OpenSession(x, agent.Open{TemplateID: id, Problem: form.Problem, Agent: form.Agent, For: agentapi.FormDuration(form.For), IncludeReport: ac.Report, IncludeDiff: ac.Diff, JobID: ac.Job, ServerIDs: sids}, web.ActorOf(c))
	if err != nil {
		if errors.Is(err, agent.ErrNoDraft) {
			return redirectGone(c, id, err)
		}
		if key := cmp.Or(agentapi.FormErrorKey(err), matchErrKey(err, agentErrs)); key != "" {
			form.Error = T(x, key)
			return h.renderAgentForm(c, 422, id, &form, &ac)
		}
		return notFound(err)
	}
	web.NoStore(c)
	res.Masked, res.Prompt, res.Size = agentapi.Mask(opened.Prompt, opened.Token), opened.Prompt, agentapi.PromptSize(opened.Prompt)
	res.ExpiresKey, res.RevokeKey, res.CopyAction, res.ExpiresAt = "agent.secret.expires", "agent.secret.revoke", "tpl.agent_copy", opened.ExpiresAt
	res.Links = []ui.AgentResultLink{{Href: actionHref(id, "/edit"), Label: T(x, "agent.to_editor"), Action: "tpl.agent_to_editor"}, {Href: tplHref(id), Label: T(x, "agent.to_template")}}
	return web.Render(c, 200, ui.AgentResultPage(h.tShell(c, res.Title), res))
}
func (h *handler) agentRevoke(c ec, id int64) error {
	x, sid := c.Request().Context(), ok1(web.ParamID(c, "sid"))
	if sess, err := h.Agent.ByID(x, h.Store.DB.R, sid); err != nil || sess.TargetID != id {
		return echo.ErrNotFound
	}
	chk(notFound(ignoreErr(h.Agent.Revoke(x, sid, web.ActorOf(c)), agent.ErrNotOpen)))
	return web.Redirect(c, actionHref(id, "?saved=revoked"))
}
func (h *handler) draftRevision(c ec, id int64) error {
	x := c.Request().Context()
	d, err := h.Templates.Draft(x, id)
	if err != nil {
		return web.Render(c, 200, templ.NopComponent)
	}
	_, serr := h.Agent.Current(x, id)
	chk(ignoreErr(serr, store.ErrNotFound))
	stale := ui.DraftStaleBand(T(x, "templates.stale.title"), T(x, "templates.stale.body"), actionHref(id, "/edit"), "", T(x, "templates.stale.reload"), T(x, "templates.stale.copy"), true)
	return web.Render(c, 200, agentapi.PollResponse(d.Revision, web.QueryInt(c, "revision"), serr == nil, ui.DraftPoller(actionHref(id, "/draft/revision")), stale))
}
