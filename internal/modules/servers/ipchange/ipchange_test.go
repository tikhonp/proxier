package ipchange_test

import (
	"context"
	"errors"
	"net"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/tikhonp/proxier/internal/modules/servers/dns/cloudflare/cloudflaretest"
	"github.com/tikhonp/proxier/internal/modules/servers/endpoint"
	"github.com/tikhonp/proxier/internal/modules/servers/ipchange"
	"github.com/tikhonp/proxier/internal/modules/servers/sealed"
	"github.com/tikhonp/proxier/internal/modules/servers/serverstest"
	"github.com/tikhonp/proxier/internal/modules/servers/store"
	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/jobs"
	"github.com/tikhonp/proxier/internal/platform/sshx"
)

var bg = context.Background()

const newIP = "10.77.0.5"

type fixture struct {
	*serverstest.Harness
	ID int64
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	h, id := serverstest.NewActive(t, serverstest.StubProxy())
	return &fixture{Harness: h, ID: id}
}

func (f *fixture) change(form ipchange.Form) jobs.Job {
	f.T.Helper()
	id, err := f.Mod.IPChange.Change(bg, f.ID, form, "member:1")
	if err != nil {
		f.T.Fatalf("change: %v", err)
	}
	f.Drain()
	j, err := f.App.Jobs.Job(bg, id)
	if err != nil {
		f.T.Fatal(err)
	}
	return j
}

func (f *fixture) record() string {
	name := f.Server(f.ID).ManagementHostname
	for _, r := range f.CF.Records("proxier.test") {
		if r.Name == name {
			return r.Content
		}
	}
	return ""
}

func (f *fixture) previous() []store.PreviousIP {
	p, err := store.PreviousIPs(bg, f.App.DB.R, f.ID)
	if err != nil {
		f.T.Fatal(err)
	}
	return p
}

func (f *fixture) pinned(ip string) bool {
	_, err := f.App.SSH.KnownHost(bg, net.JoinHostPort(ip, strconv.Itoa(f.Server(f.ID).SSHPort)))
	if err != nil && !errors.Is(err, sshx.ErrNotFound) {
		f.T.Fatal(err)
	}
	return err == nil
}

func (f *fixture) untouched() {
	f.T.Helper()
	s := f.Server(f.ID)
	recs, _ := store.DNSRecords(bg, f.App.DB.R, f.ID)
	if s.IP != "127.0.0.1" || len(f.previous()) != 0 || len(f.Events("server.ip_changed")) != 0 ||
		(!s.ManualDNS && (f.record() != "127.0.0.1" || len(recs) != 1 || recs[0].Content != "127.0.0.1")) {
		f.T.Fatalf("server changed: ip=%s cf=%s recs=%+v prev=%+v", s.IP, f.record(), recs, f.previous())
	}
}

func (f *fixture) withAltEndpoint() {
	f.T.Helper()
	const host = "alt.example.org"
	if err := f.Mod.Deploy.AddAddress(bg, f.ID, "10.77.0.9", host, "member:1"); err != nil {
		f.T.Fatal(err)
	}
	rows, _ := store.Endpoints(bg, f.App.DB.R, f.ID)
	eps, _ := sealed.OpenEndpoints(f.App.Vault, rows)
	e := eps[0]
	e.Key, e.Host, e.DisplayName, e.Params = "alt", host, "alt", map[string]string{"path": "/alt", "sni": host}
	sr := sealed.SealEndpoints(f.App.Vault, f.ID, append(eps, e))
	for i := range sr {
		sr[i].Position = i
	}
	if err := f.App.DB.Write(bg, func(tx *sqlx.Tx) error { return store.ReplaceEndpoints(bg, tx, f.ID, sr, db.At(time.Now())) }); err != nil {
		f.T.Fatal(err)
	}
	f.ProxyAccepts(func(e endpoint.Endpoint) bool { return e.Host != host })
}

func newSSHIPFixture(t *testing.T, mgmt string) *fixture {
	t.Helper()
	h := serverstest.NewHarness(t, serverstest.StubProxy())
	form := h.Form()
	form.SSHIP = mgmt
	if mgmt != form.IP {
		h.Unreachable(form.IP, true)
	}
	id := h.Create(form)
	h.Drain()
	if mgmt == form.IP {
		h.Site.Exec(`UPDATE servers_servers SET ssh_ip = ? WHERE id = ?`, mgmt, id)
	}
	return &fixture{Harness: h, ID: id}
}

