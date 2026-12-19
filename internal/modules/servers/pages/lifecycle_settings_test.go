package pages_test

import (
	"net/http"
	"net/url"
	"regexp"
	"testing"

	"github.com/tikhonp/proxier/internal/modules/servers"
	"github.com/tikhonp/proxier/internal/modules/servers/dns/cloudflare/cloudflaretest"
	"github.com/tikhonp/proxier/internal/modules/servers/serverstest"
	"github.com/tikhonp/proxier/internal/modules/servers/store"
	"github.com/tikhonp/proxier/internal/platform/module"
	"github.com/tikhonp/proxier/internal/platform/sitetest"
)

func TestChangeIPPages(t *testing.T) {
	h, id := provisioned(t)
	base := "/servers/" + sid(id)
	has(t, page(t, h, base), `href="`+base+`/ip"`)
	body := page(t, h, base+"/ip")
	has(t, body, "Change the IP of nl-1", "Add the IP to the VPS at the hosting provider", "nl-1.hosts.proxier.test → 127.0.0.1", `name="keep" value="1" checked`)
	lacks(t, body, "This template&#39;s files use the IP")

	has(t, h.Login.MustPost(base+"/ip", url.Values{"ip": {"127.0.0.1"}, "keep": {"1"}}, 422), "nl-1 has this IP already.")
	h.Login.MustRedirect(base+"/ip", url.Values{"ip": {"10.77.0.5"}, "keep": {"1"}}, base+"?job=*")
	h.Drain()
	if s := h.Server(id); s.IP != "10.77.0.5" {
		t.Fatalf("ip %s", s.IP)
	}
	has(t, page(t, h, base), ">Previous IPs<", ">127.0.0.1<")
	has(t, page(t, h, base+"/health"), ">Previous IPs<", ">Switch back<", ">Forget<", `href="`+base+`/ip?ip=127.0.0.1"`)
	has(t, page(t, h, base+"/ip?ip=127.0.0.1"), `value="127.0.0.1"`)

	prev, err := store.PreviousIPs(bg, h.App.DB.R, id)
	if err != nil || len(prev) != 1 {
		t.Fatalf("previous: %+v %v", prev, err)
	}
	h.Login.MustRedirect(base+"/previous/"+sid(prev[0].ID)+"/forget", url.Values{}, "")
	lacks(t, page(t, h, base+"/health"), ">Previous IPs<")
	code(t, h.Login.Post(base+"/previous/"+sid(prev[0].ID)+"/forget", url.Values{}), 404)
}

func TestServerAddressesPageAddsAndRemoves(t *testing.T) {
	h := serverstest.NewHarness(t, serverstest.StubProxy())
	id := h.Provisioned()
	base := "/servers/" + sid(id) + "/addresses"
	has(t, page(t, h, base), "Additional addresses", "Proxier does not write")
	h.Login.MustRedirect(base, url.Values{"ip": {"127.0.0.2"}, "hostname": {"alt.example.org"}}, "")
	addrs, err := store.ServerAddresses(bg, h.App.DB.R, id)
	if err != nil || len(addrs) != 1 || addrs[0].IP != "127.0.0.2" || addrs[0].Hostname != "alt.example.org" {
		t.Fatalf("addresses %+v %v", addrs, err)
	}
	for _, c := range []struct {
		vals url.Values
		want string
	}{
		{url.Values{"ip": {"127.0.0.1"}, "hostname": {"second.example.org"}}, "Each additional address needs its own IP"},
		{url.Values{"ip": {"127.0.0.3"}, "hostname": {"alt.example.org"}}, "needs its own hostname"},
		{url.Values{"ip": {"127.0.0.4"}, "hostname": {"not a host"}}, "full DNS name"},
	} {
		has(t, h.Login.MustPost(base, c.vals, 422), c.want)
	}
	if got, _ := store.ServerAddresses(bg, h.App.DB.R, id); len(got) != 1 {
		t.Fatalf("a refused add changed the addresses: %+v", got)
	}
	h.Login.MustRedirect(base+"/"+sid(addrs[0].ID)+"/delete", nil, "")
	if got, _ := store.ServerAddresses(bg, h.App.DB.R, id); len(got) != 0 {
		t.Fatalf("addresses after remove: %+v", got)
	}
	if len(h.Events("server.address_added")) != 1 || len(h.Events("server.address_removed")) != 1 {
		t.Errorf("unexpected address events")
	}
}

func TestAddressPageNamesTheServerThatHoldsTheIP(t *testing.T) {
	h := serverstest.NewHarness(t, serverstest.StubProxy())
	id, other := h.Provisioned(), h.AddServer("10.77.0.2")
	body := h.Login.MustPost("/servers/"+sid(id)+"/addresses", url.Values{"ip": {"10.77.0.2"}, "hostname": {"x.example.org"}}, 422)
	has(t, body, "This IP already belongs to "+h.Server(other).Name+".")
	lacks(t, body, "belongs to {")
}

