package provision_test

import (
	"crypto/ed25519"
	"crypto/rand"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"testing"

	"github.com/tikhonp/proxier/internal/modules/servers/deploy"
	"github.com/tikhonp/proxier/internal/modules/servers/ipchange"
	"github.com/tikhonp/proxier/internal/modules/servers/provision"
	"github.com/tikhonp/proxier/internal/modules/servers/proxy/proxytest"
	"github.com/tikhonp/proxier/internal/modules/servers/remote"
	"github.com/tikhonp/proxier/internal/modules/servers/sealed"
	"github.com/tikhonp/proxier/internal/modules/servers/serverstest"
	"github.com/tikhonp/proxier/internal/modules/servers/store"
	"github.com/tikhonp/proxier/internal/platform/jobs"
	"github.com/tikhonp/proxier/internal/platform/sshx"
	"golang.org/x/crypto/ssh"
)

func failed(t *testing.T, h *serverstest.Harness, id int64, step, want string) store.Server {
	t.Helper()
	srv := h.Server(id)
	if srv.State != "failed" || srv.FailedStep != step || !strings.Contains(srv.FailedError, want) {
		t.Fatalf("state %s, failed at %q with %q; want %q containing %q\n%s", srv.State, srv.FailedStep, srv.FailedError, step, want, h.Log(srv.ProvisionJobID.Int64))
	}
	return srv
}

func active(t *testing.T, h *serverstest.Harness, id int64) store.Server {
	t.Helper()
	srv := h.Server(id)
	if srv.State != "active" {
		t.Fatalf("state %s, failed at %q: %s\n%s", srv.State, srv.FailedStep, srv.FailedError, h.Log(srv.ProvisionJobID.Int64))
	}
	return srv
}

func retry(t *testing.T, h *serverstest.Harness, id int64, password string, overwrite bool) {
	t.Helper()
	if _, err := h.Mod.Provision.Retry(bg, id, password, overwrite, "admin"); err != nil {
		t.Fatalf("retry: %v", err)
	}
	h.Drain()
}

func authorizeProxier(t *testing.T, h *serverstest.Harness, user string) {
	t.Helper()
	line, _, err := h.App.SSH.PublicKey(bg)
	if err != nil {
		t.Fatal(err)
	}
	key, _, _, _, err := ssh.ParseAuthorizedKey([]byte(line))
	if err != nil {
		t.Fatal(err)
	}
	h.VPS.AuthorizeKey(user, key)
}

func TestProvisionSucceeds(t *testing.T) {
	h := serverstest.NewHarness(t)
	id := h.Create(h.Form())
	h.Drain()

	srv := active(t, h, id)
	if srv.Health != "unknown" || srv.HealthSince.IsZero() || srv.ActivatedAt.IsZero() || srv.TemplateVersion != 1 {
		t.Fatalf("server: %+v", srv)
	}
	j := h.Job(id)
	if j.State != jobs.Succeeded {
		t.Fatalf("job %s", j.State)
	}
	recs := h.CF.Records("proxier.test")
	if len(recs) != 1 || recs[0].Name != srv.ManagementHostname || recs[0].Content != "127.0.0.1" || recs[0].Proxied || recs[0].Comment != "proxier:nl-1" || recs[0].TTL != 60 {
		t.Fatalf("Cloudflare records: %+v", recs)
	}
	if stored, err := store.DNSRecords(bg, h.App.DB.R, id); err != nil || len(stored) != 1 || stored[0].RecordID != recs[0].ID || stored[0].Name != srv.ManagementHostname {
		t.Fatalf("stored DNS records: %+v %v", stored, err)
	}
	if cur, ok, err := store.CurrentDeployment(bg, h.App.DB.R, id); err != nil || !ok || cur.Kind != "provision" || cur.State != "succeeded" || cur.TemplateVersion != 1 || cur.FilesChanged != 6 {
		t.Fatalf("deployment: %+v %v %v", cur, ok, err)
	} else if files, err := store.DeployedFiles(bg, h.App.DB.R, cur.ID); err != nil || len(files) != 6 {
		t.Fatalf("deployed files: %d %v", len(files), err)
	}
	if b, ok := h.VPS.File("/opt/proxier/vless-xhttp/compose.yaml"); !ok || !strings.Contains(string(b), "services:") {
		t.Fatal("the stack is not on the server")
	}
	if eps, err := store.Endpoints(bg, h.App.DB.R, id); err != nil || len(eps) != 1 || eps[0].Key != "main" || eps[0].DisplayName != "🇳🇱 Netherlands 1" || eps[0].Port != 443 || eps[0].Host != srv.ProxyHostname {
		t.Fatalf("endpoints: %+v %v", eps, err)
	}
	ev := h.Events("server.activated")
	if len(ev) != 1 || ev[0].Payload["forced"] != false || ev[0].Actor != "job:"+strconv.FormatInt(j.ID, 10) {
		t.Fatalf("activated events: %+v", ev)
	}
	if pt, _ := ev[0].Payload["proxy_test"].(map[string]any); pt["main"] == nil {
		t.Fatalf("no proxy test timings: %+v", ev[0].Payload)
	}
	if !h.VPS.Hardened() || !h.VPS.BBR() || len(h.Events("ssh.host_key_pinned")) != 1 {
		t.Errorf("hardened=%v bbr=%v pinned=%d", h.VPS.Hardened(), h.VPS.BBR(), len(h.Events("ssh.host_key_pinned")))
	}
	if allowed, on := h.VPS.Firewall(); !on || strings.Join(allowed, " ") != fmt.Sprintf("%d/tcp 80/tcp 443/tcp", h.Form().SSHPort) {
		t.Errorf("firewall %v on=%v", allowed, on)
	}
	// Job steps and remote install order.
	steps, err := h.App.Jobs.Steps(bg, j.ID)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, s := range steps {
		names = append(names, s.Name)
	}
	if got := strings.Join(names, " "); got != "preflight install-access base-bootstrap dns generated-values upload-files install endpoints self-check smoke-test activate" {
		t.Fatalf("job steps: %s", got)
	}
	count := map[remote.Op]int{}
	var order []remote.Op
	for _, op := range h.VPS.Ops() {
		count[op]++
		switch op {
		case remote.OpRun, remote.OpComposePull, remote.OpComposeUp:
			order = append(order, op)
		case remote.OpHTTP:
			if len(order) == 3 {
				order = append(order, op)
			}
		}
	}
	if count[remote.OpApt] != 1 || count[remote.OpPrepareDirs] != 1 || fmt.Sprint(order) != fmt.Sprint([]remote.Op{remote.OpRun, remote.OpComposePull, remote.OpComposeUp, remote.OpHTTP}) {
		t.Errorf("apt=%d upload=%d order=%v", count[remote.OpApt], count[remote.OpPrepareDirs], order)
	}
}

