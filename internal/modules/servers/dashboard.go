package servers

import (
	"cmp"
	"context"
	"slices"
	"strconv"
	"strings"

	"github.com/tikhonp/proxier/internal/modules/servers/conf"
	"github.com/tikhonp/proxier/internal/modules/servers/country"
	"github.com/tikhonp/proxier/internal/modules/servers/dns/cloudflare"
	"github.com/tikhonp/proxier/internal/modules/servers/health"
	"github.com/tikhonp/proxier/internal/modules/servers/pages"
	"github.com/tikhonp/proxier/internal/modules/servers/store"
	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/i18n"
	"github.com/tikhonp/proxier/internal/platform/notify"
	"github.com/tikhonp/proxier/internal/platform/ui"
)

func (m *Module) Dashboard(ctx context.Context, w access.Who) ([]ui.DashboardArea, error) {
	loc := i18n.From(ctx)
	all, err := store.ListServers(ctx, m.deps.DB.R)
	if err != nil {
		return nil, err
	}
	v := pages.DashboardView{Counts: map[string]int{}, Health: map[string]int{}, Total: len(all)}
	for _, s := range all {
		if s.Retiring() {
			v.Counts["retiring"]++
		} else {
			v.Counts[s.State]++
		}
	}
	if w.Grant.Can(access.Settings, access.LevelManage) {
		for _, c := range []struct{ key, label, href string }{
			{cloudflare.TokenKey, "health.dash.setup_cloudflare", "/settings/integrations/cloudflare"},
			{conf.HostnamePatternKey, "health.dash.setup_pattern", "/settings/servers"},
		} {
			val, err := m.deps.Settings.Get(ctx, c.key)
			if err != nil {
				return nil, err
			}
			if val == "" {
				v.Checklist = append(v.Checklist, pages.DashCheck{Label: i18n.T(ctx, c.label), Href: c.href})
			}
		}
	}
	if len(v.Checklist) > 0 || v.Total == 0 {
		v.Checklist = append(v.Checklist, pages.DashCheck{Label: i18n.T(ctx, "health.dash.setup_server"), Href: "/servers/new", Done: v.Total > 0})
	}
	home, since, err := store.GetHome(ctx, m.deps.DB.R)
	if err != nil {
		return nil, err
	}
	if v.Total > 0 {
		v.Home = home
		if !since.IsZero() {
			v.HomeSince = loc.Ago(since.Time)
		}
	}
	slices.SortFunc(all, func(a, b store.Server) int { return strings.Compare(a.Name, b.Name) })
	defaults := map[int64]int{}
	var active []store.Server
	healthKind := map[string]string{"degraded": "look", "blocked": "blocked", "down": "broken", "unknown": "unknown", "paused": "paused"}
	for _, s := range all {
		if s.Retiring() {
			continue
		}
		flag := country.Flag(s.Country)
		switch s.State {
		case "failed":
			step := s.FailedStep
			if k := "job.servers.provision.step." + step; loc.Has(k) {
				step = i18n.T(ctx, k)
			}
			reason := s.FailedError
			if step != "" && reason != "" {
				reason = step + " · " + reason
			} else if step != "" {
				reason = step
			}
			v.Failed = append(v.Failed, pages.DashRow{ID: s.ID, Name: s.Name, Flag: flag, Kind: "broken", Word: i18n.T(ctx, "servers.state.failed"), Reason: reason})
		case "active":
			active = append(active, s)
			v.Health[s.Health]++
			if s.Health != "healthy" {
				reason, note := "", ""
				if r, ok := health.ParseReason(s.HealthReason); ok {
					reason = health.RenderReason(loc, r)
				}
				if !s.HealthSince.IsZero() {
					note = i18n.T(ctx, "servers.since", i18n.Args{"ago": loc.Ago(s.HealthSince.Time)})
				}
				v.NotHealthy = append(v.NotHealthy, pages.DashRow{ID: s.ID, Name: s.Name, Flag: flag, Kind: healthKind[s.Health], Word: i18n.T(ctx, "servers.health."+s.Health), Reason: reason, Note: note})
			}
			if _, ok := defaults[s.TemplateID]; !ok {
				if info, err := m.Templates.Get(ctx, s.TemplateID); err == nil {
					defaults[s.TemplateID] = info.DefaultVersion
				}
			}
			if d := defaults[s.TemplateID]; d > s.TemplateVersion {
				v.Updates = append(v.Updates, pages.DashRow{ID: s.ID, Name: s.Name, Flag: flag, Note: i18n.T(ctx, "health.dash.update_row", i18n.Args{"version": "v" + strconv.Itoa(d)})})
			}
		}
	}
	if err := m.dashTops(ctx, active, &v); err != nil {
		return nil, err
	}
	if v.Total == 0 && len(v.Checklist) == 0 {
		return nil, nil
	}
	area := ui.DashboardArea{Area: access.Servers, Level: access.LevelManage, Order: 20, Title: i18n.T(ctx, "servers.dash.title"), Body: pages.DashboardServers(v)}
	if v.Total > 0 {
		area.ActionHref, area.ActionLabel = "/servers", i18n.T(ctx, "servers.dash.all")+" →"
	}
	return []ui.DashboardArea{area}, nil
}

