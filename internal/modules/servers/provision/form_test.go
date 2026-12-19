package provision_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/tikhonp/proxier/internal/modules/servers/deploy"
	"github.com/tikhonp/proxier/internal/modules/servers/provision"
	"github.com/tikhonp/proxier/internal/modules/servers/serverstest"
	"github.com/tikhonp/proxier/internal/modules/servers/store"
	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/geoip"
)

var bg = context.Background()

func refused(t *testing.T, err error) provision.FieldErrors {
	t.Helper()
	var fe provision.FieldErrors
	if !errors.As(err, &fe) {
		t.Fatalf("want field errors, got %v", err)
	}
	return fe
}

func nothingCreated(t *testing.T, h *serverstest.Harness) {
	t.Helper()
	for what, q := range map[string]string{
		"servers": `SELECT count(*) FROM servers_servers`,
		"jobs":    `SELECT count(*) FROM jobs`,
		"events":  `SELECT count(*) FROM events WHERE type = 'server.created'`,
	} {
		if n := h.Count(q); n != 0 {
			t.Errorf("refused form left %d in %s", n, what)
		}
	}
}

func runConcurrent(n int, fn func(i int)) {
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func() { defer wg.Done(); fn(i) }()
	}
	wg.Wait()
}

func TestIPAlreadyUsedAndPreviousRefused(t *testing.T) {
	h := serverstest.NewHarness(t, serverstest.StubProxy())
	first := h.Provisioned()
	name := h.Server(first).Name

	f := h.Form()
	f.RootPassword = "another-password"
	_, err := h.Mod.Provision.Create(bg, f, "admin")
	if m := refused(t, err)["ip"]; m.Key != "servers.err.ip_used" || m.Args["name"] != name {
		t.Fatalf("ip error: %+v", m)
	}
	if h.Count(`SELECT count(*) FROM servers_servers`) != 1 || h.Mod.Provision.Summarize(bg, f, true).Errors["ip"].Key != "servers.err.ip_used" {
		t.Fatal("summary or server count wrong")
	}

	if err := h.App.DB.Write(bg, func(tx *sqlx.Tx) error {
		return store.AddPreviousIP(bg, tx, first, "10.77.0.9", db.At(time.Now()))
	}); err != nil {
		t.Fatal(err)
	}
	fPrev := h.Form()
	fPrev.IP = "10.77.0.9"
	if _, err := h.Mod.Provision.Create(bg, fPrev, "admin"); refused(t, err)["ip"].Key != "servers.err.ip_previous" {
		t.Fatalf("previous IP error: %v", err)
	}

	// Retired server releases its address.
	if _, err := h.App.DB.W.Exec(`UPDATE servers_servers SET state = 'retired', health = NULL`); err != nil {
		t.Fatal(err)
	}
	if s := h.Mod.Provision.Summarize(bg, f, true); len(s.Errors) != 0 {
		t.Errorf("retired server still holds IP: %+v", s.Errors)
	}
}

