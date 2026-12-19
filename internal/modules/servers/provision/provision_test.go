package provision_test

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"net"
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
	"github.com/tikhonp/proxier/internal/modules/servers/ipchange"
	"github.com/tikhonp/proxier/internal/modules/servers/provision"
	"github.com/tikhonp/proxier/internal/modules/servers/proxy/proxytest"
	"github.com/tikhonp/proxier/internal/modules/servers/remote"
	"github.com/tikhonp/proxier/internal/modules/servers/sealed"
	"github.com/tikhonp/proxier/internal/modules/servers/serverstest"
	"github.com/tikhonp/proxier/internal/modules/servers/store"
	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/geoip"
	"github.com/tikhonp/proxier/internal/platform/jobs"
	"github.com/tikhonp/proxier/internal/platform/sshx"
	"golang.org/x/crypto/ssh"
)

var bg = context.Background()

func ok(t *testing.T, cond bool, format string, args ...any) {
	t.Helper()
	if !cond {
		t.Fatalf(format, args...)
	}
}
func must[T any](v T, err error) T {
	if err != nil {
		panic(err)
	}
	return v
}
func refused(t *testing.T, err error) provision.FieldErrors {
	t.Helper()
	var fe provision.FieldErrors
	ok(t, errors.As(err, &fe), "want field errors, got %v", err)
	return fe
}
func failed(t *testing.T, h *serverstest.Harness, id int64, step, want string) store.Server {
	t.Helper()
	srv := h.Server(id)
	ok(t, srv.State == "failed" && srv.FailedStep == step && strings.Contains(srv.FailedError, want), "got %s at %q (%q)\n%s", srv.State, srv.FailedStep, srv.FailedError, h.Log(srv.ProvisionJobID.Int64))
	return srv
}
func active(t *testing.T, h *serverstest.Harness, id int64) store.Server {
	t.Helper()
	srv := h.Server(id)
	ok(t, srv.State == "active", "got %s at %q: %s\n%s", srv.State, srv.FailedStep, srv.FailedError, h.Log(srv.ProvisionJobID.Int64))
	return srv
}
func retry(t *testing.T, h *serverstest.Harness, id int64, pw string, overwrite bool) {
	t.Helper()
	must(h.Mod.Provision.Retry(bg, id, pw, overwrite, "admin"))
	h.Drain()
}
func stubH(t *testing.T) *serverstest.Harness {
	return serverstest.NewHarness(t, serverstest.StubProxy())
}
func formOf(h *serverstest.Harness, edit func(*provision.Form)) provision.Form {
	f := h.Form()
	if edit != nil {
		edit(&f)
	}
	return f
}
func createAndDrain(h *serverstest.Harness, edit func(*provision.Form)) int64 {
	id := h.Create(formOf(h, edit))
	h.Drain()
	return id
}
func runConcurrent(n int, fn func(i int)) {
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func() { defer wg.Done(); fn(i) }()
	}
	wg.Wait()
}
func authorizeProxier(t *testing.T, h *serverstest.Harness, user string) {
	line, _, err := h.App.SSH.PublicKey(bg)
	ok(t, err == nil, "%v", err)
	key, _, _, _, err := ssh.ParseAuthorizedKey([]byte(line))
	ok(t, err == nil, "%v", err)
	h.VPS.AuthorizeKey(user, key)
}

