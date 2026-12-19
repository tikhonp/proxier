package pages

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/labstack/echo/v5"
	"github.com/tikhonp/proxier/internal/modules/servers/aicheck"
	"github.com/tikhonp/proxier/internal/modules/servers/conf"
	"github.com/tikhonp/proxier/internal/modules/servers/health"
	"github.com/tikhonp/proxier/internal/modules/servers/remote"
	"github.com/tikhonp/proxier/internal/modules/servers/stats"
	"github.com/tikhonp/proxier/internal/modules/servers/store"
	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/i18n"
	"github.com/tikhonp/proxier/internal/platform/ui"
	"github.com/tikhonp/proxier/internal/platform/web"
)

func reasonText(ctx context.Context, raw string) string {
	if r, ok := health.ParseReason(raw); ok {
		return health.RenderReason(i18n.From(ctx), r)
	}
	return ""
}

// ---- health tab -------------------------------------------------------------

type matrixRow struct {
	Group, Label, Sub, Kind, Result, Detail, When, At, StripLabel string
	Strip                                                         []string
	Indent                                                        bool
}

type changeRow struct{ Time, From, To, Reason string }
type legendRow struct{ Kind, Word, Duration string }

type healthView struct {
	serverView
	AI                                                  aiView
	Health, HealthKind, Since, SinceAt, Reason, Pending string
	Home, HomeKind, HomeNote, HomeSince, PausedUntil    string
	Frozen, Paused                                      bool
	Matrix                                              []matrixRow
	Ranges                                              []ui.Chip
	Range, Msg, PollHref                                string
	Segments                                            []ui.Segment
	TimelineFrom, TimelineTo                            time.Time
	Legend                                              []legendRow
	Axis                                                []string
	Changes                                             []changeRow
	Previous                                            []previousRow
}

func (v healthView) hasVerdictBody() bool { return v.Reason != "" || v.Paused || v.Pending != "" }

func (h *handler) healthTab(c *echo.Context, s store.Server) error {
	if s.State != "active" || s.Retiring() {
		return web.Redirect(c, serverHref(s.ID))
	}
	ctx := c.Request().Context()
	v, err := h.buildHealth(ctx, s, c.QueryParam("range"))
	if err != nil {
		return err
	}
	v.Msg = c.QueryParam("msg")
	if v.AI, err = h.aiView(ctx, s.ID, ""); err != nil {
		return err
	}
	if started := web.QueryID(c, "airun"); started > 0 && started <= h.AI.Now().Unix() && h.AI.Now().Unix()-started < 180 {
		v.AI.PollHref = serverHref(s.ID) + "/health?airun=" + i64(started)
	}
	if started := web.QueryID(c, "run"); started > 0 && h.Health.Now().Unix()-started < 60 {
		v.PollHref = serverHref(s.ID) + "/health?range=" + v.Range + "&run=" + i64(started)
	}
	return web.Render(c, http.StatusOK, healthPage(h.shell(c, s.Name+" · "+i18n.T(ctx, "servers.tab.health"), "/servers"), v))
}