func TestFormRefusals(t *testing.T) {
	h := serverstest.NewHarness(t, serverstest.StubProxy())
	set := func(section string, kv map[string]string) {
		t.Helper()
		if err := h.App.Settings.Set(bg, "admin", section, kv); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []struct {
		name, field, key string
		setup            func() func()
		edit             func(*provision.Form)
	}{
		{name: "archived template", field: "template", key: "servers.err.template_archived",
			setup: func() func() {
				_ = h.Mod.Templates.Archive(bg, h.TemplateID, true, "admin")
				return func() { _ = h.Mod.Templates.Archive(bg, h.TemplateID, false, "admin") }
			}},
		{name: "missing version", field: "version", key: "servers.err.version_missing", edit: func(f *provision.Form) { f.Version = 99 }},
		{name: "missing template", field: "template", key: "servers.err.template_missing", edit: func(f *provision.Form) { f.TemplateID = 4242 }},
		{name: "not a country", field: "country", key: "servers.err.country_unknown", edit: func(f *provision.Form) { f.Country = "Atlantis" }},
		{name: "withdrawn code", field: "country", key: "servers.err.country_unknown", edit: func(f *provision.Form) { f.Country = "UK" }},
		{name: "lower-case code", field: "country", key: "servers.err.country_unknown", edit: func(f *provision.Form) { f.Country = "nl" }},
		{name: "no country", field: "country", key: "servers.err.country_required", edit: func(f *provision.Form) { f.Country = "" }},
		{name: "ipv6", field: "ip", key: "servers.err.ip_v4", edit: func(f *provision.Form) { f.IP = "2001:db8::1" }},
		{name: "not an ip", field: "ip", key: "servers.err.ip_v4", edit: func(f *provision.Form) { f.IP = "example.com" }},
		{name: "no ip", field: "ip", key: "servers.err.ip_required", edit: func(f *provision.Form) { f.IP = "" }},
		{name: "ssh port", field: "ssh_port", key: "servers.err.ssh_port", edit: func(f *provision.Form) { f.SSHPort = 70000 }},
		{name: "no password", field: "root_password", key: "servers.err.password_required", edit: func(f *provision.Form) { f.RootPassword = "" }},
		{name: "bad email", field: "param.letsencrypt_email", key: "servers.err.param_email", edit: func(f *provision.Form) { f.Params["letsencrypt_email"] = "not an address" }},
		{name: "email quote", field: "param.letsencrypt_email", key: "servers.err.param_email", edit: func(f *provision.Form) { f.Params["letsencrypt_email"] = "a'b@example.com" }},
		{name: "email dollar", field: "param.letsencrypt_email", key: "servers.err.param_email", edit: func(f *provision.Form) { f.Params["letsencrypt_email"] = "a$b@example.com" }},
		{name: "email backslash", field: "param.letsencrypt_email", key: "servers.err.param_email", edit: func(f *provision.Form) { f.Params["letsencrypt_email"] = `a\b@example.com` }},
		{name: "email name", field: "param.letsencrypt_email", key: "servers.err.param_email", edit: func(f *provision.Form) { f.Params["letsencrypt_email"] = "Me <me@example.com>" }},
		{name: "bad ssh user", field: "ssh_user", key: "servers.err.ssh_user_invalid", edit: func(f *provision.Form) {
			f.RootPassword, f.AccessMode, f.SSHUser, f.Setup = "", store.AccessKey, "not a user", store.SetupMinimal
		}},
		{name: "root key full setup", field: "setup", key: "servers.err.root_key_full_setup", edit: func(f *provision.Form) {
			f.RootPassword, f.AccessMode, f.SSHUser, f.Setup = "", store.AccessKey, "root", store.SetupFull
		}},
		{name: "unknown access", field: "access", key: "servers.err.access_unknown", edit: func(f *provision.Form) { f.RootPassword, f.AccessMode, f.Setup = "", "telepathy", "everything" }},
		{name: "unknown setup", field: "setup", key: "servers.err.setup_unknown", edit: func(f *provision.Form) { f.RootPassword, f.AccessMode, f.Setup = "", "telepathy", "everything" }},
		{name: "uncovered hostname", field: "dns", key: "servers.err.not_covered",
			setup: func() func() {
				set("servers", map[string]string{"servers.hostname_pattern": "{country}-{number}.hosts.example.org"})
				return func() { set("servers", map[string]string{"servers.hostname_pattern": serverstest.HostnamePattern}) }
			}},
		{name: "no hostname pattern", field: "hostname", key: "servers.err.no_hostname_pattern",
			setup: func() func() {
				set("servers", map[string]string{"servers.hostname_pattern": ""})
				return func() { set("servers", map[string]string{"servers.hostname_pattern": serverstest.HostnamePattern}) }
			}},
		{name: "no cloudflare", field: "dns", key: "servers.err.no_cloudflare",
			setup: func() func() {
				set("cloudflare", map[string]string{"cloudflare.api_token": ""})
				return func() { set("cloudflare", map[string]string{"cloudflare.api_token": serverstest.CFToken}) }
			}},
		{name: "addr primary IP", field: "addr_ip_0", key: "servers.err.addr_ip_dup", edit: func(f *provision.Form) {
			f.Addresses = []provision.FormAddress{{IP: f.IP, Hostname: "alt.example.org"}}
		}},
		{name: "addr primary host", field: "addr_host_0", key: "servers.err.addr_host_dup", edit: func(f *provision.Form) {
			f.Addresses = []provision.FormAddress{{IP: "127.0.0.2", Hostname: "nl-1.hosts.proxier.test"}}
		}},
		{name: "addr no host", field: "addr_host_0", key: "servers.err.hostname_required", edit: func(f *provision.Form) { f.Addresses = []provision.FormAddress{{IP: "127.0.0.2"}} }},
		{name: "addr bad IP", field: "addr_ip_0", key: "servers.err.ip_v4", edit: func(f *provision.Form) {
			f.Addresses = []provision.FormAddress{{IP: "alt", Hostname: "alt.example.org"}}
		}},
		{name: "addr bad host", field: "addr_host_0", key: "servers.err.hostname_invalid", edit: func(f *provision.Form) {
			f.Addresses = []provision.FormAddress{{IP: "127.0.0.2", Hostname: "not a host"}}
		}},
		{name: "addr dup IP", field: "addr_ip_1", key: "servers.err.addr_ip_dup", edit: func(f *provision.Form) {
			f.Addresses = []provision.FormAddress{{IP: "127.0.0.2", Hostname: "a.example.org"}, {IP: "127.0.0.2", Hostname: "b.example.org"}}
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			if c.setup != nil {
				defer c.setup()()
			}
			f := h.Form()
			if c.edit != nil {
				c.edit(&f)
			}
			_, err := h.Mod.Provision.Create(bg, f, "admin")
			if fe := refused(t, err); fe[c.field].Key != c.key {
				t.Fatalf("errors: %+v, want %s on %s", fe, c.key, c.field)
			}
			nothingCreated(t, h)
		})
	}

	// Bad SSH IPs refused; valid SSH IPs accepted and never leaked into DNS summary.
	for _, ip := range []string{"garbage", "100.64.0.1:22", "fe80::1%eth0", "0.0.0.0", "::", "224.0.0.1", "ff02::1"} {
		f := h.Form()
		f.SSHIP = ip
		if _, err := h.Mod.Provision.Create(bg, f, "admin"); refused(t, err)["ssh_ip"].Key != "servers.err.ssh_ip" {
			t.Errorf("ssh_ip %q not refused", ip)
		}
	}
	nothingCreated(t, h)
	for _, ip := range []string{"", "100.64.0.10", "fd7a:115c:a1e0::10", "::ffff:100.64.0.10"} {
		f := h.Form()
		f.SSHIP = ip
		if sum := h.Mod.Provision.Summarize(bg, f, false); len(sum.Errors) != 0 || strings.Contains(sum.DNSRecord, "100.64.") || strings.Contains(sum.DNSRecord, "fd7a:") {
			t.Fatalf("ssh_ip %q summary: %+v", ip, sum)
		}
	}

	// Multiple problems reported at once; key access & defaults accept empty password; plain email passes.
	f := h.Form()
	f.IP, f.SSHPort, f.RootPassword = "nope", 0, ""
	f.Params["letsencrypt_email"] = "x y"
	_, err := h.Mod.Provision.Create(bg, f, "admin")
	fe := refused(t, err)
	for _, field := range []string{"ip", "root_password", "param.letsencrypt_email"} {
		if _, ok := fe[field]; !ok {
			t.Errorf("missing error on %s: %+v", field, fe)
		}
	}
	set("servers", map[string]string{"servers.default_access": "key", "servers.default_setup": "minimal"})
	f = h.Form()
	f.RootPassword, f.AccessMode, f.SSHUser, f.Setup = "", "", "", ""
	if s := h.Mod.Provision.Summarize(bg, f, false); len(s.Errors) != 0 {
		t.Fatalf("key defaults left errors: %+v", s.Errors)
	}
	set("servers", map[string]string{"servers.default_access": "password", "servers.default_setup": "full"})
	f = h.Form()
	f.Params["letsencrypt_email"] = "admin@example.com"
	if _, err := h.Mod.Provision.Create(bg, f, "admin"); err != nil {
		t.Fatalf("valid email refused: %v", err)
	}
}

func TestLiveSummaryAndCountrySuggestion(t *testing.T) {
	h := serverstest.NewHarness(t, serverstest.StubProxy())
	f := h.Form()
	f.RootPassword = "the-secret-root-password"
	f.Addresses = []provision.FormAddress{{}} // blank row ignored
	s := h.Mod.Provision.Summarize(bg, f, false)
	if len(s.Errors) != 0 || s.Name != "nl-1" || s.ManagementHostname != "nl-1.hosts.proxier.test" || s.ProxyHostname != s.ManagementHostname ||
		s.DNSRecord != "A nl-1.hosts.proxier.test → 127.0.0.1, DNS only, TTL 60" || len(s.Endpoints) != 1 || s.Endpoints[0] != "🇳🇱 Netherlands 1" || len(s.Addresses) != 0 {
		t.Fatalf("summary: %+v", s)
	}
	if strings.Contains(fmt.Sprintf("%+v", s), "the-secret-root-password") || h.Count(`SELECT count(*) FROM servers_servers`) != 0 {
		t.Fatal("summary leaked password or created server")
	}
	f.RootPassword = ""
	if s := h.Mod.Provision.Summarize(bg, f, false); s.Errors["root_password"].Key != "" {
		t.Errorf("summary asked for password: %+v", s.Errors)
	}
	_ = h.App.Settings.Set(bg, "admin", "servers", map[string]string{"servers.hostname_pattern": ""})
	f.Country = ""
	if s := h.Mod.Provision.Summarize(bg, f, false); s.Errors["hostname"].Key != "servers.err.no_hostname_pattern" || s.Name != "" {
		t.Errorf("no pattern: %+v", s)
	}
	_ = h.App.Settings.Set(bg, "admin", "servers", map[string]string{"servers.hostname_pattern": serverstest.HostnamePattern})
	h.Provisioned()
	f = h.Form()
	f.IP = "127.0.0.9"
	if s := h.Mod.Provision.Summarize(bg, f, false); s.Name != "nl-2" {
		t.Errorf("next name %q", s.Name)
	}
	f.IP = "999.1.1.1"
	if s := h.Mod.Provision.Summarize(bg, f, false); s.Errors["ip"].Key != "servers.err.ip_v4" {
		t.Errorf("errors %+v", s.Errors)
	}

	// Country suggestion & cache.
	var calls atomic.Int32
	answer := "NL"
	geo := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		_, _ = w.Write([]byte(answer + "\n"))
	}))
	t.Cleanup(geo.Close)
	old := geoip.Client
	geoip.Client = geo.Client()
	t.Cleanup(func() { geoip.Client = old })
	setURL := func(u string) {
		_ = h.App.Settings.Set(bg, "admin", "servers", map[string]string{"servers.ip_country_url": u})
	}
	setURL(geo.URL + "/{ip}")
	f = h.Form()
	f.Country = ""
	if s := h.Mod.Provision.Summarize(bg, f, true); s.Suggested != "NL" {
		t.Fatalf("suggested: %+v", s)
	}
	h.Mod.Provision.Summarize(bg, f, true)
	if calls.Load() != 1 || h.Mod.Provision.Summarize(bg, f, false).Suggested != "" {
		t.Fatalf("cache/opt-out broken: calls=%d", calls.Load())
	}
	answer, f.IP = "DE", "127.0.0.7"
	if h.Mod.Provision.Summarize(bg, f, true).Suggested != "DE" {
		t.Fatal("DE not suggested")
	}
	answer, f.IP = "UK", "127.0.0.6"
	if h.Mod.Provision.Summarize(bg, f, true).Suggested != "" {
		t.Fatal("UK should not be suggested")
	}
	before := calls.Load()
	setURL("")
	f.IP = "127.0.0.8"
	if s := h.Mod.Provision.Summarize(bg, f, true); s.Suggested != "" || calls.Load() != before {
		t.Fatalf("disabled lookup ran: %+v", s)
	}
}