func TestProvisionVariants(t *testing.T) {
	const oldKey = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOLDOLDOLDOLDOLDOLDOLDOLDOLDOLDOLDOLDOLDOLD old-key"
	for _, c := range []struct {
		name  string
		setup func(*testing.T, *serverstest.Harness, *provision.Form)
		check func(*testing.T, *serverstest.Harness, int64)
	}{
		{
			name:  "no BBR",
			setup: func(_ *testing.T, h *serverstest.Harness, _ *provision.Form) { h.VPS.NoBBR = true },
			check: func(t *testing.T, h *serverstest.Harness, id int64) {
				if h.VPS.BBR() || !strings.Contains(h.Log(h.Job(id).ID), "The kernel has no TCP BBR: TCP stays on cubic") {
					t.Fatalf("bbr=%v log=%s", h.VPS.BBR(), h.Log(h.Job(id).ID))
				}
			},
		},
		{
			name:  "docker already installed",
			setup: func(_ *testing.T, h *serverstest.Harness, _ *provision.Form) { h.VPS.Docker = true },
			check: func(t *testing.T, h *serverstest.Harness, id int64) {
				if h.VPS.HasOp(remote.OpDockerInstall) || !strings.Contains(h.Log(h.Job(id).ID), "Docker already installed, skipped") {
					t.Fatalf("docker install ran or missing log")
				}
			},
		},
		{
			name: "existing deploy user reused",
			setup: func(_ *testing.T, h *serverstest.Harness, _ *provision.Form) {
				h.VPS.AddUser("proxier", oldKey)
				h.VPS.SetSudoers("# old\nproxier ALL=(ALL) ALL\n")
			},
			check: func(t *testing.T, h *serverstest.Harness, _ int64) {
				if exists, locked := h.VPS.HasUser("proxier"); !exists || !locked {
					t.Errorf("user exists=%v locked=%v", exists, locked)
				}
				if h.VPS.Sudoers() != remote.SudoersLine {
					t.Errorf("sudoers %q", h.VPS.Sudoers())
				}
				line, _, _ := h.App.SSH.PublicKey(bg)
				if keys := h.VPS.AuthorizedKeys("proxier"); len(keys) != 2 || keys[0] != oldKey || keys[1] != line {
					t.Fatalf("keys: %v", keys)
				}
			},
		},
		{
			name: "personal keys installed",
			setup: func(t *testing.T, h *serverstest.Harness, _ *provision.Form) {
				pub, _, err := ed25519.GenerateKey(rand.Reader)
				if err != nil {
					t.Fatal(err)
				}
				sshPub, _ := ssh.NewPublicKey(pub)
				personal := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sshPub))) + " me@laptop"
				if err := h.App.Settings.Set(bg, "admin", "ssh", map[string]string{"ssh.personal_keys": personal + "\n"}); err != nil {
					t.Fatal(err)
				}
			},
			check: func(t *testing.T, h *serverstest.Harness, _ int64) {
				line, _, _ := h.App.SSH.PublicKey(bg)
				keys := h.VPS.AuthorizedKeys("proxier")
				if len(keys) != 2 || keys[0] != line || !strings.HasSuffix(keys[1], " me@laptop") {
					t.Fatalf("keys: %q", keys)
				}
			},
		},
		{
			name: "key access deploy-only",
			setup: func(t *testing.T, h *serverstest.Harness, f *provision.Form) {
				authorizeProxier(t, h, "root")
				f.RootPassword, f.AccessMode, f.SSHUser, f.Setup = "", store.AccessKey, "root", store.SetupMinimal
			},
			check: func(t *testing.T, h *serverstest.Harness, id int64) {
				srv := h.Server(id)
				if !srv.KeyAccess() || srv.LoginUser() != "root" || !srv.MinimalSetup() || !h.VPS.Docker {
					t.Fatalf("srv=%+v docker=%v", srv, h.VPS.Docker)
				}
				if exists, _ := h.VPS.HasUser(remote.DeployUser); exists || h.VPS.Hardened() || h.VPS.SSHDDropin() != "" || h.VPS.BBR() {
					t.Fatal("deploy-only touched access or hardening")
				}
				if allowed, on := h.VPS.Firewall(); on || len(allowed) > 0 {
					t.Errorf("firewall %v on=%v", allowed, on)
				}
				if b, ok := h.VPS.File("/opt/proxier/vless-xhttp/compose.yaml"); !ok || !strings.Contains(string(b), "services:") {
					t.Error("stack missing")
				}
				job, err := h.Mod.Deploy.Apply(bg, id, deploy.Target{Force: true}, "", "admin")
				if err != nil {
					t.Fatalf("redeploy: %v", err)
				}
				h.Drain()
				h.MustJobState(job, jobs.Succeeded)
				for _, cmd := range h.VPS.Commands() {
					if strings.HasPrefix(cmd, remote.DeployUser+":") {
						t.Fatalf("logged in as %s: %s", remote.DeployUser, cmd)
					}
				}
			},
		},
		{
			name: "key access full setup as sudo user",
			setup: func(t *testing.T, h *serverstest.Harness, f *provision.Form) {
				authorizeProxier(t, h, "deploy")
				h.VPS.AddUser("deploy")
				h.VPS.SetSudoers("deploy ALL=(ALL) NOPASSWD:ALL\n")
				f.RootPassword, f.AccessMode, f.SSHUser, f.Setup = "", store.AccessKey, "deploy", store.SetupFull
			},
			check: func(t *testing.T, h *serverstest.Harness, _ int64) {
				if !h.VPS.Hardened() {
					t.Error("sshd not hardened")
				}
				if allowed, on := h.VPS.Firewall(); !on || strings.Join(allowed, " ") != fmt.Sprintf("%d/tcp 80/tcp 443/tcp", h.Form().SSHPort) {
					t.Errorf("firewall %v on=%v", allowed, on)
				}
				for _, cmd := range h.VPS.Commands() {
					if strings.HasPrefix(cmd, "root:") || strings.HasPrefix(cmd, remote.DeployUser+":") {
						t.Fatalf("switched account: %s", cmd)
					}
				}
			},
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := serverstest.NewHarness(t, serverstest.StubProxy())
			f := h.Form()
			c.setup(t, h, &f)
			id := h.Create(f)
			h.Drain()
			active(t, h, id)
			c.check(t, h, id)
		})
	}
}