func TestAddressDeleteOfAnEarlierAddressIsRefused(t *testing.T) {
	h := serverstest.NewHarness(t, serverstest.StubProxy())
	id := h.Provisioned()
	must(t, h.Mod.Deploy.AddAddress(bg, id, "127.0.0.2", "a.example.org", "admin"))
	must(t, h.Mod.Deploy.AddAddress(bg, id, "127.0.0.3", "b.example.org", "admin"))
	addrs, _ := store.ServerAddresses(bg, h.App.DB.R, id)
	code(t, h.Login.Post("/servers/"+sid(id)+"/addresses/"+sid(addrs[0].ID)+"/delete", nil), 409)
	if got, _ := store.ServerAddresses(bg, h.App.DB.R, id); len(got) != 2 {
		t.Fatalf("a refused remove changed the addresses: %+v", got)
	}
}

func TestAddressSavedButRedeployFailed(t *testing.T) {
	h := serverstest.NewHarness(t, serverstest.StubProxy())
	id := h.Provisioned()
	execDB(t, h.Site, `UPDATE servers_servers SET template_version = 99 WHERE id = ?`, id)
	base := "/servers/" + sid(id) + "/addresses"
	has(t, h.Login.MustPost(base, url.Values{"ip": {"127.0.0.2"}, "hostname": {"alt.example.org"}}, 200), "the redeploy did not start", "/redeploy")
	addrs, err := store.ServerAddresses(bg, h.App.DB.R, id)
	if err != nil || len(addrs) != 1 {
		t.Fatalf("addresses %+v %v", addrs, err)
	}
	h.Login.MustPost(base+"/"+sid(addrs[0].ID)+"/delete", nil, 200)
	if got, _ := store.ServerAddresses(bg, h.App.DB.R, id); len(got) != 0 {
		t.Fatalf("the remove was not kept: %+v", got)
	}
}

func TestServersSettingsZoneWarning(t *testing.T) {
	s := sitetest.New(t, sitetest.Options{Modules: []module.Module{servers.New()}})
	l := s.SignIn("")
	set := func(sec string, kv map[string]string) {
		t.Helper()
		must(t, s.App.Settings.Set(t.Context(), "admin", sec, kv))
	}
	const warning, unset = "is in no zone allowed for Cloudflare", "No hostname pattern yet, so no server can be built."

	body := l.MustGet("/settings/servers")
	has(t, body, unset)
	lacks(t, body, warning, `<a href="/settings/integrations/cloudflare">`)

	set("servers", map[string]string{"servers.hostname_pattern": "{country}-{number}.hosts.proxier.test"})
	body = l.MustGet("/settings/servers")
	lacks(t, body, unset)
	has(t, body, "xx-1.hosts.proxier.test", warning, `href="/settings/integrations/cloudflare"`, `href="/settings/servers"`)
	if !regexp.MustCompile(`<div class="alert gold" role="alert"><span>[^<]*` + warning + `[^<]*<a href="/settings/integrations/cloudflare">`).MatchString(body) {
		t.Errorf("the warning and its link aren't one span:\n%s", sitetest.Excerpt(body))
	}
	set("cloudflare", map[string]string{"cloudflare.zones": "proxier.test"})
	lacks(t, l.MustGet("/settings/servers"), warning)
	set("servers", map[string]string{"servers.hostname_pattern": "{country}-{number}.px.example.org"})
	has(t, l.MustGet("/settings/servers"), "xx-1.px.example.org", warning)
	set("cloudflare", map[string]string{"cloudflare.zones": "proxier.test,example.org"})
	lacks(t, l.MustGet("/settings/servers"), warning)
}

func TestServersSettingsSave(t *testing.T) {
	s := sitetest.New(t, sitetest.Options{Modules: []module.Module{servers.New()}})
	l := s.SignIn("")
	get := func(k string) string { v, _ := s.App.Settings.Get(t.Context(), k); return v }
	has(t, l.MustGet("/settings/servers"), "https://ipinfo.io/{ip}/country", "https://speed.cloudflare.com/__down?bytes=262144", `value="15s"`, `value="5s"`)
	has(t, l.MustPost("/settings/servers", url.Values{
		"servers.hostname_pattern": {"{country}-{number}.hosts.proxier.test"}, "servers.ip_country_url": {"http://ipinfo.io/{ip}/country"},
		"servers.proxy_test_url": {"ftp://files.example.com/x"}, "servers.proxy_test_timeout": {"1s"}, "servers.proxy_test_stall": {"2m"},
	}, 422), "must be an https:// address", "must be an http:// or https:// address", "must be from 5s to 2m0s", "must be from 1s to 1m0s", `value="http://ipinfo.io/{ip}/country"`)
	if get("servers.proxy_test_timeout") != "15s" {
		t.Error("a refused save changed a value")
	}
	has(t, l.MustPost("/settings/servers", url.Values{"servers.ip_country_url": {"https://geo.example.com/country"}}, 422), "must contain {ip}")
	l.MustRedirect("/settings/servers", url.Values{
		"servers.ip_country_url": {""}, "servers.proxy_test_url": {"https://files.example.com/100k.bin"},
		"servers.proxy_test_timeout": {"20s"}, "servers.proxy_test_stall": {"3s"},
	}, "/settings/servers?saved=1")
	if get("servers.ip_country_url") != "" || get("servers.proxy_test_url") != "https://files.example.com/100k.bin" || get("servers.proxy_test_timeout") != "20s" || get("servers.proxy_test_stall") != "3s" {
		t.Error("the values were not saved")
	}
	has(t, l.MustGet("/settings/servers?saved=1"), "Saved")
}