func TestCreateStartsProvisioning(t *testing.T) {
	h := serverstest.NewHarness(t)
	h.VPS.Close()
	f := h.Form()
	f.Notes = "from a test"
	f.Params["letsencrypt_email"] = "admin@example.com"
	id := h.Create(f)
	h.Drain()

	srv := h.Server(id)
	if srv.Name != "nl-1" || srv.Number != 1 || srv.State != "failed" || srv.TemplateVersion != 1 || srv.Notes != "from a test" ||
		srv.ManagementHostname != "nl-1.hosts.proxier.test" || srv.ProxyHostname != srv.ManagementHostname || srv.IP != "127.0.0.1" || !strings.Contains(srv.Params, "admin@example.com") {
		t.Fatalf("server: %+v", srv)
	}
	j := h.Job(id)
	if j.Type != "servers.provision" || j.ResourceKey != "server:"+strconv.FormatInt(id, 10) || j.CreatedBy != "admin" || strings.Contains(string(j.Payload), f.RootPassword) {
		t.Fatalf("job: %+v", j)
	}
	var raw []byte
	if err := h.App.DB.R.Get(&raw, `SELECT secrets FROM jobs WHERE id = ?`, j.ID); err != nil || len(raw) == 0 || strings.Contains(string(raw), f.RootPassword) {
		t.Fatalf("secrets stored wrong: err=%v len=%d", err, len(raw))
	}
	if h.JobSecrets(j.ID)["root_password"] != f.RootPassword {
		t.Fatal("sealed password mismatch")
	}
	ev := h.Events("server.created")
	if len(ev) != 1 || ev[0].Payload["ip"] != "127.0.0.1" || fmt.Sprint(ev[0].Payload["template_version"]) != "1" || ev[0].Actor != "admin" ||
		ev[0].Subject.String() != "server:"+strconv.FormatInt(id, 10) || strings.Contains(fmt.Sprint(ev[0].Payload), f.RootPassword) {
		t.Fatalf("events: %+v", ev)
	}
}