func TestProvisionFailures(t *testing.T) {
	for _, c := range []struct {
		name  string
		setup func(*testing.T, *serverstest.Harness, *provision.Form)
		step  string
		want  string
		after func(*testing.T, *serverstest.Harness, int64)
	}{
		{
			name:  "wrong root password",
			setup: func(_ *testing.T, _ *serverstest.Harness, f *provision.Form) { f.RootPassword = "not-the-password" },
			step:  "preflight", want: "authentication failed",
			after: func(t *testing.T, h *serverstest.Harness, id int64) {
				if got := h.JobSecrets(h.Job(id).ID)["root_password"]; got != "not-the-password" {
					t.Fatalf("password not kept: %q", got)
				}
				if _, err := h.Mod.Provision.Retry(bg, id, "", false, "admin"); refused(t, err)["root_password"].Key != "servers.err.password_required" || h.Server(id).State != "failed" {
					t.Fatal("empty retry should be refused without state change")
				}
				retry(t, h, id, serverstest.DefaultRootPassword, false)
				active(t, h, id)
			},
		},
		{
			name:  "unreachable at preflight",
			setup: func(_ *testing.T, h *serverstest.Harness, _ *provision.Form) { h.VPS.Close() },
			step:  "preflight",
			after: func(t *testing.T, h *serverstest.Harness, id int64) {
				if recs, _ := store.DNSRecords(bg, h.App.DB.R, id); len(h.CF.Calls()) != 0 || len(recs) != 0 {
					t.Fatalf("DNS touched: cf=%v recs=%+v", h.CF.Calls(), recs)
				}
			},
		},
		{
			name: "port in use",
			setup: func(_ *testing.T, h *serverstest.Harness, _ *provision.Form) {
				h.VPS.PortsInUse[443] = "nginx (pid 812)"
			},
			step: "preflight", want: "port 443 is in use by nginx (pid 812)",
			after: func(t *testing.T, h *serverstest.Harness, _ int64) {
				if exists, _ := h.VPS.HasUser("proxier"); exists {
					t.Error("preflight changed the server")
				}
			},
		},
		{
			name:  "unsupported OS and arch",
			setup: func(_ *testing.T, h *serverstest.Harness, _ *provision.Form) { h.VPS.OS = "ubuntu-20.04" },
			step:  "preflight", want: "ubuntu-20.04",
			after: func(t *testing.T, h *serverstest.Harness, id int64) {
				h.VPS.OS, h.VPS.Arch = "debian-12", "riscv64"
				retry(t, h, id, serverstest.DefaultRootPassword, false)
				failed(t, h, id, "preflight", "riscv64")
			},
		},
		{
			name:  "key login fails after install",
			setup: func(_ *testing.T, h *serverstest.Harness, _ *provision.Form) { h.VPS.BreakAuthorizedKeys = true },
			step:  "install-access", want: "key login as proxier failed",
			after: func(t *testing.T, h *serverstest.Harness, id int64) {
				if got := h.JobSecrets(h.Job(id).ID)["root_password"]; got != serverstest.DefaultRootPassword {
					t.Fatalf("password not kept: %q", got)
				}
				h.VPS.BreakAuthorizedKeys = false
				h.VPS.AddUser("proxier")
				retry(t, h, id, serverstest.DefaultRootPassword, false)
				active(t, h, id)
			},
		},
		{
			name: "bad sudoers not installed",
			setup: func(_ *testing.T, h *serverstest.Harness, _ *provision.Form) {
				h.VPS.VisudoFails = true
				h.VPS.SetSudoers("# the original\n")
			},
			step: "install-access", want: "visudo",
			after: func(t *testing.T, h *serverstest.Harness, id int64) {
				if h.VPS.Sudoers() != "# the original\n" || h.JobSecrets(h.Job(id).ID)["root_password"] != serverstest.DefaultRootPassword {
					t.Fatalf("sudoers=%q secret=%v", h.VPS.Sudoers(), h.JobSecrets(h.Job(id).ID))
				}
			},
		},
		{
			name:  "sudo requires tty",
			setup: func(_ *testing.T, h *serverstest.Harness, _ *provision.Form) { h.VPS.RequireTTY = true },
			step:  "install-access", want: "a terminal is required",
			after: func(t *testing.T, h *serverstest.Harness, id int64) {
				if h.JobSecrets(h.Job(id).ID)["root_password"] == "" {
					t.Error("password erased though sudo failed")
				}
			},
		},
		{
			name:  "certbot rate limited and activate anyway refused",
			setup: func(_ *testing.T, h *serverstest.Harness, _ *provision.Form) { h.VPS.CertbotRateLimited = true },
			step:  "install", want: "too many certificates",
			after: func(t *testing.T, h *serverstest.Harness, id int64) {
				if err := h.Mod.Provision.ActivateAnyway(bg, id, "admin"); err != provision.ErrNotAllowed || h.Server(id).State != "failed" {
					t.Fatalf("ActivateAnyway err=%v state=%s", err, h.Server(id).State)
				}
			},
		},
		{
			name: "missing endpoints fails before connecting",
			setup: func(t *testing.T, h *serverstest.Harness, _ *provision.Form) {
				h.PublishVersion(func(files map[string][]byte) {
					raw := string(files["manifest.yaml"])
					start := strings.Index(raw, "endpoints:")
					end := strings.Index(raw[start:], "checks:")
					files["manifest.yaml"] = []byte(raw[:start] + "endpoints: []\n\n" + raw[start+end:])
				}, true)
			},
			step: "preflight", want: "the template declares no endpoint",
			after: func(t *testing.T, h *serverstest.Harness, _ int64) {
				if len(h.VPS.Commands()) != 0 {
					t.Fatal("invalid template reached the server")
				}
			},
		},
		{
			name: "key access without the key",
			setup: func(_ *testing.T, _ *serverstest.Harness, f *provision.Form) {
				f.RootPassword, f.AccessMode, f.SSHUser, f.Setup = "", store.AccessKey, "root", store.SetupMinimal
			},
			step: "preflight", want: "refused Proxier's key for root",
			after: func(t *testing.T, h *serverstest.Harness, id int64) {
				if provision.NeedsPassword(h.Server(id)) {
					t.Error("key-access retry should not ask for password")
				}
			},
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := serverstest.NewHarness(t, serverstest.StubProxy())
			f := h.Form()
			c.setup(t, h, &f)
			id := h.Create(f)
			h.Drain()
			failed(t, h, id, c.step, c.want)
			if c.after != nil {
				c.after(t, h, id)
			}
		})
	}
}

