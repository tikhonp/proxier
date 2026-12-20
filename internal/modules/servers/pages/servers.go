package pages

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/labstack/echo/v5"
	"github.com/tikhonp/proxier/internal/modules/servers/aicheck"
	"github.com/tikhonp/proxier/internal/modules/servers/conf"
	"github.com/tikhonp/proxier/internal/modules/servers/country"
	"github.com/tikhonp/proxier/internal/modules/servers/deploy"
	"github.com/tikhonp/proxier/internal/modules/servers/endpoint"
	"github.com/tikhonp/proxier/internal/modules/servers/health"
	"github.com/tikhonp/proxier/internal/modules/servers/ipchange"
	"github.com/tikhonp/proxier/internal/modules/servers/manifest"
	"github.com/tikhonp/proxier/internal/modules/servers/provision"
	"github.com/tikhonp/proxier/internal/modules/servers/remote"
	"github.com/tikhonp/proxier/internal/modules/servers/retire"
	"github.com/tikhonp/proxier/internal/modules/servers/sealed"
	"github.com/tikhonp/proxier/internal/modules/servers/stats"
	"github.com/tikhonp/proxier/internal/modules/servers/store"
	"github.com/tikhonp/proxier/internal/modules/servers/templates"
	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/i18n"
	"github.com/tikhonp/proxier/internal/platform/jobs"
	"github.com/tikhonp/proxier/internal/platform/ui"
	"github.com/tikhonp/proxier/internal/platform/web"
)

type (
	serverRow struct {
		srv
		Kind, Word, Since, Reason, Update, ProxyMS, Traffic, Subs string
		Sample                                                    *store.Sample
		traffic                                                   int64
		rank                                                      int
	}
	serversView struct {
		Rows          []serverRow
		Chips         []ui.Chip
		Form          *ui.FilterForm
		Clear, Notice string
		Total         int
	}
	paramField struct {
		manifest.Parameter
		Name, Value, Err string
	}
	newView struct {
		provision.Form
		Errs                                   map[string]string
		Country, Port, Auto, Hint, CreateLabel string
		NoTemplates                            bool
		Countries                              []string
		Templates, Versions                    []ui.FilterOption
		Params                                 []paramField
		ParamsFor                              string
		Sum                                    provision.Summary
		SumErrors                              []string
	}
	jobSide struct {
		ID          int64
		State, Href string
		Steps       []ui.JobStep
		Lines       []ui.LogLine
		Stream      string
		Reload      bool
	}
	rollbackBand struct{ Kind, Error, JobHref string }
	serverView   struct {
		S                      srv
		Usage, Err             string
		Job, Change, RetireJob *jobSide
		Endpoints              []store.EndpointRow
		Events                 []ui.EventLine
		Saved, RetireFailed    bool
		RetireStep, RetireErr  string
		Actions                []ui.Action
		Rollback               *rollbackBand
		UpdateTo               int
		Previous               []store.PreviousIP
		Addresses              []store.Address
	}
	ipView struct {
		S                    srv
		DNS                  []store.DNSRecord
		Previous             []store.PreviousIP
		NamesIP, Keep, Force bool
		IP                   string
		Errs                 map[string]string
	}
	previousRow struct {
		store.PreviousIP
		Kind, Word, Since, Left, Detail, When, At string
		Strip                                     []string
	}
	addressView struct {
		S                     srv
		Addresses             []store.Address
		IP, Host, RedeployErr string
		Errs                  map[string]string
		Saved                 bool
	}
	planView struct {
		S                      srv
		Kind, Title, Note, Err string
		Plan                   *deploy.Plan
		Summary                []string
		Diff                   ui.DiffView
		Form, Missing          bool
		Versions               []ui.FilterOption
		Fields                 []paramField
		Version                int
		Act                    *ui.Action
	}
	rolloutPlanItem struct {
		deploy.RolloutItemPlan
		Flag   string
		Fields []paramField
	}
	rolloutPlanView struct {
		Items     []rolloutPlanItem
		ServerIDs []int64
		To        int
		CanStart  bool
		Err       string
	}
	rolloutRow struct {
		store.RolloutItem
		Name, Flag, Step string
	}
	stackDeployment struct {
		store.Deployment
		Result, DiffHref string
		Current          bool
	}
	stackView struct {
		S                             srv
		Dep                           *store.Deployment
		DepNote, Selected, RevealHref string
		Files                         []ui.TreeRow
		Secrets                       map[string]bool
		Code                          []ui.CodeLine
		CanRoll                       bool
		History                       []stackDeployment
	}
	matrixRow struct {
		Group, Label, Sub, Kind, Result, Detail, When, At string
		Strip                                             []string
		Indent                                            bool
	}
	changeRow  struct{ Time, From, To, Reason string }
	legendRow  struct{ Kind, Word, Duration string }
	healthView struct {
		S                        srv
		HR                       store.Health
		AI                       aiView
		Pending, Home, HomeSince string
		Matrix                   []matrixRow
		Ranges                   []ui.Chip
		Msg, PollHref            string
		Segments                 []ui.Segment
		TimelineFrom, TimelineTo time.Time
		Legend                   []legendRow
		Axis                     []string
		Changes                  []changeRow
		Previous                 []previousRow
	}
	statCell  struct{ Label, Value, Sub string }
	chartView struct {
		ID, Title, Last string
		Series          []ui.Series
		Range           ui.Range
		Legend, Axis    []string
		Gaps            bool
	}
	statsView struct {
		S          srv
		Ranges     []ui.Chip
		SampleAt   string
		Now        []statCell
		Charts     []chartView
		Containers []remote.Container
	}
	aiRow struct {
		aicheck.Snapshot
		Server, Href, Score, State, Flags string
		Rank                              int
		Value                             float64
	}
	aiView struct {
		ServerID int64
		Enabled  bool
		Rows     []aiRow
		PollHref string
		Chips    []ui.Chip
	}
)

var (
	listStates       = []string{"active", "provisioning", "failed", "retiring", "retired"}
	listHealths      = []string{"healthy", "degraded", "blocked", "down", "unknown", "paused"}
	healthRank       = map[string]int{"down": 0, "blocked": 1, "degraded": 2, "unknown": 3, "paused": 4, "healthy": 5}
	rolloutKinds     = map[string]string{"running": "running", "done": "ok", "stopped": "broken", "cancelled": "off"}
	rolloutItemKinds = map[string]string{"waiting": "unknown", "running": "running", "done": "ok", "failed": "broken", "skipped": "off"}
)

func (r serverRow) active() bool { return r.State == "active" && !r.Retiring() }
func (p paramField) inputType() string {
	return pick(p.Secret, "password", pick(p.Type == "email", "email", "text"))
}
func (p paramField) inputMode() string { return pick(p.Type == "int", "numeric", "text") }
func (v healthView) paused() bool      { return !v.HR.PausedUntil.IsZero() }
func (r aiRow) okSuccess() bool {
	return r.Success != nil && !r.Invalidated && r.Success.IP == r.CurrentIP
}
func (r aiRow) reachability(x cx) string {
	return pick(r.Attempt.ID > 0, T(x, pick(r.Attempt.Reachable, "ai.responded", "ai.unreachable"))+pick(r.Attempt.HTTPStatus > 0, " · HTTP "+itoa(r.Attempt.HTTPStatus), ""), "")
}
func (v newView) hasAddresses() bool {
	for k := range v.Errs {
		if strings.HasPrefix(k, "addr_") {
			return true
		}
	}
	return slices.ContainsFunc(v.Addresses, func(a provision.FormAddress) bool {
		return strings.TrimSpace(a.IP) != "" || strings.TrimSpace(a.Hostname) != ""
	})
}

// ---- server list & bulk actions ---------------------------------------------