func (h *handler) buildHealth(ctx context.Context, s store.Server, rangeParam string) (healthView, error) {
	loc, now := i18n.From(ctx), h.Health.Now()
	v := healthView{serverView: h.headView(ctx, s)}
	hr, err := store.GetHealth(ctx, h.Store.DB.R, s.ID)
	if err != nil {
		return v, err
	}
	detail := health.ParseDetail(hr.Detail)
	v.Health, v.HealthKind, v.Reason = hr.Health, healthKind(hr.Health), reasonText(ctx, hr.Reason)
	if !hr.Since.IsZero() {
		v.Since, v.SinceAt = loc.Ago(hr.Since.Time), loc.Time(hr.Since.Time)
	}
	if detail.Candidate != "" && detail.Candidate != hr.Health && detail.Candidate != health.Paused && hr.CandidateCount > 0 {
		v.Pending = i18n.T(ctx, "health.pending", i18n.Args{"state": i18n.T(ctx, "servers.health."+detail.Candidate), "reason": health.RenderReason(loc, detail.Reason), "n": hr.CandidateCount})
	}
	if v.Paused = !hr.PausedUntil.IsZero(); v.Paused && hr.PausedUntil.Before(store.PausedForever.Time) {
		v.PausedUntil = loc.Time(hr.PausedUntil.Time)
	}
	home, homeSince, err := store.GetHome(ctx, h.Store.DB.R)
	if err != nil {
		return v, err
	}
	v.Home, v.HomeKind = home, map[string]string{store.HomeOnline: "ok", store.HomeForeignUnreachable: "look", store.HomeOffline: "broken"}[home]
	if v.Frozen = home != store.HomeOnline; v.Frozen {
		v.HomeNote = i18n.T(ctx, "health.frozen."+home)
		if !homeSince.IsZero() {
			v.HomeSince = loc.Ago(homeSince.Time)
		}
	}
	if err := h.buildMatrix(ctx, s, now, &v); err != nil {
		return v, err
	}
	if v.Previous, err = h.previousRows(ctx, s, now); err != nil {
		return v, err
	}
	return v, h.buildTimeline(ctx, s, hr, now, rangeParam, &v)
}