func TestSSHDChangeIsRolledBack(t *testing.T) {
	h := serverstest.NewHarness(t, serverstest.StubProxy())
	h.VPS.BreakKeyLoginAfterSSHD = true
	id := h.Create(h.Form())
	h.Drain()
	failed(t, h, id, "base-bootstrap", "reverted")
	if h.VPS.SSHDDropin() != "" || h.VPS.Hardened() {
		t.Fatal("the drop-in is still there")
	}
	sub := "server:" + strconv.FormatInt(id, 10)
	for _, hop := range []sshx.Hop{
		{Address: h.VPS.Addr, User: "proxier", Subject: sub},
		{Address: h.VPS.Addr, User: "root", Password: serverstest.DefaultRootPassword, Subject: sub},
	} {
		c, err := h.App.SSH.Connect(bg, sshx.Target{Hop: hop}, nil)
		if err != nil {
			t.Fatalf("login %s failed: %v", hop.User, err)
		}
		_ = c.Close()
	}
	h.VPS.BreakKeyLoginAfterSSHD = false
	retry(t, h, id, "", false)
	active(t, h, id)
	if !h.VPS.Hardened() {
		t.Error("sshd is not hardened after retry")
	}
}

func TestRootPasswordIsErased(t *testing.T) {
	h := serverstest.NewHarness(t, serverstest.StubProxy())
	h.VPS.DockerInstallFails = true
	id := h.Create(h.Form())
	h.Drain()
	failed(t, h, id, "base-bootstrap", "")
	jobID := h.Job(id).ID
	if got := h.JobSecrets(jobID); len(got) != 0 {
		t.Fatalf("password still stored: %v", got)
	}
	pw := serverstest.DefaultRootPassword
	var dump strings.Builder
	dump.WriteString(h.Log(jobID))
	for _, q := range []string{`SELECT payload FROM jobs`, `SELECT payload FROM events`, `SELECT text FROM job_log_lines`, `SELECT failed_error FROM servers_servers`, `SELECT params FROM servers_servers`} {
		var col []string
		if err := h.App.DB.R.Select(&col, q); err != nil {
			t.Fatalf("%s: %v", q, err)
		}
		dump.WriteString(strings.Join(col, "\n"))
	}
	if strings.Contains(dump.String(), pw) {
		t.Fatal("root password leaked into DB or log")
	}
	for _, c := range h.VPS.Commands() {
		if strings.Contains(c, pw) {
			t.Fatalf("password sent in command: %s", c)
		}
	}
	h.VPS.DockerInstallFails = false
	retry(t, h, id, "", false)
	active(t, h, id)
}