func (h *handler) serversList(c ec) error {
	x := c.Request().Context()
	st, hl, sr, cc, tplID := c.QueryParam("state"), c.QueryParam("health"), c.QueryParam("sort"), strings.ToUpper(c.QueryParam("country")), web.QueryID(c, "template")
	st = pick(st == "" && c.QueryParam("retired") == "1", "all", pick(st == "all" || slices.Contains(listStates, st), st, ""))
	hl, cc, sr = pick(slices.Contains(listHealths, hl), hl, ""), pick(country.Valid(cc), cc, ""), pick(sr == "health" || sr == "traffic", sr, "")
	all := ok1(store.ListServers(x, h.Store.DB.R))
	if !web.Can(x, access.Servers, access.LevelManage) {
		var rows []srv
		for _, s := range all {
			if s.State == "active" && !s.Retiring() {
				rows = append(rows, s)
			}
		}
		sort.SliceStable(rows, func(i, j int) bool { return rows[i].Name < rows[j].Name })
		return web.Render(c, 200, serversBriefPage(h.sShell(c, T(x, "servers.title")), rows))
	}
	tpls, samples, defaults, loc, v := ok1(h.Templates.List(x, true)), map[int64]store.Sample{}, map[int64]int{}, i18n.From(x), serversView{Total: len(all)}
	for _, t := range tpls {
		defaults[t.ID] = t.DefaultVersion
	}
	if rows, err := store.LatestSamples(x, h.Store.DB.R); err == nil {
		for _, sm := range rows {
			samples[sm.ServerID] = sm
		}
	}
	for _, s := range all {
		life := pick(s.Retiring(), "retiring", s.State)
		if (st == "" && life == "retired") || (st != "" && st != "all" && st != life) || (hl != "" && (s.State != "active" || s.Health != hl)) || (cc != "" && s.Country != cc) || (tplID > 0 && s.TemplateID != tplID) {
			continue
		}
		kind, word := stateKind(x, s)
		row := serverRow{srv: s, Kind: kind, Word: word, Subs: "—", ProxyMS: "—", Traffic: "—", rank: 10}
		if row.active() {
			row.rank, row.Reason = healthRank[s.Health], reasonText(x, s.HealthReason)
			if !s.HealthSince.IsZero() {
				row.Since = T(x, "servers.since", A{"ago": loc.Ago(s.HealthSince.Time)})
			}
			if def := defaults[s.TemplateID]; def > s.TemplateVersion {
				row.Update = T(x, "servers.update_available", A{"version": vlabel(def)})
			}
			if ms, ok := h.proxyMS(x, s.ID); ok {
				row.ProxyMS = itoa(ms) + " ms"
			}
		}
		if sm, ok := samples[s.ID]; ok && s.State == "active" {
			row.Sample = &sm
		}
		if h.Stats != nil && s.State == "active" {
			if rx, tx, err := h.Stats.TrafficToday(x, s.ID); err == nil && rx+tx > 0 {
				row.traffic, row.Traffic = rx+tx, HumanBytes(rx+tx)
			}
		}
		if subs, _, ok, err := h.usage(x, s.ID); ok && err == nil {
			row.Subs = itoa(len(subs))
		}
		v.Rows = append(v.Rows, row)
	}
	sort.SliceStable(v.Rows, func(i, j int) bool {
		a, b := v.Rows[i], v.Rows[j]
		return pick(sr == "health" && a.rank != b.rank, a.rank < b.rank, pick(sr == "traffic" && a.traffic != b.traffic, a.traffic > b.traffic, a.Name < b.Name))
	})
	h.buildListFilters(x, st, hl, cc, sr, tplID, all, tpls, &v)
	if b := c.QueryParam("bulk"); b == "checks" || b == "pause" {
		v.Notice = T(x, "servers.bulk."+b+"_done", A{"n": c.QueryParam("n")})
	}
	return web.Render(c, 200, serversPage(h.sShell(c, T(x, "servers.title")), v))
}
func (h *handler) proxyMS(x cx, id int64) (best int, found bool) {
	rows, _ := store.LatestResults(x, h.Store.DB.R, id, "proxy")
	for _, r := range rows {
		var d struct {
			FirstByteMS int `json:"first_byte_ms"`
		}
		if r.OK && !r.Inconclusive && json.Unmarshal([]byte(r.Detail), &d) == nil && (!found || d.FirstByteMS > best) {
			best, found = d.FirstByteMS, true
		}
	}
	return best, found
}
func (h *handler) buildListFilters(x cx, st, hl, cc, sr string, tplID int64, all []srv, tpls []templates.Summary, v *serversView) {
	tplVal, lang, codes := pick(tplID > 0, i64(tplID), ""), string(i18n.From(x).Lang), []string{}
	q := web.NewQuery("state", st, "health", hl, "country", cc, "template", tplVal, "sort", sr)
	v.Chips = []ui.Chip{{Label: T(x, "servers.chip.retired"), On: st == "all", Href: q.Toggle("state", "all").Href("/servers")}}
	opts := func(first string, vals []string, prefix string) []ui.FilterOption {
		out := []ui.FilterOption{{Label: T(x, first)}}
		for _, val := range vals {
			out = append(out, ui.FilterOption{Value: val, Label: T(x, prefix+val)})
		}
		return out
	}
	for _, s := range all {
		if !slices.Contains(codes, s.Country) {
			codes = append(codes, s.Country)
		}
	}
	if cc != "" && !slices.Contains(codes, cc) {
		codes = append(codes, cc)
	}
	sort.Slice(codes, func(i, j int) bool { return country.Name(codes[i], lang) < country.Name(codes[j], lang) })
	cOpts, tOpts := []ui.FilterOption{{Label: T(x, "servers.filter.country_any")}}, []ui.FilterOption{{Label: T(x, "servers.filter.template_any")}}
	for _, c := range codes {
		cOpts = append(cOpts, ui.FilterOption{Value: c, Label: strings.TrimSpace(country.Flag(c) + " " + country.Name(c, lang))})
	}
	for _, t := range tpls {
		tOpts = append(tOpts, ui.FilterOption{Value: i64(t.ID), Label: t.Name})
	}
	v.Form = &ui.FilterForm{
		Action: "/servers", Apply: T(x, "jobs.filter.apply"), Hidden: map[string]string{},
		Selects: []ui.FilterSelect{
			{Name: "state", Label: T(x, "servers.filter.state"), Value: st, Options: append(opts("servers.filter.state_default", listStates, "servers.state."), ui.FilterOption{Value: "all", Label: T(x, "servers.filter.state_all")})},
			{Name: "health", Label: T(x, "servers.filter.health"), Value: hl, Options: opts("servers.filter.health_any", listHealths, "servers.health.")},
			{Name: "country", Label: T(x, "servers.filter.country"), Value: cc, Options: cOpts},
			{Name: "template", Label: T(x, "servers.filter.template"), Value: tplVal, Options: tOpts},
			{Name: "sort", Label: T(x, "servers.filter.sort"), Value: sr, Options: opts("servers.sort.name", []string{"health", "traffic"}, "servers.sort.")},
		},
	}
	v.Clear = pick(st != "" || hl != "" || cc != "" || tplID > 0 || sr != "", "/servers", "")
}
func (h *handler) selected(c ec) (out []srv, ids []int64) {
	x, seen := c.Request().Context(), map[int64]bool{}
	for _, id := range web.FormIDs(c, "server") {
		if seen[id] {
			continue
		}
		seen[id] = true
		s := okNF(store.GetServer(x, h.Store.DB.R, id))
		if s.State != "active" || s.Retiring() {
			chk(echo.NewHTTPError(409, s.Name+" is not active"))
		}
		out, ids = append(out, s), append(ids, id)
	}
	if len(out) == 0 {
		chk(echo.NewHTTPError(422, "select at least one server"))
	}
	return out, ids
}
func (h *handler) bulkChecks(c ec) error {
	servers, _ := h.selected(c)
	x, n := c.Request().Context(), 0
	for _, s := range servers {
		n += pick(!ok1(h.Health.RunNow(x, s.ID, web.ActorOf(c))).Busy, 1, 0)
	}
	return web.Redirect(c, "/servers?bulk=checks&n="+itoa(n))
}
func (h *handler) bulkPause(c ec) error {
	servers, ids := h.selected(c)
	x := c.Request().Context()
	if d, forever, ok := parsePause(c.FormValue("d")); !ok {
		bad := c.FormValue("d") != ""
		return web.Render(c, pick(bad, 422, 200), bulkPausePage(h.sShell(c, T(x, "servers.bulk.pause_title")), servers, pick(bad, T(x, "health.pause.err"), "")))
	} else {
		chk(h.Health.Pause(x, ids, d, forever, web.ActorOf(c)))
	}
	return web.Redirect(c, "/servers?bulk=pause&n="+itoa(len(ids)))
}

// ---- new server -------------------------------------------------------------

func formOf(c ec) provision.Form {
	f := provision.Form{
		IP: c.FormValue("ip"), SSHIP: c.FormValue("ssh_ip"), RootPassword: c.FormValue("root_password"),
		SSHPort: int(web.FormID(c, "ssh_port")), AccessMode: c.FormValue("access"), SSHUser: c.FormValue("ssh_user"),
		Setup: c.FormValue("setup"), Country: cmp.Or(country.Parse(c.FormValue("country")), strings.TrimSpace(c.FormValue("country"))),
		TemplateID: web.FormID(c, "template"), Version: int(web.FormID(c, "version")),
		Notes: c.FormValue("notes"), Hostname: c.FormValue("hostname"), Params: web.FormPrefixed(c, "param."),
		CheckDNS: c.FormValue("check_dns") == "1", SkipDNS: c.FormValue("skip_dns") == "1",
	}
	if vals, err := c.FormValues(); err == nil {
		ips, hosts := vals["add_ip"], vals["add_host"]
		for i := range max(len(ips), len(hosts)) {
			f.Addresses = append(f.Addresses, provision.FormAddress{IP: at(ips, i), Hostname: at(hosts, i)})
		}
	}
	return f
}
func (h *handler) newViewOf(x cx, f *provision.Form, auto string) newView {
	lang := string(i18n.From(x).Lang)
	if f.AccessMode == "" || f.Setup == "" {
		acc, set := h.Provision.Defaults(x)
		f.AccessMode, f.Setup = cmp.Or(f.AccessMode, acc), cmp.Or(f.Setup, set)
	}
	f.SSHUser = cmp.Or(f.SSHUser, "root")
	v := newView{Form: *f, Auto: auto, Country: pick(country.Valid(f.Country), country.Label(f.Country, lang), f.Country), Port: pick(f.SSHPort != 0, itoa(f.SSHPort), "")}
	if len(v.Addresses) == 0 {
		v.Addresses = []provision.FormAddress{{}}
	}
	for _, e := range country.List(lang) {
		v.Countries = append(v.Countries, country.Label(e.Code, lang))
	}
	for _, t := range ok1(h.Templates.List(x, false)) {
		if t.DefaultVersion > 0 {
			v.TemplateID = cmp.Or(v.TemplateID, t.ID)
			v.Templates = append(v.Templates, ui.FilterOption{Value: i64(t.ID), Label: t.Name})
		}
	}
	if v.NoTemplates = len(v.Templates) == 0; v.NoTemplates {
		return v
	}
	vers, known, defVer := ok1(h.Templates.Versions(x, v.TemplateID)), false, 0
	for _, ver := range vers {
		known, defVer = known || ver.Number == v.Version, pick(ver.Default, ver.Number, defVer)
	}
	v.Version = pick(known, v.Version, defVer)
	f.TemplateID, f.Version = v.TemplateID, v.Version
	v.Versions, v.ParamsFor = versionOptions(x, vers, 0), i64(v.TemplateID)+":"+itoa(v.Version)
	if m := h.loadManifest(x, v.TemplateID, v.Version); m != nil {
		for _, p := range m.Parameters {
			pf := paramField{Parameter: p, Name: "param." + p.Key}
			if !p.Secret {
				pf.Value = f.Params[p.Key]
				if pf.Value == "" && p.Default != nil && len(f.Params) == 0 {
					pf.Value = *p.Default
				}
			}
			v.Params = append(v.Params, pf)
		}
	}
	return v
}
func (h *handler) setSummary(x cx, v *newView, sum provision.Summary) {
	v.Sum, v.CreateLabel, v.SumErrors = sum, pick(sum.Name != "", T(x, "servers.new.create_named", A{"name": sum.Name}), T(x, "servers.new.create")), nil
	keys := make([]string, 0, len(sum.Errors))
	for k := range sum.Errors {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		if m := sum.Errors[k]; !strings.HasSuffix(m.Key, "_required") && m.Key != "servers.err.no_version" && m.Key != "servers.err.country_unknown" {
			v.SumErrors = append(v.SumErrors, T(x, m.Key, m.Args))
		}
	}
}
func (h *handler) renderNewServer(c ec, status int, f *provision.Form, auto string, errs map[string]string) error {
	x := c.Request().Context()
	f = cmp.Or(f, &provision.Form{TemplateID: web.QueryID(c, "template"), Params: map[string]string{}})
	v := h.newViewOf(x, f, auto)
	v.Errs, v.CreateLabel = errs, T(x, "servers.new.create")
	if !v.NoTemplates {
		h.setSummary(x, &v, h.Provision.Summarize(x, *f, false))
	}
	return web.Render(c, status, newServerPage(h.sShell(c, T(x, "servers.new.title")), v))
}
func (h *handler) newSummary(c ec) error {
	x, f := c.Request().Context(), formOf(c)
	f.RootPassword = ""
	text, auto := strings.TrimSpace(c.FormValue("country")), country.Parse(c.FormValue("country_auto"))
	untouched := text == "" && auto == "" || text != "" && auto != "" && f.Country == auto
	if prev, _, ok := strings.Cut(c.FormValue("params_for"), ":"); ok && prev != i64(f.TemplateID) {
		f.Version, f.Params = 0, map[string]string{}
	}
	v := h.newViewOf(x, &f, auto)
	sum, swap := h.Provision.Summarize(x, f, untouched), false
	if untouched && sum.Suggested != "" && sum.Suggested != auto {
		f.Country, auto, swap = sum.Suggested, sum.Suggested, true
		v.Auto, v.Country = auto, country.Label(auto, string(i18n.From(x).Lang))
		sum = h.Provision.Summarize(x, f, false)
	}
	if !country.Valid(f.Country) {
		v.Country = c.FormValue("country")
	}
	v.Hint = pick(untouched && auto != "", T(x, "servers.new.suggested", A{"country": auto}), "")
	h.setSummary(x, &v, sum)
	return web.Render(c, 200, summaryFragment(v, c.FormValue("params_for") != v.ParamsFor, swap))
}
func (h *handler) createServer(c ec) error {
	x, f := c.Request().Context(), formOf(c)
	id, err := h.Provision.Create(x, f, web.ActorOf(c))
	var fe provision.FieldErrors
	if errors.As(err, &fe) {
		return h.renderNewServer(c, 422, &f, country.Parse(c.FormValue("country_auto")), translateMsgs(x, fe))
	}
	chk(err)
	return web.Redirect(c, serverHref(id))
}

