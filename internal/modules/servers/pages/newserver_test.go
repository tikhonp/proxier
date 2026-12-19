package pages_test

import (
	"context"
	"net/url"
	"strconv"
	"strings"
	"testing"

	"github.com/tikhonp/proxier/internal/modules/servers"
	"github.com/tikhonp/proxier/internal/modules/servers/serverstest"
	"github.com/tikhonp/proxier/internal/modules/servers/store"
)

type routedGuard struct{ asked []string }

func (g *routedGuard) Covering(_ context.Context, hostnames []string) ([]servers.RoutedName, error) {
	g.asked = append(g.asked, hostnames...)
	var out []servers.RoutedName
	for _, h := range hostnames {
		if strings.HasSuffix(h, ".proxier.test") {
			out = append(out, servers.RoutedName{Hostname: h, Domain: "proxier.test", Service: "my-sites", List: "Main"})
		}
	}
	return out, nil
}

func TestCountryPickerFollowsTheIPUntilChosen(t *testing.T) {
	h := serverstest.NewHarness(t, serverstest.StubProxy())
	answer := "NL"
	suggestIP(t, h, &answer)
	summary := func(ip, text, auto string) string {
		t.Helper()
		return h.Login.MustPost("/servers/new/summary", newServerForm(h, "ip", ip, "country", text, "country_auto", auto, "-root_password"), 200)
	}
	const nl = "🇳🇱 Netherlands · NL"
	s := summary("203.0.113.24", "", "")
	has(t, s, `<div id="country-pick" class="field" hx-swap-oob="true">`, `value="`+nl+`"`, `name="country_auto" value="NL"`, "Suggested from the IP (NL)", "nl-1.hosts.proxier.test", "🇳🇱 Netherlands 1")
	lacks(t, s, `<datalist`)

	s = summary("203.0.113.24", nl, "NL")
	lacks(t, s, `id="country-pick"`)
	has(t, s, `<p class="help" id="country-hint" hx-swap-oob="true">Suggested from the IP (NL)`)
	answer = "DE"
	has(t, summary("203.0.113.25", nl, "NL"), `id="country-pick"`, `value="🇩🇪 Germany · DE"`, `name="country_auto" value="DE"`, "de-1")

	answer = "SE"
	for _, c := range []struct{ text, auto, name string }{
		{"Neth", "DE", ""}, {"Neth", "", ""}, {"", "DE", ""}, {"Germany", "", "de-1"}, {"🇫🇮 Finland · FI", "DE", "fi-1"},
	} {
		s := summary("203.0.113.26", c.text, c.auto)
		lacks(t, s, `id="country-pick"`, "Suggested from the IP (")
		has(t, s, `<p class="help" id="country-hint" hx-swap-oob="true">Suggested from the IP&#39;s country.`)
		if c.name != "" {
			has(t, s, c.name+".hosts.proxier.test")
		} else {
			has(t, s, "Pick a country to see the server&#39;s name.")
			lacks(t, s, "Pick a country from the list.")
		}
	}
}