func TestDNSConflictThenOverwrite(t *testing.T) {
	h := serverstest.NewHarness(t, serverstest.StubProxy())
	h.CF.AddRecord("proxier.test", "nl-1.hosts.proxier.test", "203.0.113.9", "")
	id := h.Create(h.Form())
	h.Drain()
	failed(t, h, id, "dns", "203.0.113.9")
	if recs := h.CF.Records("proxier.test"); len(recs) != 1 || recs[0].Content != "203.0.113.9" {
		t.Fatalf("foreign record touched: %+v", recs)
	}
	retry(t, h, id, "", false)
	failed(t, h, id, "dns", "203.0.113.9")
	retry(t, h, id, "", true)
	active(t, h, id)
	if recs := h.CF.Records("proxier.test"); len(recs) != 1 || recs[0].Content != "127.0.0.1" || recs[0].Comment != "proxier:nl-1" {
		t.Fatalf("records after overwrite: %+v", recs)
	}
}

func TestDNSWaitTimeoutThenRetry(t *testing.T) {
	h := serverstest.NewHarness(t, serverstest.StubProxy())
	h.HideDNS(true)
	h.Mod.Waiter.Timeout = 50e6
	id := h.Create(h.Form())
	h.Drain()
	failed(t, h, id, "dns", "not visible")
	if len(h.CF.Records("proxier.test")) != 1 {
		t.Fatalf("cf records: %d", len(h.CF.Records("proxier.test")))
	}
	h.HideDNS(false)
	retry(t, h, id, "", false)
	active(t, h, id)
	if recs, _ := store.DNSRecords(bg, h.App.DB.R, id); len(h.CF.Records("proxier.test")) != 1 || len(recs) != 1 {
		t.Fatalf("duplicate records: cf=%d stored=%d", len(h.CF.Records("proxier.test")), len(recs))
	}
	steps, _ := h.App.Jobs.Steps(bg, h.Job(id).ID)
	if steps[0].CarriedFrom == 0 || steps[1].CarriedFrom == 0 || steps[2].CarriedFrom == 0 || steps[3].CarriedFrom != 0 {
		t.Fatalf("steps: %+v", steps)
	}
}

