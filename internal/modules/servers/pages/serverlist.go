package pages

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"sort"
	"strings"

	"github.com/labstack/echo/v5"
	"github.com/tikhonp/proxier/internal/modules/servers/country"
	"github.com/tikhonp/proxier/internal/modules/servers/store"
	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/i18n"
	"github.com/tikhonp/proxier/internal/platform/ui"
	"github.com/tikhonp/proxier/internal/platform/web"
)

type listFilter struct {
	State, Health, Country, Sort string
	Template                     int64
}

var (
	listStates  = []string{"active", "provisioning", "failed", "retiring", "retired"}
	listHealths = []string{"healthy", "degraded", "blocked", "down", "unknown", "paused"}
	healthRank  = map[string]int{"down": 0, "blocked": 1, "degraded": 2, "unknown": 3, "paused": 4, "healthy": 5}
)

func parseListFilter(c *echo.Context) listFilter {
	f := listFilter{State: c.QueryParam("state"), Health: c.QueryParam("health"), Sort: c.QueryParam("sort"), Template: web.QueryID(c, "template")}
	if c.QueryParam("retired") == "1" && f.State == "" {
		f.State = "all"
	}
	if f.State != "all" && !slices.Contains(listStates, f.State) {
		f.State = ""
	}
	if !slices.Contains(listHealths, f.Health) {
		f.Health = ""
	}
	if f.Sort != "health" && f.Sort != "traffic" {
		f.Sort = ""
	}
	if cc := strings.ToUpper(c.QueryParam("country")); country.Valid(cc) {
		f.Country = cc
	}
	return f
}

func (f listFilter) query() web.Query {
	return web.NewQuery("state", f.State, "health", f.Health, "country", f.Country, "template", pick(f.Template > 0, i64(f.Template), ""), "sort", f.Sort)
}

func (f listFilter) matches(s store.Server) bool {
	life := pick(s.Retiring(), "retiring", s.State)
	return (f.State != "" || life != "retired") &&
		(f.State == "" || f.State == "all" || f.State == life) &&
		(f.Health == "" || s.State == "active" && s.Health == f.Health) &&
		(f.Country == "" || s.Country == f.Country) &&
		(f.Template == 0 || s.TemplateID == f.Template)
}

type serverRow struct {
	ID                                               int64
	Href, Flag, Name, Kind, Word, Since, Reason      string
	IP, Proxy, Template, Update, ProxyMS             string
	HasSample, Bulk                                  bool
	CPU, MemUsed, MemTot, DiskUsed, DiskTot, traffic int64
	Traffic, Subs                                    string
	rank                                             int
}

type serversView struct {
	Rows          []serverRow
	Chips         []ui.Chip
	Form          *ui.FilterForm
	Clear, Notice string
	Total         int
}