func (h *handler) buildMatrix(ctx context.Context, s store.Server, now time.Time, v *healthView) error {
	loc, q := i18n.From(ctx), h.Store.DB.R
	cfg, err := h.Health.Config(ctx)
	if err != nil {
		return err
	}
	since, stripLabel := db.At(now.Add(-24*time.Hour)), i18n.T(ctx, "health.m.strip")
	group := func(key string) { v.Matrix = append(v.Matrix, matrixRow{Group: i18n.T(ctx, key)}) }
	results := func(kind string) ([]store.CheckResult, []store.CheckResult, error) {
		latest, err := store.LatestResults(ctx, q, s.ID, kind)
		if err != nil {
			return nil, nil, err
		}
		hist, err := store.ResultsSince(ctx, q, s.ID, kind, since)
		return latest, hist, err
	}
	noRes := func(label, sub, key string) matrixRow {
		return matrixRow{Label: label, Sub: sub, Kind: "unknown", Result: i18n.T(ctx, key)}
	}
	mkRow := func(label, sub string, r store.CheckResult, every time.Duration, res, detail string, hist []store.CheckResult, ep, vantage string) matrixRow {
		kind := pick(r.Inconclusive || r.At.Before(now.Add(-2*every)), "unknown", pick(r.OK, "ok", "broken"))
		return matrixRow{Label: label, Sub: sub, Kind: kind, Result: res, Detail: detail, When: loc.Ago(r.At.Time), At: loc.Time(r.At.Time), Strip: strip24h(hist, ep, vantage, now), StripLabel: stripLabel}
	}

	group("health.m.home")
	refs, err := store.RecentReferences(ctx, q, 1)
	if err != nil {
		return err
	}
	refRow := matrixRow{Label: i18n.T(ctx, "health.m.reference"), Kind: v.HomeKind, Result: i18n.T(ctx, "health.home."+v.Home)}
	if len(refs) > 0 {
		d := unmarshalJSON[health.RefDetail](refs[0].Detail)
		refRow.When, refRow.At = loc.Ago(refs[0].At.Time), loc.Time(refs[0].At.Time)
		refRow.Detail = i18n.T(ctx, "health.m.reference_detail", i18n.Args{"dom": okCount(d.Domestic), "dom_n": len(d.Domestic), "for": okCount(d.Foreign), "for_n": len(d.Foreign)})
	}
	v.Matrix = append(v.Matrix, refRow)

	group("health.m.self")
	selfs, selfHist, err := results("self")
	if err != nil {
		return err
	}
	if len(selfs) == 0 {
		v.Matrix = append(v.Matrix, noRes(i18n.T(ctx, "health.m.none"), "", "health.m.no_result"))
	}
	for _, r := range selfs {
		d := unmarshalJSON[struct {
			Checks []struct {
				Kind, Message string
				Pass          bool
			}
			Error string
		}](r.Detail)
		cls := cmp.Or(r.Class, pick(r.OK, "ok", ""))
		resWord := pick(loc.Has("health.self."+cls), i18n.T(ctx, "health.self."+cls), pick(r.OK, i18n.T(ctx, "health.m.ok"), cls))
		v.Matrix = append(v.Matrix, mkRow(i18n.T(ctx, "health.m.self_check"), "", r, cfg.SelfEvery, resWord, d.Error, selfHist, "", ""))
		for _, ch := range d.Checks {
			k := pick(ch.Pass, "ok", "broken")
			v.Matrix = append(v.Matrix, matrixRow{Label: ch.Kind, Kind: k, Result: i18n.T(ctx, "health.m.check_"+k), Detail: ch.Message, Indent: true})
		}
	}

	eps, err := store.Endpoints(ctx, q, s.ID)
	if err != nil {
		return err
	}
	if len(eps) > 0 {
		group("health.m.proxy")
		proxies, proxyHist, err := results("proxy")
		if err != nil {
			return err
		}
		byKey := make(map[string]store.CheckResult, len(proxies))
		for _, r := range proxies {
			byKey[r.EndpointKey] = r
		}
		for _, e := range eps {
			label := cmp.Or(e.DisplayName, e.Key)
			r, ok := byKey[e.Key]
			if !ok {
				v.Matrix = append(v.Matrix, noRes(label, e.Key, "health.m.no_result"))
				continue
			}
			d := unmarshalJSON[struct {
				ConnectMS   int    `json:"connect_ms"`
				FirstByteMS int    `json:"first_byte_ms"`
				Kbps        int    `json:"kbps"`
				Error       string `json:"error"`
			}](r.Detail)
			det := pick(r.OK, i18n.T(ctx, "health.m.proxy_detail", i18n.Args{"connect": d.ConnectMS, "first": d.FirstByteMS, "kbps": d.Kbps}), d.Error)
			if r.Inconclusive {
				det = strings.TrimSpace(det + " " + i18n.T(ctx, "health.m.inconclusive"))
			}
			v.Matrix = append(v.Matrix, mkRow(label, e.Key, r, cfg.SelfEvery, pick(r.OK, i18n.T(ctx, "health.m.ok"), r.Class), det, proxyHist, e.Key, ""))
		}
	}

	ext, extHist, err := results("external")
	if err != nil {
		return err
	}
	var newest db.Time
	for _, r := range ext {
		if r.At.After(newest.Time) {
			newest = r.At
		}
	}
	cities := map[string]string{}
	if known, err := store.CheckhostNodes(ctx, q); err == nil {
		for _, n := range known {
			cities[n.Name] = n.City
		}
	}
	byRegion := map[string][]store.CheckResult{}
	var meta *store.CheckResult
	for i, r := range ext {
		if !r.At.Equal(newest.Time) {
			continue
		}
		if r.Vantage == "check-host" {
			meta = &ext[i]
			continue
		}
		reg := unmarshalJSON[struct{ Region string }](r.Detail).Region
		byRegion[reg] = append(byRegion[reg], r)
	}
	nodeRows := func(region string) []matrixRow {
		list := byRegion[region]
		sort.Slice(list, func(i, j int) bool { return list[i].Vantage < list[j].Vantage })
		rows := make([]matrixRow, 0, len(list))
		for _, r := range list {
			d := unmarshalJSON[struct {
				MS    int
				Error string
			}](r.Detail)
			short := strings.TrimSuffix(r.Vantage, ".node.check-host.net")
			rows = append(rows, mkRow(cmp.Or(cities[r.Vantage], short), short, r, cfg.ExternalEvery,
				pick(r.OK, i18n.T(ctx, "health.m.connected"), r.Class), pick(r.OK, itoa(d.MS)+" ms", d.Error), extHist, "", r.Vantage))
		}
		return rows
	}
	if ru, abroad := nodeRows("ru"), nodeRows("abroad"); len(ru)+len(abroad) > 0 {
		for _, rg := range []struct {
			key  string
			rows []matrixRow
		}{{"health.m.ru", ru}, {"health.m.abroad", abroad}} {
			group(rg.key)
			if len(rg.rows) == 0 {
				rg.rows = []matrixRow{noRes("check-host.net", "", "health.m.no_nodes")}
			}
			v.Matrix = append(v.Matrix, rg.rows...)
		}
	} else {
		group("health.m.nodes")
		row := noRes("check-host.net", "", "health.m.no_result")
		if meta != nil {
			row.Result, row.Detail, row.When, row.At = i18n.T(ctx, "health.ext."+meta.Class), unmarshalJSON[struct{ Reason string }](meta.Detail).Reason, loc.Ago(meta.At.Time), loc.Time(meta.At.Time)
		}
		v.Matrix = append(v.Matrix, row)
	}
	return nil
}