func TestDNSWaitAsksTheNameserversFirst(t *testing.T) {
	h := serverstest.NewHarness(t, serverstest.StubProxy())
	id := h.Provisioned()
	active(t, h, id)
	log := h.Log(h.Job(id).ID)
	ns := strings.Index(log, "proxier.test's nameservers (ns.fake) answer 127.0.0.1")
	cf := strings.Index(log, "Cloudflare (doh) answered 127.0.0.1")
	if ns < 0 || cf < ns {
		t.Fatalf("nameservers should be asked first:\n%s", log)
	}
	h = serverstest.NewHarness(t, serverstest.StubProxy())
	h.NameserversDown(true)
	id = h.Provisioned()
	active(t, h, id)
	if log := h.Log(h.Job(id).ID); !strings.Contains(log, "Can't ask ns.fake (127.0.0.1) about nl-1.hosts.proxier.test: i/o timeout; asking the public resolvers in 1ms instead") {
		t.Fatalf("log:\n%s", log)
	}
}

func TestResumeAtBaseBootstrap(t *testing.T) {
	h := serverstest.NewHarness(t, serverstest.StubProxy())
	reached, release := h.VPS.Hold(remote.OpDockerInstall)
	id := h.Create(h.Form())
	<-reached
	h.StopJobs()
	if st := h.Job(id).State; st != jobs.Interrupted {
		t.Fatalf("job %s, want interrupted", st)
	}
	release()
	h.StartJobs()
	h.Drain()
	active(t, h, id)
	if h.VPS.AptRuns() != 2 || len(h.VPS.AuthorizedKeys("proxier")) != 1 || h.VPS.SSHDDropin() != remote.SSHDDropin {
		t.Errorf("apt=%d keys=%v dropin=%q", h.VPS.AptRuns(), h.VPS.AuthorizedKeys("proxier"), h.VPS.SSHDDropin())
	}
	steps, _ := h.App.Jobs.Steps(bg, h.Job(id).ID)
	if steps[0].State != "succeeded" || steps[1].State != "succeeded" {
		t.Fatalf("steps: %+v", steps)
	}
}

func TestSmokeTestStallsAndActivateAnyway(t *testing.T) {
	h := serverstest.NewHarness(t)
	h.Proxy.SetMode(proxytest.StallAfter(16 << 10))
	id := h.Create(h.Form())
	h.Drain()
	srv := failed(t, h, id, "smoke-test", "stalled")
	if !strings.Contains(srv.FailedError, "the proxy test through main failed") || strings.Count(h.Log(h.Job(id).ID), "Proxy test through main, attempt") != 3 {
		t.Fatalf("err=%q log=%s", srv.FailedError, h.Log(h.Job(id).ID))
	}
	if eps, _ := store.Endpoints(bg, h.App.DB.R, id); len(eps) != 1 {
		t.Errorf("endpoints: %v", eps)
	}
	if dep, ok, _ := store.FailedDeployment(bg, h.App.DB.R, id, "provision"); !ok || dep.State != "failed" {
		t.Errorf("deployment: %+v", dep)
	}
	if ev := h.Events("server.provisioning_failed"); len(ev) != 1 || ev[0].Payload["step"] != "smoke-test" || ev[0].Payload["cancelled"] != nil {
		t.Fatalf("events: %+v", ev)
	}
	if err := h.Mod.Provision.ActivateAnyway(bg, id, "admin"); err != nil {
		t.Fatal(err)
	}
	srv = active(t, h, id)
	if srv.Health != "unknown" || srv.FailedStep != "" || srv.FailedError != "" {
		t.Fatalf("server: %+v", srv)
	}
	if ev := h.Events("server.activated"); len(ev) != 1 || ev[0].Payload["forced"] != true || ev[0].Actor != "admin" {
		t.Fatalf("events: %+v", ev)
	}
	if cur, ok, _ := store.CurrentDeployment(bg, h.App.DB.R, id); !ok || cur.State != "succeeded" {
		t.Fatalf("current deployment: %+v %v", cur, ok)
	}
	if err := h.Mod.Provision.ActivateAnyway(bg, id, "admin"); err == nil {
		t.Error("active server was activated again")
	}
}

