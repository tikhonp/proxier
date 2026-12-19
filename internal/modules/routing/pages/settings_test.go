package pages_test

import (
	"net/url"
	"testing"

	"github.com/tikhonp/proxier/internal/modules/routing/routingtest"
	"github.com/tikhonp/proxier/internal/platform/sitetest"
)

func routingSettingsForm(over map[string]string) url.Values {
	f := url.Values{
		"routing.refresh_at": {"04:00"}, "routing.shrink_min": {"20"}, "routing.shrink_pct": {"50"},
		"routing.catalog_at": {"04:30"}, "routing.sync_delay": {"5s"}, "routing.drift_every": {"6h0m0s"}, "routing.drift_repair": {"true"},
	}
	for k, v := range over {
		f.Set(k, v)
	}
	return f
}

func TestRoutingSettingsPage(t *testing.T) {
	h := routingtest.New(t)
	body := h.Login.MustGet("/settings/routing")
	sitetest.MustContain(t, body, "Upstream refresh", "Catalog", "<legend>Routers</legend>", "How routers sync after a change and how often they are checked for drift.", `href="/settings/routing"`,
		`name="routing.refresh_at" class="pc-inp" value="04:00"`, `name="routing.shrink_min"`, `name="routing.shrink_pct"`,
		`name="routing.catalog_at"`, `name="routing.github_token" type="password"`, `name="routing.sync_delay"`,
		`name="routing.drift_every"`, `name="routing.drift_repair"`, "Daily refresh at", "Hold back a loss over, %")
	mustOrder(t, body, "<legend>Upstream refresh</legend>", "<legend>Routers</legend>")
	sitetest.MustNotContain(t, body, "clear.routing.github_token")
	sitetest.MustContain(t, h.Login.MustGet("/settings/general"), `href="/settings/routing"`)

	check := func(want map[string]string) {
		t.Helper()
		for k, w := range want {
			if v, _ := h.App.Settings.Get(bg(), k); v != w {
				t.Errorf("%s = %q, want %q", k, v, w)
			}
		}
	}
	saved := map[string]string{"routing.refresh_at": "03:15", "routing.shrink_pct": "40", "routing.github_token": "ghp_abc", "routing.drift_repair": "false"}
	h.Login.MustRedirect("/settings/routing", routingSettingsForm(saved), "/settings/routing?saved=1")
	check(map[string]string{"routing.refresh_at": "03:15", "routing.shrink_pct": "40", "routing.github_token": "ghp_abc", "routing.drift_repair": "false", "routing.catalog_at": "04:30"})
	body = h.Login.MustGet("/settings/routing?saved=1")
	sitetest.MustContain(t, body, "Saved.", `value="03:15"`, "clear.routing.github_token", "leave empty to keep")
	sitetest.MustNotContain(t, body, "ghp_abc")

	saved["routing.github_token"] = ""
	h.Login.MustRedirect("/settings/routing", routingSettingsForm(saved), "/settings/routing?saved=1")
	check(map[string]string{"routing.github_token": "ghp_abc"})
	saved["clear.routing.github_token"] = "1"
	h.Login.MustRedirect("/settings/routing", routingSettingsForm(saved), "/settings/routing?saved=1")
	check(map[string]string{"routing.github_token": ""})

	sitetest.MustContain(t, h.Login.MustPost("/settings/routing", routingSettingsForm(map[string]string{"routing.refresh_at": "25:00", "routing.shrink_pct": "20"}), 422),
		"must be a time of day as HH:MM", `value="25:00"`)
	check(map[string]string{"routing.shrink_pct": "40"})
}