func okCount(ps []health.RefProbe) (n int) {
	for _, p := range ps {
		if p.OK {
			n++
		}
	}
	return n
}

func strip24h(rs []store.CheckResult, endpoint, vantage string, now time.Time) []string {
	const cells, step = 48, 30 * time.Minute
	out := make([]string, cells)
	for i := range out {
		out[i] = ui.CellNone
	}
	start := now.Add(-cells * step)
	for _, r := range rs {
		if (endpoint != "" && r.EndpointKey != endpoint) || (vantage != "" && r.Vantage != vantage) || r.Inconclusive || r.Class == "skipped" || r.Class == "unavailable" {
			continue
		}
		if i := int(r.At.Sub(start) / step); i >= 0 && i < cells {
			if !r.OK {
				out[i] = ui.CellFail
			} else if out[i] == ui.CellNone {
				out[i] = ui.CellOK
			}
		}
	}
	return out
}

func (h *handler) buildTimeline(ctx context.Context, s store.Server, hr store.Health, now time.Time, rangeParam string, v *healthView) error {
	loc := i18n.From(ctx)
	span := map[string]time.Duration{"24h": 24 * time.Hour, "7d": 7 * 24 * time.Hour, "30d": 30 * 24 * time.Hour}
	rng := pick(span[rangeParam] > 0, rangeParam, "24h")
	v.Range, v.Ranges = rng, rangeChips(ctx, serverHref(s.ID)+"/health", rng)
	from, to := now.Add(-span[rng]), now
	if !s.ActivatedAt.IsZero() && s.ActivatedAt.After(from) {
		from = s.ActivatedAt.Time
	}
	v.TimelineFrom, v.TimelineTo = from, to

	list, err := events.List(ctx, h.Store.DB.R, events.Filter{Type: "server.health_changed", Subject: store.ServerSubject(s.ID), Limit: 500})
	if err != nil {
		return err
	}
	slices.Reverse(list)
	type change struct {
		at               time.Time
		from, to, reason string
	}
	changes := make([]change, 0, len(list))
	for _, e := range list {
		f, _ := e.Payload["from"].(string)
		t, _ := e.Payload["to"].(string)
		r, _ := e.Payload["reason"].(string)
		if key, _ := e.Payload["reason_key"].(string); key != "" {
			args, _ := e.Payload["reason_args"].(map[string]any)
			r = health.RenderReason(loc, health.Reason{Key: key, Args: args})
		}
		changes = append(changes, change{e.Time.Time, f, t, r})
	}
	cur, at, dur := hr.Health, from, map[string]time.Duration{}
	for _, c := range changes {
		if c.at.After(from) {
			cur = c.from
			break
		}
	}
	push := func(kind string, a, b time.Time) {
		if b.After(a) {
			dur[kind] += b.Sub(a)
			v.Segments = append(v.Segments, ui.Segment{Kind: healthKind(kind), From: a, To: b, Title: i18n.T(ctx, "servers.health."+kind) + " · " + loc.Time(a) + " – " + loc.Time(b)})
		}
	}
	for _, c := range changes {
		if c.at.After(from) {
			push(cur, at, c.at)
			cur, at = c.to, c.at
		}
	}
	push(cur, at, to)
	for _, k := range []string{"healthy", "degraded", "blocked", "down", "paused", "unknown"} {
		if dur[k] > 0 {
			v.Legend = append(v.Legend, legendRow{healthKind(k), i18n.T(ctx, "servers.health."+k), loc.Duration(dur[k].Round(time.Minute))})
		}
	}
	v.Axis = timeAxis(loc, from, to, rng == "24h")
	for i := len(changes) - 1; i >= 0; i-- {
		if c := changes[i]; !c.at.Before(from) {
			v.Changes = append(v.Changes, changeRow{loc.Time(c.at), i18n.T(ctx, "servers.health."+c.from), i18n.T(ctx, "servers.health."+c.to), c.reason})
		}
	}
	return nil
}