func TestNewServerForm(t *testing.T) {
	h := serverstest.NewHarness(t, serverstest.StubProxy())
	body := page(t, h, "/servers/new")
	has(t, body, `hx-post="/servers/new/summary"`, `hx-params="not root_password"`, `name="root_password"`, `type="password"`,
		"Will be created", "Let&#39;s Encrypt email", "VLESS XHTTP behind nginx", "v1 · default",
		`name="country"`, `list="countries"`, `<datalist id="countries">`, `<option value="🇳🇱 Netherlands · NL">`, `<option value="🇸🇪 Sweden · SE">`,
		`name="country_auto" value=""`, "Its code is the first half of the server name.", "Pick a country to see the server&#39;s name.")
	lacks(t, body, `· UK"`, `· DD"`, `· SU"`)
	has(t, inRussian(t, h, "/servers/new"), `<option value="🇳🇱 Нидерланды · NL">`)

	s := h.Login.MustPost("/servers/new/summary", newServerForm(h, "ip", "203.0.113.24", "root_password", "must-not-be-read", "country", "🇳🇱 Netherlands · NL", "country_auto", ""), 200)
	has(t, s, "nl-1", "nl-1.hosts.proxier.test", "A nl-1.hosts.proxier.test → 203.0.113.24", "Netherlands 1")
	lacks(t, s, "must-not-be-read", `id="params"`)
	has(t, h.Login.MustPost("/servers/new/summary", newServerForm(h, "ip", "203.0.113.24", "country", "NL", "params_for", "0:0"), 200),
		`id="params"`, `hx-swap-oob="true"`, "Let&#39;s Encrypt email")

	for _, c := range []struct {
		vals  url.Values
		wants []string
		lacks []string
	}{
		{url.Values{"ip": {"nope"}, "country": {"nl"}, "template": {sid(h.TemplateID)}, "root_password": {"typed-secret"}},
			[]string{"Enter an IPv4 address", `value="🇳🇱 Netherlands · NL"`}, []string{"typed-secret"}},
		{url.Values{"ip": {"203.0.113.24"}, "country": {"Atlantis"}, "country_auto": {"NL"}, "template": {sid(h.TemplateID)}, "root_password": {"x"}},
			[]string{"Pick a country from the list.", `value="Atlantis"`, `name="country_auto" value="NL"`, `aria-invalid`}, nil},
		{url.Values{"ip": {"203.0.113.24"}, "template": {sid(h.TemplateID)}, "root_password": {"x"}}, []string{"Pick a country."}, nil},
	} {
		b := h.Login.MustPost("/servers", c.vals, 422)
		has(t, b, c.wants...)
		lacks(t, b, c.lacks...)
	}
	if srvs, _ := store.ListServers(bg, h.App.DB.R); len(srvs) != 0 {
		t.Fatalf("created anyway: %+v", srvs)
	}
}

func TestCreateServerFromForm(t *testing.T) {
	h := serverstest.NewHarness(t, serverstest.StubProxy())
	f := h.Form()
	h.Login.MustRedirect("/servers", newServerForm(h, "country", "🇳🇱 Netherlands · NL", "notes", "made by a test", "param.letsencrypt_email", "me@example.com"), "/servers/*")
	h.Drain()
	srvs, _ := store.ListServers(bg, h.App.DB.R)
	if len(srvs) != 1 || srvs[0].State != "active" || srvs[0].Notes != "made by a test" || srvs[0].Country != "NL" || srvs[0].Name != "nl-1" || !strings.Contains(srvs[0].Params, "me@example.com") {
		t.Fatalf("servers: %+v", srvs)
	}
	lacks(t, page(t, h, "/servers/"+sid(srvs[0].ID)), f.RootPassword)
}

func TestNewServerRefusedWhenRouted(t *testing.T) {
	h := serverstest.NewHarness(t, serverstest.StubProxy())
	g := &routedGuard{}
	h.Mod.SetRouting(g)
	const want = "nl-1.hosts.proxier.test is covered by proxier.test (my-sites) in Main: Proxier&#39;s checks would go into the tunnel. Take it out of the list first."
	has(t, h.Login.MustPost("/servers/new/summary", newServerForm(h, "ip", "203.0.113.24"), 200), want)
	form := newServerForm(h, "param.letsencrypt_email", "me@example.com")
	has(t, h.Login.MustPost("/servers", form, 422), want)
	if srvs, _ := store.ListServers(bg, h.App.DB.R); len(srvs) != 0 {
		t.Fatalf("created anyway: %+v", srvs)
	}
	if len(g.asked) == 0 || g.asked[len(g.asked)-1] != "nl-1.hosts.proxier.test" {
		t.Errorf("asked %v", g.asked)
	}
	h.Mod.SetRouting(nil)
	h.Login.MustRedirect("/servers", form, "/servers/*")
}

func TestNewServerTemplateVersionRefresh(t *testing.T) {
	h := serverstest.NewHarness(t, serverstest.StubProxy())
	for range 5 {
		h.PublishVersion(func(files map[string][]byte) {
			files["site/index.html"] = append(files["site/index.html"], []byte("<!-- revision -->")...)
		}, true)
	}
	form := url.Values{"template": {sid(h.TemplateID)}, "version": {"1"}, "params_for": {"0:1"}, "country": {"NL"}}
	body := h.Login.MustPost("/servers/new/summary", form, 200)
	has(t, body, `id="srv-ver"`, `hx-swap-oob="true"`, `name="params_for" value="`+sid(h.TemplateID)+`:6"`, `<option value="6" selected`)
	for i := 1; i <= 6; i++ {
		has(t, body, `<option value="`+strconv.Itoa(i)+`"`)
	}
	form.Set("params_for", sid(h.TemplateID)+":6")
	has(t, h.Login.MustPost("/servers/new/summary", form, 200), `<option value="1" selected`, `name="params_for" value="`+sid(h.TemplateID)+`:1"`)
	form.Set("params_for", sid(h.TemplateID)+":1")
	lacks(t, h.Login.MustPost("/servers/new/summary", form, 200), `id="srv-ver"`, `id="params"`)

	f := h.Form()
	form.Set("ip", f.IP)
	form.Set("root_password", f.RootPassword)
	form.Set("version", "6")
	form.Set("param.letsencrypt_email", "me@example.com")
	h.Login.MustRedirect("/servers", form, "/servers/*")
	if srvs, err := store.ListServers(bg, h.App.DB.R); err != nil || len(srvs) != 1 || srvs[0].TemplateVersion != 6 {
		t.Fatalf("servers: %+v %v", srvs, err)
	}
}