func (h *handler) serversList(c *echo.Context) error {
	ctx, f := c.Request().Context(), parseListFilter(c)
	all, err := store.ListServers(ctx, h.Store.DB.R)
	if err != nil {
		return err
	}
	if !web.Can(ctx, access.Servers, access.LevelManage) {
		var rows []briefRow
		for _, s := range all {
			if s.State == "active" && !s.Retiring() {
				k, w := stateKind(ctx, s)
				rows = append(rows, briefRow{country.Flag(s.Country), s.Name, countryName(ctx, s.Country), k, w})
			}
		}
		sort.SliceStable(rows, func(i, j int) bool { return rows[i].Name < rows[j].Name })
		return web.Render(c, http.StatusOK, serversBriefPage(h.shell(c, i18n.T(ctx, "servers.title"), "/servers"), rows))
	}
	samples, defaults, loc, v := map[int64]store.Sample{}, map[int64]int{}, i18n.From(ctx), serversView{Total: len(all)}
	if rows, err := store.LatestSamples(ctx, h.Store.DB.R); err == nil {
		for _, sm := range rows {
			samples[sm.ServerID] = sm
		}
	}
	for _, s := range all {
		if !f.matches(s) {
			continue
		}
		kind, word := stateKind(ctx, s)
		active := s.State == "active" && !s.Retiring()
		row := serverRow{
			ID: s.ID, Href: serverHref(s.ID), Flag: country.Flag(s.Country), Name: s.Name, Kind: kind, Word: word,
			IP: s.IP, Proxy: s.ProxyHostname, Template: s.TemplateName + " " + vlabel(s.TemplateVersion),
			Subs: "—", ProxyMS: "—", Traffic: "—", Bulk: active, rank: 10,
		}
		if active {
			row.rank, row.Reason = healthRank[s.Health], reasonText(ctx, s.HealthReason)
			if !s.HealthSince.IsZero() {
				row.Since = i18n.T(ctx, "servers.since", i18n.Args{"ago": loc.Ago(s.HealthSince.Time)})
			}
			def, ok := defaults[s.TemplateID]
			if !ok {
				if info, err := h.Templates.Get(ctx, s.TemplateID); err == nil {
					def = info.DefaultVersion
				}
				defaults[s.TemplateID] = def
			}
			if def > s.TemplateVersion {
				row.Update = i18n.T(ctx, "servers.update_available", i18n.Args{"version": vlabel(def)})
			}
			if ms, ok := h.proxyMS(ctx, s.ID); ok {
				row.ProxyMS = itoa(ms) + " ms"
			}
		}
		if sm, ok := samples[s.ID]; ok && s.State == "active" {
			row.HasSample, row.MemUsed, row.MemTot, row.DiskUsed, row.DiskTot = true, sm.MemUsed, sm.MemTotal, sm.DiskUsed, sm.DiskTotal
			if sm.CPUPct.Valid {
				row.CPU = int64(sm.CPUPct.Float64 * 10)
			}
		}
		if h.Stats != nil && s.State == "active" {
			if rx, tx, err := h.Stats.TrafficToday(ctx, s.ID); err == nil && rx+tx > 0 {
				row.traffic, row.Traffic = rx+tx, HumanBytes(rx+tx)
			}
		}
		if subs, _, ok, err := h.usage(ctx, s.ID); ok && err == nil {
			row.Subs = itoa(len(subs))
		}
		v.Rows = append(v.Rows, row)
	}
	sort.SliceStable(v.Rows, func(i, j int) bool {
		a, b := v.Rows[i], v.Rows[j]
		if f.Sort == "health" && a.rank != b.rank {
			return a.rank < b.rank
		}
		if f.Sort == "traffic" && a.traffic != b.traffic {
			return a.traffic > b.traffic
		}
		return a.Name < b.Name
	})
	if err := h.listFilters(ctx, f, all, &v); err != nil {
		return err
	}
	if b := c.QueryParam("bulk"); b == "checks" || b == "pause" {
		v.Notice = i18n.T(ctx, "servers.bulk."+b+"_done", i18n.Args{"n": c.QueryParam("n")})
	}
	return web.Render(c, http.StatusOK, serversPage(h.shell(c, i18n.T(ctx, "servers.title"), "/servers"), v))
}