func (h *handler) runChecks(c *echo.Context, s store.Server) error {
	res, err := h.Health.RunNow(c.Request().Context(), s.ID, web.ActorOf(c))
	if errors.Is(err, health.ErrNotActive) {
		return web.Redirect(c, serverHref(s.ID))
	}
	if err != nil {
		return err
	}
	msg, run := "queued", "&run="+i64(h.Health.Now().Unix())
	if res.Busy {
		msg, run = "busy", ""
	} else if res.OverBudget {
		msg = "over_budget"
	}
	return web.Redirect(c, serverHref(s.ID)+"/health?msg="+msg+run)
}

type pauseView struct {
	S                         store.Server
	Health, Since, Every, Err string
}

func (h *handler) renderPause(c *echo.Context, status int, s store.Server, errMsg string, dialog bool) error {
	ctx := c.Request().Context()
	loc, v := i18n.From(ctx), pauseView{S: s, Health: i18n.T(ctx, "servers.health."+s.Health), Err: errMsg}
	if !s.HealthSince.IsZero() {
		v.Since = loc.Time(s.HealthSince.Time)
	}
	if every, err := h.Settings.GetDuration(ctx, conf.SelfcheckEvery); err == nil {
		v.Every = loc.Duration(every)
	}
	if dialog {
		return web.Render(c, status, pauseDialog(v))
	}
	return web.Render(c, status, pausePage(h.shell(c, i18n.T(ctx, "health.pause.title", i18n.Args{"name": s.Name}), "/servers"), v))
}

func (h *handler) pauseForm(c *echo.Context, s store.Server) error {
	return h.renderPause(c, http.StatusOK, s, "", web.HTMX(c))
}

func (h *handler) pause(c *echo.Context, s store.Server) error {
	ctx := c.Request().Context()
	d, forever, ok := parsePause(c.FormValue("d"))
	if !ok {
		return h.renderPause(c, http.StatusUnprocessableEntity, s, i18n.T(ctx, "health.pause.err"), false)
	}
	if err := h.Health.Pause(ctx, []int64{s.ID}, d, forever, web.ActorOf(c)); err != nil {
		return err
	}
	return web.Redirect(c, serverHref(s.ID)+"/health")
}

func (h *handler) resume(c *echo.Context, s store.Server) error {
	if err := h.Health.Resume(c.Request().Context(), s.ID, web.ActorOf(c)); err != nil {
		return err
	}
	return web.Redirect(c, serverHref(s.ID)+"/health?run="+i64(h.Health.Now().Unix()))
}

// ---- stats tab --------------------------------------------------------------

type statCell struct{ Label, Value, Sub string }

type chartView struct {
	ID, Title, Last string
	Series          []ui.Series
	Range           ui.Range
	Legend, Axis    []string
	Gaps            bool
}

type statsView struct {
	serverView
	Ranges     []ui.Chip
	HasData    bool
	SampleAt   string
	Now        []statCell
	Charts     []chartView
	Containers []remote.Container
}

func containerKind(state string) string {
	return cmp.Or(map[string]string{"running": "ok", "restarting": "look", "exited": "broken", "dead": "broken", "paused": "paused"}[state], "unknown")
}

// HumanBytes writes a size with a binary unit.
func HumanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit && exp < 4; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTP"[exp])
}