func TestNewServerCustomHostname(t *testing.T) {
	h := serverstest.NewHarness(t, serverstest.StubProxy())
	h.Mod.SetRouting(&routedGuard{})
	const want = "vpn.proxier.test is covered by proxier.test (my-sites) in Main"
	has(t, h.Login.MustPost("/servers/new/summary", newServerForm(h, "ip", "203.0.113.24", "hostname", "vpn.proxier.test"), 200), want)
	form := newServerForm(h, "hostname", "vpn.proxier.test")
	has(t, h.Login.MustPost("/servers", form, 422), want, `name="hostname" value="vpn.proxier.test"`)
	h.Mod.SetRouting(nil)
	form.Set("hostname", "vpn")
	has(t, h.Login.MustPost("/servers", form, 422), "Enter a full DNS name such as vpn.example.com.")
	form.Set("hostname", "vpn.proxier.test")
	h.Login.MustRedirect("/servers", form, "/servers/*")
	h.Drain()
	if srvs, _ := store.ListServers(bg, h.App.DB.R); len(srvs) != 1 || srvs[0].ManagementHostname != "vpn.proxier.test" {
		t.Fatalf("servers: %+v", srvs)
	}
}

func TestNewServerHostnameByHand(t *testing.T) {
	h := serverstest.NewHarness(t, serverstest.StubProxy())
	sum := newServerForm(h, "hostname", "vpn.example.org", "-root_password")
	body := h.Login.MustPost("/servers/new/summary", sum, 200)
	has(t, body, "A vpn.example.org → 127.0.0.1", "Create this record at your DNS provider", `data-action="srv.check_dns"`, `hx-vals='{"check_dns": "1"}'`)
	lacks(t, body, "proxier:nl-1", "does not point")

	sum.Set("check_dns", "1")
	has(t, h.Login.MustPost("/servers/new/summary", sum, 200), "vpn.example.org does not point to 127.0.0.1 yet (ns.fake answered nothing)")
	h.SetRecord("vpn.example.org", "127.0.0.1")
	has(t, h.Login.MustPost("/servers/new/summary", sum, 200), "The record is in place: ns.fake answered 127.0.0.1.")

	h.SetRecord("vpn.example.org")
	form := newServerForm(h, "hostname", "vpn.example.org")
	has(t, h.Login.MustPost("/servers", form, 422), "Create the record A vpn.example.org → 127.0.0.1 at your DNS provider and check again.")
	h.SetRecord("vpn.example.org", "127.0.0.1")
	h.Login.MustRedirect("/servers", form, "/servers/*")
	h.Drain()
	srvs, _ := store.ListServers(bg, h.App.DB.R)
	if len(srvs) != 1 || srvs[0].State != "active" {
		t.Fatalf("servers: %+v", srvs)
	}
	base := "/servers/" + sid(srvs[0].ID)
	has(t, page(t, h, base+"/ip"), "Point vpn.example.org at the new IP at your DNS provider", "Checks that vpn.example.org points to the new IP")
	has(t, page(t, h, base+"/retire"), "The record of vpn.example.org was made by hand at another DNS provider")
}

func TestNewServerAccessAndSetup(t *testing.T) {
	h := serverstest.NewHarness(t, serverstest.StubProxy())
	body := page(t, h, "/servers/new")
	has(t, body, `name="access"`, `value="password"`, `value="key"`, `name="ssh_user"`, `name="setup"`, `value="minimal"`)
	lacks(t, body, `name="skip_dns"`)
	lacks(t, h.Login.MustPost("/servers/new/summary", newServerForm(h, "-root_password", "access", "key", "ssh_user", "root", "setup", "minimal"), 200), "Enter the root password")
	has(t, h.Login.MustPost("/servers", newServerForm(h, "-root_password", "access", "key", "ssh_user", "not a user", "setup", "minimal", "param.letsencrypt_email", "me@example.com"), 422), "Use an account name")
	if srvs, _ := store.ListServers(bg, h.App.DB.R); len(srvs) != 0 {
		t.Fatalf("created anyway: %+v", srvs)
	}
}