func TestConcurrentCreates(t *testing.T) {
	t.Run("distinct names", func(t *testing.T) {
		h := serverstest.NewHarness(t)
		h.StopJobs()
		const n = 5
		ids := make([]int64, n)
		runConcurrent(n, func(i int) {
			f := h.Form()
			f.IP = fmt.Sprintf("127.0.0.%d", 10+i)
			id, err := h.Mod.Provision.Create(bg, f, "admin")
			if err != nil {
				t.Errorf("create %d: %v", i, err)
			}
			ids[i] = id
		})
		seen := map[string]bool{}
		for _, id := range ids {
			seen[h.Server(id).Name] = true
		}
		for i := 1; i <= n; i++ {
			if !seen[fmt.Sprintf("nl-%d", i)] {
				t.Errorf("missing nl-%d in %v", i, seen)
			}
		}
	})

	t.Run("shared hostname", func(t *testing.T) {
		h := serverstest.NewHarness(t)
		h.StopJobs()
		const n = 5
		var ok, used atomic.Int32
		runConcurrent(n, func(i int) {
			f := h.Form()
			f.IP, f.Hostname = fmt.Sprintf("127.0.0.%d", 10+i), "vpn.proxier.test"
			_, err := h.Mod.Provision.Create(bg, f, "admin")
			var fe provision.FieldErrors
			switch {
			case err == nil:
				ok.Add(1)
			case errors.As(err, &fe) && fe["hostname"].Key == "servers.err.hostname_used":
				used.Add(1)
			default:
				t.Errorf("create %d: %v", i, err)
			}
		})
		if ok.Load() != 1 || used.Load() != n-1 {
			t.Fatalf("%d created, %d refused", ok.Load(), used.Load())
		}
	})

	t.Run("shared additional address", func(t *testing.T) {
		h := serverstest.NewHarness(t, serverstest.StubProxy())
		a, b := h.Provisioned(), h.AddServer("10.77.0.2")
		errs := make([]error, 2)
		runConcurrent(2, func(i int) {
			errs[i] = h.Mod.Deploy.AddAddress(bg, []int64{a, b}[i], "127.0.0.9", []string{"a.example.org", "b.example.org"}[i], "admin")
		})
		checkOneOfEach := func(errs []error) {
			t.Helper()
			var ok, bad int
			for _, err := range errs {
				var fe provision.FieldErrors
				switch {
				case err == nil:
					ok++
				case errors.As(err, &fe):
					bad++
				default:
					t.Fatalf("unexpected error: %v", err)
				}
			}
			if ok != 1 || bad != 1 {
				t.Fatalf("results %v", errs)
			}
		}
		checkOneOfEach(errs)
		errs = make([]error, 2)
		runConcurrent(2, func(i int) {
			f := h.Form()
			f.IP = []string{"127.0.0.21", "127.0.0.22"}[i]
			f.Addresses = []provision.FormAddress{{IP: "127.0.0.30", Hostname: "shared.example.org"}}
			_, errs[i] = h.Mod.Provision.Create(bg, f, "admin")
		})
		checkOneOfEach(errs)
	})
}