func (h *handler) statsTab(c *echo.Context, s store.Server) error {
	if s.State != "active" || s.Retiring() {
		return web.Redirect(c, serverHref(s.ID))
	}
	ctx := c.Request().Context()
	v, err := h.buildStats(ctx, s, stats.ParseRange(c.QueryParam("range")))
	if err != nil {
		return err
	}
	return web.Render(c, http.StatusOK, statsPage(h.shell(c, s.Name+" · "+i18n.T(ctx, "servers.tab.stats"), "/servers"), v))
}

func (h *handler) buildStats(ctx context.Context, s store.Server, r stats.Range) (statsView, error) {
	loc := i18n.From(ctx)
	v := statsView{serverView: h.headView(ctx, s), Ranges: rangeChips(ctx, serverHref(s.ID)+"/stats", string(r))}
	series, err := h.Stats.Series(ctx, s.ID, r)
	if err != nil {
		return v, err
	}
	cur, ok, err := h.Stats.Latest(ctx, s.ID)
	if err != nil || !ok {
		return v, err
	}
	v.HasData, v.SampleAt, v.Containers = true, loc.Ago(cur.Sample.At.Time), cur.Containers
	rxToday, txToday, err := h.Stats.TrafficToday(ctx, s.ID)
	if err != nil {
		return v, err
	}
	rxMonth, txMonth, err := h.Stats.TrafficMonth(ctx, s.ID)
	if err != nil {
		return v, err
	}
	p, cpu := cur.Point, "—"
	if p.CPU != nil {
		cpu = fmt.Sprintf("%.0f %%", *p.CPU)
	}
	load, mem, disk := fmt.Sprintf("%.2f", p.Load1), fmt.Sprintf("%.0f %%", p.MemPct), fmt.Sprintf("%.0f %%", p.DiskPct)
	v.Now = []statCell{
		{i18n.T(ctx, "stats.cpu"), cpu, ""}, {i18n.T(ctx, "stats.load"), load, ""},
		{i18n.T(ctx, "stats.memory"), mem, HumanBytes(p.MemUsed) + " / " + HumanBytes(p.MemTotal)},
		{i18n.T(ctx, "stats.disk"), disk, HumanBytes(p.DiskUsed) + " / " + HumanBytes(p.DiskTotal)},
		{i18n.T(ctx, "stats.traffic_today"), HumanBytes(rxToday + txToday), "↓ " + HumanBytes(rxToday) + " · ↑ " + HumanBytes(txToday)},
		{i18n.T(ctx, "stats.traffic_month"), HumanBytes(rxMonth + txMonth), "↓ " + HumanBytes(rxMonth) + " · ↑ " + HumanBytes(txMonth)},
		{i18n.T(ctx, "stats.uptime"), loc.Duration(time.Duration(cur.Sample.Uptime) * time.Second), ""},
	}
	axis := timeAxis(loc, series.From, series.To, r == stats.Range24h)
	line := func(name, class string, f func(stats.Point) (float64, bool)) ui.Series {
		sr := ui.Series{Name: name, Class: class}
		for _, pt := range series.Points {
			if val, ok := f(pt); ok {
				sr.Points = append(sr.Points, ui.P(pt.At, val))
			} else {
				sr.Points = append(sr.Points, ui.Point{At: pt.At})
			}
		}
		return sr
	}
	add := func(id, title, last string, max float64, sr ...ui.Series) {
		cv := chartView{ID: id, Title: title, Last: last, Series: sr, Axis: axis, Range: ui.Range{From: series.From, To: series.To, Gap: series.Gap, Max: max, Label: title}}
		for _, one := range sr {
			if len(sr) > 1 {
				cv.Legend = append(cv.Legend, one.Name)
			}
			for i := 1; i < len(one.Points); i++ {
				if one.Points[i].At.Sub(one.Points[i-1].At) > series.Gap {
					cv.Gaps = true
					break
				}
			}
		}
		v.Charts = append(v.Charts, cv)
	}
	optF := func(p *float64) (float64, bool) {
		if p == nil {
			return 0, false
		}
		return *p, true
	}
	optI := func(p *int64) (float64, bool) {
		if p == nil {
			return 0, false
		}
		return float64(*p), true
	}
	for _, spec := range []struct {
		id, key, last string
		max           float64
		fn            func(stats.Point) (float64, bool)
	}{
		{"cpu", "stats.cpu", cpu, 100, func(pt stats.Point) (float64, bool) { return optF(pt.CPU) }},
		{"load", "stats.load", load, 0, func(pt stats.Point) (float64, bool) { return pt.Load1, true }},
		{"memory", "stats.memory", mem, 100, func(pt stats.Point) (float64, bool) { return pt.MemPct, true }},
		{"disk", "stats.disk", disk, 100, func(pt stats.Point) (float64, bool) { return pt.DiskPct, true }},
	} {
		add(spec.id, i18n.T(ctx, spec.key), spec.last, spec.max, line(spec.id, "", spec.fn))
	}
	add("traffic", i18n.T(ctx, "stats.traffic")+" · "+i18n.T(ctx, pick(series.Hourly, "stats.per_hour", "stats.per_sample")), "", 0,
		line(i18n.T(ctx, "stats.rx"), "", func(pt stats.Point) (float64, bool) { return optI(pt.RX) }),
		line(i18n.T(ctx, "stats.tx"), "chart-b", func(pt stats.Point) (float64, bool) { return optI(pt.TX) }))
	return v, nil
}