func TestChangeMoveKeepSwitchBackAndForget(t *testing.T) {
	f := newFixture(t)
	f.BlockIP("127.0.0.1", true)
	f.Site.Exec(`UPDATE servers_servers SET health = 'blocked' WHERE id = ?`, f.ID)
	eps, _ := store.Endpoints(bg, f.App.DB.R, f.ID)

	j := f.change(ipchange.Form{IP: newIP, Keep: true})
	f.MustJobState(j.ID, jobs.Succeeded)
	s := f.Server(f.ID)
	recs, _ := store.DNSRecords(bg, f.App.DB.R, f.ID)
	if s.IP != newIP || f.record() != newIP || len(recs) != 1 || recs[0].Content != newIP || s.IPChangedAt.IsZero() || s.Health != "healthy" {
		t.Fatalf("after move: ip=%s cf=%s health=%s", s.IP, f.record(), s.Health)
	}
	if p := f.previous(); len(p) != 1 || p[0].IP != "127.0.0.1" || p[0].State != store.PreviousFails {
		t.Fatalf("previous: %+v", p)
	}
	if !f.pinned(newIP) || !f.pinned("127.0.0.1") {
		t.Fatal("both IPs must stay pinned")
	}
	if after, _ := store.Endpoints(bg, f.App.DB.R, f.ID); len(after) != len(eps) || after[0].Host != s.ProxyHostname {
		t.Fatalf("endpoints changed: %+v", after)
	}
	if ev := f.Events("server.ip_changed"); len(ev) != 1 || ev[0].Payload["from"] != "127.0.0.1" || ev[0].Payload["to"] != newIP || ev[0].Payload["kept"] != true || ev[0].Actor != "job:"+strconv.FormatInt(j.ID, 10) {
		t.Fatalf("ip_changed: %+v", ev)
	}
	if hc := f.Events("server.health_changed"); len(hc) != 2 || hc[1].Payload["from"] != "blocked" || hc[1].Payload["to"] != "unknown" || hc[1].Payload["reason_key"] != "health.reason.ip_changed" || hc[0].Payload["to"] != "healthy" {
		t.Fatalf("health_changed: %+v", hc)
	}
	// Nameservers were asked before public resolvers.
	log := f.Log(j.ID)
	if ns, cf := strings.Index(log, "proxier.test's nameservers (ns.fake) answer "+newIP), strings.Index(log, "Cloudflare (doh) answered "+newIP); ns < 0 || cf < ns {
		t.Fatalf("nameserver ordering:\n%s", log)
	}

	// Switch back with nameservers down (falls back to public resolvers).
	f.BlockIP("127.0.0.1", false)
	f.NameserversDown(true)
	j = f.change(ipchange.Form{IP: "127.0.0.1", Keep: true})
	f.MustJobState(j.ID, jobs.Succeeded)
	if f.Server(f.ID).IP != "127.0.0.1" || f.record() != "127.0.0.1" || len(f.previous()) != 1 || f.previous()[0].IP != newIP ||
		f.Events("server.ip_changed")[0].Payload["back"] != true || !strings.Contains(f.Log(j.ID), "asking the public resolvers in 1ms instead") {
		t.Fatalf("switch back: ip=%s prev=%+v", f.Server(f.ID).IP, f.previous())
	}

	// Forget previous IP -> deletes pin & results, allows reuse, double forget -> ErrNotFound.
	prevID := f.previous()[0].ID
	if err := f.Mod.IPChange.Forget(bg, f.ID, prevID, "member:1"); err != nil {
		t.Fatal(err)
	}
	if len(f.previous()) != 0 || f.pinned(newIP) || f.Count(`SELECT count(*) FROM servers_previous_ip_results`) != 0 ||
		len(f.Events("server.previous_ip_forgotten")) != 1 {
		t.Fatal("forget left state behind")
	}
	if err := f.Mod.IPChange.Forget(bg, f.ID, prevID, "member:1"); !errors.Is(err, ipchange.ErrNotFound) {
		t.Fatalf("double forget: %v", err)
	}
	f.AddServer(newIP)

	// Without Keep: forgets old IP & pin.
	f2 := newFixture(t)
	j2 := f2.change(ipchange.Form{IP: newIP})
	f2.MustJobState(j2.ID, jobs.Succeeded)
	if len(f2.previous()) != 0 || f2.pinned("127.0.0.1") || f2.Events("server.ip_changed")[0].Payload["kept"] != false {
		t.Fatalf("no-keep left old pin or previous")
	}
}