func (h *handler) proxyMS(ctx context.Context, id int64) (int, bool) {
	rows, err := store.LatestResults(ctx, h.Store.DB.R, id, "proxy")
	if err != nil {
		return 0, false
	}
	best, found := 0, false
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

func (h *handler) listFilters(ctx context.Context, f listFilter, all []store.Server, v *serversView) error {
	v.Chips = []ui.Chip{{Label: i18n.T(ctx, "servers.chip.retired"), On: f.State == "all", Href: f.query().Toggle("state", "all").Href("/servers")}}
	opts := func(first string, vals []string, prefix string) []ui.FilterOption {
		out := []ui.FilterOption{{Label: i18n.T(ctx, first)}}
		for _, x := range vals {
			out = append(out, ui.FilterOption{Value: x, Label: i18n.T(ctx, prefix+x)})
		}
		return out
	}
	lang := string(i18n.From(ctx).Lang)
	var codes []string
	for _, s := range all {
		if !slices.Contains(codes, s.Country) {
			codes = append(codes, s.Country)
		}
	}
	if f.Country != "" && !slices.Contains(codes, f.Country) {
		codes = append(codes, f.Country)
	}
	sort.Slice(codes, func(i, j int) bool { return country.Name(codes[i], lang) < country.Name(codes[j], lang) })
	countryOpts := []ui.FilterOption{{Label: i18n.T(ctx, "servers.filter.country_any")}}
	for _, cc := range codes {
		countryOpts = append(countryOpts, ui.FilterOption{Value: cc, Label: strings.TrimSpace(country.Flag(cc) + " " + country.Name(cc, lang))})
	}
	tpls, err := h.Templates.List(ctx, true)
	if err != nil {
		return err
	}
	tplOpts := []ui.FilterOption{{Label: i18n.T(ctx, "servers.filter.template_any")}}
	for _, t := range tpls {
		tplOpts = append(tplOpts, ui.FilterOption{Value: i64(t.ID), Label: t.Name})
	}
	v.Form = &ui.FilterForm{
		Action: "/servers", Apply: i18n.T(ctx, "jobs.filter.apply"), Hidden: map[string]string{},
		Selects: []ui.FilterSelect{
			{Name: "state", Label: i18n.T(ctx, "servers.filter.state"), Value: f.State, Options: append(opts("servers.filter.state_default", listStates, "servers.state."), ui.FilterOption{Value: "all", Label: i18n.T(ctx, "servers.filter.state_all")})},
			{Name: "health", Label: i18n.T(ctx, "servers.filter.health"), Value: f.Health, Options: opts("servers.filter.health_any", listHealths, "servers.health.")},
			{Name: "country", Label: i18n.T(ctx, "servers.filter.country"), Value: f.Country, Options: countryOpts},
			{Name: "template", Label: i18n.T(ctx, "servers.filter.template"), Value: pick(f.Template > 0, i64(f.Template), ""), Options: tplOpts},
			{Name: "sort", Label: i18n.T(ctx, "servers.filter.sort"), Value: f.Sort, Options: opts("servers.sort.name", []string{"health", "traffic"}, "servers.sort.")},
		},
	}
	v.Clear = pick(f.State != "" || f.Health != "" || f.Country != "" || f.Template > 0 || f.Sort != "", "/servers", "")
	return nil
}

func (h *handler) selected(c *echo.Context) ([]store.Server, []int64, error) {
	ctx, seen := c.Request().Context(), map[int64]bool{}
	var out []store.Server
	var ids []int64
	for _, id := range web.FormIDs(c, "server") {
		if seen[id] {
			continue
		}
		seen[id] = true
		s, err := store.GetServer(ctx, h.Store.DB.R, id)
		if err != nil {
			return nil, nil, notFound(err)
		}
		if s.State != "active" || s.Retiring() {
			return nil, nil, echo.NewHTTPError(http.StatusConflict, s.Name+" is not active: the bulk actions take active servers only")
		}
		out, ids = append(out, s), append(ids, id)
	}
	if len(out) == 0 {
		return nil, nil, echo.NewHTTPError(http.StatusUnprocessableEntity, "select at least one server")
	}
	return out, ids, nil
}

func (h *handler) bulkChecks(c *echo.Context) error {
	servers, _, err := h.selected(c)
	if err != nil {
		return err
	}
	ctx, n := c.Request().Context(), 0
	for _, s := range servers {
		res, err := h.Health.RunNow(ctx, s.ID, web.ActorOf(c))
		if err != nil {
			return err
		}
		n += pick(!res.Busy, 1, 0)
	}
	return web.Redirect(c, "/servers?bulk=checks&n="+itoa(n))
}

func (h *handler) bulkPause(c *echo.Context) error {
	servers, ids, err := h.selected(c)
	if err != nil {
		return err
	}
	ctx := c.Request().Context()
	if d, forever, ok := parsePause(c.FormValue("d")); !ok {
		bad := c.FormValue("d") != ""
		return web.Render(c, pick(bad, http.StatusUnprocessableEntity, http.StatusOK), bulkPausePage(h.shell(c, i18n.T(ctx, "servers.bulk.pause_title"), "/servers"), servers, pick(bad, i18n.T(ctx, "health.pause.err"), "")))
	} else if err := h.Health.Pause(ctx, ids, d, forever, web.ActorOf(c)); err != nil {
		return err
	}
	return web.Redirect(c, "/servers?bulk=pause&n="+itoa(len(ids)))
}

type briefRow struct{ Flag, Name, Country, Kind, Word string }