// ---- AI IP reputation -------------------------------------------------------

type aiRow struct {
	Server, Endpoint, Service, Href                           string
	IP, Score, Raw, Country, Eligibility, Reachability, State string
	Observed, Lookup, Attempt, Error, Flags                   string
	Rank                                                      int
	Value                                                     float64
}

type aiView struct {
	ServerID int64
	Enabled  bool
	Rows     []aiRow
	PollHref string
	Chips    []ui.Chip
}

func (h *handler) aiView(ctx context.Context, id int64, mode string) (aiView, error) {
	on, err := h.AI.Enabled(ctx)
	v := aiView{ServerID: id, Enabled: on}
	if err != nil || !on {
		return v, err
	}
	rows, err := h.AI.Read(ctx, id)
	if err != nil {
		return v, err
	}
	for _, r := range rows {
		if mode != "" && (mode == "ip" && r.Service != aicheck.Claude || mode != "ip" && r.Service != mode) {
			continue
		}
		v.Rows = append(v.Rows, aiRowOf(ctx, r, cmp.Or(mode, r.Service)))
	}
	return v, nil
}

func aiRowOf(ctx context.Context, r aicheck.Snapshot, mode string) aiRow {
	loc := i18n.From(ctx)
	v := aiRow{Endpoint: r.EndpointKey, Service: i18n.T(ctx, "ai.service."+r.Service), IP: r.CurrentIP, Score: i18n.T(ctx, "ai.no_score"), Rank: 2, State: i18n.T(ctx, "ai.state.missing")}
	if r.Attempt.ID > 0 {
		v.State = i18n.T(ctx, pick(r.Service == aicheck.OpenAIAPI, "ai.state.checked", "ai.state.failed"))
		v.Attempt, v.Reachability = loc.Time(r.Attempt.AttemptedAt.Time), i18n.T(ctx, pick(r.Attempt.Reachable, "ai.responded", "ai.unreachable"))
		if r.Attempt.HTTPStatus > 0 {
			v.Reachability += " · HTTP " + itoa(r.Attempt.HTTPStatus)
		}
		if r.Attempt.Error != "" {
			v.Error = aiError(ctx, r.Attempt.Error)
		}
	}
	if r.Success != nil && !r.Invalidated && r.Success.IP == r.CurrentIP {
		v.Raw, v.Country = strconv.FormatFloat(*r.Success.RawScore, 'f', -1, 64), r.Success.Country
		v.Eligibility = i18n.T(ctx, "ai.eligibility."+aicheck.Eligibility(v.Country))
		v.Observed, v.Lookup = loc.Time(r.Success.ObservedAt.Time), loc.Time(r.Success.LookupAt.Time)
		v.State = i18n.T(ctx, pick(r.Fresh, "ai.state.fresh", "ai.state.stale"))
		if r.Fresh {
			v.Rank = 1
		}
		rep := unmarshalJSON[aicheck.Reputation](r.Success.Flags)
		var parts []string
		for _, f := range []struct {
			k string
			v *bool
		}{{"datacenter", rep.Datacenter}, {"residential", rep.Residential}, {"vpn", rep.VPN}, {"proxy", rep.Proxy}, {"tor", rep.Tor}, {"crawler", rep.Crawler}, {"abuser", rep.Abuser}, {"mobile", rep.Mobile}} {
			if f.v != nil {
				parts = append(parts, i18n.T(ctx, "ai.flag."+f.k)+": "+i18n.T(ctx, pick(*f.v, "ai.yes", "ai.no")))
			}
		}
		v.Flags = strings.Join(parts, " · ")
	} else if r.Success != nil {
		v.State = i18n.T(ctx, "ai.state.changed")
	}
	if score, ok := r.Score(mode); ok {
		v.Score, v.Value = strconv.FormatFloat(score, 'f', -1, 64)+" / 100", score
		if aicheck.Eligibility(v.Country) != "unknown" {
			v.Rank = 0
		}
	}
	return v
}