func TestNamesNeverReusedAndLegacyLocations(t *testing.T) {
	h := serverstest.NewHarness(t)
	h.StopJobs()
	for _, s := range []struct {
		name   string
		number int
	}{{"ams-7", 7}, {"nl-1", 1}} {
		if _, err := h.App.DB.W.Exec(`INSERT INTO servers_servers (country, number, name, ip, management_hostname, proxy_hostname, state,
			template_id, template_version, created_at, retired_at) VALUES ('NL', ?, ?, '203.0.113.9', 'h', 'h', 'retired', ?, 1, '2026-10-07T00:00:00.000Z', '2026-10-07T00:00:00.000Z')`,
			s.number, s.name, h.TemplateID); err != nil {
			t.Fatal(err)
		}
	}
	id := h.Create(h.Form())
	if got := h.Server(id); got.Name != "nl-2" || got.Country != "NL" || got.ManagementHostname != "nl-2.hosts.proxier.test" {
		t.Fatalf("next server: %+v", got)
	}
	if ev := h.Events("server.created"); len(ev) != 1 || ev[0].Payload["country"] != "NL" {
		t.Errorf("server.created %+v", ev)
	}
	if _, err := h.App.DB.W.Exec(`UPDATE servers_servers SET state = 'retired' WHERE id = ?`, id); err != nil {
		t.Fatal(err)
	}
	f := h.Form()
	f.IP = "127.0.0.2"
	if got := h.Server(h.Create(f)).Name; got != "nl-3" {
		t.Fatalf("reused retired name: %s", got)
	}
}