func TestProvisionSucceedsAndVariants(t *testing.T) {
	h := serverstest.NewHarness(t)
	id := h.Provisioned()
	srv, j, recs, stored := active(t, h, id), h.Job(id), h.CF.Records("proxier.test"), must(store.DNSRecords(bg, h.App.DB.R, id))
	cur, hasCur, err := store.CurrentDeployment(bg, h.App.DB.R, id)
	b, hasCompose := h.VPS.File("/opt/proxier/vless-xhttp/compose.yaml")
	eps, ev := must(store.Endpoints(bg, h.App.DB.R, id)), h.Events("server.activated")
	pt, _ := ev[0].Payload["proxy_test"].(map[string]any)
	allowed, on := h.VPS.Firewall()
	var stepNames []string
	for _, s := range must(h.App.Jobs.Steps(bg, j.ID)) {
		stepNames = append(stepNames, s.Name)
	}
	count, order := map[remote.Op]int{}, []remote.Op{}
	for _, op := range h.VPS.Ops() {
		count[op]++
		if op == remote.OpRun || op == remote.OpComposePull || op == remote.OpComposeUp || (op == remote.OpHTTP && len(order) == 3) {
			order = append(order, op)
		}
	}
	ok(t, srv.Health == "unknown" && !srv.HealthSince.IsZero() && !srv.ActivatedAt.IsZero() && srv.TemplateVersion == 1 && j.State == jobs.Succeeded &&
		len(recs) == 1 && recs[0].Name == srv.ManagementHostname && recs[0].Content == "127.0.0.1" && !recs[0].Proxied && recs[0].Comment == "proxier:nl-1" && recs[0].TTL == 60 &&
		len(stored) == 1 && stored[0].RecordID == recs[0].ID && err == nil && hasCur && cur.Kind == "provision" && cur.State == "succeeded" && cur.FilesChanged == 6 &&
		len(must(store.DeployedFiles(bg, h.App.DB.R, cur.ID))) == 6 && hasCompose && strings.Contains(string(b), "services:") &&
		len(eps) == 1 && eps[0].Key == "main" && eps[0].DisplayName == "🇳🇱 Netherlands 1" && eps[0].Port == 443 && eps[0].Host == srv.ProxyHostname &&
		len(ev) == 1 && ev[0].Payload["forced"] == false && ev[0].Actor == "job:"+strconv.FormatInt(j.ID, 10) && pt["main"] != nil &&
		h.VPS.Hardened() && h.VPS.BBR() && len(h.Events("ssh.host_key_pinned")) == 1 && on && strings.Join(allowed, " ") == fmt.Sprintf("%d/tcp 80/tcp 443/tcp", h.Form().SSHPort) &&
		strings.Join(stepNames, " ") == "preflight install-access base-bootstrap dns generated-values upload-files install endpoints self-check smoke-test activate" &&
		count[remote.OpApt] == 1 && count[remote.OpPrepareDirs] == 1 && fmt.Sprint(order) == fmt.Sprint([]remote.Op{remote.OpRun, remote.OpComposePull, remote.OpComposeUp, remote.OpHTTP}),
		"provision state mismatch")

	const oldKey = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOLDOLDOLDOLDOLDOLDOLDOLDOLDOLDOLDOLDOLDOLD old-key"
	for _, c := range []struct {
		name  string
		setup func(*testing.T, *serverstest.Harness, *provision.Form)
		check func(*testing.T, *serverstest.Harness, int64)
	}{
		{"no BBR", func(_ *testing.T, h *serverstest.Harness, _ *provision.Form) { h.VPS.NoBBR = true },
			func(t *testing.T, h *serverstest.Harness, id int64) {
				ok(t, !h.VPS.BBR() && strings.Contains(h.Log(h.Job(id).ID), "TCP stays on cubic"), "bbr")
			}},
		{"docker installed", func(_ *testing.T, h *serverstest.Harness, _ *provision.Form) { h.VPS.Docker = true },
			func(t *testing.T, h *serverstest.Harness, id int64) {
				ok(t, !h.VPS.HasOp(remote.OpDockerInstall) && strings.Contains(h.Log(h.Job(id).ID), "Docker already installed, skipped"), "docker")
			}},
		{"existing deploy user", func(_ *testing.T, h *serverstest.Harness, _ *provision.Form) {
			h.VPS.AddUser("proxier", oldKey)
			h.VPS.SetSudoers("# old\nproxier ALL=(ALL) ALL\n")
		}, func(t *testing.T, h *serverstest.Harness, _ int64) {
			exists, locked := h.VPS.HasUser("proxier")
			line, _, _ := h.App.SSH.PublicKey(bg)
			keys := h.VPS.AuthorizedKeys("proxier")
			ok(t, exists && locked && h.VPS.Sudoers() == remote.SudoersLine && len(keys) == 2 && keys[0] == oldKey && keys[1] == line, "keys")
		}},
		{"personal keys", func(t *testing.T, h *serverstest.Harness, _ *provision.Form) {
			pub, _, _ := ed25519.GenerateKey(rand.Reader)
			sshPub, _ := ssh.NewPublicKey(pub)
			ok(t, h.App.Settings.Set(bg, "admin", "ssh", map[string]string{"ssh.personal_keys": strings.TrimSpace(string(ssh.MarshalAuthorizedKey(sshPub))) + " me@laptop\n"}) == nil, "set")
		}, func(t *testing.T, h *serverstest.Harness, _ int64) {
			line, _, _ := h.App.SSH.PublicKey(bg)
			keys := h.VPS.AuthorizedKeys("proxier")
			ok(t, len(keys) == 2 && keys[0] == line && strings.HasSuffix(keys[1], " me@laptop"), "keys")
		}},
		{"key deploy-only", func(t *testing.T, h *serverstest.Harness, f *provision.Form) {
			authorizeProxier(t, h, "root")
			f.RootPassword, f.AccessMode, f.SSHUser, f.Setup = "", store.AccessKey, "root", store.SetupMinimal
		}, func(t *testing.T, h *serverstest.Harness, id int64) {
			srv := h.Server(id)
			exists, _ := h.VPS.HasUser(remote.DeployUser)
			allowed, on := h.VPS.Firewall()
			b, has := h.VPS.File("/opt/proxier/vless-xhttp/compose.yaml")
			ok(t, srv.KeyAccess() && srv.LoginUser() == "root" && srv.MinimalSetup() && h.VPS.Docker && !exists && !h.VPS.Hardened() && h.VPS.SSHDDropin() == "" && !h.VPS.BBR() && !on && len(allowed) == 0 && has && strings.Contains(string(b), "services:"), "deploy-only")
			job := must(h.Mod.Deploy.Apply(bg, id, deploy.Target{Force: true}, "", "admin"))
			h.Drain()
			h.MustJobState(job, jobs.Succeeded)
			for _, cmd := range h.VPS.Commands() {
				ok(t, !strings.HasPrefix(cmd, remote.DeployUser+":"), "used deploy user: %s", cmd)
			}
		}},
		{"key full sudo", func(t *testing.T, h *serverstest.Harness, f *provision.Form) {
			authorizeProxier(t, h, "deploy")
			h.VPS.AddUser("deploy")
			h.VPS.SetSudoers("deploy ALL=(ALL) NOPASSWD:ALL\n")
			f.RootPassword, f.AccessMode, f.SSHUser, f.Setup = "", store.AccessKey, "deploy", store.SetupFull
		}, func(t *testing.T, h *serverstest.Harness, _ int64) {
			allowed, on := h.VPS.Firewall()
			ok(t, h.VPS.Hardened() && on && strings.Join(allowed, " ") == fmt.Sprintf("%d/tcp 80/tcp 443/tcp", h.Form().SSHPort), "fw")
			for _, cmd := range h.VPS.Commands() {
				ok(t, !strings.HasPrefix(cmd, "root:") && !strings.HasPrefix(cmd, remote.DeployUser+":"), "switched account: %s", cmd)
			}
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := stubH(t)
			id := createAndDrain(h, func(f *provision.Form) { c.setup(t, h, f) })
			active(t, h, id)
			c.check(t, h, id)
		})
	}
}