// ---- server overview, endpoints, notes, retry, lifecycle --------------------

func serverTabs(x cx, s srv) [][3]string {
	href := serverHref(s.ID)
	tabs := [][3]string{{"overview", href, T(x, "servers.tab.overview")}}
	if s.State == "active" && !s.Retiring() {
		tabs = append(tabs, [3]string{"health", href + "/health", T(x, "servers.tab.health")}, [3]string{"stats", href + "/stats", T(x, "servers.tab.stats")})
	}
	if s.State != "provisioning" {
		tabs = append(tabs, [3]string{"stack", href + "/stack", T(x, "servers.tab.stack")})
	}
	return append(tabs, [3]string{"", "/jobs?subject=server:" + i64(s.ID), T(x, "servers.tab.jobs")}, [3]string{"", "/activity?subject=server:" + i64(s.ID), T(x, "servers.tab.activity")})
}
func serverHeadActions(x cx, s srv, retireFailed bool) (acts []ui.Action) {
	href, retiring, live := serverHref(s.ID), s.Retiring(), !s.Retiring() && s.State != "retired"
	if s.State == "provisioning" && s.ProvisionJobID.Valid && live {
		acts = append(acts, ui.Action{ID: "server.cancel", Label: "servers.cancel", Method: "POST", Href: href + "/cancel", Confirm: confirm1(T(x, "servers.cancel"), T(x, "servers.cancel.body"))})
	}
	if s.State == "failed" && live {
		acts = append(acts, ui.Action{ID: "server.retry", Label: "servers.retry", Method: "GET", Href: href + "/retry", Kind: ui.Primary, Key: "r"})
		if s.FailedStep == provision.StepSmokeTest {
			acts = append(acts, ui.Action{ID: "server.activate", Label: "servers.activate", Method: "POST", Href: href + "/activate", Confirm: confirm2(T(x, "servers.activate.title", A{"name": s.Name}), s.FailedError, ts(x, "servers.activate.c1", "servers.activate.c2")...)})
		}
	}
	if retireFailed {
		acts = append(acts,
			ui.Action{ID: "server.retire.skip_stack", Label: "servers.retire.skip_stack", Method: "POST", Href: href + "/retire/retry?skip_stack=1", Confirm: confirm2(T(x, "servers.retire.skip_stack"), T(x, "servers.retire.skip_stack.body"))},
			ui.Action{ID: "server.retire.retry", Label: "servers.retire.retry", Method: "POST", Href: href + "/retire/retry", Kind: ui.Primary, Key: "r"})
	}
	if s.State == "active" && !retiring {
		acts = append(acts, ui.Action{ID: "health.run", Label: "health.run", Method: "POST", Href: href + "/checks/run", Key: "r"}, ui.Action{ID: "server.redeploy", Label: "servers.act.redeploy", Method: "GET", Href: href + "/redeploy", Kind: ui.Primary, Key: "d"})
	}
	if live {
		acts = append(acts, ui.Action{ID: "server.retire", Label: "servers.retire", Method: "GET", Href: href + "/retire", Kind: ui.Danger, Key: "x"})
	}
	return acts
}
func (h *handler) serverPage(c ec, s srv) error {
	x := c.Request().Context()
	v := h.buildServer(x, s, web.QueryID(c, "job"))
	v.Saved = c.QueryParam("saved") == "notes"
	return web.Render(c, 200, serverOverviewPage(h.sShell(c, s.Name+" · "+T(x, "servers.title")), v))
}
func (h *handler) buildServer(x cx, s srv, jobParam int64) serverView {
	v := serverView{S: s, Usage: "—"}
	if subs, links, ok, err := h.usage(x, s.ID); ok && err == nil {
		v.Usage = pick(len(subs) == 0, T(x, "servers.usage.none"), T(x, "servers.usage", A{"subs": strings.Join(subs, ", "), "links": links}))
	}
	if s.Retiring() && h.Jobs != nil {
		var j jobs.Job
		v.RetireJob, j = h.jobSide(x, s.RetireJobID.Int64)
		if j.State == jobs.Failed || j.State == jobs.Cancelled {
			v.RetireFailed, v.RetireErr = true, pick(j.State == jobs.Cancelled, T(x, "servers.retire.cancelled"), j.Error)
			if j.ErrorStep != "" {
				v.RetireStep = T(x, "job.servers.retire.step."+j.ErrorStep)
			}
		}
	} else if (s.State == "provisioning" || s.State == "failed") && s.ProvisionJobID.Valid && h.Jobs != nil {
		v.Job, _ = h.jobSide(x, s.ProvisionJobID.Int64)
	}
	h.changeView(x, s, jobParam, &v)
	v.Addresses, v.Endpoints = ok1(h.Deploy.Addresses(x, s.ID)), ok1(store.Endpoints(x, h.Store.DB.R, s.ID))
	v.Previous, v.Events = ok1(store.PreviousIPs(x, h.Store.DB.R, s.ID)), ok1(web.RecentActivity(x, h.Store.DB.R, store.ServerSubject(s.ID), s.Name, 8, nil))
	return v
}
func (h *handler) jobSide(x cx, id int64) (*jobSide, jobs.Job) {
	j, steps, lines := ok1(h.Jobs.Job(x, id)), ok1(h.Jobs.Steps(x, id)), ok1(h.Jobs.LogTail(x, id, 200))
	loc, out := i18n.From(x), &jobSide{ID: id, State: string(j.State), Href: "/jobs/" + i64(id)}
	for _, st := range steps {
		dur := pick(!st.FinishedAt.IsZero() && !st.StartedAt.IsZero(), loc.Duration(st.FinishedAt.Sub(st.StartedAt.Time)), "")
		out.Steps = append(out.Steps, ui.JobStep{Name: T(x, "job."+j.Type+".step."+st.Name), State: string(st.State), Kind: ui.JobStepKind(string(st.State)), Time: dur})
	}
	var last int64
	for _, l := range lines {
		out.Lines, last = append(out.Lines, ui.LogLine{ID: l.ID, Time: loc.Clock(l.Time.Time), Level: l.Level, Text: l.Text}), l.ID
	}
	if j.State == jobs.Queued || j.State == jobs.Running || j.State == jobs.Interrupted {
		out.Stream, out.Reload = "/jobs/"+i64(id)+"/stream?after="+i64(last), true
	}
	return out, j
}
func (h *handler) endpointFrag(c ec, s srv, qr bool) error {
	for _, r := range ok1(store.Endpoints(c.Request().Context(), h.Store.DB.R, s.ID)) {
		if r.Key != c.Param("key") {
			continue
		}
		e := ok1(sealed.OpenEndpoint(h.Vault, r))
		t, ok := endpoint.Lookup(e.Type)
		if !ok {
			return fmt.Errorf("unknown endpoint type %q", e.Type)
		}
		web.NoStore(c)
		uri := t.URI(e)
		if qr {
			return web.Render(c, 200, qrDialog(e.DisplayName, uri))
		}
		return web.Render(c, 200, uriRevealed(e.Key, uri, serverHref(s.ID)+"/endpoints/"+e.Key+"/qr"))
	}
	return echo.ErrNotFound
}
func (h *handler) saveNotes(c ec, s srv) error {
	x := c.Request().Context()
	err := h.Store.SetServerNotes(x, s.ID, strings.ReplaceAll(c.FormValue("notes"), "\r\n", "\n"), web.ActorOf(c))
	if errs, ok := storeFieldErrors(c, err); ok {
		v := h.buildServer(x, s, 0)
		v.S.Notes, v.Err = c.FormValue("notes"), errs["notes"]
		return web.Render(c, 422, serverOverviewPage(h.sShell(c, s.Name+" · "+T(x, "servers.title")), v))
	}
	chk(err)
	return web.Redirect(c, serverHref(s.ID)+"?saved=notes")
}
func (h *handler) activateSrv(c ec, s srv) (string, error) {
	return serverHref(s.ID), web.StatusError(h.Provision.ActivateAnyway(c.Request().Context(), s.ID, web.ActorOf(c)), 409, provision.ErrNotAllowed)
}
func (h *handler) retireRetry(c ec, s srv) (string, error) {
	return serverHref(s.ID), web.StatusError(drop1(h.Retire.RetryFailed(c.Request().Context(), s.ID, web.ActorOf(c), c.QueryParam("skip_stack") == "1")), 409, retire.ErrNotRetiring)
}
func (h *handler) cancelProvisioning(c ec, s srv) (string, error) {
	if s.State != "provisioning" || !s.ProvisionJobID.Valid {
		return "", echo.NewHTTPError(409, "nothing is being provisioned")
	}
	return serverHref(s.ID), ignoreErr(h.Jobs.Cancel(c.Request().Context(), s.ProvisionJobID.Int64, web.ActorOf(c)), jobs.ErrNotActive)
}
func (h *handler) retryForm(c ec, s srv) error {
	if s.State != "failed" {
		return web.Redirect(c, serverHref(s.ID))
	}
	return web.Render(c, 200, retryPage(h.sShell(c, T(c.Request().Context(), "servers.retry.title", A{"name": s.Name})), s, nil))
}
func (h *handler) retry(c ec, s srv) error {
	x := c.Request().Context()
	_, err := h.Provision.Retry(x, s.ID, c.FormValue("root_password"), c.FormValue("overwrite_dns") == "1", web.ActorOf(c))
	var fe provision.FieldErrors
	if errors.As(err, &fe) {
		return web.Render(c, 422, retryPage(h.sShell(c, T(x, "servers.retry.title", A{"name": s.Name})), s, translateMsgs(x, fe)))
	}
	chk(ignoreErr(err, provision.ErrNotAllowed))
	return web.Redirect(c, serverHref(s.ID))
}
func (h *handler) renderRetire(c ec, st int, s srv, typed, errMsg string, remove *bool) error {
	x, cons := c.Request().Context(), ok1(h.Retire.Consequences(c.Request().Context(), s.ID))
	rm := pick(remove != nil, remove != nil && *remove && cons.StackPossible, cons.StackDefault)
	return web.Render(c, st, retirePageView(h.sShell(c, T(x, "servers.retire.title", A{"name": s.Name})), cons, typed, errMsg, rm))
}
func (h *handler) retirePage(c ec, s srv) error {
	if s.State == "retired" || s.Retiring() {
		return web.Redirect(c, serverHref(s.ID))
	}
	return h.renderRetire(c, 200, s, "", "", nil)
}
func (h *handler) retirePost(c ec, s srv) error {
	x, remove := c.Request().Context(), c.FormValue("remove_stack") == "1"
	if _, err := h.Retire.Retire(x, s.ID, c.FormValue("name"), remove, web.ActorOf(c)); errors.Is(err, retire.ErrNameMismatch) {
		return h.renderRetire(c, 422, s, c.FormValue("name"), T(x, "servers.retire.mismatch"), &remove)
	} else {
		chk(web.StatusError(err, 409, retire.ErrNotAllowed))
	}
	return web.Redirect(c, serverHref(s.ID))
}
func (h *handler) renderIP(c ec, st int, s srv, ip string, keep, force bool, errs map[string]string) error {
	x := c.Request().Context()
	v := ipView{S: s, IP: ip, Keep: keep, Force: force, Errs: errs, DNS: ok1(store.DNSRecords(x, h.Store.DB.R, s.ID)), Previous: ok1(store.PreviousIPs(x, h.Store.DB.R, s.ID))}
	if names, err := h.Deploy.StackNamesIP(x, s.ID, "192.0.2.1"); err != nil {
		h.Log.Warn("servers: does the stack name the IP", "server", s.Name, "error", err)
	} else {
		v.NamesIP = names
	}
	return web.Render(c, st, ipPageView(h.sShell(c, T(x, "servers.ip.title", A{"name": s.Name})), v))
}
func (h *handler) ipPage(c ec, s srv) error {
	return h.renderIP(c, 200, s, c.QueryParam("ip"), true, false, nil)
}
func (h *handler) ipPost(c ec, s srv) error {
	x, f := c.Request().Context(), ipchange.Form{IP: c.FormValue("ip"), Keep: c.FormValue("keep") == "1", Force: c.FormValue("force") == "1"}
	job, err := h.IPChange.Change(x, s.ID, f, web.ActorOf(c))
	var fe ipchange.FieldErrors
	if errors.As(err, &fe) {
		return h.renderIP(c, 422, s, f.IP, f.Keep, f.Force, translateMsgs(x, fe))
	}
	chk(notFound(web.StatusError(err, 409, ipchange.ErrNotActive)))
	return web.Redirect(c, serverHref(s.ID)+"?job="+i64(job))
}
func (h *handler) forgetPrevious(c ec, s srv) (string, error) {
	return serverHref(s.ID) + "/health", web.NotFound(web.StatusError(h.IPChange.Forget(c.Request().Context(), s.ID, ok1(web.ParamID(c, "pid")), web.ActorOf(c)), 409, ipchange.ErrNotActive), ipchange.ErrNotFound)
}
func (h *handler) previousRows(x cx, s srv, now time.Time) (out []previousRow) {
	loc := i18n.From(x)
	for _, p := range ok1(store.PreviousIPs(x, h.Store.DB.R, s.ID)) {
		row := previousRow{PreviousIP: p, Word: T(x, "servers.previous.state."+p.State), Kind: cmp.Or(map[string]string{store.PreviousWorks: "ok", store.PreviousFails: "blocked"}[p.State], "unknown"), Since: loc.Ago(p.StateSince.Time), Left: loc.Time(p.Since.Time), Detail: T(x, "servers.previous.untested")}
		if last, ok := ok2(store.LatestPreviousResult(x, h.Store.DB.R, p.ID)); ok {
			row.When, row.At = loc.Ago(last.At.Time), loc.Time(last.At.Time)
			d := health.ParsePreviousDetail(last.Detail)
			switch {
			case last.Inconclusive:
				row.Detail = T(x, "servers.previous.inconclusive")
			case !last.OK:
				row.Detail = d.FirstError()
			case len(d.Endpoints) > 0:
				row.Detail = T(x, "servers.previous.passed", A{"first": d.Endpoints[0].FirstByteMS, "kbps": d.Endpoints[0].Kbps})
			default:
				row.Detail = ""
			}
		}
		hist := ok1(store.PreviousResultsSince(x, h.Store.DB.R, p.ID, db.At(now.Add(-24*time.Hour))))
		row.Strip = fillStrip(now, func(add func(time.Time, bool)) {
			for _, r := range hist {
				if !r.Inconclusive && r.Class != "skipped" && r.Class != "unavailable" {
					add(r.At.Time, r.OK)
				}
			}
		})
		out = append(out, row)
	}
	return out
}
func previousActions(x cx, s srv, p previousRow) (ui.Action, ui.Action) {
	return ui.Action{ID: "server.previous.back." + i64(p.ID), Label: "servers.previous.back", Method: "GET", Href: serverHref(s.ID) + "/ip?ip=" + p.IP, Small: true},
		ui.Action{ID: "server.previous.forget." + i64(p.ID), Label: "servers.previous.forget", Method: "POST", Href: serverHref(s.ID) + "/previous/" + i64(p.ID) + "/forget", Small: true, Confirm: confirm1(T(x, "servers.previous.forget.title", A{"ip": p.IP}), T(x, "servers.previous.forget.body", A{"name": s.Name}))}
}
func (h *handler) renderAddresses(c ec, st int, s srv, v *addressView) error {
	x := c.Request().Context()
	v = cmp.Or(v, &addressView{Saved: c.QueryParam("saved") == "1"})
	v.S, v.Addresses = s, ok1(h.Deploy.Addresses(x, s.ID))
	return web.Render(c, st, serverAddressPage(h.sShell(c, T(x, "servers.addr.title", A{"name": s.Name})), *v))
}
func (h *handler) addressesPost(c ec, s srv) error {
	x, ip, host := c.Request().Context(), c.FormValue("ip"), c.FormValue("hostname")
	if err := h.Deploy.AddAddress(x, s.ID, ip, host, web.ActorOf(c)); err != nil {
		var fe deploy.FieldErrors
		if errors.As(err, &fe) {
			return h.renderAddresses(c, 422, s, &addressView{IP: ip, Host: host, Errs: translateMsgs(x, fe)})
		}
		return err
	}
	return h.redeployAddresses(c, s)
}
func (h *handler) addressDelete(c ec, s srv) error {
	if err := h.Deploy.RemoveAddress(c.Request().Context(), s.ID, ok1(web.ParamID(c, "aid")), web.ActorOf(c)); err != nil {
		var fe deploy.FieldErrors
		if errors.As(err, &fe) {
			if m, ok := fe["address"]; ok {
				return echo.NewHTTPError(409, T(c.Request().Context(), m.Key, m.Args))
			}
		}
		return notFound(err)
	}
	return h.redeployAddresses(c, s)
}
func (h *handler) redeployAddresses(c ec, s srv) error {
	if _, err := h.Deploy.Apply(c.Request().Context(), s.ID, deploy.Target{Force: true}, "", web.ActorOf(c)); err != nil && !errors.Is(err, deploy.ErrNothingToChange) {
		h.Log.Warn("redeploy after an address change did not start", "server", s.ID, "error", err)
		return h.renderAddresses(c, 200, s, &addressView{RedeployErr: err.Error()})
	}
	return web.Redirect(c, serverHref(s.ID)+"/addresses?saved=1")
}