func TestCustomHostname(t *testing.T) {
	h := serverstest.NewHarness(t, serverstest.StubProxy())
	f := h.Form()
	f.Hostname = " VPN.Proxier.test. "
	if s := h.Mod.Provision.Summarize(bg, f, false); len(s.Errors) != 0 || s.Name != "nl-1" || s.ManagementHostname != "vpn.proxier.test" || s.DNSRecord != "A vpn.proxier.test → 127.0.0.1, DNS only, TTL 60" {
		t.Fatalf("summary: %+v", s)
	}
	id := h.Create(f)
	h.Drain()
	if srv := active(t, h, id); srv.ManagementHostname != "vpn.proxier.test" || srv.ProxyHostname != "vpn.proxier.test" {
		t.Fatalf("server: %+v", srv)
	}
	if recs := h.CF.Records("proxier.test"); len(recs) != 1 || recs[0].Name != "vpn.proxier.test" {
		t.Errorf("DNS records %+v", recs)
	}
	if ev := h.Events("server.created"); len(ev) != 1 || ev[0].Payload["hostname"] != "vpn.proxier.test" {
		t.Errorf("server.created %+v", ev)
	}

	// Refusals (invalid + already used + pattern collision).
	h.StopJobs()
	for _, c := range []struct{ name, host, key string }{
		{"one label", "vpn", "servers.err.hostname_invalid"},
		{"space", "my vpn.proxier.test", "servers.err.hostname_invalid"},
		{"leading hyphen", "-vpn.proxier.test", "servers.err.hostname_invalid"},
		{"wildcard", "*.proxier.test", "servers.err.hostname_invalid"},
		{"URL", "https://vpn.proxier.test/", "servers.err.hostname_invalid"},
		{"another server's", "VPN.proxier.test", "servers.err.hostname_used"},
	} {
		f := h.Form()
		f.IP, f.Hostname = "127.0.0.2", c.host
		_, err := h.Mod.Provision.Create(bg, f, "admin")
		if fe := refused(t, err); fe["hostname"].Key != c.key || (c.key == "servers.err.hostname_used" && fe["hostname"].Args["name"] != "nl-1") {
			t.Fatalf("%s: %+v", c.name, fe)
		}
		if s := h.Mod.Provision.Summarize(bg, f, false); s.Errors["hostname"].Key != c.key {
			t.Errorf("%s summary: %+v", c.name, s.Errors)
		}
	}
	// Pattern name held by a custom hostname is refused; retired server releases its hostname.
	f = h.Form()
	f.IP, f.Hostname = "127.0.0.3", "nl-3.hosts.proxier.test"
	h.Create(f) // nl-2
	f = h.Form()
	f.IP = "127.0.0.4"
	if _, err := h.Mod.Provision.Create(bg, f, "admin"); refused(t, err)["hostname"].Args["name"] != "nl-2" {
		t.Fatalf("pattern collision not refused: %v", err)
	}
	_, _ = h.App.DB.W.Exec(`UPDATE servers_servers SET state = 'retired', health = NULL WHERE id = ?`, id)
	f = h.Form()
	f.IP, f.Hostname = "127.0.0.5", "vpn.proxier.test"
	if _, err := h.Mod.Provision.Create(bg, f, "admin"); err != nil {
		t.Fatalf("retired hostname still held: %v", err)
	}
	// Custom hostname needs no pattern.
	_ = h.App.Settings.Set(bg, "admin", "servers", map[string]string{"servers.hostname_pattern": ""})
	f = h.Form()
	f.IP, f.Hostname = "127.0.0.6", "nopattern.proxier.test"
	if s := h.Mod.Provision.Summarize(bg, f, false); len(s.Errors) != 0 || h.Server(h.Create(f)).ManagementHostname != "nopattern.proxier.test" {
		t.Fatalf("custom hostname without pattern failed: %+v", s)
	}
}