func TestProvisionFailuresAndSecurity(t *testing.T) {
	for _, c := range []struct {
		name, step, want string
		setup            func(*serverstest.Harness, *provision.Form)
		after            func(*testing.T, *serverstest.Harness, int64)
	}{
		{"wrong password", "preflight", "authentication failed",
			func(_ *serverstest.Harness, f *provision.Form) { f.RootPassword = "not-the-password" },
			func(t *testing.T, h *serverstest.Harness, id int64) {
				_, err := h.Mod.Provision.Retry(bg, id, "", false, "admin")
				ok(t, h.JobSecrets(h.Job(id).ID)["root_password"] == "not-the-password" && refused(t, err)["root_password"].Key == "servers.err.password_required" && h.Server(id).State == "failed", "retry")
				retry(t, h, id, serverstest.DefaultRootPassword, false)
				active(t, h, id)
			}},
		{"unreachable", "preflight", "", func(h *serverstest.Harness, _ *provision.Form) { h.VPS.Close() },
			func(t *testing.T, h *serverstest.Harness, id int64) {
				recs, _ := store.DNSRecords(bg, h.App.DB.R, id)
				ok(t, len(h.CF.Calls()) == 0 && len(recs) == 0, "DNS touched")
			}},
		{"port in use", "preflight", "port 443 is in use by nginx (pid 812)",
			func(h *serverstest.Harness, _ *provision.Form) { h.VPS.PortsInUse[443] = "nginx (pid 812)" },
			func(t *testing.T, h *serverstest.Harness, _ int64) {
				ex, _ := h.VPS.HasUser("proxier")
				ok(t, !ex, "changed")
			}},
		{"bad OS/arch", "preflight", "ubuntu-20.04", func(h *serverstest.Harness, _ *provision.Form) { h.VPS.OS = "ubuntu-20.04" },
			func(t *testing.T, h *serverstest.Harness, id int64) {
				h.VPS.OS, h.VPS.Arch = "debian-12", "riscv64"
				retry(t, h, id, serverstest.DefaultRootPassword, false)
				failed(t, h, id, "preflight", "riscv64")
			}},
		{"broken authorized_keys", "install-access", "key login as proxier failed",
			func(h *serverstest.Harness, _ *provision.Form) { h.VPS.BreakAuthorizedKeys = true },
			func(t *testing.T, h *serverstest.Harness, id int64) {
				ok(t, h.JobSecrets(h.Job(id).ID)["root_password"] == serverstest.DefaultRootPassword, "pw")
				h.VPS.BreakAuthorizedKeys = false
				h.VPS.AddUser("proxier")
				retry(t, h, id, serverstest.DefaultRootPassword, false)
				active(t, h, id)
			}},
		{"visudo fails", "install-access", "visudo",
			func(h *serverstest.Harness, _ *provision.Form) {
				h.VPS.VisudoFails = true
				h.VPS.SetSudoers("# orig\n")
			},
			func(t *testing.T, h *serverstest.Harness, id int64) {
				ok(t, h.VPS.Sudoers() == "# orig\n" && h.JobSecrets(h.Job(id).ID)["root_password"] == serverstest.DefaultRootPassword, "sudoers")
			}},
		{"requiretty", "install-access", "a terminal is required", func(h *serverstest.Harness, _ *provision.Form) { h.VPS.RequireTTY = true },
			func(t *testing.T, h *serverstest.Harness, id int64) {
				ok(t, h.JobSecrets(h.Job(id).ID)["root_password"] != "", "pw erased")
			}},
		{"certbot rate limit", "install", "too many certificates", func(h *serverstest.Harness, _ *provision.Form) { h.VPS.CertbotRateLimited = true },
			func(t *testing.T, h *serverstest.Harness, id int64) {
				ok(t, h.Mod.Provision.ActivateAnyway(bg, id, "admin") == provision.ErrNotAllowed && h.Server(id).State == "failed", "activate")
			}},
		{"no endpoints", "preflight", "the template declares no endpoint",
			func(h *serverstest.Harness, _ *provision.Form) {
				h.PublishVersion(func(files map[string][]byte) {
					raw := string(files["manifest.yaml"])
					s, e := strings.Index(raw, "endpoints:"), strings.Index(raw[strings.Index(raw, "endpoints:"):], "checks:")
					files["manifest.yaml"] = []byte(raw[:s] + "endpoints: []\n\n" + raw[s+e:])
				}, true)
			},
			func(t *testing.T, h *serverstest.Harness, _ int64) {
				ok(t, len(h.VPS.Commands()) == 0, "reached server")
			}},
		{"key access missing key", "preflight", "refused Proxier's key for root",
			func(_ *serverstest.Harness, f *provision.Form) {
				f.RootPassword, f.AccessMode, f.SSHUser, f.Setup = "", store.AccessKey, "root", store.SetupMinimal
			},
			func(t *testing.T, h *serverstest.Harness, id int64) {
				ok(t, !provision.NeedsPassword(h.Server(id)), "asked pw")
			}},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := stubH(t)
			id := createAndDrain(h, func(f *provision.Form) { c.setup(h, f) })
			failed(t, h, id, c.step, c.want)
			c.after(t, h, id)
		})
	}

	h := stubH(t)
	h.VPS.BreakKeyLoginAfterSSHD = true
	id := h.Provisioned()
	failed(t, h, id, "base-bootstrap", "reverted")
	ok(t, h.VPS.SSHDDropin() == "" && !h.VPS.Hardened(), "dropin left")
	sub := "server:" + strconv.FormatInt(id, 10)
	for _, hop := range []sshx.Hop{{Address: h.VPS.Addr, User: "proxier", Subject: sub}, {Address: h.VPS.Addr, User: "root", Password: serverstest.DefaultRootPassword, Subject: sub}} {
		_ = must(h.App.SSH.Connect(bg, sshx.Target{Hop: hop}, nil)).Close()
	}
	h.VPS.BreakKeyLoginAfterSSHD = false
	retry(t, h, id, "", false)
	ok(t, active(t, h, id).State == "active" && h.VPS.Hardened(), "sshd retry")

	h2 := stubH(t)
	h2.VPS.DockerInstallFails = true
	id2 := h2.Provisioned()
	failed(t, h2, id2, "base-bootstrap", "")
	jobID, pw := h2.Job(id2).ID, serverstest.DefaultRootPassword
	var dump strings.Builder
	dump.WriteString(h2.Log(jobID))
	for _, q := range []string{`SELECT payload FROM jobs`, `SELECT payload FROM events`, `SELECT text FROM job_log_lines`, `SELECT failed_error FROM servers_servers`, `SELECT params FROM servers_servers`} {
		var col []string
		ok(t, h2.App.DB.R.Select(&col, q) == nil, "select")
		dump.WriteString(strings.Join(col, "\n"))
	}
	ok(t, len(h2.JobSecrets(jobID)) == 0 && !strings.Contains(dump.String(), pw) && !strings.Contains(strings.Join(h2.VPS.Commands(), "\n"), pw), "password leaked")
	_, _ = h2.App.DB.W.Exec(`UPDATE job_steps SET state = 'failed' WHERE job_id = ? AND name = 'install-access'`, jobID)
	h2.VPS.DockerInstallFails = false
	retry(t, h2, id2, "", false)
	ok(t, active(t, h2, id2).State == "active" && strings.Contains(h2.Log(h2.Job(id2).ID), "already in place"), "resume via key")

	h3 := stubH(t)
	h3.PublishVersion(func(files map[string][]byte) {
		m := strings.Replace(string(files["manifest.yaml"]), "generated:", "  - key: api_secret\n    label: API secret\n    type: string\n    secret: true\n    required: false\n    sample: s3cret-sample\n\ngenerated:", 1)
		files["manifest.yaml"] = []byte(strings.Replace(m, "    - compose-up: { pull: true }", "    - run: echo {{ .Params.api_secret }}\n    - compose-up: { pull: true }", 1))
	}, true)
	h3.VPS.RunHooks["echo hunter2-api-secret"] = func(v *serverstest.VPS, dir string, out, _ io.Writer) int {
		cfg, _ := v.File(dir + "/xray-config.json")
		_, _ = out.Write([]byte("api secret is hunter2-api-secret\n" + string(cfg)))
		return 0
	}
	id3 := createAndDrain(h3, func(f *provision.Form) { f.Params["api_secret"] = "hunter2-api-secret" })
	active(t, h3, id3)
	log3 := h3.Log(h3.Job(id3).ID)
	rows, _ := store.GeneratedValues(bg, h3.App.DB.R, id3)
	eps, _ := store.Endpoints(bg, h3.App.DB.R, id3)
	ep := must(sealed.OpenEndpoint(h3.App.Vault, eps[0]))
	ok(t, strings.Contains(log3, "api secret is") && !strings.Contains(log3, "hunter2-api-secret") && strings.Contains(log3, jobs.Redacted) &&
		len(rows) == 3 && ep.Credential != "" && !strings.Contains(log3, ep.Credential) && ep.Params["path"] != "" && !strings.Contains(log3, ep.Params["path"]), "redaction")
}