func TestChangeRefusedBeforeSwitch(t *testing.T) {
	for _, tc := range []struct {
		name, step, wantErr string
		setup               func(*testing.T) *fixture
		extra               func(*testing.T, *fixture)
	}{
		{"another machine", ipchange.StepConnect, "another machine", func(t *testing.T) *fixture {
			f := newFixture(t)
			f.RouteSSH(newIP, serverstest.NewVPS(t).Addr)
			return f
		}, func(t *testing.T, f *fixture) {
			if f.pinned(newIP) || len(f.Events("server.ip_change_failed")) != 1 {
				t.Fatal("other machine pinned or missing failed event")
			}
		}},
		{"no SSH", ipchange.StepConnect, "is the IP set up on the VPS", func(t *testing.T) *fixture {
			f := newFixture(t)
			f.Unreachable(newIP, true)
			return f
		}, nil},
		{"blocked IP without force", ipchange.StepProxyTest, "nothing was changed", func(t *testing.T) *fixture {
			f := newFixture(t)
			f.BlockIP(newIP, true)
			return f
		}, func(t *testing.T, f *fixture) {
			// Forced switch succeeds.
			j := f.change(ipchange.Form{IP: newIP, Keep: true, Force: true})
			f.MustJobState(j.ID, jobs.Succeeded)
			if f.Server(f.ID).IP != newIP || !strings.Contains(f.Log(j.ID), "Switching anyway") || f.Events("server.ip_changed")[0].Payload["forced"] != true {
				t.Fatalf("forced switch failed: ip=%s", f.Server(f.ID).IP)
			}
		}},
		{"conflicting DNS", ipchange.StepDNS, "Proxier did not create", func(t *testing.T) *fixture {
			f := newFixture(t)
			for _, r := range f.CF.Records("proxier.test") {
				if r.Name == f.Server(f.ID).ManagementHostname {
					f.CF.Change(r.ID, func(r *cloudflaretest.Record) { r.Comment = "by hand" })
				}
			}
			return f
		}, nil},
		{"manual DNS not pointed", ipchange.StepDNS, "A vpn.example.org → " + newIP, func(t *testing.T) *fixture {
			h := serverstest.NewHarness(t, serverstest.StubProxy())
			h.SetRecord("vpn.example.org", "127.0.0.1")
			form := h.Form()
			form.Hostname = "vpn.example.org"
			f := &fixture{Harness: h, ID: h.Create(form)}
			h.Drain()
			return f
		}, func(t *testing.T, f *fixture) {
			// Once pointed by hand, change succeeds without touching Cloudflare.
			f.SetRecord("vpn.example.org", newIP)
			j := f.change(ipchange.Form{IP: newIP, Keep: true})
			f.MustJobState(j.ID, jobs.Succeeded)
			if recs, _ := store.DNSRecords(bg, f.App.DB.R, f.ID); f.Server(f.ID).IP != newIP || len(recs) != 0 || len(f.CF.Records("proxier.test")) != 0 || len(f.previous()) != 1 {
				t.Fatalf("manual DNS switch failed: ip=%s", f.Server(f.ID).IP)
			}
		}},
		{"SSH IP down", ipchange.StepConnect, "SSH connection IP", func(t *testing.T) *fixture {
			f := newSSHIPFixture(t, "100.64.0.10")
			f.Unreachable("100.64.0.10", true)
			return f
		}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := tc.setup(t)
			j := f.change(ipchange.Form{IP: newIP, Keep: true})
			if j.State != jobs.Failed || j.ErrorStep != tc.step || !strings.Contains(j.Error, tc.wantErr) {
				t.Fatalf("got %s at %s: %s", j.State, j.ErrorStep, j.Error)
			}
			f.untouched()
			if tc.extra != nil {
				tc.extra(t, f)
			}
		})
	}
}

