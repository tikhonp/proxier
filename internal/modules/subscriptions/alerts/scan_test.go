package alerts_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tikhonp/proxier/internal/modules/subscriptions/alerts"
	"github.com/tikhonp/proxier/internal/modules/subscriptions/substest"
	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/geoip"
	"github.com/tikhonp/proxier/internal/platform/jobs"
	"github.com/tikhonp/proxier/internal/platform/sitetest"
)

var (
	bg   = context.Background()
	apps = []string{"Happ/1.6.1", "v2RayTun/4.0", "HiddifyNext/2.5", "Shadowrocket/2.2", "Streisand/1.6", "v2rayNG/1.9"}
)

func netIP(n int) string { return fmt.Sprintf("198.51.%d.7", n) }

func TestAlertThresholdCases(t *testing.T) {
	for _, c := range []struct {
		name                           string
		setup                          func(*substest.Harness, int64)
		wantAlerts, wantNets, wantApps int
		check                          func(*testing.T, events.Event)
	}{
		{"same /24 counts once", func(h *substest.Harness, id int64) {
			for i := range 10 {
				h.FetchAt(id, h.Now.Add(-time.Duration(i)*time.Minute), "198.51.100."+strconv.Itoa(10+i), apps[0])
			}
		}, 0, 1, 1, nil},
		{"10 networks quiet", func(h *substest.Harness, id int64) {
			for i := range 10 {
				h.FetchAt(id, h.Now.Add(-time.Hour), netIP(i), apps[0])
			}
		}, 0, 10, 1, nil},
		{"11 networks alert without IP", func(h *substest.Harness, id int64) {
			for i := range 11 {
				h.FetchAt(id, h.Now, netIP(i), apps[0])
			}
		}, 1, 11, 1, func(t *testing.T, e events.Event) {
			substest.Check(t, e.Actor == "job:1" && events.Int(e.Payload, "networks") == 11 && events.Int(e.Payload, "apps") == 1 && e.Payload["window"] == "24h" && !strings.Contains(fmt.Sprint(e.Payload), "198.51."), "event: %+v", e)
		}},
		{"link previews excluded", func(h *substest.Harness, id int64) {
			for i := range 10 {
				h.FetchAt(id, h.Now.Add(-time.Hour), netIP(i), apps[i%5])
			}
			h.FetchAt(id, h.Now, netIP(10), "Mozilla/5.0 Chrome/155 (compatible; Google-Read-Aloud)")
			h.FetchAt(id, h.Now, netIP(11), "TelegramBot (like TwitterBot)")
		}, 0, 10, 5, nil},
		{"6 apps alert", func(h *substest.Harness, id int64) {
			for i, ua := range apps {
				h.FetchAt(id, h.Now, netIP(i), ua)
			}
		}, 1, 6, 6, func(t *testing.T, e events.Event) {
			substest.Check(t, events.Int(e.Payload, "networks") == 6 && events.Int(e.Payload, "apps") == 6, "6 apps: %+v", e.Payload)
		}},
		{"per-link override suppresses", func(h *substest.Harness, id int64) {
			sitetest.Must(t, h.Mod.Alerts.SetLimits(bg, id, access.All, 20, 0, false, "admin"))
			for i := range 12 {
				h.FetchAt(id, h.Now, netIP(i), apps[0])
			}
		}, 0, 12, 1, nil},
		{"muted suppresses but keeps counts", func(h *substest.Harness, id int64) {
			sitetest.Must(t, h.Mod.Alerts.SetLimits(bg, id, access.All, 0, 0, true, "admin"))
			for i := range 20 {
				h.FetchAt(id, h.Now, netIP(i), apps[i%len(apps)])
			}
		}, 0, 20, 6, nil},
		{"disabled link still alerts", func(h *substest.Harness, id int64) {
			sitetest.Must(t, h.Mod.Links.Disable(bg, id, access.All, "admin"))
			for i := range 11 {
				h.FetchAt(id, h.Now, netIP(i), apps[0])
			}
		}, 1, 11, 1, nil},
		{"older than 24h quiet", func(h *substest.Harness, id int64) {
			for i := range 20 {
				h.FetchAt(id, h.Now.Add(-25*time.Hour), netIP(i), apps[i%len(apps)])
			}
		}, 0, 0, 0, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := substest.New(t)
			id, _ := h.Link(h.Subscription("Friends", 1), "Alex")
			c.setup(h, id)
			sitetest.Must(t, h.Mod.Alerts.Scan(bg, h.Now, "job:1"))
			evs := h.Events("link.shared_suspected")
			substest.MustCheck(t, len(evs) == c.wantAlerts, "alerts=%d, want %d", len(evs), c.wantAlerts)
			if c.check != nil {
				c.check(t, evs[0])
			}
			got, err := h.Mod.Alerts.Counts(bg, id, h.Now.Add(-alerts.Window))
			substest.Check(t, err == nil && len(got.Networks) == c.wantNets && len(got.Apps) == c.wantApps, "counts %d/%d %v", len(got.Networks), len(got.Apps), err)
			l, _ := h.Mod.Links.Get(bg, id, access.All)
			substest.Check(t, c.wantAlerts == 0 || h.Mod.Alerts.HasAlert(l, h.Now), "expected HasAlert")
		})
	}
}