func TestDNSLifecycleAndSSHIP(t *testing.T) {
	h := stubH(t)
	h.CF.AddRecord("proxier.test", "nl-1.hosts.proxier.test", "203.0.113.9", "")
	id := h.Provisioned()
	failed(t, h, id, "dns", "203.0.113.9")
	ok(t, len(h.CF.Records("proxier.test")) == 1 && h.CF.Records("proxier.test")[0].Content == "203.0.113.9", "touched foreign")
	retry(t, h, id, "", false)
	failed(t, h, id, "dns", "203.0.113.9")
	retry(t, h, id, "", true)
	active(t, h, id)
	ok(t, h.CF.Records("proxier.test")[0].Content == "127.0.0.1" && h.CF.Records("proxier.test")[0].Comment == "proxier:nl-1", "overwrite")

	h2 := stubH(t)
	h2.HideDNS(true)
	h2.Mod.Waiter.Timeout = 50e6
	id2 := h2.Provisioned()
	failed(t, h2, id2, "dns", "not visible")
	h2.HideDNS(false)
	retry(t, h2, id2, "", false)
	active(t, h2, id2)
	recs, _ := store.DNSRecords(bg, h2.App.DB.R, id2)
	steps, _ := h2.App.Jobs.Steps(bg, h2.Job(id2).ID)
	log2 := h2.Log(h2.Job(id2).ID)
	ns, cf := strings.Index(log2, "proxier.test's nameservers (ns.fake) answer 127.0.0.1"), strings.Index(log2, "Cloudflare (doh) answered 127.0.0.1")
	ok(t, len(h2.CF.Records("proxier.test")) == 1 && len(recs) == 1 && steps[0].CarriedFrom != 0 && steps[1].CarriedFrom != 0 && steps[2].CarriedFrom != 0 && steps[3].CarriedFrom == 0 && ns >= 0 && cf > ns, "dns retry/order")

	h3 := stubH(t)
	h3.NameserversDown(true)
	id3 := h3.Provisioned()
	ok(t, active(t, h3, id3).State == "active" && strings.Contains(h3.Log(h3.Job(id3).ID), "asking the public resolvers in 1ms instead"), "ns fallback")

	h4 := stubH(t)
	reached, release := h4.VPS.Hold(remote.OpDockerInstall)
	id4 := h4.Create(h4.Form())
	<-reached
	h4.StopJobs()
	ok(t, h4.Job(id4).State == jobs.Interrupted, "interrupted")
	release()
	h4.StartJobs()
	h4.Drain()
	active(t, h4, id4)
	steps4, _ := h4.App.Jobs.Steps(bg, h4.Job(id4).ID)
	ok(t, h4.VPS.AptRuns() == 2 && len(h4.VPS.AuthorizedKeys("proxier")) == 1 && h4.VPS.SSHDDropin() == remote.SSHDDropin && steps4[0].State == "succeeded" && steps4[1].State == "succeeded", "resume")

	h5 := stubH(t)
	h5.HideDNS(true)
	h5.Mod.Waiter.Timeout = 60e9
	id5 := h5.Create(h5.Form())
	jid5 := h5.Job(id5).ID
	h5.WaitFor("DNS wait", func() bool { return strings.Contains(h5.Log(jid5), "Waiting for resolvers") })
	ok(t, h5.App.Jobs.Cancel(bg, jid5, "admin") == nil, "cancel")
	h5.Drain()
	failed(t, h5, id5, "dns", "cancelled")
	ev5 := h5.Events("server.provisioning_failed")
	ok(t, h5.Job(id5).State == jobs.Cancelled && len(h5.CF.Records("proxier.test")) == 1 && h5.Count(`SELECT count(*) FROM notifications`) == 0 && len(ev5) == 1 && ev5[0].Payload["cancelled"] == true, "cancel")
	h5.HideDNS(false)
	retry(t, h5, id5, "", false)
	active(t, h5, id5)

	h6 := serverstest.NewHarness(t)
	h6.Proxy.SetMode(proxytest.StallAfter(16 << 10))
	id6 := h6.Provisioned()
	srv6 := failed(t, h6, id6, "smoke-test", "stalled")
	eps6, _ := store.Endpoints(bg, h6.App.DB.R, id6)
	dep6, hasDep6, _ := store.FailedDeployment(bg, h6.App.DB.R, id6, "provision")
	ev6 := h6.Events("server.provisioning_failed")
	ok(t, strings.Contains(srv6.FailedError, "the proxy test through main failed") && strings.Count(h6.Log(h6.Job(id6).ID), "Proxy test through main, attempt") == 3 &&
		len(eps6) == 1 && hasDep6 && dep6.State == "failed" && len(ev6) == 1 && ev6[0].Payload["step"] == "smoke-test" && ev6[0].Payload["cancelled"] == nil, "smoke fail")
	ok(t, h6.Mod.Provision.ActivateAnyway(bg, id6, "admin") == nil, "activate anyway")
	srv6 = active(t, h6, id6)
	act6 := h6.Events("server.activated")
	cur6, hasCur6, _ := store.CurrentDeployment(bg, h6.App.DB.R, id6)
	ok(t, srv6.Health == "unknown" && srv6.FailedStep == "" && len(act6) == 1 && act6[0].Payload["forced"] == true && act6[0].Actor == "admin" && hasCur6 && cur6.State == "succeeded" &&
		h6.Mod.Provision.ActivateAnyway(bg, id6, "admin") != nil, "activated anyway")

	h7 := stubH(t)
	h7.VPS.ComposeUpFails = "port is already allocated"
	id7 := h7.Provisioned()
	failed(t, h7, id7, "install", "")
	first7, has7, _ := store.FailedDeployment(bg, h7.App.DB.R, id7, "provision")
	ok(t, has7 && first7.Uploaded && h7.PublishVersion(func(files map[string][]byte) {
		files["site/index.html"] = append(files["site/index.html"], []byte("<!-- v2 -->")...)
	}, true) == 2, "v2")
	h7.VPS.ComposeUpFails = ""
	newJob7 := must(h7.Mod.Provision.Retry(bg, id7, "", false, "admin"))
	h7.Drain()
	b7, _ := h7.VPS.File("/opt/proxier/vless-xhttp/site/index.html")
	var all7 []store.Deployment
	_ = h7.App.DB.R.Select(&all7, `SELECT id, server_id, kind, state, uploaded, job_id FROM servers_deployments`)
	cur7, hasCur7, _ := store.CurrentDeployment(bg, h7.App.DB.R, id7)
	ok(t, active(t, h7, id7).TemplateVersion == 1 && !strings.Contains(string(b7), "v2") && len(all7) == 1 && all7[0].ID == first7.ID && all7[0].State == "succeeded" && all7[0].JobID.Int64 == newJob7 && hasCur7 && cur7.ID == first7.ID, "reopen dep")

	for _, mgmt := range []string{"100.64.0.10", "fd7a:115c:a1e0::10"} {
		hs := stubH(t)
		hs.PublishVersion(func(files map[string][]byte) {
			files["site/index.html"] = []byte(`service={{ .Server.IP }} ssh={{ .Server.SSHIP }} primary={{ (index .Addresses 0).IP }}`)
		}, true)
		f := formOf(hs, func(f *provision.Form) { f.SSHIP = " " + mgmt + " " })
		hs.Unreachable(f.IP, true)
		sid := hs.Create(f)
		hs.Drain()
		srv := active(t, hs, sid)
		b, _ := hs.VPS.File("/opt/proxier/vless-xhttp/site/index.html")
		ok(t, srv.SSHIP == mgmt && srv.IP == f.IP && hs.CF.Records("proxier.test")[0].Content == f.IP && string(b) == "service="+f.IP+" ssh="+mgmt+" primary="+f.IP, "ssh_ip=%s", mgmt)
		plan := must(hs.Mod.Deploy.Plan(bg, sid, deploy.Target{Force: true}))
		j := must(hs.Mod.Deploy.Apply(bg, sid, deploy.Target{Force: true}, plan.Hash, "admin"))
		hs.Drain()
		hs.MustJobState(j, jobs.Succeeded)
		must(hs.Mod.Health.RunNow(bg, sid, "admin"))
		hs.Drain()
		checks := must(store.LatestResults(bg, hs.App.DB.R, sid, "self"))
		const newPub = "203.0.113.20"
		hs.Unreachable(newPub, true)
		ipj := must(hs.Mod.IPChange.Change(bg, sid, ipchange.Form{IP: newPub, Force: true}, "admin"))
		hs.Drain()
		hs.MustJobState(ipj, jobs.Succeeded)
		_, khErr := hs.App.SSH.KnownHost(bg, net.JoinHostPort(mgmt, strconv.Itoa(srv.SSHPort)))
		must(hs.Mod.Retire.Retire(bg, sid, srv.Name, true, "admin"))
		hs.Drain()
		ok(t, len(checks) > 0 && checks[0].OK && hs.Server(sid).IP == newPub && hs.Server(sid).SSHIP == mgmt && khErr == nil && hs.Server(sid).State == "retired", "lifecycle %s", mgmt)
	}
	he := stubH(t)
	ide := createAndDrain(he, func(f *provision.Form) { f.SSHIP = " " + f.IP + " " })
	ok(t, active(t, he, ide).SSHIP == "" && he.Server(ide).ConnectIP() == he.Form().IP, "equal ssh_ip")
}