// ---- deploy, plans, rotation, rollout, stack --------------------------------

func (h *handler) changeView(x cx, s srv, jobParam int64, v *serverView) {
	if h.Deploy == nil || s.Retiring() || s.State == "retired" {
		return
	}
	if s.State == "failed" {
		if ok1(store.HasUploadedDeployment(x, h.Store.DB.R, s.ID)) {
			v.Actions = []ui.Action{act("server.logs", "servers.act.logs", "POST", serverHref(s.ID)+"/logs")}
		}
		return
	}
	if s.State != "active" {
		return
	}
	info, canRoll := ok1(h.Templates.Get(x, s.TemplateID)), h.Deploy.CanRollBack(x, s.ID)
	v.UpdateTo = pick(info.DefaultVersion > s.TemplateVersion, info.DefaultVersion, 0)
	v.Actions = h.serverActions(x, s, canRoll, info.Latest > 1, v.UpdateTo)
	if canRoll {
		if d, ok := ok2(store.LatestDeployment(x, h.Store.DB.R, s.ID)); ok {
			v.Rollback = &rollbackBand{d.Kind, d.Error, pick(d.JobID.Valid, "/jobs/"+i64(d.JobID.Int64), "")}
		}
	}
	id := jobParam
	if id == 0 {
		for _, j := range ok1(h.Jobs.List(x, jobs.Filter{Subject: store.ServerSubject(s.ID), States: []jobs.State{jobs.Queued, jobs.Running, jobs.Interrupted}, Limit: 5})) {
			if j.Type != provision.JobType && strings.HasPrefix(j.Type, "servers.") {
				id = j.ID
				break
			}
		}
	}
	if id != 0 {
		if j, err := h.Jobs.Job(x, id); err == nil && j.Subject == store.ServerSubject(s.ID) && j.Type != provision.JobType && strings.HasPrefix(j.Type, "servers.") {
			v.Change, _ = h.jobSide(x, id)
		}
	}
}
func (h *handler) serverActions(x cx, s srv, canRoll, otherVersions bool, updateTo int) (acts []ui.Action) {
	href := serverHref(s.ID)
	if canRoll {
		acts = append(acts, ui.Action{ID: "server.rollback", Label: "servers.act.rollback", Method: "GET", Href: href + "/rollback", Kind: ui.Primary})
	}
	if otherVersions {
		acts = append(acts, act("server.upgrade", pick(updateTo > 0, "servers.act.upgrade_available", "servers.act.upgrade"), "GET", href+"/upgrade"))
	}
	for _, a := range [][2]string{{"params", "servers.act.params"}, {"rotate", "servers.act.rotate"}, {"ip", "servers.act.ip"}, {"addresses", "servers.act.addresses"}} {
		acts = append(acts, act("server."+a[0], a[1], "GET", href+"/"+a[0]))
	}
	return append(acts,
		ui.Action{ID: "server.restart", Label: "servers.act.restart", Method: "POST", Href: href + "/restart", Confirm: confirm1(T(x, "servers.act.restart"), T(x, "servers.restart.body", A{"name": s.Name}))},
		ui.Action{ID: "server.images", Label: "servers.act.images", Method: "POST", Href: href + "/images", Confirm: confirm1(T(x, "servers.act.images"), T(x, "servers.images.body", A{"name": s.Name}))},
		ui.Action{ID: "server.reboot", Label: "servers.act.reboot", Method: "POST", Href: href + "/reboot", Confirm: confirm2(T(x, "servers.reboot.title", A{"name": s.Name}), T(x, "servers.reboot.body"), ts(x, "servers.reboot.c1", "servers.reboot.c2")...)},
		act("server.logs", "servers.act.logs", "POST", href+"/logs"),
	)
}
func epChange(x cx, e deploy.EndpointChange) (string, string) {
	k := pick(e.Change == "removed" || e.Change == "added", e.Change, pick(e.URIChanged, "uri", "changed"))
	return pick(k == "removed" || k == "uri", "look", "ok"), T(x, "servers.plan.ep."+k, A{"key": e.Key})
}
func parseTarget(c ec, kind string) deploy.Target {
	return deploy.Target{Kind: pick(kind == "rollback", deploy.KindRedeploy, kind), Version: int(web.FormID(c, "version")), Force: c.FormValue("force") == "1", Params: web.FormPrefixed(c, "param.")}
}
func (h *handler) planGet(c ec, s srv, kind string) error {
	x, t := c.Request().Context(), deploy.Target{Kind: kind}
	switch kind {
	case "redeploy":
		t.Force = c.QueryParam("force") == "1"
	case "upgrade":
		if t.Version = web.QueryInt(c, "version"); t.Version == 0 {
			t.Version = ok1(h.Templates.Get(x, s.TemplateID)).DefaultVersion
		}
	case "rollback":
		var err error
		if t, err = h.Deploy.RollBack(x, s.ID); errors.Is(err, deploy.ErrNoRollBack) {
			return web.Redirect(c, serverHref(s.ID))
		}
		chk(err)
	}
	return h.renderPlan(c, 200, s, kind, t, nil)
}
func (h *handler) planPost(c ec, s srv) error {
	k := c.FormValue("kind")
	k = pick(k == "upgrade" || k == "params" || k == "redeploy" || k == "rollback", k, "redeploy")
	return h.renderPlan(c, 200, s, k, parseTarget(c, k), nil)
}
func (h *handler) applyPost(c ec, s srv) error {
	kind := c.FormValue("kind")
	t := parseTarget(c, kind)
	job, err := h.Deploy.Apply(c.Request().Context(), s.ID, t, c.FormValue("hash"), web.ActorOf(c))
	var fe deploy.FieldErrors
	var re *deploy.RenderError
	switch {
	case errors.As(err, &fe):
		return h.renderPlan(c, 422, s, kind, t, fe)
	case errors.Is(err, deploy.ErrNothingToChange):
		return h.renderPlan(c, 200, s, kind, t, nil)
	case errors.Is(err, deploy.ErrNotActive):
		return web.Redirect(c, serverHref(s.ID))
	case errors.As(err, &re):
		return h.renderPlan(c, 422, s, kind, t, nil)
	}
	chk(err)
	return web.Redirect(c, serverHref(s.ID)+"?job="+i64(job))
}
func (h *handler) renderPlan(c ec, status int, s srv, kind string, t deploy.Target, refused deploy.FieldErrors) error {
	x := c.Request().Context()
	web.NoStore(c)
	v := planView{S: s, Kind: kind, Form: kind == "upgrade" || kind == "params", Version: cmp.Or(t.Version, s.TemplateVersion)}
	plan, err := h.Deploy.Plan(x, s.ID, t)
	var re *deploy.RenderError
	switch {
	case errors.Is(err, deploy.ErrNotActive):
		return web.Redirect(c, serverHref(s.ID))
	case errors.As(err, &re):
		v.Err, status = T(x, "servers.plan.render_error", A{"error": re.Message}), 422
	default:
		chk(notFound(err))
		v.Plan, v.Version = &plan, plan.ToVersion
	}
	v.Title = T(x, "servers.plan."+cmp.Or(map[string]string{"upgrade": "upgrade", "params": "params", "rollback": "rollback"}[kind], "redeploy")+".title", A{"name": s.Name, "from": vlabel(s.TemplateVersion), "to": vlabel(v.Version)})
	v.Note = T(x, "servers.plan.note", A{"name": s.Name, "time": i18n.From(x).Clock(h.Deploy.Now())})
	if v.Form {
		if refused == nil && v.Plan != nil {
			refused = v.Plan.Problems
		}
		h.planForm(x, &v, t, refused)
	}
	if v.Plan != nil {
		h.fillPlan(x, &v, t)
	}
	return web.Render(c, status, planPage(h.sShell(c, v.Title), v))
}
func (h *handler) planForm(x cx, v *planView, t deploy.Target, errs map[string]deploy.Msg) {
	s := v.S
	if v.Kind == "upgrade" {
		v.Versions = versionOptions(x, ok1(h.Templates.Versions(x, s.TemplateID)), s.TemplateVersion)
	}
	m := h.loadManifest(x, s.TemplateID, v.Version)
	if m == nil {
		return
	}
	stored, secret := store.ParseParams(s.Params), ok1(sealed.OpenParams(h.Vault, s.ID, s.ParamsSecret))
	for _, p := range m.Parameters {
		pf := paramField{Parameter: p, Name: "param." + p.Key}
		if p.Secret {
			if _, has := secret[p.Key]; has {
				pf.Help = T(x, "servers.plan.secret_kept")
			}
		} else if given, ok := t.Params[p.Key]; ok {
			pf.Value = given
		} else if stored[p.Key] != "" {
			pf.Value = stored[p.Key]
		} else if p.Default != nil {
			pf.Value = *p.Default
		}
		if msg, ok := errs["param."+p.Key]; ok {
			pf.Err = T(x, msg.Key, msg.Args)
		}
		v.Fields = append(v.Fields, pf)
	}
}
func (h *handler) fillPlan(x cx, v *planView, t deploy.Target) {
	p, loc, added, removed := v.Plan, i18n.From(x), 0, 0
	for _, f := range p.Files {
		added, removed = added+pick(f.Change == "added", 1, 0), removed+pick(f.Change == "removed", 1, 0)
		note := pick(f.SecretOnly, T(x, "servers.plan.secret_only"), pick(f.Change == "changed" && f.ModeFrom != f.ModeTo, T(x, "servers.plan.mode", A{"from": fmt.Sprintf("%04o", f.ModeFrom), "to": fmt.Sprintf("%04o", f.ModeTo)}), ""))
		v.Diff.Files = append(v.Diff.Files, ui.DiffFile{Path: f.Path, Change: f.Change, Hunks: ui.ParseUnified(f.Diff), Note: note})
	}
	for _, s := range []struct {
		k string
		n int
	}{{"files", len(p.Files)}, {"added", added}, {"removed", removed}, {"generated", len(p.NewGenerated)}} {
		if s.n > 0 {
			v.Summary = append(v.Summary, loc.N("servers.plan.sum."+s.k, int64(s.n)))
		}
	}
	if slices.ContainsFunc(p.Endpoints, func(e deploy.EndpointChange) bool { return e.URIChanged }) {
		v.Summary = append(v.Summary, T(x, "servers.plan.sum.uri"))
	}
	if p.Force && p.UploadCount > 0 {
		v.Summary = append(v.Summary, loc.N("servers.plan.sum.forced", int64(p.UploadCount)))
	}
	if v.Missing = len(p.MissingParams) > 0 || len(p.Problems) > 0; v.Missing {
		return
	}
	fields, href := map[string]string{"kind": v.Kind, "version": itoa(p.ToVersion), "hash": p.Hash}, serverHref(v.S.ID)+"/apply"
	for k, val := range t.Params {
		fields["param."+k] = val
	}
	if p.Empty {
		fields["force"], fields["hash"] = "1", ""
		v.Act = &ui.Action{ID: "server.force", Label: "servers.plan.force", Method: "POST", Href: href, Fields: fields, Confirm: confirm1(T(x, "servers.plan.force"), T(x, "servers.plan.force.body", A{"name": v.S.Name}))}
		return
	}
	if p.Force {
		fields["force"] = "1"
	}
	v.Act = &ui.Action{ID: "server.apply", Label: "servers.plan.apply." + v.Kind, Method: "POST", Href: href, Fields: fields, Kind: ui.Primary, Key: "a"}
}
func (h *handler) rotatePage(c ec, s srv) error {
	x, keys := c.Request().Context(), ok1(h.Deploy.RotatableKeys(c.Request().Context(), s.ID))
	subs, links, ok, err := h.usage(x, s.ID)
	chk(err)
	usage := pick(ok && (links > 0 || len(subs) > 0), T(x, "servers.rotate.usage", A{"links": links, "subs": len(subs)}), T(x, "servers.rotate.usage_none"))
	return web.Render(c, 200, rotatePageView(h.sShell(c, T(x, "servers.rotate.title", A{"name": s.Name})), s, keys, usage))
}
func rolloutParams(c ec) map[int64]map[string]string {
	out := map[int64]map[string]string{}
	for rest, val := range web.FormPrefixed(c, "param.") {
		idStr, key, ok := strings.Cut(rest, ".")
		if id, err := strconv.ParseInt(idStr, 10, 64); ok && err == nil {
			if out[id] == nil {
				out[id] = map[string]string{}
			}
			out[id][key] = val
		}
	}
	return out
}
func (h *handler) renderRolloutPlan(c ec, status int, refused deploy.FieldErrors) error {
	x := c.Request().Context()
	web.NoStore(c)
	ids, params := web.FormIDs(c, "server"), rolloutParams(c)
	items, err := h.Deploy.PlanRolloutWith(x, ids, params)
	v := rolloutPlanView{ServerIDs: ids}
	if errors.Is(err, deploy.ErrMixedTemplates) || errors.Is(err, deploy.ErrNothingToRoll) {
		v.Err = T(x, pick(errors.Is(err, deploy.ErrMixedTemplates), "servers.rollout.err.mixed", "servers.rollout.err.none"))
	} else {
		chk(notFound(err))
	}
	byID, pDefs := h.serverMap(x), map[string]manifest.Parameter{}
	if len(items) > 0 {
		v.To = items[0].To
		if man := h.loadManifest(x, byID[items[0].ServerID].TemplateID, items[0].To); man != nil {
			for _, p := range man.Parameters {
				pDefs[p.Key] = p
			}
		}
	}
	v.CanStart = len(items) > 0
	runnable := 0
	for _, it := range items {
		row := rolloutPlanItem{RolloutItemPlan: it, Flag: flag(byID[it.ServerID].Country)}
		if it.Skip == "" && it.Problem != "" {
			v.CanStart = false
		} else if it.Skip == "" {
			runnable++
			for _, key := range it.MissingParams {
				pf := paramField{Parameter: manifest.Parameter{Label: key}, Name: "param." + i64(it.ServerID) + "." + key}
				if p, ok := pDefs[key]; ok {
					pf.Parameter = p
				}
				pf.Value = pick(!pf.Secret, params[it.ServerID][key], "")
				if msg, ok := refused["server."+i64(it.ServerID)+".param."+key]; ok {
					pf.Err = T(x, msg.Key, msg.Args)
				}
				row.Fields = append(row.Fields, pf)
			}
			v.CanStart = v.CanStart && len(it.MissingParams) == 0
		}
		v.Items = append(v.Items, row)
	}
	v.CanStart = v.CanStart && runnable > 0
	return web.Render(c, status, rolloutPlanPage(h.sShell(c, T(x, "servers.rollout.plan.title", A{"n": len(items), "to": vlabel(v.To)})), v))
}
func (h *handler) rolloutStart(c ec) error {
	id, err := h.Deploy.StartRollout(c.Request().Context(), web.FormIDs(c, "server"), rolloutParams(c), web.ActorOf(c))
	var fe deploy.FieldErrors
	if errors.As(err, &fe) {
		return h.renderRolloutPlan(c, 422, fe)
	}
	if errors.Is(err, deploy.ErrMixedTemplates) || errors.Is(err, deploy.ErrNothingToRoll) || errors.Is(err, deploy.ErrRolloutProblem) {
		return h.renderRolloutPlan(c, 422, nil)
	}
	chk(notFound(err))
	return web.Redirect(c, "/servers/rollouts/"+i64(id))
}
func (h *handler) rolloutPage(c ec) error {
	x, id := c.Request().Context(), ok1(web.ParamID(c, "id"))
	ro, items, byID := okNF(store.GetRollout(x, h.Store.DB.R, id)), ok1(store.RolloutItems(x, h.Store.DB.R, id)), h.serverMap(x)
	var rows []rolloutRow
	counts, prevName := map[string]int{}, ""
	for _, it := range items {
		counts[it.State]++
		s, ok := byID[it.ServerID]
		if !ok {
			return echo.ErrNotFound
		}
		row := rolloutRow{RolloutItem: it, Name: s.Name, Flag: flag(s.Country)}
		switch it.State {
		case "waiting":
			row.Step = pick(ro.State == "running" && prevName != "", T(x, "servers.rollout.waits", A{"name": prevName}), T(x, "servers.rollout.not_started"))
		case "skipped":
			row.Step = T(x, it.Error)
		case "failed":
			row.Step = it.Error
		case "done":
			row.Step = T(x, "servers.rollout.done_step")
		case "running":
			if it.JobID.Valid {
				if steps, err := h.Jobs.Steps(x, it.JobID.Int64); err == nil {
					for _, st := range steps {
						if st.State == string(jobs.Running) {
							row.Step = T(x, "job.servers.deploy.step."+st.Name)
						}
					}
				}
			}
		}
		prevName, rows = s.Name, append(rows, row)
	}
	sort.SliceStable(rows, func(i, j int) bool { return rows[i].Position < rows[j].Position })
	return web.Render(c, 200, rolloutProgressPage(h.sShell(c, T(x, "servers.rollout.title", A{"to": vlabel(ro.ToVersion)})), ro, rows, counts))
}
func (h *handler) openDeployedFiles(x cx, depID int64, mask *deploy.Masker) map[string][]byte {
	rows := ok1(store.DeployedFiles(x, h.Store.DB.R, depID))
	out := make(map[string][]byte, len(rows))
	for _, f := range rows {
		b := ok1(sealed.OpenFile(h.Vault, depID, f.Path, f.Content))
		if mask != nil {
			b = mask.Apply(b)
		}
		out[f.Path] = b
	}
	return out
}
func (h *handler) loadDeployment(c ec, s srv) store.Deployment {
	dep, err := store.GetDeployment(c.Request().Context(), h.Store.DB.R, ok1(web.ParamID(c, "deployment")))
	if err != nil || dep.ServerID != s.ID {
		chk(echo.ErrNotFound)
	}
	return dep
}
func (h *handler) stackTab(c ec, s srv) error {
	if s.State == "provisioning" {
		return web.Redirect(c, serverHref(s.ID))
	}
	x, loc := c.Request().Context(), i18n.From(c.Request().Context())
	web.NoStore(c)
	v := stackView{S: s, Secrets: map[string]bool{}, CanRoll: h.Deploy != nil && s.State == "active" && !s.Retiring() && h.Deploy.CanRollBack(x, s.ID)}
	cur, ok := ok2(store.CurrentDeployment(x, h.Store.DB.R, s.ID))
	if ok && s.State != "retired" {
		v.Dep, v.DepNote = &cur, T(x, "servers.stack.deployed", A{"time": loc.Time(cur.StartedAt.Time), "version": vlabel(cur.TemplateVersion), "kind": T(x, "servers.dep.kind."+cur.Kind)})
		mask, contents := deploy.Mask(ok1(h.Deploy.StoredSecrets(x, s, &cur))), h.openDeployedFiles(x, cur.ID, nil)
		paths := make([]string, 0, len(contents))
		for p, b := range contents {
			v.Secrets[p], paths = string(mask.Apply(b)) != string(b), append(paths, p)
		}
		slices.Sort(paths)
		v.Files, v.Selected = ui.TreeRows(paths), c.QueryParam("file")
		if _, exists := contents[v.Selected]; !exists {
			v.Selected = firstFile(v.Files)
		}
		if v.Selected != "" {
			v.Code, v.RevealHref = ui.Highlight(v.Selected, mask.Apply(contents[v.Selected])), pick(v.Secrets[v.Selected], serverHref(s.ID)+"/stack/files/"+i64(cur.ID)+"/"+v.Selected, "")
		}
	}
	for _, d := range ok1(store.Deployments(x, h.Store.DB.R, s.ID)) {
		row := stackDeployment{Deployment: d, Current: ok && d.ID == cur.ID, Result: T(x, cmp.Or(map[string]string{"succeeded": "servers.dep.state.succeeded", "failed": "servers.dep.state.failed"}[d.State], "servers.dep.state.running"))}
		if d.Uploaded {
			row.Result += " · " + loc.N("servers.dep.files", int64(d.FilesChanged))
			if _, has := ok2(store.PreviousUploading(x, h.Store.DB.R, s.ID, d.ID)); has && d.State == "succeeded" && s.State != "retired" {
				row.DiffHref = serverHref(s.ID) + "/stack/diff/" + i64(d.ID)
			}
		}
		v.History = append(v.History, row)
	}
	return web.Render(c, 200, stackPage(h.sShell(c, T(x, "servers.stack.title", A{"name": s.Name})), v))
}
func (h *handler) stackFile(c ec, s srv) error {
	x, dep, p := c.Request().Context(), h.loadDeployment(c, s), strings.TrimPrefix(c.Param("*"), "/")
	for _, f := range ok1(store.DeployedFiles(x, h.Store.DB.R, dep.ID)) {
		if f.Path == p {
			web.NoStore(c)
			return web.Render(c, 200, stackCode(p, ui.Highlight(p, ok1(sealed.OpenFile(h.Vault, dep.ID, f.Path, f.Content))), ""))
		}
	}
	return echo.ErrNotFound
}
func (h *handler) stackDiff(c ec, s srv) error {
	x, dep := c.Request().Context(), h.loadDeployment(c, s)
	prev, ok := ok2(store.PreviousUploading(x, h.Store.DB.R, s.ID, dep.ID))
	if !dep.Uploaded || !ok {
		return echo.ErrNotFound
	}
	web.NoStore(c)
	om, nm := ok2(h.Deploy.DiffMaskers(x, s, prev, dep))
	dv, _ := buildDiffView(x, h.openDeployedFiles(x, prev.ID, &om), h.openDeployedFiles(x, dep.ID, &nm), c.QueryParam("view") == "split")
	return web.Render(c, 200, stackDiffPage(h.sShell(c, T(x, "servers.stack.diff.title", A{"name": s.Name})), s, prev, dep, dv))
}