func TestCancelDuringDNS(t *testing.T) {
	h := serverstest.NewHarness(t, serverstest.StubProxy())
	h.HideDNS(true)
	h.Mod.Waiter.Timeout = 60e9
	id := h.Create(h.Form())
	jobID := h.Job(id).ID
	h.WaitFor("the DNS wait", func() bool { return strings.Contains(h.Log(jobID), "Waiting for resolvers") })
	if err := h.App.Jobs.Cancel(bg, jobID, "admin"); err != nil {
		t.Fatal(err)
	}
	h.Drain()
	if st := h.Job(id).State; st != jobs.Cancelled {
		t.Fatalf("job %s", st)
	}
	failed(t, h, id, "dns", "cancelled")
	if len(h.CF.Records("proxier.test")) != 1 || h.Count(`SELECT count(*) FROM notifications`) != 0 {
		t.Fatalf("cf=%d notifications=%d", len(h.CF.Records("proxier.test")), h.Count(`SELECT count(*) FROM notifications`))
	}
	if ev := h.Events("server.provisioning_failed"); len(ev) != 1 || ev[0].Payload["cancelled"] != true {
		t.Fatalf("events: %+v", ev)
	}
	h.HideDNS(false)
	retry(t, h, id, "", false)
	active(t, h, id)
}

func TestRetryKeepsVersionAndReopensDeployment(t *testing.T) {
	h := serverstest.NewHarness(t, serverstest.StubProxy())
	h.VPS.ComposeUpFails = "port is already allocated"
	id := h.Create(h.Form())
	h.Drain()
	failed(t, h, id, "install", "")
	first, ok, _ := store.FailedDeployment(bg, h.App.DB.R, id, "provision")
	if !ok || !first.Uploaded {
		t.Fatalf("failed deployment: %+v", first)
	}
	if v2 := h.PublishVersion(func(files map[string][]byte) {
		files["site/index.html"] = append(files["site/index.html"], []byte("<!-- version two -->")...)
	}, true); v2 != 2 {
		t.Fatalf("published v%d", v2)
	}
	h.VPS.ComposeUpFails = ""
	newJob, err := h.Mod.Provision.Retry(bg, id, "", false, "admin")
	if err != nil {
		t.Fatal(err)
	}
	h.Drain()
	if srv := active(t, h, id); srv.TemplateVersion != 1 {
		t.Fatalf("retry moved server to v%d", srv.TemplateVersion)
	}
	if b, _ := h.VPS.File("/opt/proxier/vless-xhttp/site/index.html"); strings.Contains(string(b), "version two") {
		t.Error("retry deployed v2")
	}
	var all []store.Deployment
	if err := h.App.DB.R.Select(&all, `SELECT id, server_id, kind, state, uploaded, job_id FROM servers_deployments`); err != nil {
		t.Fatal(err)
	}
	if len(all) != 1 || all[0].ID != first.ID || all[0].State != "succeeded" || !all[0].Uploaded || all[0].JobID.Int64 != newJob {
		t.Fatalf("deployments: %+v (new job %d)", all, newJob)
	}
	if cur, ok, _ := store.CurrentDeployment(bg, h.App.DB.R, id); !ok || cur.ID != first.ID {
		t.Fatalf("current deployment: %+v", cur)
	}
}

func TestProvisionLogIsRedacted(t *testing.T) {
	h := serverstest.NewHarness(t, serverstest.StubProxy())
	h.PublishVersion(func(files map[string][]byte) {
		m := string(files["manifest.yaml"])
		m = strings.Replace(m, "generated:", "  - key: api_secret\n    label: API secret\n    type: string\n    secret: true\n    required: false\n    sample: s3cret-sample\n\ngenerated:", 1)
		m = strings.Replace(m, "    - compose-up: { pull: true }", "    - run: echo {{ .Params.api_secret }}\n    - compose-up: { pull: true }", 1)
		files["manifest.yaml"] = []byte(m)
	}, true)
	h.VPS.RunHooks["echo hunter2-api-secret"] = func(v *serverstest.VPS, dir string, out, _ io.Writer) int {
		cfg, _ := v.File(dir + "/xray-config.json")
		_, _ = out.Write([]byte("api secret is hunter2-api-secret\n" + string(cfg)))
		return 0
	}
	f := h.Form()
	f.Params["api_secret"] = "hunter2-api-secret"
	id := h.Create(f)
	h.Drain()
	active(t, h, id)
	log := h.Log(h.Job(id).ID)
	if !strings.Contains(log, "api secret is") || strings.Contains(log, "hunter2-api-secret") || !strings.Contains(log, jobs.Redacted) {
		t.Fatalf("redaction failed:\n%s", log)
	}
	if rows, _ := store.GeneratedValues(bg, h.App.DB.R, id); len(rows) != 3 {
		t.Fatalf("%d generated values", len(rows))
	}
	eps, _ := store.Endpoints(bg, h.App.DB.R, id)
	ep, err := sealed.OpenEndpoint(h.App.Vault, eps[0])
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{ep.Credential, ep.Params["path"]} {
		if secret == "" || strings.Contains(log, secret) {
			t.Errorf("generated value %q in log", secret)
		}
	}
}