func TestFormRefusalsSummaryAndGeo(t *testing.T) {
	h := stubH(t)
	set := func(sec string, kv map[string]string) { ok(t, h.App.Settings.Set(bg, "admin", sec, kv) == nil, "set") }
	for _, c := range []struct {
		name, field, key string
		setup            func() func()
		edit             func(*provision.Form)
	}{
		{"archived tpl", "template", "servers.err.template_archived", func() func() {
			_ = h.Mod.Templates.Archive(bg, h.TemplateID, true, "admin")
			return func() { _ = h.Mod.Templates.Archive(bg, h.TemplateID, false, "admin") }
		}, nil},
		{"missing ver", "version", "servers.err.version_missing", nil, func(f *provision.Form) { f.Version = 99 }},
		{"missing tpl", "template", "servers.err.template_missing", nil, func(f *provision.Form) { f.TemplateID = 4242 }},
		{"bad country", "country", "servers.err.country_unknown", nil, func(f *provision.Form) { f.Country = "Atlantis" }},
		{"UK country", "country", "servers.err.country_unknown", nil, func(f *provision.Form) { f.Country = "UK" }},
		{"lower country", "country", "servers.err.country_unknown", nil, func(f *provision.Form) { f.Country = "nl" }},
		{"no country", "country", "servers.err.country_required", nil, func(f *provision.Form) { f.Country = "" }},
		{"ipv6", "ip", "servers.err.ip_v4", nil, func(f *provision.Form) { f.IP = "2001:db8::1" }},
		{"not ip", "ip", "servers.err.ip_v4", nil, func(f *provision.Form) { f.IP = "example.com" }},
		{"no ip", "ip", "servers.err.ip_required", nil, func(f *provision.Form) { f.IP = "" }},
		{"bad port", "ssh_port", "servers.err.ssh_port", nil, func(f *provision.Form) { f.SSHPort = 70000 }},
		{"no pw", "root_password", "servers.err.password_required", nil, func(f *provision.Form) { f.RootPassword = "" }},
		{"bad email", "param.letsencrypt_email", "servers.err.param_email", nil, func(f *provision.Form) { f.Params["letsencrypt_email"] = "not an address" }},
		{"email quote", "param.letsencrypt_email", "servers.err.param_email", nil, func(f *provision.Form) { f.Params["letsencrypt_email"] = "a'b@example.com" }},
		{"email dollar", "param.letsencrypt_email", "servers.err.param_email", nil, func(f *provision.Form) { f.Params["letsencrypt_email"] = "a$b@example.com" }},
		{"email slash", "param.letsencrypt_email", "servers.err.param_email", nil, func(f *provision.Form) { f.Params["letsencrypt_email"] = `a\b@example.com` }},
		{"email name", "param.letsencrypt_email", "servers.err.param_email", nil, func(f *provision.Form) { f.Params["letsencrypt_email"] = "Me <me@example.com>" }},
		{"bad user", "ssh_user", "servers.err.ssh_user_invalid", nil, func(f *provision.Form) {
			f.RootPassword, f.AccessMode, f.SSHUser, f.Setup = "", store.AccessKey, "not a user", store.SetupMinimal
		}},
		{"root key full", "setup", "servers.err.root_key_full_setup", nil, func(f *provision.Form) {
			f.RootPassword, f.AccessMode, f.SSHUser, f.Setup = "", store.AccessKey, "root", store.SetupFull
		}},
		{"bad access", "access", "servers.err.access_unknown", nil, func(f *provision.Form) { f.RootPassword, f.AccessMode, f.Setup = "", "telepathy", "everything" }},
		{"bad setup", "setup", "servers.err.setup_unknown", nil, func(f *provision.Form) { f.RootPassword, f.AccessMode, f.Setup = "", "telepathy", "everything" }},
		{"uncovered", "dns", "servers.err.not_covered", func() func() {
			set("servers", map[string]string{"servers.hostname_pattern": "{country}-{number}.hosts.example.org"})
			return func() { set("servers", map[string]string{"servers.hostname_pattern": serverstest.HostnamePattern}) }
		}, nil},
		{"no pattern", "hostname", "servers.err.no_hostname_pattern", func() func() {
			set("servers", map[string]string{"servers.hostname_pattern": ""})
			return func() { set("servers", map[string]string{"servers.hostname_pattern": serverstest.HostnamePattern}) }
		}, nil},
		{"no cf", "dns", "servers.err.no_cloudflare", func() func() {
			set("cloudflare", map[string]string{"cloudflare.api_token": ""})
			return func() { set("cloudflare", map[string]string{"cloudflare.api_token": serverstest.CFToken}) }
		}, nil},
		{"addr primary IP", "addr_ip_0", "servers.err.addr_ip_dup", nil, func(f *provision.Form) {
			f.Addresses = []provision.FormAddress{{IP: f.IP, Hostname: "alt.example.org"}}
		}},
		{"addr primary host", "addr_host_0", "servers.err.addr_host_dup", nil, func(f *provision.Form) {
			f.Addresses = []provision.FormAddress{{IP: "127.0.0.2", Hostname: "nl-1.hosts.proxier.test"}}
		}},
		{"addr no host", "addr_host_0", "servers.err.hostname_required", nil, func(f *provision.Form) { f.Addresses = []provision.FormAddress{{IP: "127.0.0.2"}} }},
		{"addr bad IP", "addr_ip_0", "servers.err.ip_v4", nil, func(f *provision.Form) {
			f.Addresses = []provision.FormAddress{{IP: "alt", Hostname: "alt.example.org"}}
		}},
		{"addr bad host", "addr_host_0", "servers.err.hostname_invalid", nil, func(f *provision.Form) {
			f.Addresses = []provision.FormAddress{{IP: "127.0.0.2", Hostname: "not a host"}}
		}},
		{"addr dup IP", "addr_ip_1", "servers.err.addr_ip_dup", nil, func(f *provision.Form) {
			f.Addresses = []provision.FormAddress{{IP: "127.0.0.2", Hostname: "a.example.org"}, {IP: "127.0.0.2", Hostname: "b.example.org"}}
		}},
	} {
		func() {
			if c.setup != nil {
				defer c.setup()()
			}
			_, err := h.Mod.Provision.Create(bg, formOf(h, c.edit), "admin")
			ok(t, refused(t, err)[c.field].Key == c.key && h.Count(`SELECT count(*) FROM servers_servers`)+h.Count(`SELECT count(*) FROM jobs`)+h.Count(`SELECT count(*) FROM events WHERE type = 'server.created'`) == 0, "%s: %v", c.name, err)
		}()
	}
	for _, ip := range []string{"garbage", "100.64.0.1:22", "fe80::1%eth0", "0.0.0.0", "::", "224.0.0.1", "ff02::1"} {
		_, err := h.Mod.Provision.Create(bg, formOf(h, func(f *provision.Form) { f.SSHIP = ip }), "admin")
		ok(t, refused(t, err)["ssh_ip"].Key == "servers.err.ssh_ip", "ssh_ip %q", ip)
	}
	for _, ip := range []string{"", "100.64.0.10", "fd7a:115c:a1e0::10", "::ffff:100.64.0.10"} {
		sum := h.Mod.Provision.Summarize(bg, formOf(h, func(f *provision.Form) { f.SSHIP = ip }), false)
		ok(t, len(sum.Errors) == 0 && !strings.Contains(sum.DNSRecord, "100.64.") && !strings.Contains(sum.DNSRecord, "fd7a:"), "ssh_ip %q", ip)
	}
	_, err := h.Mod.Provision.Create(bg, formOf(h, func(f *provision.Form) {
		f.IP, f.SSHPort, f.RootPassword, f.Params["letsencrypt_email"] = "nope", 0, "", "x y"
	}), "admin")
	fe := refused(t, err)
	ok(t, fe["ip"].Key != "" && fe["root_password"].Key != "" && fe["param.letsencrypt_email"].Key != "", "multi errors")
	set("servers", map[string]string{"servers.default_access": "key", "servers.default_setup": "minimal"})
	ok(t, len(h.Mod.Provision.Summarize(bg, formOf(h, func(f *provision.Form) { f.RootPassword, f.AccessMode, f.SSHUser, f.Setup = "", "", "", "" }), false).Errors) == 0, "key defaults")
	set("servers", map[string]string{"servers.default_access": "password", "servers.default_setup": "full"})

	// Live summary, IP used/previous/retired reuse, and GeoIP suggestion.
	fs := formOf(h, func(f *provision.Form) {
		f.RootPassword, f.Addresses = "the-secret-root-password", []provision.FormAddress{{}}
	})
	s := h.Mod.Provision.Summarize(bg, fs, false)
	fs.RootPassword = ""
	ok(t, len(s.Errors) == 0 && s.Name == "nl-1" && s.ManagementHostname == "nl-1.hosts.proxier.test" && s.ProxyHostname == s.ManagementHostname &&
		s.DNSRecord == "A nl-1.hosts.proxier.test → 127.0.0.1, DNS only, TTL 60" && len(s.Endpoints) == 1 && s.Endpoints[0] == "🇳🇱 Netherlands 1" &&
		len(s.Addresses) == 0 && !strings.Contains(fmt.Sprintf("%+v", s), "the-secret-root-password") && h.Count(`SELECT count(*) FROM servers_servers`) == 0 &&
		h.Mod.Provision.Summarize(bg, fs, false).Errors["root_password"].Key == "", "summary")
	set("servers", map[string]string{"servers.hostname_pattern": ""})
	fs.Country = ""
	s = h.Mod.Provision.Summarize(bg, fs, false)
	ok(t, s.Errors["hostname"].Key == "servers.err.no_hostname_pattern" && s.Name == "", "no pattern")
	set("servers", map[string]string{"servers.hostname_pattern": serverstest.HostnamePattern})

	var calls atomic.Int32
	answer := "NL"
	geo := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { calls.Add(1); _, _ = w.Write([]byte(answer + "\n")) }))
	t.Cleanup(geo.Close)
	old := geoip.Client
	geoip.Client = geo.Client()
	t.Cleanup(func() { geoip.Client = old })
	set("servers", map[string]string{"servers.ip_country_url": geo.URL + "/{ip}"})
	fs = formOf(h, func(f *provision.Form) { f.Country = "" })
	firstGeo, secondGeo := h.Mod.Provision.Summarize(bg, fs, true).Suggested, h.Mod.Provision.Summarize(bg, fs, true).Suggested
	ok(t, firstGeo == "NL" && secondGeo == "NL" &&
		calls.Load() == 1 && h.Mod.Provision.Summarize(bg, fs, false).Suggested == "", "geo cache")
	answer, fs.IP = "DE", "127.0.0.7"
	ok(t, h.Mod.Provision.Summarize(bg, fs, true).Suggested == "DE", "DE")
	answer, fs.IP = "UK", "127.0.0.6"
	ok(t, h.Mod.Provision.Summarize(bg, fs, true).Suggested == "", "UK")
	before := calls.Load()
	set("servers", map[string]string{"servers.ip_country_url": ""})
	fs.IP = "127.0.0.8"
	ok(t, h.Mod.Provision.Summarize(bg, fs, true).Suggested == "" && calls.Load() == before, "disabled geo")

	first := createAndDrain(h, func(f *provision.Form) { f.Params["letsencrypt_email"] = "admin@example.com" })
	active(t, h, first)
	f0 := formOf(h, func(f *provision.Form) { f.RootPassword = "another-password" })
	_, err = h.Mod.Provision.Create(bg, f0, "admin")
	m0 := refused(t, err)["ip"]
	ok(t, m0.Key == "servers.err.ip_used" && m0.Args["name"] == h.Server(first).Name && h.Count(`SELECT count(*) FROM servers_servers`) == 1 && h.Mod.Provision.Summarize(bg, f0, true).Errors["ip"].Key == "servers.err.ip_used", "ip used")
	ok(t, h.App.DB.Write(bg, func(tx *sqlx.Tx) error { return store.AddPreviousIP(bg, tx, first, "10.77.0.9", db.At(time.Now())) }) == nil, "prev")
	_, err = h.Mod.Provision.Create(bg, formOf(h, func(f *provision.Form) { f.IP = "10.77.0.9" }), "admin")
	ok(t, refused(t, err)["ip"].Key == "servers.err.ip_previous" && h.Mod.Provision.Summarize(bg, formOf(h, func(f *provision.Form) { f.IP = "127.0.0.9" }), false).Name == "nl-2" &&
		h.Mod.Provision.Summarize(bg, formOf(h, func(f *provision.Form) { f.IP = "999.1.1.1" }), false).Errors["ip"].Key == "servers.err.ip_v4", "prev/nl-2/badip")
	_, _ = h.App.DB.W.Exec(`UPDATE servers_servers SET state = 'retired', health = NULL`)
	ok(t, len(h.Mod.Provision.Summarize(bg, f0, true).Errors) == 0, "retired holds IP")
}

