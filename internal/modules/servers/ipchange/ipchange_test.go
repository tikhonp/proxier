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
	h, id := serverstest.NewActive(t, serverstest.StubProxy())
	return &fixture{Harness: h, ID: id}
}
func (f *fixture) ok(cond bool, format string, args ...any) {
	f.T.Helper()
	if !cond {
		f.T.Fatalf(format, args...)
	}
}
func (f *fixture) change(form ipchange.Form) jobs.Job {
	id, err := f.Mod.IPChange.Change(bg, f.ID, form, "member:1")
	f.ok(err == nil, "change: %v", err)
	f.Drain()
	j, err := f.App.Jobs.Job(bg, id)
	f.ok(err == nil, "job: %v", err)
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
	f.ok(err == nil, "%v", err)
	return p
}
func (f *fixture) pinned(ip string) bool {
	_, err := f.App.SSH.KnownHost(bg, net.JoinHostPort(ip, strconv.Itoa(f.Server(f.ID).SSHPort)))
	f.ok(err == nil || errors.Is(err, sshx.ErrNotFound), "%v", err)
	return err == nil
}
func (f *fixture) untouched() {
	s := f.Server(f.ID)
	recs, _ := store.DNSRecords(bg, f.App.DB.R, f.ID)
	f.ok(s.IP == "127.0.0.1" && len(f.previous()) == 0 && len(f.Events("server.ip_changed")) == 0 &&
		(s.ManualDNS || (f.record() == "127.0.0.1" && len(recs) == 1 && recs[0].Content == "127.0.0.1")), "changed")
}
func newSSHIPFixture(t *testing.T, mgmt string) *fixture {
	h := serverstest.NewHarness(t, serverstest.StubProxy())
	form := h.Form()
	form.SSHIP = mgmt
	if mgmt != form.IP {
		h.Unreachable(form.IP, true)
	}
	id := h.Create(form)
	h.Drain()
	if mgmt == form.IP {
		h.Exec(`UPDATE servers_servers SET ssh_ip = ? WHERE id = ?`, mgmt, id)
	}
	return &fixture{Harness: h, ID: id}
}

func TestChangeMoveKeepSwitchBackAndForget(t *testing.T) {
	f := newFixture(t)
	f.BlockIP("127.0.0.1", true)
	f.Exec(`UPDATE servers_servers SET health = 'blocked' WHERE id = ?`, f.ID)
	eps, _ := store.Endpoints(bg, f.App.DB.R, f.ID)

	j := f.change(ipchange.Form{IP: newIP, Keep: true})
	f.MustJobState(j.ID, jobs.Succeeded)
	s := f.Server(f.ID)
	recs, _ := store.DNSRecords(bg, f.App.DB.R, f.ID)
	after, _ := store.Endpoints(bg, f.App.DB.R, f.ID)
	ev, hc, log := f.Events("server.ip_changed"), f.Events("server.health_changed"), f.Log(j.ID)
	ns, cf := strings.Index(log, "proxier.test's nameservers (ns.fake) answer "+newIP), strings.Index(log, "Cloudflare (doh) answered "+newIP)
	f.ok(s.IP == newIP && f.record() == newIP && len(recs) == 1 && recs[0].Content == newIP && !s.IPChangedAt.IsZero() && s.Health == "healthy" &&
		len(f.previous()) == 1 && f.previous()[0].IP == "127.0.0.1" && f.previous()[0].State == store.PreviousFails &&
		f.pinned(newIP) && f.pinned("127.0.0.1") && len(after) == len(eps) && after[0].Host == s.ProxyHostname &&
		len(ev) == 1 && ev[0].Payload["from"] == "127.0.0.1" && ev[0].Payload["to"] == newIP && ev[0].Payload["kept"] == true && ev[0].Actor == "job:"+strconv.FormatInt(j.ID, 10) &&
		len(hc) == 2 && hc[1].Payload["from"] == "blocked" && hc[1].Payload["to"] == "unknown" && hc[1].Payload["reason_key"] == "health.reason.ip_changed" && hc[0].Payload["to"] == "healthy" &&
		ns >= 0 && cf > ns, "after move")

	f.BlockIP("127.0.0.1", false)
	f.NameserversDown(true)
	j = f.change(ipchange.Form{IP: "127.0.0.1", Keep: true})
	f.MustJobState(j.ID, jobs.Succeeded)
	f.ok(f.Server(f.ID).IP == "127.0.0.1" && f.record() == "127.0.0.1" && len(f.previous()) == 1 && f.previous()[0].IP == newIP &&
		f.Events("server.ip_changed")[0].Payload["back"] == true && strings.Contains(f.Log(j.ID), "asking the public resolvers in 1ms instead"), "switch back")

	prevID := f.previous()[0].ID
	f.ok(f.Mod.IPChange.Forget(bg, f.ID, prevID, "member:1") == nil && len(f.previous()) == 0 && !f.pinned(newIP) &&
		f.Count(`SELECT count(*) FROM servers_previous_ip_results`) == 0 && len(f.Events("server.previous_ip_forgotten")) == 1 &&
		errors.Is(f.Mod.IPChange.Forget(bg, f.ID, prevID, "member:1"), ipchange.ErrNotFound), "forget")
	f.AddServer(newIP)

	f2 := newFixture(t)
	f2.MustJobState(f2.change(ipchange.Form{IP: newIP}).ID, jobs.Succeeded)
	f2.ok(len(f2.previous()) == 0 && !f2.pinned("127.0.0.1") && f2.Events("server.ip_changed")[0].Payload["kept"] == false, "no-keep")
}