func TestInstallAccessResumesAfterPasswordErased(t *testing.T) {
	h := serverstest.NewHarness(t, serverstest.StubProxy())
	h.VPS.DockerInstallFails = true
	id := h.Create(h.Form())
	h.Drain()
	failed(t, h, id, "base-bootstrap", "")
	jobID := h.Job(id).ID
	if len(h.JobSecrets(jobID)) != 0 {
		t.Fatal("password still stored")
	}
	if _, err := h.App.DB.W.Exec(`UPDATE job_steps SET state = 'failed' WHERE job_id = ? AND name = 'install-access'`, jobID); err != nil {
		t.Fatal(err)
	}
	h.VPS.DockerInstallFails = false
	retry(t, h, id, "", false)
	active(t, h, id)
	if !strings.Contains(h.Log(h.Job(id).ID), "already in place") {
		t.Errorf("install-access did not resume through key login:\n%s", h.Log(h.Job(id).ID))
	}
}

func TestSeparateSSHIP(t *testing.T) {
	// Full lifecycle with IPv4 and IPv6 management addresses while primary IP is unreachable.
	for _, management := range []string{"100.64.0.10", "fd7a:115c:a1e0::10"} {
		t.Run(management, func(t *testing.T) {
			h := serverstest.NewHarness(t, serverstest.StubProxy())
			h.PublishVersion(func(files map[string][]byte) {
				files["site/index.html"] = []byte(`service={{ .Server.IP }} ssh={{ .Server.SSHIP }} primary={{ (index .Addresses 0).IP }}`)
			}, true)
			f := h.Form()
			f.SSHIP = " " + management + " "
			h.Unreachable(f.IP, true)
			id := h.Create(f)
			h.Drain()
			srv := active(t, h, id)
			if srv.SSHIP != management || srv.IP != f.IP {
				t.Fatalf("stored addresses: %+v", srv)
			}
			for _, rec := range h.CF.Records("proxier.test") {
				if rec.Content != f.IP {
					t.Fatalf("management IP leaked into DNS: %+v", rec)
				}
			}
			if b, _ := h.VPS.File("/opt/proxier/vless-xhttp/site/index.html"); string(b) != "service="+f.IP+" ssh="+management+" primary="+f.IP {
				t.Fatalf("rendered: %q", b)
			}
			target := deploy.Target{Force: true}
			plan, err := h.Mod.Deploy.Plan(bg, id, target)
			if err != nil {
				t.Fatal(err)
			}
			jobID, err := h.Mod.Deploy.Apply(bg, id, target, plan.Hash, "admin")
			if err != nil {
				t.Fatal(err)
			}
			h.Drain()
			h.MustJobState(jobID, jobs.Succeeded)
			if _, err := h.Mod.Health.RunNow(bg, id, "admin"); err != nil {
				t.Fatal(err)
			}
			h.Drain()
			if checks, err := store.LatestResults(bg, h.App.DB.R, id, "self"); err != nil || len(checks) == 0 || !checks[0].OK {
				t.Fatalf("self-check: %+v %v", checks, err)
			}
			const newPublic = "203.0.113.20"
			h.Unreachable(newPublic, true)
			if jobID, err = h.Mod.IPChange.Change(bg, id, ipchange.Form{IP: newPublic, Force: true}, "admin"); err != nil {
				t.Fatal(err)
			}
			h.Drain()
			h.MustJobState(jobID, jobs.Succeeded)
			if got := h.Server(id); got.IP != newPublic || got.SSHIP != management {
				t.Fatalf("IP change affected management: %+v", got)
			}
			if _, err := h.App.SSH.KnownHost(bg, net.JoinHostPort(management, strconv.Itoa(srv.SSHPort))); err != nil {
				t.Fatalf("management host key forgotten: %v", err)
			}
			if _, err = h.Mod.Retire.Retire(bg, id, srv.Name, true, "admin"); err != nil {
				t.Fatal(err)
			}
			h.Drain()
			if got := h.Server(id); got.State != "retired" {
				t.Fatalf("retirement did not use management IP: %+v", got)
			}
		})
	}

	// SSHIP equal to primary IP is stored empty so SSH follows IP changes.
	t.Run("equal to primary IP stored empty", func(t *testing.T) {
		h := serverstest.NewHarness(t, serverstest.StubProxy())
		f := h.Form()
		f.SSHIP = " " + f.IP + " "
		id := h.Create(f)
		h.Drain()
		if srv := active(t, h, id); srv.SSHIP != "" || srv.ConnectIP() != f.IP {
			t.Fatalf("ssh ip %q, connect IP %q", srv.SSHIP, srv.ConnectIP())
		}
	})
}