func TestConcurrencyManualDNSAndAddresses(t *testing.T) {
	hc := serverstest.NewHarness(t)
	hc.VPS.Close()
	fc := formOf(hc, func(f *provision.Form) { f.Notes, f.Params["letsencrypt_email"] = "from a test", "admin@example.com" })
	idc := hc.Create(fc)
	hc.Drain()
	srvc, jc, evc := hc.Server(idc), hc.Job(idc), hc.Events("server.created")
	var raw []byte
	ok(t, hc.App.DB.R.Get(&raw, `SELECT secrets FROM jobs WHERE id = ?`, jc.ID) == nil &&
		srvc.Name == "nl-1" && srvc.State == "failed" && srvc.Notes == "from a test" && strings.Contains(srvc.Params, "admin@example.com") &&
		jc.ResourceKey == "server:"+strconv.FormatInt(idc, 10) && !strings.Contains(string(jc.Payload), fc.RootPassword) &&
		len(raw) > 0 && !strings.Contains(string(raw), fc.RootPassword) && hc.JobSecrets(jc.ID)["root_password"] == fc.RootPassword &&
		len(evc) == 1 && evc[0].Payload["ip"] == "127.0.0.1" && !strings.Contains(fmt.Sprint(evc[0].Payload), fc.RootPassword), "create")

	h := stubH(t)
	h.StopJobs()
	ids := make([]int64, 5)
	runConcurrent(5, func(i int) {
		ids[i] = must(h.Mod.Provision.Create(bg, formOf(h, func(f *provision.Form) { f.IP = fmt.Sprintf("127.0.0.%d", 10+i) }), "admin"))
	})
	seen := map[string]bool{}
	for _, id := range ids {
		seen[h.Server(id).Name] = true
	}
	for i := 1; i <= 5; i++ {
		ok(t, seen[fmt.Sprintf("nl-%d", i)], "missing nl-%d", i)
	}
	var created, used atomic.Int32
	runConcurrent(5, func(i int) {
		_, err := h.Mod.Provision.Create(bg, formOf(h, func(f *provision.Form) { f.IP, f.Hostname = fmt.Sprintf("127.0.0.%d", 20+i), "vpn.proxier.test" }), "admin")
		var fe provision.FieldErrors
		if err == nil {
			created.Add(1)
		} else if errors.As(err, &fe) && fe["hostname"].Key == "servers.err.hostname_used" {
			used.Add(1)
		}
	})
	ok(t, created.Load() == 1 && used.Load() == 4, "shared host %d/%d", created.Load(), used.Load())

	ha := stubH(t)
	a, b := ha.Provisioned(), ha.AddServer("10.77.0.2")
	checkOne := func(errs []error) {
		var g, bad int
		for _, e := range errs {
			var fe provision.FieldErrors
			if e == nil {
				g++
			} else if errors.As(e, &fe) {
				bad++
			}
		}
		ok(t, g == 1 && bad == 1, "concurrent %v", errs)
	}
	errs := make([]error, 2)
	runConcurrent(2, func(i int) {
		errs[i] = ha.Mod.Deploy.AddAddress(bg, []int64{a, b}[i], "127.0.0.9", []string{"a.example.org", "b.example.org"}[i], "admin")
	})
	checkOne(errs)
	runConcurrent(2, func(i int) {
		_, errs[i] = ha.Mod.Provision.Create(bg, formOf(ha, func(f *provision.Form) {
			f.IP, f.Addresses = []string{"127.0.0.21", "127.0.0.22"}[i], []provision.FormAddress{{IP: "127.0.0.30", Hostname: "shared.example.org"}}
		}), "admin")
	})
	checkOne(errs)

	hn := stubH(t)
	hn.StopJobs()
	for _, s := range []struct {
		name string
		num  int
	}{{"ams-7", 7}, {"nl-1", 1}} {
		_, _ = hn.App.DB.W.Exec(`INSERT INTO servers_servers (country, number, name, ip, management_hostname, proxy_hostname, state, template_id, template_version, created_at, retired_at) VALUES ('NL', ?, ?, '203.0.113.9', 'h', 'h', 'retired', ?, 1, '2026-10-07T00:00:00.000Z', '2026-10-07T00:00:00.000Z')`, s.num, s.name, hn.TemplateID)
	}
	idn := hn.Create(hn.Form())
	ok(t, hn.Server(idn).Name == "nl-2" && hn.Server(idn).ManagementHostname == "nl-2.hosts.proxier.test", "next name")
	_, _ = hn.App.DB.W.Exec(`UPDATE servers_servers SET state = 'retired' WHERE id = ?`, idn)
	ok(t, hn.Server(hn.Create(formOf(hn, func(f *provision.Form) { f.IP = "127.0.0.2" }))).Name == "nl-3", "reused retired name")

	hm := stubH(t)
	fm := formOf(hm, func(f *provision.Form) { f.Hostname = " VPN.Proxier.test. " })
	sm := hm.Mod.Provision.Summarize(bg, fm, false)
	idm := hm.Create(fm)
	hm.Drain()
	ok(t, len(sm.Errors) == 0 && sm.ManagementHostname == "vpn.proxier.test" && active(t, hm, idm).ManagementHostname == "vpn.proxier.test" && hm.CF.Records("proxier.test")[0].Name == "vpn.proxier.test", "custom host")
	hm.StopJobs()
	for _, c := range [][2]string{{"vpn", "servers.err.hostname_invalid"}, {"my vpn.proxier.test", "servers.err.hostname_invalid"}, {"-vpn.proxier.test", "servers.err.hostname_invalid"}, {"*.proxier.test", "servers.err.hostname_invalid"}, {"https://vpn.proxier.test/", "servers.err.hostname_invalid"}, {"VPN.proxier.test", "servers.err.hostname_used"}} {
		_, err := hm.Mod.Provision.Create(bg, formOf(hm, func(f *provision.Form) { f.IP, f.Hostname = "127.0.0.2", c[0] }), "admin")
		ok(t, refused(t, err)["hostname"].Key == c[1], "host %s", c[0])
	}
	hm.Create(formOf(hm, func(f *provision.Form) { f.IP, f.Hostname = "127.0.0.3", "nl-3.hosts.proxier.test" }))
	_, err := hm.Mod.Provision.Create(bg, formOf(hm, func(f *provision.Form) { f.IP = "127.0.0.4" }), "admin")
	ok(t, refused(t, err)["hostname"].Args["name"] == "nl-2", "collision")
	_, _ = hm.App.DB.W.Exec(`UPDATE servers_servers SET state = 'retired', health = NULL WHERE id = ?`, idm)
	must(hm.Mod.Provision.Create(bg, formOf(hm, func(f *provision.Form) { f.IP, f.Hostname = "127.0.0.5", "vpn.proxier.test" }), "admin"))
	_ = hm.App.Settings.Set(bg, "admin", "servers", map[string]string{"servers.hostname_pattern": ""})
	ok(t, hm.Server(hm.Create(formOf(hm, func(f *provision.Form) { f.IP, f.Hostname = "127.0.0.6", "nopattern.proxier.test" }))).ManagementHostname == "nopattern.proxier.test", "no pattern custom")

	ho := stubH(t)
	fo := formOf(ho, func(f *provision.Form) { f.Hostname = "vpn.example.org" })
	ok(t, ho.Mod.Provision.Summarize(bg, fo, false).ManualDNS, "manual")
	for _, c := range []struct {
		rec  []string
		said string
	}{{nil, "answered nothing"}, {[]string{"198.51.100.1"}, "answered 198.51.100.1"}, {[]string{"127.0.0.1", "198.51.100.1"}, "answered 127.0.0.1, 198.51.100.1"}} {
		ho.SetRecord("vpn.example.org", c.rec...)
		_, err := ho.Mod.Provision.Create(bg, fo, "admin")
		m, chk := refused(t, err)["dns"], fo
		chk.CheckDNS = true
		ok(t, m.Key == "servers.err.dns_manual_missing" && strings.Contains(m.Args["said"].(string), c.said) && ho.Mod.Provision.Summarize(bg, chk, false).Errors["dns"].Key == "servers.err.dns_manual_missing" && ho.Count(`SELECT count(*) FROM servers_servers`) == 0, "manual check %s", c.said)
	}
	ho.SetRecord("vpn.example.org", "127.0.0.1")
	chk := fo
	chk.CheckDNS = true
	ok(t, strings.Contains(ho.Mod.Provision.Summarize(bg, chk, false).DNSFound, "answered 127.0.0.1"), "found")
	ido := ho.Create(fo)
	ho.Drain()
	recsO, _ := store.DNSRecords(bg, ho.App.DB.R, ido)
	ok(t, active(t, ho, ido).ManualDNS && len(recsO) == 0 && len(ho.CF.Records("proxier.test")) == 0 && strings.Contains(ho.Log(ho.Job(ido).ID), "made by hand"), "manual ok")

	ho.StopJobs()
	_ = ho.App.Settings.Set(bg, "admin", "cloudflare", map[string]string{"cloudflare.api_token": ""})
	fnc := formOf(ho, func(f *provision.Form) { f.IP = "127.0.0.2" })
	ok(t, ho.Mod.Provision.Summarize(bg, fnc, false).Errors["dns"].Key == "servers.err.no_cloudflare", "no cf")
	fnc.Hostname = "vpn.proxier.test"
	ho.SetRecord("vpn.proxier.test", "127.0.0.2")
	ok(t, ho.Mod.Provision.Summarize(bg, fnc, false).ManualDNS && ho.Server(ho.Create(fnc)).ManualDNS, "manual without cf")

	hg := stubH(t)
	hg.StopJobs()
	hg.SetRecord("vpn.example.org", "127.0.0.1")
	idg := hg.Create(formOf(hg, func(f *provision.Form) { f.Hostname = "vpn.example.org" }))
	hg.SetRecord("vpn.example.org")
	hg.StartJobs()
	hg.Drain()
	failed(t, hg, idg, "dns", "A vpn.example.org → 127.0.0.1")

	hsk := stubH(t)
	hsk.SetRecord("vpn.example.org", "198.51.100.1")
	fsk := formOf(hsk, func(f *provision.Form) { f.Hostname, f.SkipDNS = "vpn.example.org", true })
	csk := fsk
	csk.CheckDNS = true
	ok(t, hsk.Mod.Provision.Summarize(bg, csk, false).Errors["dns"].Key == "", "skip summary")
	idsk := hsk.Create(fsk)
	hsk.Drain()
	ok(t, active(t, hsk, idsk).ManualDNS && strings.Contains(hsk.Log(hsk.Job(idsk).ID), "The DNS check is skipped"), "skip dns")

	// Additional addresses: create endpoint, uniqueness, remove last, redeploy.
	publishAlt := func(h *serverstest.Harness) {
		h.PublishVersion(func(files map[string][]byte) {
			alt := "  - key: alt\n    type: vless-xhttp-tls\n    address: 2\n    port: 443\n    credential: \"{{ .Gen.client_uuid }}\"\n    params:\n      path: \"{{ .Gen.xhttp_path }}\"\n      sni: \"{{ .Address.Hostname }}\"\n      mode: stream-up\n      fp: chrome\n      alpn: h2\n"
			files["manifest.yaml"] = []byte(strings.Replace(string(files["manifest.yaml"]), "\nchecks:", "\n"+alt+"\nchecks:", 1))
		}, true)
	}
	hU := stubH(t)
	publishAlt(hU)
	idA := createAndDrain(hU, func(f *provision.Form) {
		f.Addresses = []provision.FormAddress{{IP: "127.0.0.2", Hostname: "alt.example.org"}}
	})
	active(t, hU, idA)
	addrsA, epsA := must(store.ServerAddresses(bg, hU.App.DB.R, idA)), must(store.Endpoints(bg, hU.App.DB.R, idA))
	ok(t, len(addrsA) == 1 && addrsA[0].IP == "127.0.0.2" && addrsA[0].Position == 2 && len(epsA) == 2 && epsA[1].Host == "alt.example.org", "alt ep")

	other := hU.AddServer("10.77.0.2")
	otherName := hU.Server(other).Name
	ok(t, hU.Mod.Deploy.AddAddress(bg, other, "127.0.0.9", "other-alt.example.org", "admin") == nil, "add other")
	for _, c := range []struct{ ip, host, field, formField, key string }{
		{"10.77.0.2", "x.example.org", "ip", "addr_ip_0", "servers.err.addr_ip_used"},
		{"127.0.0.9", "x.example.org", "ip", "addr_ip_0", "servers.err.addr_ip_used"},
		{"127.0.0.10", "other-alt.example.org", "hostname", "addr_host_0", "servers.err.addr_host_used"},
	} {
		m := refused(t, hU.Mod.Deploy.AddAddress(bg, idA, c.ip, c.host, "admin"))[c.field]
		_, err := hU.Mod.Provision.Create(bg, formOf(hU, func(f *provision.Form) {
			f.IP, f.Addresses = "127.0.0.20", []provision.FormAddress{{IP: c.ip, Hostname: c.host}}
		}), "admin")
		mf := refused(t, err)[c.formField]
		ok(t, m.Key == c.key && m.Args["name"] == otherName && mf.Key == c.key && mf.Args["name"] == otherName, "uniq %s", c.ip)
	}
	ok(t, hU.Mod.Deploy.AddAddress(bg, idA, "127.0.0.3", "b.example.org", "admin") == nil, "add b")
	_, _ = hU.App.DB.W.Exec(`INSERT INTO servers_previous_ips (server_id, ip, since, state_since) VALUES (?, '127.0.0.7', '2026-01-01T00:00:00.000Z', '2026-01-01T00:00:00.000Z')`, idA)
	for _, ip := range []string{"127.0.0.2", "127.0.0.7", "127.0.0.1"} {
		ok(t, refused(t, hU.Mod.Deploy.AddAddress(bg, idA, ip, "again.example.org", "admin"))["ip"].Key == "servers.err.addr_ip_dup", "dup %s", ip)
	}
	ok(t, refused(t, hU.Mod.Deploy.AddAddress(bg, idA, "127.0.0.4", "alt.example.org", "admin"))["hostname"].Key == "servers.err.addr_host_dup", "host dup")
	addrsU, _ := store.ServerAddresses(bg, hU.App.DB.R, idA)
	ok(t, refused(t, hU.Mod.Deploy.RemoveAddress(bg, idA, addrsU[0].ID, "admin"))["address"].Key == "servers.err.addr_remove_last" && len(hU.Events("server.address_removed")) == 0, "remove non-last")
	for i := 1; i >= 0; i-- {
		ok(t, hU.Mod.Deploy.RemoveAddress(bg, idA, addrsU[i].ID, "admin") == nil, "rem %d", i)
		must(hU.Mod.Deploy.Apply(bg, idA, deploy.Target{Force: true}, "", "admin"))
		hU.Drain()
		ok(t, len(must(store.Endpoints(bg, hU.App.DB.R, idA))) == i+1, "eps %d", i)
	}
	ok(t, hU.Mod.Deploy.AddAddress(bg, idA, "127.0.0.5", "c.example.org", "admin") == nil, "re-add")
	gotU, _ := store.ServerAddresses(bg, hU.App.DB.R, idA)
	ok(t, len(gotU) == 1 && gotU[0].Position == 2, "pos")
}