type dashItem struct {
	s   store.Server
	val float64
}

func top3(items []dashItem, fmtVal func(float64) string) []pages.DashRank {
	slices.SortStableFunc(items, func(a, b dashItem) int { return cmp.Compare(b.val, a.val) })
	out := make([]pages.DashRank, 0, min(len(items), 3))
	for _, r := range items[:min(len(items), 3)] {
		out = append(out, pages.DashRank{ID: r.s.ID, Name: r.s.Name, Value: fmtVal(r.val)})
	}
	return out
}

func (m *Module) dashTops(ctx context.Context, active []store.Server, v *pages.DashboardView) error {
	samples, err := store.LatestSamples(ctx, m.deps.DB.R)
	if err != nil {
		return err
	}
	byID := make(map[int64]store.Server, len(active))
	var disk, traffic []dashItem
	for _, s := range active {
		byID[s.ID] = s
		rx, tx, err := m.Stats.TrafficToday(ctx, s.ID)
		if err != nil {
			return err
		}
		if rx+tx > 0 {
			traffic = append(traffic, dashItem{s, float64(rx + tx)})
		}
	}
	for _, sm := range samples {
		if s, ok := byID[sm.ServerID]; ok && sm.DiskTotal > 0 {
			disk = append(disk, dashItem{s, float64(sm.DiskUsed) / float64(sm.DiskTotal) * 100})
		}
	}
	v.TopDisk = top3(disk, func(x float64) string { return strconv.Itoa(int(x+0.5)) + " %" })
	v.TopTraffic = top3(traffic, func(x float64) string { return pages.HumanBytes(int64(x)) })
	return nil
}

func (m *Module) RenderNotification(ctx context.Context, e events.Event, loc *i18n.Localizer) (notify.Message, bool, error) {
	id, ok := e.Subject.Int64()
	if !ok || (e.Type != "server.activated" && e.Type != "server.health_changed") {
		return notify.Message{}, false, nil
	}
	s, err := store.GetServer(ctx, m.deps.DB.R, id)
	if err != nil {
		return notify.Message{}, false, nil
	}
	name := country.Flag(s.Country) + " " + s.Name
	if e.Type == "server.health_changed" {
		to := payloadTo(e.Payload)
		emoji := map[string]string{"down": "🔴", "blocked": "🟣", "healthy": "🟢"}[to]
		if emoji == "" || !loc.Has("notify.server.health_changed."+to) {
			return notify.Message{}, false, nil
		}
		msg := notify.Message{Emoji: emoji, Title: loc.T("notify.server.health_changed."+to, i18n.Args{"subject": name})}
		if key, _ := e.Payload["reason_key"].(string); key != "" && to != "healthy" {
			args, _ := e.Payload["reason_args"].(map[string]any)
			msg.Body = health.RenderReason(loc, health.Reason{Key: key, Args: args})
		}
		return msg, true, nil
	}
	if events.Bool(e.Payload, "forced") {
		return notify.Message{Title: loc.T("notify.server.activated.forced", i18n.Args{"subject": name})}, true, nil
	}
	return notify.Message{Title: loc.T("notify.server.activated", i18n.Args{"subject": name}) + " (" + country.Name(s.Country, "en") + " " + strconv.Itoa(s.Number) + ")"}, true, nil
}