func TestChangeFormRefusalsAndStackIPWarning(t *testing.T) {
	f := newFixture(t)
	otherID := f.AddServer("10.77.0.2")
	if err := f.Mod.Deploy.AddAddress(bg, f.ID, "10.77.0.9", "alt.example.org", "member:1"); err != nil {
		t.Fatal(err)
	}
	f.MustJobState(f.change(ipchange.Form{IP: newIP, Keep: true}).ID, jobs.Succeeded)
	for _, c := range []struct {
		server  int64
		ip, key string
	}{
		{f.ID, "", "servers.err.ip_required"},
		{f.ID, "2001:db8::1", "servers.err.ip_v4"},
		{f.ID, "nl-1", "servers.err.ip_v4"},
		{f.ID, newIP, "servers.ip.err.same"},
		{f.ID, "10.77.0.2", "servers.err.ip_used"},
		{otherID, "127.0.0.1", "servers.err.ip_previous"},
		{f.ID, "10.77.0.9", "servers.ip.err.additional"},
	} {
		_, err := f.Mod.IPChange.Change(bg, c.server, ipchange.Form{IP: c.ip, Keep: true}, "member:1")
		var fe ipchange.FieldErrors
		if !errors.As(err, &fe) || fe["ip"].Key != c.key {
			t.Errorf("%q: got %v, want %s", c.ip, err, c.key)
		}
	}
	if names, err := f.Mod.Deploy.StackNamesIP(bg, f.ID, newIP); err != nil || names {
		t.Fatalf("seed names IP: %v %v", names, err)
	}

	// Template naming {{ .Server.IP }} warns to redeploy.
	h := serverstest.NewHarness(t, serverstest.StubProxy())
	h.PublishVersion(func(files map[string][]byte) {
		files["site/index.html"] = append(files["site/index.html"], []byte("<!-- {{ .Server.IP }} -->")...)
	}, true)
	f2 := &fixture{Harness: h, ID: h.Provisioned()}
	if names, err := h.Mod.Deploy.StackNamesIP(bg, f2.ID, newIP); err != nil || !names {
		t.Fatalf("StackNamesIP: %v %v", names, err)
	}
	j := f2.change(ipchange.Form{IP: newIP, Keep: true})
	f2.MustJobState(j.ID, jobs.Succeeded)
	if !strings.Contains(f2.Log(j.ID), "redeploy nl-1 to bring them to "+newIP) {
		t.Fatalf("missing redeploy warning:\n%s", f2.Log(j.ID))
	}
}

func TestChangeAdditionalAddressesAndSSHIP(t *testing.T) {
	// Skips additional-address endpoints, still fails when primary is blocked.
	f := newFixture(t)
	f.withAltEndpoint()
	f.BlockIP(newIP, true)
	if j := f.change(ipchange.Form{IP: newIP, Keep: true}); j.State != jobs.Failed || j.ErrorStep != ipchange.StepProxyTest {
		t.Fatalf("blocked primary: %s at %s", j.State, j.ErrorStep)
	}
	f.untouched()
	f.BlockIP(newIP, false)
	j := f.change(ipchange.Form{IP: newIP, Keep: true})
	f.MustJobState(j.ID, jobs.Succeeded)
	if log := f.Log(j.ID); f.Server(f.ID).IP != newIP || !strings.Contains(log, "Skipped alt") || strings.Contains(log, "through alt at") {
		t.Fatalf("alt endpoint skip:\n%s", log)
	}

	// Explicit SSH IP keeps SSH & pin there even when new IP refuses SSH and old IP isn't kept.
	for _, mgmt := range []string{"100.64.0.10", "127.0.0.1"} {
		t.Run("ssh_ip="+mgmt, func(t *testing.T) {
			f := newSSHIPFixture(t, mgmt)
			f.Unreachable(newIP, true)
			f.MustJobState(f.change(ipchange.Form{IP: newIP}).ID, jobs.Succeeded)
			s := f.Server(f.ID)
			if s.IP != newIP || s.SSHIP != mgmt || f.record() != newIP || !f.pinned(mgmt) || f.pinned(newIP) {
				t.Fatalf("ssh_ip=%s: ip=%s cf=%s pinMgmt=%v pinNew=%v", mgmt, s.IP, f.record(), f.pinned(mgmt), f.pinned(newIP))
			}
		})
	}
}