func TestAlertCooldownWindowJobAndCountries(t *testing.T) {
	t.Run("cooldown, rolling window, unknown UA, job", func(t *testing.T) {
		h := substest.New(t)
		start := time.Date(2026, 10, 7, 10, 0, 0, 0, time.UTC)
		h.Now = start
		id, _ := h.Link(h.Subscription("Friends", 1), "Alex")
		over := func() {
			for i := range 11 {
				h.FetchAt(id, h.Now, netIP(i), apps[0])
			}
		}
		over()
		sitetest.Must(t, h.Mod.Alerts.Scan(bg, h.Now, "job:1"))
		for h.Now.Before(start.Add(23*time.Hour + 45*time.Minute)) {
			h.Advance(15 * time.Minute)
			over()
			sitetest.Must(t, h.Mod.Alerts.Scan(bg, h.Now, "job:1"))
		}
		substest.MustCheck(t, len(h.Events("link.shared_suspected")) == 1, "alerted twice within 24h")
		h.Now = start.Add(24 * time.Hour)
		over()
		sitetest.Must(t, h.Mod.Alerts.Scan(bg, h.Now, "job:1"))
		substest.Check(t, len(h.Events("link.shared_suspected")) == 2, "did not alert again at +24h")

		h2 := substest.New(t)
		h2.Now = start
		sub2 := h2.Subscription("Friends", 1)
		id2, _ := h2.Link(sub2, "Alex")
		plan := map[time.Duration]string{}
		for i := range 6 {
			plan[time.Duration(5+5*i)*time.Minute] = netIP(i)
		}
		for i := range 5 {
			plan[24*time.Hour+time.Duration(35+5*i)*time.Minute] = netIP(6 + i)
		}
		maxSeen := 0
		for h2.Now = start; !h2.Now.After(start.Add(25 * time.Hour)); h2.Advance(5 * time.Minute) {
			if ip, ok := plan[h2.Now.Sub(start)]; ok {
				h2.FetchAt(id2, h2.Now, ip, apps[0])
			}
			if h2.Now.Sub(start)%(15*time.Minute) == 0 {
				sitetest.Must(t, h2.Mod.Alerts.Scan(bg, h2.Now, "job:1"))
				c, _ := h2.Mod.Alerts.Counts(bg, id2, h2.Now.Add(-alerts.Window))
				maxSeen = max(maxSeen, len(c.Networks))
			}
		}
		substest.Check(t, maxSeen == 6 && len(h2.Events("link.shared_suspected")) == 0, "rolling: max=%d", maxSeen)
		id3, _ := h2.Link(sub2, "Bob")
		for _, ua := range []string{"okhttp/4.12", "Dalvik/2.1", "Dalvik/2.1"} {
			h2.FetchAt(id3, h2.Now, netIP(1), ua)
		}
		c, _ := h2.Mod.Alerts.Counts(bg, id3, h2.Now.Add(-alerts.Window))
		substest.Check(t, len(c.Apps) == 2 && c.Apps[0].Key == "ua:Dalvik/2.1" && c.Apps[0].Fetches == 2 && c.Apps[1].Key == "ua:okhttp/4.12", "unknown UAs: %+v", c.Apps)

		substest.MustCheck(t, slices.ContainsFunc(h2.Mod.Schedules(), func(s jobs.Schedule) bool { return s.Name == alerts.JobSharedScan && s.Every == 15*time.Minute }), "schedule missing")
		for i := range 11 {
			h2.FetchAt(id3, h2.Now, netIP(i), apps[0])
		}
		h2.StartJobs()
		e, err := h2.App.Jobs.EnqueueNow(bg, jobs.Request{Type: alerts.JobSharedScan, CreatedBy: "schedule:" + alerts.JobSharedScan})
		sitetest.Must(t, err)
		h2.Drain()
		j, err := h2.App.Jobs.Job(bg, e.ID)
		substest.MustCheck(t, err == nil && j.State == jobs.Succeeded, "job: %+v %v", j, err)
		evs := h2.Events("link.shared_suspected")
		substest.Check(t, len(evs) == 1 && evs[0].Actor == events.JobActor(e.ID), "job alert: %+v", evs)
	})

	t.Run("network country lookup and retry", func(t *testing.T) {
		var mu sync.Mutex
		answers, asked := map[string]string{"198.51.100.0": "nl", "2001:db8:4f2::": "DE"}, []string{}
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ip := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/"), "/country")
			mu.Lock()
			asked = append(asked, ip)
			cc, ok := answers[ip]
			mu.Unlock()
			if !ok {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			_, _ = w.Write([]byte(cc + "\n"))
		}))
		t.Cleanup(srv.Close)
		old := geoip.Client
		geoip.Client = srv.Client()
		t.Cleanup(func() { geoip.Client = old })

		h := substest.New(t)
		h.SetSetting("subscriptions", "subscriptions.network_country_url", srv.URL+"/{ip}/country")
		_, token := h.Link(h.Subscription("Friends", 1), "Alex")
		jobsCount := func() int { return h.Count(`SELECT count(*) FROM jobs WHERE type = ?`, alerts.JobCountries) }
		countryOf := func(net string) (string, bool) {
			var cc []string
			sitetest.Must(t, h.App.DB.R.SelectContext(bg, &cc, `SELECT country FROM subs_network_countries WHERE network = ?`, net))
			if len(cc) == 0 {
				return "", false
			}
			return cc[0], true
		}

		h.Fetch("GET", "/s/"+token, "198.51.100.23:5000", "Happ/1.6")
		h.Fetch("GET", "/s/"+token, "198.51.100.99:5000", "Happ/1.6")
		h.Fetch("GET", "/s/"+token, "[2001:db8:4f2:7::9]:5000", "v2RayTun/4.0")
		substest.MustCheck(t, jobsCount() == 1, "coalescing: %d jobs", jobsCount())
		h.StartJobs()
		h.Drain()
		mu.Lock()
		got := slices.Clone(asked)
		mu.Unlock()
		slices.Sort(got)
		substest.Check(t, slices.Equal(got, []string{"198.51.100.0", "2001:db8:4f2::"}), "asked %q", got)
		cc4, _ := countryOf("198.51.100.0/24")
		cc6, _ := countryOf("2001:db8:4f2::/48")
		substest.Check(t, cc4 == "NL" && cc6 == "DE", "countries=%q/%q", cc4, cc6)
		h.Fetch("GET", "/s/"+token, "198.51.100.5:5000", "Happ/1.6")
		h.Drain()
		substest.Check(t, jobsCount() == 1, "known net queued job")
		sitetest.MustContain(t, h.Login.MustGet("/links/1"), "🇳🇱 NL", "🇩🇪 DE")

		h.Fetch("GET", "/s/"+token, "198.51.200.23:5000", "Happ/1.6")
		h.Drain()
		cc, ok := countryOf("198.51.200.0/24")
		substest.MustCheck(t, ok && cc == "" && jobsCount() == 2, "failed lookup: %q %v", cc, ok)
		h.Fetch("GET", "/s/"+token, "198.51.200.24:5000", "Happ/1.6")
		h.Drain()
		substest.MustCheck(t, jobsCount() == 2, "unknown row re-queued before 24h")
		h.Advance(23 * time.Hour)
		sitetest.Must(t, h.Mod.Links.PruneStep(bg, h.Now))
		_, ok = countryOf("198.51.200.0/24")
		substest.MustCheck(t, ok, "pruned before 24h")
		h.Advance(time.Hour)
		sitetest.Must(t, h.Mod.Links.PruneStep(bg, h.Now))
		_, ok = countryOf("198.51.200.0/24")
		substest.MustCheck(t, !ok, "survived 24h")
		mu.Lock()
		answers["198.51.200.0"] = "FR"
		mu.Unlock()
		h.Fetch("GET", "/s/"+token, "198.51.200.25:5000", "Happ/1.6")
		h.Drain()
		cc, _ = countryOf("198.51.200.0/24")
		substest.Check(t, jobsCount() == 3 && cc == "FR", "retry: jobs=%d cc=%q", jobsCount(), cc)
		h.SetSetting("subscriptions", "subscriptions.network_country_url", "")
		h.Fetch("GET", "/s/"+token, "203.0.113.5:5000", "Happ/1.6")
		h.Drain()
		substest.Check(t, jobsCount() == 3, "lookups off queued job")
	})
}