// ---- health, stats, AI IP reputation ----------------------------------------

func reasonText(x cx, raw string) string {
	if r, ok := health.ParseReason(raw); ok {
		return health.RenderReason(i18n.From(x), r)
	}
	return ""
}
func (h *handler) healthTab(c ec, s srv) error {
	if s.State != "active" || s.Retiring() {
		return web.Redirect(c, serverHref(s.ID))
	}
	x := c.Request().Context()
	v, rng := h.buildHealth(x, s, c.QueryParam("range"))
	v.AI, v.Msg = h.aiView(x, s.ID, ""), c.QueryParam("msg")
	if st := web.QueryID(c, "airun"); st > 0 && st <= h.AI.Now().Unix() && h.AI.Now().Unix()-st < 180 {
		v.AI.PollHref = serverHref(s.ID) + "/health?airun=" + i64(st)
	}
	if st := web.QueryID(c, "run"); st > 0 && h.Health.Now().Unix()-st < 60 {
		v.PollHref = serverHref(s.ID) + "/health?range=" + rng + "&run=" + i64(st)
	}
	return web.Render(c, 200, healthPage(h.sShell(c, s.Name+" · "+T(x, "servers.tab.health")), v))
}
func (h *handler) buildHealth(x cx, s srv, rangeParam string) (healthView, string) {
	loc, now := i18n.From(x), h.Health.Now()
	hr := ok1(store.GetHealth(x, h.Store.DB.R, s.ID))
	home, homeSince := ok2(store.GetHome(x, h.Store.DB.R))
	detail := health.ParseDetail(hr.Detail)
	v := healthView{S: s, HR: hr, Home: home, HomeSince: pick(home != store.HomeOnline && !homeSince.IsZero(), loc.Ago(homeSince.Time), ""), Previous: h.previousRows(x, s, now)}
	if detail.Candidate != "" && detail.Candidate != hr.Health && detail.Candidate != health.Paused && hr.CandidateCount > 0 {
		v.Pending = T(x, "health.pending", A{"state": T(x, "servers.health."+detail.Candidate), "reason": health.RenderReason(loc, detail.Reason), "n": hr.CandidateCount})
	}
	h.buildMatrix(x, s, now, &v)
	rng := h.buildTimeline(x, s, hr, now, rangeParam, &v)
	return v, rng
}
func (h *handler) buildMatrix(x cx, s srv, now time.Time, v *healthView) {
	type (
		selfD struct {
			Checks []struct {
				Kind, Message string
				Pass          bool
			}
			Error string
		}
		proxyD struct {
			ConnectMS   int    `json:"connect_ms"`
			FirstByteMS int    `json:"first_byte_ms"`
			Kbps        int    `json:"kbps"`
			Error       string `json:"error"`
		}
		extD struct {
			Region, Error, Reason string
			MS                    int
		}
	)
	loc, q, since := i18n.From(x), h.Store.DB.R, db.At(now.Add(-24*time.Hour))
	cfg, refs, eps := ok1(h.Health.Config(x)), ok1(store.RecentReferences(x, q, 1)), ok1(store.Endpoints(x, q, s.ID))
	selfs, selfHist := ok1(store.LatestResults(x, q, s.ID, "self")), ok1(store.ResultsSince(x, q, s.ID, "self", since))
	proxies, proxyHist := ok1(store.LatestResults(x, q, s.ID, "proxy")), ok1(store.ResultsSince(x, q, s.ID, "proxy", since))
	ext, extHist := ok1(store.LatestResults(x, q, s.ID, "external")), ok1(store.ResultsSince(x, q, s.ID, "external", since))
	add := func(r ...matrixRow) { v.Matrix = append(v.Matrix, r...) }
	grp := func(k string) { add(matrixRow{Group: T(x, k)}) }
	noRes := func(label, sub, k string) matrixRow {
		return matrixRow{Label: label, Sub: sub, Kind: "unknown", Result: T(x, k)}
	}
	mkRow := func(label, sub string, r store.CheckResult, every time.Duration, res, det string, hist []store.CheckResult, ep, vn string) matrixRow {
		return matrixRow{Label: label, Sub: sub, Kind: pick(r.Inconclusive || r.At.Before(now.Add(-2*every)), "unknown", pick(r.OK, "ok", "broken")), Result: res, Detail: det, When: loc.Ago(r.At.Time), At: loc.Time(r.At.Time), Strip: strip24h(hist, ep, vn, now)}
	}
	grp("health.m.home")
	ref := matrixRow{Label: T(x, "health.m.reference"), Kind: map[string]string{store.HomeOnline: "ok", store.HomeForeignUnreachable: "look", store.HomeOffline: "broken"}[v.Home], Result: T(x, "health.home."+v.Home)}
	if len(refs) > 0 {
		d := unmarshalJSON[health.RefDetail](refs[0].Detail)
		ref.When, ref.At = loc.Ago(refs[0].At.Time), loc.Time(refs[0].At.Time)
		ref.Detail = T(x, "health.m.reference_detail", A{"dom": okCount(d.Domestic), "dom_n": len(d.Domestic), "for": okCount(d.Foreign), "for_n": len(d.Foreign)})
	}
	add(ref)
	grp("health.m.self")
	if len(selfs) == 0 {
		add(noRes(T(x, "health.m.none"), "", "health.m.no_result"))
	}
	for _, r := range selfs {
		d, cls := unmarshalJSON[selfD](r.Detail), cmp.Or(r.Class, pick(r.OK, "ok", ""))
		res := cls
		if loc.Has("health.self." + cls) {
			res = T(x, "health.self."+cls)
		} else if r.OK {
			res = T(x, "health.m.ok")
		}
		add(mkRow(T(x, "health.m.self_check"), "", r, cfg.SelfEvery, res, d.Error, selfHist, "", ""))
		for _, ch := range d.Checks {
			k := pick(ch.Pass, "ok", "broken")
			add(matrixRow{Label: ch.Kind, Kind: k, Result: T(x, "health.m.check_"+k), Detail: ch.Message, Indent: true})
		}
	}
	if len(eps) > 0 {
		grp("health.m.proxy")
		byKey := make(map[string]store.CheckResult, len(proxies))
		for _, r := range proxies {
			byKey[r.EndpointKey] = r
		}
		for _, e := range eps {
			label := cmp.Or(e.DisplayName, e.Key)
			if r, ok := byKey[e.Key]; !ok {
				add(noRes(label, e.Key, "health.m.no_result"))
			} else {
				d := unmarshalJSON[proxyD](r.Detail)
				det := strings.TrimSpace(pick(r.OK, T(x, "health.m.proxy_detail", A{"connect": d.ConnectMS, "first": d.FirstByteMS, "kbps": d.Kbps}), d.Error) + pick(r.Inconclusive, " "+T(x, "health.m.inconclusive"), ""))
				add(mkRow(label, e.Key, r, cfg.SelfEvery, pick(r.OK, T(x, "health.m.ok"), r.Class), det, proxyHist, e.Key, ""))
			}
		}
	}
	var newest db.Time
	for _, r := range ext {
		if r.At.After(newest.Time) {
			newest = r.At
		}
	}
	cities, byRegion := map[string]string{}, map[string][]store.CheckResult{}
	if known, err := store.CheckhostNodes(x, q); err == nil {
		for _, n := range known {
			cities[n.Name] = n.City
		}
	}
	var meta *store.CheckResult
	for i, r := range ext {
		if !r.At.Equal(newest.Time) {
			continue
		}
		if r.Vantage == "check-host" {
			meta = &ext[i]
		} else {
			reg := unmarshalJSON[extD](r.Detail).Region
			byRegion[reg] = append(byRegion[reg], r)
		}
	}
	nodeRows := func(region string) (rows []matrixRow) {
		list := byRegion[region]
		sort.Slice(list, func(i, j int) bool { return list[i].Vantage < list[j].Vantage })
		for _, r := range list {
			d, short := unmarshalJSON[extD](r.Detail), strings.TrimSuffix(r.Vantage, ".node.check-host.net")
			rows = append(rows, mkRow(cmp.Or(cities[r.Vantage], short), short, r, cfg.ExternalEvery, pick(r.OK, T(x, "health.m.connected"), r.Class), pick(r.OK, itoa(d.MS)+" ms", d.Error), extHist, "", r.Vantage))
		}
		return rows
	}
	if ru, abroad := nodeRows("ru"), nodeRows("abroad"); len(ru)+len(abroad) > 0 {
		for _, rg := range []struct {
			k string
			r []matrixRow
		}{{"health.m.ru", ru}, {"health.m.abroad", abroad}} {
			grp(rg.k)
			add(pick(len(rg.r) > 0, rg.r, []matrixRow{noRes("check-host.net", "", "health.m.no_nodes")})...)
		}
	} else {
		grp("health.m.nodes")
		row := noRes("check-host.net", "", "health.m.no_result")
		if meta != nil {
			row.Result, row.Detail, row.When, row.At = T(x, "health.ext."+meta.Class), unmarshalJSON[extD](meta.Detail).Reason, loc.Ago(meta.At.Time), loc.Time(meta.At.Time)
		}
		add(row)
	}
}
func okCount(ps []health.RefProbe) (n int) {
	for _, p := range ps {
		n += pick(p.OK, 1, 0)
	}
	return n
}
func fillStrip(now time.Time, iter func(add func(time.Time, bool))) []string {
	const cells, step = 48, 30 * time.Minute
	out, start := slices.Repeat([]string{ui.CellNone}, cells), now.Add(-cells*step)
	iter(func(at time.Time, ok bool) {
		if i := int(at.Sub(start) / step); i >= 0 && i < cells && (!ok || out[i] == ui.CellNone) {
			out[i] = pick(ok, ui.CellOK, ui.CellFail)
		}
	})
	return out
}
func strip24h(rs []store.CheckResult, endpoint, vantage string, now time.Time) []string {
	return fillStrip(now, func(add func(time.Time, bool)) {
		for _, r := range rs {
			if (endpoint == "" || r.EndpointKey == endpoint) && (vantage == "" || r.Vantage == vantage) && !r.Inconclusive && r.Class != "skipped" && r.Class != "unavailable" {
				add(r.At.Time, r.OK)
			}
		}
	})
}
func (h *handler) buildTimeline(x cx, s srv, hr store.Health, now time.Time, rangeParam string, v *healthView) string {
	loc, spans := i18n.From(x), map[string]time.Duration{"24h": 24 * time.Hour, "7d": 7 * 24 * time.Hour, "30d": 30 * 24 * time.Hour}
	rng := pick(spans[rangeParam] > 0, rangeParam, "24h")
	from, to := now.Add(-spans[rng]), now
	if !s.ActivatedAt.IsZero() && s.ActivatedAt.After(from) {
		from = s.ActivatedAt.Time
	}
	v.Ranges, v.TimelineFrom, v.TimelineTo, v.Axis = rangeChips(x, serverHref(s.ID)+"/health", rng), from, to, timeAxis(loc, from, to, rng == "24h")
	list := ok1(events.List(x, h.Store.DB.R, events.Filter{Type: "server.health_changed", Subject: store.ServerSubject(s.ID), Limit: 500}))
	slices.Reverse(list)
	decode := func(e events.Event) (fromS, toS, reason string) {
		fromS, _ = e.Payload["from"].(string)
		toS, _ = e.Payload["to"].(string)
		reason, _ = e.Payload["reason"].(string)
		if key, _ := e.Payload["reason_key"].(string); key != "" {
			args, _ := e.Payload["reason_args"].(map[string]any)
			reason = health.RenderReason(loc, health.Reason{Key: key, Args: args})
		}
		return
	}
	cur, at, dur := hr.Health, from, map[string]time.Duration{}
	for _, e := range list {
		if e.Time.After(from) {
			cur, _, _ = decode(e)
			break
		}
	}
	push := func(kind string, a, b time.Time) {
		if b.After(a) {
			dur[kind] += b.Sub(a)
			v.Segments = append(v.Segments, ui.Segment{Kind: healthKinds[kind], From: a, To: b, Title: T(x, "servers.health."+kind) + " · " + loc.Time(a) + " – " + loc.Time(b)})
		}
	}
	for _, e := range list {
		if e.Time.After(from) {
			_, toS, _ := decode(e)
			push(cur, at, e.Time.Time)
			cur, at = toS, e.Time.Time
		}
	}
	push(cur, at, to)
	for _, k := range listHealths {
		if dur[k] > 0 {
			v.Legend = append(v.Legend, legendRow{healthKinds[k], T(x, "servers.health."+k), loc.Duration(dur[k].Round(time.Minute))})
		}
	}
	for i := len(list) - 1; i >= 0; i-- {
		if e := list[i]; !e.Time.Before(from) {
			fromS, toS, reason := decode(e)
			v.Changes = append(v.Changes, changeRow{loc.Time(e.Time.Time), T(x, "servers.health."+fromS), T(x, "servers.health."+toS), reason})
		}
	}
	return rng
}
func (h *handler) runChecks(c ec, s srv) error {
	res, err := h.Health.RunNow(c.Request().Context(), s.ID, web.ActorOf(c))
	if errors.Is(err, health.ErrNotActive) {
		return web.Redirect(c, serverHref(s.ID))
	}
	chk(err)
	return web.Redirect(c, serverHref(s.ID)+"/health?msg="+pick(res.Busy, "busy", pick(res.OverBudget, "over_budget", "queued"))+pick(res.Busy, "", "&run="+i64(h.Health.Now().Unix())))
}
func (h *handler) resumeChecks(c ec, s srv) (string, error) {
	return serverHref(s.ID) + "/health?run=" + i64(h.Health.Now().Unix()), h.Health.Resume(c.Request().Context(), s.ID, web.ActorOf(c))
}
func (h *handler) renderPause(c ec, status int, s srv, errMsg string, dialog bool) error {
	x, every := c.Request().Context(), ""
	if d, err := h.Settings.GetDuration(x, conf.SelfcheckEvery); err == nil {
		every = i18n.From(x).Duration(d)
	}
	if dialog {
		return web.Render(c, status, pauseDialog(s, every, errMsg))
	}
	return web.Render(c, status, pausePage(h.sShell(c, T(x, "health.pause.title", A{"name": s.Name})), s, every, errMsg))
}
func (h *handler) pause(c ec, s srv) error {
	x := c.Request().Context()
	d, forever, ok := parsePause(c.FormValue("d"))
	if !ok {
		return h.renderPause(c, 422, s, T(x, "health.pause.err"), false)
	}
	chk(h.Health.Pause(x, []int64{s.ID}, d, forever, web.ActorOf(c)))
	return web.Redirect(c, serverHref(s.ID)+"/health")
}
func containerKind(state string) string {
	return cmp.Or(map[string]string{"running": "ok", "restarting": "look", "exited": "broken", "dead": "broken", "paused": "paused"}[state], "unknown")
}
func optNum[T ~float64 | ~int64](p *T) (float64, bool) {
	if p == nil {
		return 0, false
	}
	return float64(*p), true
}
func (h *handler) statsTab(c ec, s srv) error {
	if s.State != "active" || s.Retiring() {
		return web.Redirect(c, serverHref(s.ID))
	}
	x := c.Request().Context()
	return web.Render(c, 200, statsPage(h.sShell(c, s.Name+" · "+T(x, "servers.tab.stats")), h.buildStats(x, s, stats.ParseRange(c.QueryParam("range")))))
}
func (h *handler) buildStats(x cx, s srv, r stats.Range) statsView {
	loc := i18n.From(x)
	v := statsView{S: s, Ranges: rangeChips(x, serverHref(s.ID)+"/stats", string(r))}
	series := ok1(h.Stats.Series(x, s.ID, r))
	cur, ok := ok2(h.Stats.Latest(x, s.ID))
	if !ok {
		return v
	}
	rxT, txT := ok2(h.Stats.TrafficToday(x, s.ID))
	rxM, txM := ok2(h.Stats.TrafficMonth(x, s.ID))
	v.SampleAt, v.Containers = loc.Ago(cur.Sample.At.Time), cur.Containers
	p, cpu := cur.Point, "—"
	if p.CPU != nil {
		cpu = fmt.Sprintf("%.0f %%", *p.CPU)
	}
	load, mem, disk := fmt.Sprintf("%.2f", p.Load1), fmt.Sprintf("%.0f %%", p.MemPct), fmt.Sprintf("%.0f %%", p.DiskPct)
	v.Now = []statCell{
		{T(x, "stats.cpu"), cpu, ""}, {T(x, "stats.load"), load, ""},
		{T(x, "stats.memory"), mem, HumanBytes(p.MemUsed) + " / " + HumanBytes(p.MemTotal)},
		{T(x, "stats.disk"), disk, HumanBytes(p.DiskUsed) + " / " + HumanBytes(p.DiskTotal)},
		{T(x, "stats.traffic_today"), HumanBytes(rxT + txT), "↓ " + HumanBytes(rxT) + " · ↑ " + HumanBytes(txT)},
		{T(x, "stats.traffic_month"), HumanBytes(rxM + txM), "↓ " + HumanBytes(rxM) + " · ↑ " + HumanBytes(txM)},
		{T(x, "stats.uptime"), loc.Duration(time.Duration(cur.Sample.Uptime) * time.Second), ""},
	}
	axis := timeAxis(loc, series.From, series.To, r == stats.Range24h)
	line := func(name, class string, f func(stats.Point) (float64, bool)) ui.Series {
		sr := ui.Series{Name: name, Class: class}
		for _, pt := range series.Points {
			val, ok := f(pt)
			sr.Points = append(sr.Points, pick(ok, ui.P(pt.At, val), ui.Point{At: pt.At}))
		}
		return sr
	}
	add := func(id, title, last string, max float64, sr ...ui.Series) {
		cv := chartView{ID: id, Title: title, Last: last, Series: sr, Axis: axis, Range: ui.Range{From: series.From, To: series.To, Gap: series.Gap, Max: max, Label: title}}
		for _, one := range sr {
			if len(sr) > 1 {
				cv.Legend = append(cv.Legend, one.Name)
			}
			for i := 1; i < len(one.Points) && !cv.Gaps; i++ {
				cv.Gaps = one.Points[i].At.Sub(one.Points[i-1].At) > series.Gap
			}
		}
		v.Charts = append(v.Charts, cv)
	}
	for _, sp := range []struct {
		id, k, last string
		max         float64
		fn          func(stats.Point) (float64, bool)
	}{
		{"cpu", "stats.cpu", cpu, 100, func(pt stats.Point) (float64, bool) { return optNum(pt.CPU) }},
		{"load", "stats.load", load, 0, func(pt stats.Point) (float64, bool) { return pt.Load1, true }},
		{"memory", "stats.memory", mem, 100, func(pt stats.Point) (float64, bool) { return pt.MemPct, true }},
		{"disk", "stats.disk", disk, 100, func(pt stats.Point) (float64, bool) { return pt.DiskPct, true }},
	} {
		add(sp.id, T(x, sp.k), sp.last, sp.max, line(sp.id, "", sp.fn))
	}
	add("traffic", T(x, "stats.traffic")+" · "+T(x, pick(series.Hourly, "stats.per_hour", "stats.per_sample")), "", 0,
		line(T(x, "stats.rx"), "", func(pt stats.Point) (float64, bool) { return optNum(pt.RX) }),
		line(T(x, "stats.tx"), "chart-b", func(pt stats.Point) (float64, bool) { return optNum(pt.TX) }))
	return v
}
func (h *handler) aiView(x cx, id int64, mode string) aiView {
	v := aiView{ServerID: id, Enabled: ok1(h.AI.Enabled(x))}
	if !v.Enabled {
		return v
	}
	for _, r := range ok1(h.AI.Read(x, id)) {
		if mode == "" || (mode == "ip" && r.Service == aicheck.Claude) || (mode != "ip" && r.Service == mode) {
			v.Rows = append(v.Rows, aiRowOf(x, r, cmp.Or(mode, r.Service)))
		}
	}
	return v
}
func aiRowOf(x cx, r aicheck.Snapshot, mode string) aiRow {
	v := aiRow{Snapshot: r, Score: T(x, "ai.no_score"), Rank: 2, State: T(x, pick(r.Attempt.ID > 0, pick(r.Service == aicheck.OpenAIAPI, "ai.state.checked", "ai.state.failed"), "ai.state.missing"))}
	if v.okSuccess() {
		v.State, v.Rank = T(x, pick(r.Fresh, "ai.state.fresh", "ai.state.stale")), pick(r.Fresh, 1, 2)
		rep := unmarshalJSON[aicheck.Reputation](r.Success.Flags)
		var parts []string
		for _, f := range []struct {
			k string
			v *bool
		}{{"datacenter", rep.Datacenter}, {"residential", rep.Residential}, {"vpn", rep.VPN}, {"proxy", rep.Proxy}, {"tor", rep.Tor}, {"crawler", rep.Crawler}, {"abuser", rep.Abuser}, {"mobile", rep.Mobile}} {
			if f.v != nil {
				parts = append(parts, T(x, "ai.flag."+f.k)+": "+T(x, pick(*f.v, "ai.yes", "ai.no")))
			}
		}
		v.Flags = strings.Join(parts, " · ")
	} else if r.Success != nil {
		v.State = T(x, "ai.state.changed")
	}
	if score, ok := r.Score(mode); ok {
		v.Score, v.Value = strconv.FormatFloat(score, 'f', -1, 64)+" / 100", score
		v.Rank = pick(v.okSuccess() && aicheck.Eligibility(r.Success.Country) != "unknown", 0, v.Rank)
	}
	return v
}
func aiError(x cx, err string) string {
	for _, p := range [][2]string{{"trace HTTP ", "ai.error.http"}, {"API HTTP ", "ai.error.http"}, {"reputation HTTP ", "ai.error.reputation_http"}} {
		if s, ok := strings.CutPrefix(err, p[0]); ok {
			return T(x, p[1], A{"status": s})
		}
	}
	return T(x, "ai.error."+cmp.Or(map[string]string{"proxy dialer failed": "proxy", "trace request failed": "trace", "API request failed": "api", "reputation request failed": "reputation", "reputation rate limited": "limited"}[err], "invalid"))
}
func (h *handler) runAI(c ec, s srv) (string, error) {
	x := c.Request().Context()
	if _, err := h.AI.Queue(x, s.ID, web.ActorOf(c)); errors.Is(err, aicheck.ErrDisabled) {
		return "", echo.NewHTTPError(409, T(x, "ai.disabled"))
	} else {
		chk(web.StatusError(err, 409, aicheck.ErrNotActive))
	}
	return serverHref(s.ID) + "/health?airun=" + i64(h.AI.Now().Unix()) + "#ai-results", nil
}
func (h *handler) aiRanking(c ec) error {
	x, mode := c.Request().Context(), pick(c.QueryParam("score") == "claude" || c.QueryParam("score") == "chatgpt", c.QueryParam("score"), "ip")
	v := aiView{Enabled: ok1(h.AI.Enabled(x))}
	for _, m := range []string{"ip", "claude", "chatgpt"} {
		v.Chips = append(v.Chips, ui.Chip{Label: T(x, "ai.mode."+m), Href: "/servers/ai?score=" + m, On: mode == m})
	}
	if v.Enabled {
		for _, s := range ok1(store.ListServers(x, h.Store.DB.R)) {
			if s.State != "active" || s.Retiring() {
				continue
			}
			for _, row := range h.aiView(x, s.ID, mode).Rows {
				row.Server, row.Href = s.Name, serverHref(s.ID)+"/health#ai-results"
				v.Rows = append(v.Rows, row)
			}
		}
		sort.SliceStable(v.Rows, func(i, j int) bool {
			a, b := v.Rows[i], v.Rows[j]
			return pick(a.Rank != b.Rank, a.Rank < b.Rank, pick(a.Rank < 2 && a.Value != b.Value, a.Value > b.Value, cmp.Or(cmp.Compare(a.Server, b.Server), cmp.Compare(a.EndpointKey, b.EndpointKey)) < 0))
		})
	}
	return web.Render(c, 200, aiRankingPage(h.sShell(c, T(x, "ai.ranking")), v))
}