func TestNewServerShowsRelevantOptions(t *testing.T) {
	h := serverstest.NewHarness(t, serverstest.StubProxy())
	body := page(t, h, "/servers/new")
	if hasAttr(t, body, "details", "class", "srv-options", "open") || !hasAttr(t, body, "input", "name", "ssh_user", "disabled") || hasAttr(t, body, "input", "name", "root_password", "disabled") {
		t.Fatal("default password/full control states wrong")
	}
	must(t, h.App.Settings.Set(bg, "admin", "servers", map[string]string{"servers.default_access": "key", "servers.default_setup": "minimal"}))
	body = page(t, h, "/servers/new")
	if !hasAttr(t, body, "details", "class", "srv-options", "open") || !hasAttr(t, body, "input", "name", "root_password", "disabled") || hasAttr(t, body, "input", "name", "ssh_user", "disabled") {
		t.Fatal("key/minimal control states wrong")
	}
	errBody := h.Login.MustPost("/servers", newServerForm(h, "-root_password", "access", "key", "ssh_user", "root", "setup", "full", "param.letsencrypt_email", "me@example.com"), 422)
	if !hasAttr(t, errBody, "details", "class", "srv-options", "open") {
		t.Fatal("setup validation error is hidden")
	}
	form := newServerForm(h, "-root_password", "access", "key", "setup", "minimal", "hostname", "vpn.example.org", "skip_dns", "1")
	sum := h.Login.MustPost("/servers/new/summary", form, 200)
	if !hasAttr(t, sum, "input", "name", "skip_dns", "checked") || !hasAttr(t, sum, "button", "data-action", "srv.check_dns", "disabled") {
		t.Fatal("skip_dns or check_dns state wrong")
	}
	lacks(t, page(t, h, "/servers/new"), `<details class="srv-options" open><summary>Additional addresses`)
	has(t, h.Login.MustPost("/servers", newServerForm(h, "-root_password", "access", "key", "ssh_user", "proxier", "setup", "full", "add_ip", "not-an-ip", "add_host", "alt.example.com"), 422),
		`<details class="srv-options" open><summary>Additional addresses`)
	form.Set("hostname", "vpn.proxier.test")
	lacks(t, h.Login.MustPost("/servers/new/summary", form, 200), `name="skip_dns"`)
}

func TestNewServerSeparateConnectionIP(t *testing.T) {
	h := serverstest.NewHarness(t, serverstest.StubProxy())
	has(t, page(t, h, "/servers/new"), `name="ssh_ip"`, "Advanced IP configuration")
	f := h.Form()
	form := newServerForm(h, "ssh_ip", "192.168.1.10")
	has(t, h.Login.MustPost("/servers/new/summary", form, 200), "192.168.1.10", "A nl-1.hosts.proxier.test → "+f.IP)
	form.Set("country", "invalid")
	has(t, h.Login.MustPost("/servers", form, 422), `name="ssh_ip" value="192.168.1.10"`)
	form.Set("country", h.Country)
	form.Set("ssh_ip", "not-an-ip")
	has(t, h.Login.MustPost("/servers", form, 422), "Enter a valid IPv4 or IPv6 address for SSH")
	form.Set("ssh_ip", "192.168.1.10")
	h.Unreachable(f.IP, true)
	h.Login.MustRedirect("/servers", form, "/servers/*")
	h.Drain()
	if srvs, err := store.ListServers(bg, h.App.DB.R); err != nil || len(srvs) != 1 || srvs[0].SSHIP != "192.168.1.10" || srvs[0].IP != f.IP || srvs[0].State != "active" {
		t.Fatalf("servers: %+v %v", srvs, err)
	}
}

func TestNewServerFormHasAddressRows(t *testing.T) {
	h := serverstest.NewHarness(t, serverstest.StubProxy())
	has(t, page(t, h, "/servers/new"), `name="add_ip"`, `name="add_host"`, `data-addr-add`, "Additional addresses")
}