func TestChangeRefusalsAddressesAndSSHIP(t *testing.T) {
	for _, tc := range []struct {
		name, step, wantErr string
		setup               func(*testing.T) *fixture
		extra               func(*fixture)
	}{
		{"another machine", ipchange.StepConnect, "another machine", func(t *testing.T) *fixture {
			f := newFixture(t)
			f.RouteSSH(newIP, serverstest.NewVPS(t).Addr)
			return f
		},
			func(f *fixture) {
				f.ok(!f.pinned(newIP) && len(f.Events("server.ip_change_failed")) == 1, "other machine")
			}},
		{"no SSH", ipchange.StepConnect, "is the IP set up on the VPS", func(t *testing.T) *fixture { f := newFixture(t); f.Unreachable(newIP, true); return f }, nil},
		{"blocked IP without force", ipchange.StepProxyTest, "nothing was changed", func(t *testing.T) *fixture { f := newFixture(t); f.BlockIP(newIP, true); return f },
			func(f *fixture) {
				j := f.change(ipchange.Form{IP: newIP, Keep: true, Force: true})
				f.MustJobState(j.ID, jobs.Succeeded)
				f.ok(f.Server(f.ID).IP == newIP && strings.Contains(f.Log(j.ID), "Switching anyway") && f.Events("server.ip_changed")[0].Payload["forced"] == true, "forced")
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
		}, func(f *fixture) {
			f.SetRecord("vpn.example.org", newIP)
			f.MustJobState(f.change(ipchange.Form{IP: newIP, Keep: true}).ID, jobs.Succeeded)
			recs, _ := store.DNSRecords(bg, f.App.DB.R, f.ID)
			f.ok(f.Server(f.ID).IP == newIP && len(recs) == 0 && len(f.CF.Records("proxier.test")) == 0 && len(f.previous()) == 1, "manual DNS")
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
			f.ok(j.State == jobs.Failed && j.ErrorStep == tc.step && strings.Contains(j.Error, tc.wantErr), "got %s at %s: %s", j.State, j.ErrorStep, j.Error)
			f.untouched()
			if tc.extra != nil {
				tc.extra(f)
			}
		})
	}

	f := newFixture(t)
	otherID := f.AddServer("10.77.0.2")
	f.ok(f.Mod.Deploy.AddAddress(bg, f.ID, "10.77.0.9", "alt.example.org", "member:1") == nil, "add addr")
	f.MustJobState(f.change(ipchange.Form{IP: newIP, Keep: true}).ID, jobs.Succeeded)
	for _, c := range []struct {
		server  int64
		ip, key string
	}{
		{f.ID, "", "servers.err.ip_required"}, {f.ID, "2001:db8::1", "servers.err.ip_v4"}, {f.ID, "nl-1", "servers.err.ip_v4"},
		{f.ID, newIP, "servers.ip.err.same"}, {f.ID, "10.77.0.2", "servers.err.ip_used"},
		{otherID, "127.0.0.1", "servers.err.ip_previous"}, {f.ID, "10.77.0.9", "servers.ip.err.additional"},
	} {
		_, err := f.Mod.IPChange.Change(bg, c.server, ipchange.Form{IP: c.ip, Keep: true}, "member:1")
		var fe ipchange.FieldErrors
		f.ok(errors.As(err, &fe) && fe["ip"].Key == c.key, "%q: %v", c.ip, err)
	}
	names, err := f.Mod.Deploy.StackNamesIP(bg, f.ID, newIP)
	f.ok(err == nil && !names, "seed names IP")

	h := serverstest.NewHarness(t, serverstest.StubProxy())
	h.PublishVersion(func(files map[string][]byte) {
		files["site/index.html"] = append(files["site/index.html"], []byte("<!-- {{ .Server.IP }} -->")...)
	}, true)
	f2 := &fixture{Harness: h, ID: h.Provisioned()}
	names, err = h.Mod.Deploy.StackNamesIP(bg, f2.ID, newIP)
	j := f2.change(ipchange.Form{IP: newIP, Keep: true})
	f2.MustJobState(j.ID, jobs.Succeeded)
	f2.ok(err == nil && names && strings.Contains(f2.Log(j.ID), "redeploy nl-1 to bring them to "+newIP), "redeploy warn")

	f3 := newFixture(t)
	const host = "alt.example.org"
	f3.ok(f3.Mod.Deploy.AddAddress(bg, f3.ID, "10.77.0.9", host, "member:1") == nil, "add alt")
	rows, _ := store.Endpoints(bg, f3.App.DB.R, f3.ID)
	eps, _ := sealed.OpenEndpoints(f3.App.Vault, rows)
	alt := eps[0]
	alt.Key, alt.Host, alt.DisplayName, alt.Params = "alt", host, "alt", map[string]string{"path": "/alt", "sni": host}
	sr := sealed.SealEndpoints(f3.App.Vault, f3.ID, append(eps, alt))
	for i := range sr {
		sr[i].Position = i
	}
	f3.ok(f3.App.DB.Write(bg, func(tx *sqlx.Tx) error { return store.ReplaceEndpoints(bg, tx, f3.ID, sr, db.At(time.Now())) }) == nil, "replace eps")
	f3.ProxyAccepts(func(e endpoint.Endpoint) bool { return e.Host != host })
	f3.BlockIP(newIP, true)
	j3 := f3.change(ipchange.Form{IP: newIP, Keep: true})
	f3.ok(j3.State == jobs.Failed && j3.ErrorStep == ipchange.StepProxyTest, "blocked primary")
	f3.untouched()
	f3.BlockIP(newIP, false)
	j3 = f3.change(ipchange.Form{IP: newIP, Keep: true})
	f3.MustJobState(j3.ID, jobs.Succeeded)
	f3.ok(f3.Server(f3.ID).IP == newIP && strings.Contains(f3.Log(j3.ID), "Skipped alt") && !strings.Contains(f3.Log(j3.ID), "through alt at"), "alt skip")

	for _, mgmt := range []string{"100.64.0.10", "127.0.0.1"} {
		f4 := newSSHIPFixture(t, mgmt)
		f4.Unreachable(newIP, true)
		f4.MustJobState(f4.change(ipchange.Form{IP: newIP}).ID, jobs.Succeeded)
		s := f4.Server(f4.ID)
		f4.ok(s.IP == newIP && s.SSHIP == mgmt && f4.record() == newIP && f4.pinned(mgmt) && !f4.pinned(newIP), "ssh_ip=%s", mgmt)
	}
}