func TestManualDNS(t *testing.T) {
	t.Run("outside zones", func(t *testing.T) {
		h := serverstest.NewHarness(t, serverstest.StubProxy())
		f := h.Form()
		f.Hostname = "vpn.example.org"
		if s := h.Mod.Provision.Summarize(bg, f, false); len(s.Errors) != 0 || !s.ManualDNS || s.DNSRecord != "A vpn.example.org → 127.0.0.1" || s.DNSFound != "" {
			t.Fatalf("summary: %+v", s)
		}
		for _, c := range []struct {
			name   string
			record []string
			said   string
		}{
			{"no record", nil, "answered nothing"},
			{"elsewhere", []string{"198.51.100.1"}, "answered 198.51.100.1"},
			{"second address", []string{"127.0.0.1", "198.51.100.1"}, "answered 127.0.0.1, 198.51.100.1"},
		} {
			h.SetRecord("vpn.example.org", c.record...)
			_, err := h.Mod.Provision.Create(bg, f, "admin")
			if m := refused(t, err)["dns"]; m.Key != "servers.err.dns_manual_missing" || !strings.Contains(m.Args["said"].(string), c.said) || m.Args["ip"] != "127.0.0.1" {
				t.Fatalf("%s: %+v", c.name, m)
			}
			nothingCreated(t, h)
			check := f
			check.CheckDNS = true
			if s := h.Mod.Provision.Summarize(bg, check, false); s.Errors["dns"].Key != "servers.err.dns_manual_missing" {
				t.Fatalf("%s check: %+v", c.name, s)
			}
		}
		h.SetRecord("vpn.example.org", "127.0.0.1")
		check := f
		check.CheckDNS = true
		if s := h.Mod.Provision.Summarize(bg, check, false); len(s.Errors) != 0 || !strings.Contains(s.DNSFound, "answered 127.0.0.1") {
			t.Fatalf("checked summary: %+v", s)
		}
		id := h.Create(f)
		h.Drain()
		if srv := active(t, h, id); !srv.ManualDNS || srv.ManagementHostname != "vpn.example.org" {
			t.Fatalf("server: %+v", srv)
		}
		if recs, _ := store.DNSRecords(bg, h.App.DB.R, id); len(recs) != 0 || len(h.CF.Records("proxier.test")) != 0 {
			t.Fatal("manual DNS wrote a record")
		}
		if ev := h.Events("server.created"); len(ev) != 1 || ev[0].Payload["manual_dns"] != true || !strings.Contains(h.Log(h.Job(id).ID), "made by hand") {
			t.Fatalf("event/log missing manual_dns")
		}
	})

	t.Run("without cloudflare", func(t *testing.T) {
		h := serverstest.NewHarness(t)
		h.StopJobs()
		_ = h.App.Settings.Set(bg, "admin", "cloudflare", map[string]string{"cloudflare.api_token": ""})
		f := h.Form()
		if s := h.Mod.Provision.Summarize(bg, f, false); s.Errors["dns"].Key != "servers.err.no_cloudflare" {
			t.Fatalf("pattern summary: %+v", s.Errors)
		}
		for _, host := range []string{"vpn.example.org", "vpn.proxier.test"} {
			f.Hostname = host
			if s := h.Mod.Provision.Summarize(bg, f, false); len(s.Errors) != 0 || !s.ManualDNS {
				t.Fatalf("%s: %+v", host, s)
			}
		}
		h.SetRecord("vpn.proxier.test", "127.0.0.1")
		if !h.Server(h.Create(f)).ManualDNS {
			t.Fatal("expected manual DNS")
		}
	})

	t.Run("record gone before DNS step", func(t *testing.T) {
		h := serverstest.NewHarness(t, serverstest.StubProxy())
		h.StopJobs()
		h.SetRecord("vpn.example.org", "127.0.0.1")
		f := h.Form()
		f.Hostname = "vpn.example.org"
		id := h.Create(f)
		h.SetRecord("vpn.example.org")
		h.StartJobs()
		h.Drain()
		failed(t, h, id, "dns", "A vpn.example.org → 127.0.0.1")
	})

	t.Run("check skipped", func(t *testing.T) {
		h := serverstest.NewHarness(t, serverstest.StubProxy())
		h.SetRecord("vpn.example.org", "198.51.100.1")
		f := h.Form()
		f.Hostname, f.SkipDNS = "vpn.example.org", true
		if s := h.Mod.Provision.Summarize(bg, f, false); len(s.Errors) != 0 || !s.ManualDNS || s.DNSFound != "" {
			t.Fatalf("summary: %+v", s)
		}
		check := f
		check.CheckDNS = true
		if s := h.Mod.Provision.Summarize(bg, check, false); s.Errors["dns"].Key != "" {
			t.Fatalf("checked summary: %+v", s)
		}
		id := h.Create(f)
		h.Drain()
		if srv := active(t, h, id); !srv.ManualDNS || !strings.Contains(h.Log(h.Job(id).ID), "The DNS check is skipped") {
			t.Fatalf("server=%+v", srv)
		}
	})
}