func TestDashboardFirstRun(t *testing.T) {
	s := sitetest.New(t, sitetest.Options{Modules: []module.Module{servers.New()}})
	l := s.SignIn("")
	const cloudflare, pattern, first = "Connect Cloudflare", "Set the hostname pattern", "Add the first server"
	has(t, l.MustGet("/"), cloudflare, pattern, first, `href="/settings/servers"`)
	must(t, s.App.Settings.Set(t.Context(), "admin", "servers", map[string]string{"servers.hostname_pattern": "{country}-{number}.hosts.proxier.test"}))
	body := l.MustGet("/")
	lacks(t, body, pattern)
	has(t, body, cloudflare, first)
}

func TestCloudflareSettingsPage(t *testing.T) {
	const cfToken = "cf-page-TOKEN-0123456789"
	s := sitetest.New(t, sitetest.Options{Modules: []module.Module{servers.New()}})
	f := cloudflaretest.New(t, cfToken, "proxier.test", "example.org")
	m, _ := s.App.Module("servers")
	mod := m.(*servers.Module)
	mod.CloudflareClient = f.ClientFor
	l := s.SignIn("")
	get := func(k string) string { v, err := s.App.Settings.Get(t.Context(), k); must(t, err); return v }

	has(t, l.MustGet("/settings/integrations"), "Cloudflare", "not configured")
	fresh := l.MustGet("/settings/integrations/cloudflare")
	has(t, fresh, `name="token"`)
	lacks(t, fresh, `name="zone"`)

	refused := l.MustPost("/settings/integrations/cloudflare/token", url.Values{"token": {"cf-WRONG-token"}}, 422)
	has(t, refused, "Cloudflare refused this token.")
	lacks(t, refused, "WRONG-token")
	if get("cloudflare.api_token") != "" {
		t.Error("a refused token was saved")
	}
	has(t, l.MustPost("/settings/integrations/cloudflare/token", url.Values{"token": {" "}}, 422), "Paste an API token.")

	f2 := cloudflaretest.New(t, cfToken, "proxier.test")
	f2.Fail("GET /user/tokens/verify", 500, 500, 500, 500)
	mod.CloudflareClient = f2.ClientFor
	has(t, l.MustPost("/settings/integrations/cloudflare/token", url.Values{"token": {cfToken}}, 502), "Cloudflare could not be reached.")
	if get("cloudflare.api_token") != "" {
		t.Error("unreachable saved token")
	}
	mod.CloudflareClient = f.ClientFor

	l.MustRedirect("/settings/integrations/cloudflare/token", url.Values{"token": {cfToken}}, "/settings/integrations/cloudflare?saved=token")
	if get("cloudflare.api_token") != cfToken {
		t.Error("the token was not saved")
	}
	body := l.MustGet("/settings/integrations/cloudflare?saved=token")
	has(t, body, "Token saved.", `value="proxier.test"`, `value="example.org"`)
	lacks(t, body, "checked", cfToken)

	l.MustRedirect("/settings/integrations/cloudflare/zones", url.Values{"zone": {"proxier.test", "not-mine.net"}}, "")
	if get("cloudflare.zones") != "proxier.test" {
		t.Fatalf("saved %q", get("cloudflare.zones"))
	}
	body = l.MustGet("/settings/integrations/cloudflare?saved=zones")
	has(t, body, `value="proxier.test" checked`, "Zones saved.")
	lacks(t, body, `value="example.org" checked`)
	has(t, l.MustGet("/settings/integrations"), "Token saved · allowed zones: 1")
	has(t, l.MustPost("/settings/integrations/cloudflare/test", nil, 200), "The token works. Zones it sees: 2.")

	f.RejectToken()
	has(t, l.MustGet("/settings/integrations/cloudflare"), "Cloudflare refused this token.")
	has(t, l.MustPost("/settings/integrations/cloudflare/test", nil, 200), "Cloudflare refused this token.")
	if rec := l.Post("/settings/integrations/cloudflare/zones", url.Values{"zone": {"example.org"}}); rec.Code == http.StatusSeeOther || get("cloudflare.zones") != "proxier.test" {
		t.Errorf("zones saved with a dead token: %d, %q", rec.Code, get("cloudflare.zones"))
	}
	if rec := s.Do(sitetest.Req{Path: "/settings/integrations/cloudflare"}); rec.Code == http.StatusOK {
		t.Errorf("signed out: %d", rec.Code)
	}
	if z, ok, _ := mod.DNS.Covers(t.Context(), "nl-1.hosts.proxier.test"); !ok || z != "proxier.test" {
		t.Errorf("the driver does not see the saved zones: %q %v", z, ok)
	}
}