func aiError(ctx context.Context, err string) string {
	for _, p := range []struct{ pfx, key string }{{"trace HTTP ", "ai.error.http"}, {"API HTTP ", "ai.error.http"}, {"reputation HTTP ", "ai.error.reputation_http"}} {
		if s, ok := strings.CutPrefix(err, p.pfx); ok {
			return i18n.T(ctx, p.key, i18n.Args{"status": s})
		}
	}
	return i18n.T(ctx, "ai.error."+cmp.Or(map[string]string{
		"proxy dialer failed": "proxy", "trace request failed": "trace", "API request failed": "api",
		"reputation request failed": "reputation", "reputation rate limited": "limited",
	}[err], "invalid"))
}

func (h *handler) runAI(c *echo.Context, srv store.Server) error {
	ctx := c.Request().Context()
	if _, err := h.AI.Queue(ctx, srv.ID, web.ActorOf(c)); errors.Is(err, aicheck.ErrDisabled) {
		return echo.NewHTTPError(http.StatusConflict, i18n.T(ctx, "ai.disabled"))
	} else if err != nil {
		return web.StatusError(err, http.StatusConflict, aicheck.ErrNotActive)
	}
	return web.Redirect(c, serverHref(srv.ID)+"/health?airun="+i64(h.AI.Now().Unix())+"#ai-results")
}

func (h *handler) aiRanking(c *echo.Context) error {
	ctx := c.Request().Context()
	on, err := h.AI.Enabled(ctx)
	if err != nil {
		return err
	}
	mode := pick(c.QueryParam("score") == "claude" || c.QueryParam("score") == "chatgpt", c.QueryParam("score"), "ip")
	v := aiView{Enabled: on}
	for _, m := range []string{"ip", "claude", "chatgpt"} {
		v.Chips = append(v.Chips, ui.Chip{Label: i18n.T(ctx, "ai.mode."+m), Href: "/servers/ai?score=" + m, On: mode == m})
	}
	if on {
		servers, err := store.ListServers(ctx, h.Store.DB.R)
		if err != nil {
			return err
		}
		for _, srv := range servers {
			if srv.State != "active" || srv.Retiring() {
				continue
			}
			view, err := h.aiView(ctx, srv.ID, mode)
			if err != nil {
				return err
			}
			for _, row := range view.Rows {
				row.Server, row.Href = srv.Name, serverHref(srv.ID)+"/health#ai-results"
				v.Rows = append(v.Rows, row)
			}
		}
		sort.SliceStable(v.Rows, func(i, j int) bool {
			a, b := v.Rows[i], v.Rows[j]
			if a.Rank != b.Rank {
				return a.Rank < b.Rank
			}
			if a.Rank < 2 && a.Value != b.Value {
				return a.Value > b.Value
			}
			return cmp.Or(cmp.Compare(a.Server, b.Server), cmp.Compare(a.Endpoint, b.Endpoint)) < 0
		})
	}
	return web.Render(c, http.StatusOK, aiRankingPage(h.shell(c, i18n.T(ctx, "ai.ranking"), "/servers"), v))
}