func TestAdditionalAddresses(t *testing.T) {
	publishAlt := func(h *serverstest.Harness) {
		h.PublishVersion(func(files map[string][]byte) {
			raw := string(files["manifest.yaml"])
			alt := "  - key: alt\n    type: vless-xhttp-tls\n    address: 2\n    port: 443\n    credential: \"{{ .Gen.client_uuid }}\"\n    params:\n      path: \"{{ .Gen.xhttp_path }}\"\n      sni: \"{{ .Address.Hostname }}\"\n      mode: stream-up\n      fp: chrome\n      alpn: h2\n"
			files["manifest.yaml"] = []byte(strings.Replace(raw, "\nchecks:", "\n"+alt+"\nchecks:", 1))
		}, true)
	}

	t.Run("second address gets endpoint on create", func(t *testing.T) {
		h := serverstest.NewHarness(t, serverstest.StubProxy())
		publishAlt(h)
		f := h.Form()
		f.Addresses = []provision.FormAddress{{IP: "127.0.0.2", Hostname: "alt.example.org"}}
		id := h.Create(f)
		h.Drain()
		active(t, h, id)
		if addrs, err := store.ServerAddresses(bg, h.App.DB.R, id); err != nil || len(addrs) != 1 || addrs[0].IP != "127.0.0.2" || addrs[0].Position != 2 {
			t.Fatalf("addresses %+v %v", addrs, err)
		}
		eps, err := store.Endpoints(bg, h.App.DB.R, id)
		if err != nil || len(eps) != 2 {
			t.Fatalf("endpoints %+v %v", eps, err)
		}
		for _, e := range eps {
			if e.Key == "alt" && (e.Host != "alt.example.org" || e.Port != 443) {
				t.Errorf("alt endpoint %+v", e)
			}
		}
	})

	t.Run("add remove redeploy and uniqueness rules", func(t *testing.T) {
		h := serverstest.NewHarness(t, serverstest.StubProxy())
		publishAlt(h)
		id := h.Provisioned()
		other := h.AddServer("10.77.0.2")
		otherName := h.Server(other).Name
		if err := h.Mod.Deploy.AddAddress(bg, other, "127.0.0.9", "other-alt.example.org", "admin"); err != nil {
			t.Fatal(err)
		}
		// Another server's addresses refused by name on both page & form.
		for _, c := range []struct{ ip, host, field, formField, key string }{
			{"10.77.0.2", "x.example.org", "ip", "addr_ip_0", "servers.err.addr_ip_used"},
			{"127.0.0.9", "x.example.org", "ip", "addr_ip_0", "servers.err.addr_ip_used"},
			{"127.0.0.10", "other-alt.example.org", "hostname", "addr_host_0", "servers.err.addr_host_used"},
		} {
			if m := refused(t, h.Mod.Deploy.AddAddress(bg, id, c.ip, c.host, "admin"))[c.field]; m.Key != c.key || m.Args["name"] != otherName {
				t.Fatalf("page %s: %+v", c.ip, m)
			}
			f := h.Form()
			f.IP, f.Addresses = "127.0.0.20", []provision.FormAddress{{IP: c.ip, Hostname: c.host}}
			_, err := h.Mod.Provision.Create(bg, f, "admin")
			if m := refused(t, err)[c.formField]; m.Key != c.key || m.Args["name"] != otherName {
				t.Fatalf("form %s: %+v", c.ip, m)
			}
		}
		if h.Count(`SELECT count(*) FROM servers_servers`) != 2 {
			t.Fatal("refused form created server")
		}

		// Add two addresses, test own duplicates (additional, previous, primary IP, own host), and only-last-removable rule.
		for _, a := range [][2]string{{"127.0.0.2", "alt.example.org"}, {"127.0.0.3", "b.example.org"}} {
			if err := h.Mod.Deploy.AddAddress(bg, id, a[0], a[1], "admin"); err != nil {
				t.Fatal(err)
			}
		}
		_, _ = h.App.DB.W.Exec(`INSERT INTO servers_previous_ips (server_id, ip, since, state_since) VALUES (?, '127.0.0.7', '2026-01-01T00:00:00.000Z', '2026-01-01T00:00:00.000Z')`, id)
		for _, ip := range []string{"127.0.0.2", "127.0.0.7", "127.0.0.1"} {
			if refused(t, h.Mod.Deploy.AddAddress(bg, id, ip, "again.example.org", "admin"))["ip"].Key != "servers.err.addr_ip_dup" {
				t.Errorf("%s should be dup", ip)
			}
		}
		if refused(t, h.Mod.Deploy.AddAddress(bg, id, "127.0.0.4", "alt.example.org", "admin"))["hostname"].Key != "servers.err.addr_host_dup" {
			t.Error("own hostname should be dup")
		}
		addrs, _ := store.ServerAddresses(bg, h.App.DB.R, id)
		if refused(t, h.Mod.Deploy.RemoveAddress(bg, id, addrs[0].ID, "admin"))["address"].Key != "servers.err.addr_remove_last" || len(h.Events("server.address_removed")) != 0 {
			t.Fatal("non-last address removal should be refused")
		}
		if err := h.Mod.Deploy.RemoveAddress(bg, id, addrs[1].ID, "admin"); err != nil {
			t.Fatal(err)
		}
		// Redeploy picks up the remaining address (alt), then remove it and redeploy removes alt.
		if _, err := h.Mod.Deploy.Apply(bg, id, deploy.Target{Force: true}, "", "admin"); err != nil {
			t.Fatal(err)
		}
		h.Drain()
		if eps, _ := store.Endpoints(bg, h.App.DB.R, id); len(eps) != 2 {
			t.Fatalf("endpoints after add: %+v", eps)
		}
		if err := h.Mod.Deploy.RemoveAddress(bg, id, addrs[0].ID, "admin"); err != nil {
			t.Fatal(err)
		}
		if _, err := h.Mod.Deploy.Apply(bg, id, deploy.Target{Force: true}, "", "admin"); err != nil {
			t.Fatal(err)
		}
		h.Drain()
		if eps, _ := store.Endpoints(bg, h.App.DB.R, id); len(eps) != 1 || eps[0].Key != "main" {
			t.Fatalf("endpoints after remove: %+v", eps)
		}
		// Freed position is reused on next add.
		if err := h.Mod.Deploy.AddAddress(bg, id, "127.0.0.5", "c.example.org", "admin"); err != nil {
			t.Fatal(err)
		}
		if got, _ := store.ServerAddresses(bg, h.App.DB.R, id); len(got) != 1 || got[0].Position != 2 {
			t.Fatalf("positions: %+v", got)
		}
	})
}
