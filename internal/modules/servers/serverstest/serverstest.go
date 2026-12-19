// Package serverstest provides a fake VPS and a full servers-module harness.
package serverstest

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/tikhonp/proxier/internal/modules/servers"
	"github.com/tikhonp/proxier/internal/modules/servers/checkhost/checkhosttest"
	"github.com/tikhonp/proxier/internal/modules/servers/dns"
	"github.com/tikhonp/proxier/internal/modules/servers/dns/cloudflare/cloudflaretest"
	"github.com/tikhonp/proxier/internal/modules/servers/endpoint"
	"github.com/tikhonp/proxier/internal/modules/servers/provision"
	"github.com/tikhonp/proxier/internal/modules/servers/proxy"
	"github.com/tikhonp/proxier/internal/modules/servers/proxy/proxytest"
	"github.com/tikhonp/proxier/internal/modules/servers/remote"
	"github.com/tikhonp/proxier/internal/modules/servers/sealed"
	"github.com/tikhonp/proxier/internal/modules/servers/seed"
	"github.com/tikhonp/proxier/internal/modules/servers/store"
	"github.com/tikhonp/proxier/internal/platform/db/dbtest"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/jobs"
	"github.com/tikhonp/proxier/internal/platform/jobs/jobstest"
	"github.com/tikhonp/proxier/internal/platform/module"
	"github.com/tikhonp/proxier/internal/platform/sitetest"
	"github.com/tikhonp/proxier/internal/platform/sshx"
	"github.com/tikhonp/proxier/internal/platform/sshx/sshxtest"
	"go.yaml.in/yaml/v3"
	"golang.org/x/crypto/ssh"
)

const (
	DefaultRootPassword = "hunter2-root-pw"
	CFToken             = "cf-test-token"
	HostnamePattern     = "{country}-{number}.hosts.proxier.test"
	statsHeader         = "##loadavg\n0.20 0.30 0.25 1/200 1234\n##stat\ncpu  1000 0 0 9000 0 0 0 0 0 0\n##meminfo\nMemTotal:        2097152 kB\nMemAvailable:    1048576 kB\n" +
		"##df\nFilesystem        1-blocks       Used  Available Capacity Mounted on\n/dev/vda1 21474836480 5368709120 16106127360 25% /\n" +
		"##route\ndefault via 10.0.0.1 dev eth0 proto dhcp src 10.0.0.5 metric 100\n" +
		"##netdev\nInter-|   Receive |  Transmit\n face |bytes packets errs drop fifo frame compressed multicast|bytes packets errs drop fifo colls carrier compressed\n" +
		"    lo: 111111 100 0 0 0 0 0 0 111111 100 0 0 0 0 0 0\n  eth0: 1048576 4000 0 0 0 0 0 0 1048576 3000 0 0 0 0 0 0\ndocker0: 349532 500 0 0 0 0 0 0 349532 500 0 0 0 0 0 0\n" +
		"##uptime\n100000.00 5000.00\n##docker\n"
)

var (
	sudoerRe   = regexp.MustCompile(`^[a-z_][a-z0-9_-]* ALL=\(ALL\) NOPASSWD:ALL$`)
	procRe     = regexp.MustCompile(`^(\S+)(?: \(pid (\d+)\))?$`)
	domainLine = regexp.MustCompile(`DOMAIN='([^']+)'`)
	rootOps    = map[remote.Op]bool{remote.OpEnsureUser: true, remote.OpInstallSudoer: true, remote.OpInstallKeys: true, remote.OpSSHDDropin: true}
	archMap    = map[string]string{"arm64": "aarch64", "amd64": "x86_64"}
)

type (
	VPS struct {
		*sshxtest.Server
		t                                                                    testing.TB
		OS, Arch, ComposeUpFails                                             string
		PortsInUse                                                           map[int]string
		HTTPStatus                                                           map[string]string
		Docker, PSArray                                                      bool
		DiskFreePct                                                          float64
		CertDaysLeft                                                         int
		BreakKeyLoginAfterSSHD, BreakAuthorizedKeys, VisudoFails, RequireTTY bool
		CertbotRateLimited, DockerInstallFails, NoBBR, RebootNeverReturns    bool
		RunHooks                                                             map[string]func(v *VPS, dir string, stdout, stderr io.Writer) int
		RebootDowntime                                                       time.Duration

		mu                         sync.Mutex
		images, services           map[string]string
		newImages                  map[string]bool
		imageSeq, reboots, aptRuns int
		holds                      map[remote.Op]*hold
		fails                      map[remote.Op]*failure
		rootPass, sudoers, dropin  string
		users                      map[string]*user
		ufwAllowed, commands       []string
		ufwOn, bbr, hardened       bool
	}
	user struct {
		locked bool
		keys   []string
	}
	failure struct {
		msg   string
		times int
	}
	hold struct {
		reached, gate chan struct{}
		once          sync.Once
	}
	Harness struct {
		*sitetest.Site
		Mod        *servers.Module
		Login      *sitetest.Login
		VPS        *VPS
		CF         *cloudflaretest.Fake
		Proxy      *proxytest.Server
		CH         *checkhosttest.Fake
		Country    string
		TemplateID int64

		mu                                 sync.Mutex
		dnsVisible, nsDown, stubbed, stall bool
		accepts                            func(endpoint.Endpoint) bool
		refused, blocked                   map[string]bool
		routes                             map[string]string
		byHand                             map[string][]netip.Addr
		extra                              func(m *servers.Module) []module.Module
	}
	Option func(*Harness)
	SSHEnv struct {
		T       testing.TB
		SSH     *sshx.SSH
		Jobs    *jobstest.Harness
		Key     ssh.PublicKey
		KeyLine string
	}
)

func locked[T any](mu *sync.Mutex, fn func() T) T { mu.Lock(); defer mu.Unlock(); return fn() }
func fatalIf(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
func say(w io.Writer, format string, args ...any) { _, _ = fmt.Fprintf(w, format, args...) }
func sayln(w io.Writer, args ...any)              { _, _ = fmt.Fprintln(w, args...) }

// --- fake VPS

func NewVPS(t testing.TB) *VPS {
	t.Helper()
	v := &VPS{
		Server: sshxtest.NewServer(t, nil), t: t, OS: "debian-12", Arch: "amd64", DiskFreePct: 60, CertDaysLeft: 89,
		PortsInUse: map[int]string{}, HTTPStatus: map[string]string{},
		RunHooks: map[string]func(*VPS, string, io.Writer, io.Writer) int{},
		rootPass: DefaultRootPassword, users: map[string]*user{"root": {locked: true}},
		services: map[string]string{}, images: map[string]string{}, newImages: map[string]bool{},
		holds: map[remote.Op]*hold{}, fails: map[remote.Op]*failure{}, RebootDowntime: 30 * time.Millisecond,
	}
	v.AllowPassword("root", v.rootPass)
	v.HandleFunc(func(string, string) bool { return true }, v.exec)
	return v
}

func (v *VPS) lock(fn func()) { v.mu.Lock(); defer v.mu.Unlock(); fn() }
func (v *VPS) Fail(op remote.Op, msg string, times int) {
	v.lock(func() {
		if times == 0 {
			delete(v.fails, op)
		} else {
			v.fails[op] = &failure{msg: msg, times: times}
		}
	})
}
func (v *VPS) Hold(op remote.Op) (<-chan struct{}, func()) {
	h := &hold{reached: make(chan struct{}), gate: make(chan struct{})}
	v.lock(func() { v.holds[op] = h })
	var once sync.Once
	release := func() { once.Do(func() { v.lock(func() { delete(v.holds, op) }); close(h.gate) }) }
	v.t.Cleanup(release)
	return h.reached, release
}
func (v *VPS) Unharden() {
	pw := locked(&v.mu, func() string { v.dropin, v.hardened = "", false; return v.rootPass })
	v.AllowPassword("root", pw)
	v.BlockLogins("root", false)
}
func (v *VPS) SetRootPassword(pw string) {
	v.lock(func() { v.rootPass = pw })
	v.AllowPassword("root", pw)
}
func (v *VPS) AddUser(name string, k ...string) {
	v.lock(func() { v.users[name] = &user{locked: true, keys: slices.Clone(k)} })
}
func (v *VPS) Sudoers() string     { return locked(&v.mu, func() string { return v.sudoers }) }
func (v *VPS) SetSudoers(s string) { v.lock(func() { v.sudoers = s }) }
func (v *VPS) SSHDDropin() string  { return locked(&v.mu, func() string { return v.dropin }) }
func (v *VPS) Hardened() bool      { return locked(&v.mu, func() bool { return v.hardened }) }
func (v *VPS) BBR() bool           { return locked(&v.mu, func() bool { return v.bbr }) }
func (v *VPS) AptRuns() int        { return locked(&v.mu, func() int { return v.aptRuns }) }
func (v *VPS) Reboots() int        { return locked(&v.mu, func() int { return v.reboots }) }
func (v *VPS) Commands() []string {
	return locked(&v.mu, func() []string { return slices.Clone(v.commands) })
}
func (v *VPS) SetService(name, st string) { v.lock(func() { v.services[name] = st }) }
func (v *VPS) Services() map[string]string {
	return locked(&v.mu, func() map[string]string { return maps.Clone(v.services) })
}
func (v *VPS) NewImage(service string) { v.lock(func() { v.newImages[service] = true }) }
func (v *VPS) HasOp(op remote.Op) bool { return slices.Contains(v.Ops(), op) }
func (v *VPS) real(p string) string {
	return filepath.Join(v.Dir(), filepath.FromSlash(filepath.Clean("/"+p)))
}
func (v *VPS) File(path string) ([]byte, bool) {
	b, err := os.ReadFile(v.real(path))
	return b, err == nil
}
func (v *VPS) Firewall() (a []string, on bool) {
	v.lock(func() { a, on = slices.Clone(v.ufwAllowed), v.ufwOn })
	return
}
func (v *VPS) HasUser(name string) (e, l bool) {
	v.lock(func() {
		if u := v.users[name]; u != nil {
			e, l = true, u.locked
		}
	})
	return
}
func (v *VPS) AuthorizedKeys(name string) []string {
	return locked(&v.mu, func() []string {
		if u := v.users[name]; u != nil {
			return slices.Clone(u.keys)
		}
		return nil
	})
}
func (v *VPS) Ops() (out []remote.Op) {
	for _, c := range v.Commands() {
		if _, cmd, ok := strings.Cut(c, ": "); ok {
			if call, ok := remote.Parse(cmd); ok {
				out = append(out, call.Op)
			}
		}
	}
	return out
}
func (v *VPS) PutFile(path string, data []byte) {
	v.t.Helper()
	p := v.real(path)
	fatalIf(v.t, os.MkdirAll(filepath.Dir(p), 0o755))
	fatalIf(v.t, os.WriteFile(p, data, 0o644))
}
func (v *VPS) Files(dir string) (out []string) {
	root := v.real(dir)
	_ = filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			rel, _ := filepath.Rel(root, p)
			out = append(out, filepath.ToSlash(rel))
		}
		return nil
	})
	slices.Sort(out)
	return out
}

func (v *VPS) exec(s *sshxtest.Session) int {
	v.lock(func() { v.commands = append(v.commands, s.User+": "+s.Command) })
	fail := func(code int, msg string) int { sayln(s.Stderr, msg); return code }
	call, ok := remote.Parse(s.Command)
	if !ok {
		return fail(127, "serverstest: not a command of package remote: "+s.Command)
	}
	if h := locked(&v.mu, func() *hold { return v.holds[call.Op] }); h != nil {
		h.once.Do(func() { close(h.reached) })
		<-h.gate
	}
	if msg := locked(&v.mu, func() string {
		f := v.fails[call.Op]
		if f == nil {
			return ""
		}
		if f.times > 0 {
			if f.times--; f.times == 0 {
				delete(v.fails, call.Op)
			}
		}
		return f.msg
	}); msg != "" {
		return fail(1, msg)
	}
	root := s.User == "root"
	if call.Sudo && !root {
		var has, tty bool
		v.lock(func() { has, tty = v.sudoers != "", v.RequireTTY })
		if tty {
			return fail(1, "sudo: a terminal is required to read the password; either use the -S option to read from standard input or configure an askpass helper")
		}
		if !has {
			return fail(1, "sudo: a password is required")
		}
	}
	if rootOps[call.Op] && !root && !call.Sudo {
		return fail(1, "Permission denied")
	}

	switch call.Op {
	case remote.OpOSRelease:
		id, ver, _ := strings.Cut(v.OS, "-")
		say(s.Stdout, "PRETTY_NAME=\"%s %s\"\nNAME=\"%s\"\nVERSION_ID=\"%s\"\nID=%s\n", id, ver, id, ver, id)
	case remote.OpArch:
		sayln(s.Stdout, cmp.Or(archMap[v.Arch], v.Arch))
	case remote.OpBootID:
		say(s.Stdout, "00000000-0000-4000-8000-%012d\n", v.Reboots())
	case remote.OpListeners:
		for _, p := range slices.Sorted(maps.Keys(v.PortsInUse)) {
			name, pid := v.PortsInUse[p], 1
			if m := procRe.FindStringSubmatch(name); m != nil {
				n, _ := strconv.Atoi(m[2])
				name, pid = m[1], max(n, 1)
			}
			say(s.Stdout, "LISTEN 0      511          0.0.0.0:%d        0.0.0.0:*    users:((\"%s\",pid=%d,fd=6))\n", p, name, pid)
		}
	case remote.OpEnsureUser:
		v.lock(func() {
			if v.users[remote.DeployUser] == nil {
				v.users[remote.DeployUser] = &user{locked: true}
			}
		})
	case remote.OpInstallSudoer:
		body, _ := io.ReadAll(s.Stdin)
		if v.VisudoFails || !sudoerRe.MatchString(strings.TrimSpace(string(body))) {
			return fail(1, "visudo: >>> /tmp/tmp.x: syntax error near line 1 <<<")
		}
		v.SetSudoers(string(body))
	case remote.OpInstallKeys:
		body, _ := io.ReadAll(s.Stdin)
		v.lock(func() {
			u := v.users[remote.DeployUser]
			if u == nil {
				return
			}
			for _, line := range strings.Split(string(body), "\n") {
				if line = strings.TrimSpace(line); line == "" || slices.Contains(u.keys, line) {
					continue
				}
				u.keys = append(u.keys, line)
				if !v.BreakAuthorizedKeys {
					if key, _, _, _, err := ssh.ParseAuthorizedKey([]byte(line)); err == nil {
						v.AuthorizeKey(remote.DeployUser, key)
					}
				}
			}
		})
	case remote.OpSudoCheck, remote.OpHushlogin:
	case remote.OpSSHDDropin:
		body, _ := io.ReadAll(s.Stdin)
		v.lock(func() { v.dropin = string(body) })
	case remote.OpSSHDReload:
		v.reloadSSHD()
	case remote.OpSSHDRollback:
		v.lock(func() { v.dropin = "" })
		v.reloadSSHD()
	case remote.OpApt:
		v.lock(func() { v.aptRuns++ })
	case remote.OpBBR:
		v.lock(func() { v.bbr = !v.NoBBR })
		if v.NoBBR {
			sayln(s.Stdout, "cubic")
		} else {
			sayln(s.Stdout, "bbr")
		}
	case remote.OpDockerCheck:
		if !v.Docker {
			return fail(1, "docker: 'compose' is not a docker command.")
		}
	case remote.OpDockerInstall:
		if v.DockerInstallFails {
			return fail(6, "curl: (6) Could not resolve host: get.docker.com")
		}
		v.Docker = true
	case remote.OpFirewall:
		v.lock(func() { v.ufwAllowed, v.ufwOn = slices.Clone(call.Args), true })
	case remote.OpPrepareDirs:
		for _, d := range call.Args {
			if err := os.MkdirAll(v.real(d), 0o755); err != nil {
				return fail(1, err.Error())
			}
		}
	case remote.OpRemove:
		for _, p := range call.Args {
			_ = os.Remove(v.real(p))
		}
	case remote.OpRemoveDir:
		_ = os.RemoveAll(v.real(call.Args[0]))
	case remote.OpRun:
		if hook := v.RunHooks[call.Args[1]]; hook != nil {
			return hook(v, call.Args[0], s.Stdout, s.Stderr)
		}
		if call.Args[1] == "./issue-cert.sh" {
			return v.issueCert(call.Args[0], s)
		}
	case remote.OpComposePull:
		v.lock(func() {
			for svc := range v.newImages {
				v.imageSeq++
				v.images[svc] = fmt.Sprintf("sha256:%064d", v.imageSeq)
			}
			v.newImages = map[string]bool{}
		})
	case remote.OpComposeRestart:
		if locked(&v.mu, func() int {
			for name := range v.services {
				v.services[name] = "running"
			}
			return len(v.services)
		}) == 0 {
			return fail(1, "no container to restart")
		}
	case remote.OpComposeImages, remote.OpComposePS:
		v.writeCompose(s.Stdout, call.Op == remote.OpComposeImages)
	case remote.OpComposeLogs:
		for i := 1; i <= 200; i++ {
			say(s.Stdout, "%s-1  | log line %d of %s\n", call.Args[1], i, call.Args[1])
		}
	case remote.OpReboot:
		var down time.Duration
		var never bool
		v.lock(func() { v.reboots++; down, never = v.RebootDowntime, v.RebootNeverReturns })
		v.BlockLogins(remote.DeployUser, true)
		if !never {
			timer := time.AfterFunc(down, func() {
				v.BlockLogins(remote.DeployUser, locked(&v.mu, func() bool { return v.hardened && v.BreakKeyLoginAfterSSHD }))
			})
			v.t.Cleanup(func() { timer.Stop() })
		}
	case remote.OpComposeUp:
		return v.composeUp(call.Args[0], s)
	case remote.OpComposeDown:
		v.lock(func() { v.services = map[string]string{} })
	case remote.OpHTTP:
		sayln(s.Stdout, locked(&v.mu, func() string {
			if st, ok := v.HTTPStatus[call.Args[0]]; ok {
				return st
			}
			if len(v.services) == 0 {
				return "000"
			}
			for _, st := range v.services {
				if st != "running" {
					return "000"
				}
			}
			return "200"
		}))
	case remote.OpCertExpiry:
		if b, ok := v.File(call.Args[0]); !ok || len(bytes.TrimSpace(b)) == 0 {
			return fail(3, "missing")
		}
		say(s.Stdout, "notAfter=%s\n", time.Now().UTC().Add(time.Duration(v.CertDaysLeft)*24*time.Hour+12*time.Hour).Format("Jan _2 15:04:05 2006 GMT"))
	case remote.OpStats:
		svcs := v.Services()
		_, _ = io.WriteString(s.Stdout, statsHeader)
		for _, n := range slices.Sorted(maps.Keys(svcs)) {
			say(s.Stdout, "/stack-%s-1|%s|0|img/%s:latest\n", n, svcs[n], n)
		}
	case remote.OpDisk:
		const total = 10_000_000
		avail := int(total * v.DiskFreePct / 100)
		say(s.Stdout, "Filesystem     1024-blocks    Used Available Capacity Mounted on\n/dev/vda1         %d %d %d %d%% /\n", total, total-avail, avail, 100-int(v.DiskFreePct))
	default:
		return fail(127, "serverstest: no behaviour for "+string(call.Op))
	}
	return 0
}

func (v *VPS) writeCompose(w io.Writer, images bool) {
	var items []any
	var arr bool
	v.lock(func() {
		arr = v.PSArray
		for _, n := range slices.Sorted(maps.Keys(v.services)) {
			if images {
				items = append(items, map[string]string{"ContainerName": "stack-" + n + "-1", "Repository": n, "Tag": "latest", "ID": v.images[n]})
			} else {
				items = append(items, map[string]string{"Service": n, "Name": "stack-" + n + "-1", "State": v.services[n], "Health": ""})
			}
		}
	})
	if arr {
		b, _ := json.Marshal(items)
		sayln(w, string(b))
		return
	}
	for _, it := range items {
		b, _ := json.Marshal(it)
		sayln(w, string(b))
	}
}

func (v *VPS) reloadSSHD() {
	var has bool
	var pw string
	v.lock(func() { has, pw = v.dropin != "", v.rootPass; v.hardened = has })
	if has {
		v.AllowPassword("root", "")
		v.BlockLogins("root", true)
		v.BlockLogins(remote.DeployUser, v.BreakKeyLoginAfterSSHD)
		return
	}
	v.AllowPassword("root", pw)
	v.BlockLogins("root", false)
	v.BlockLogins(remote.DeployUser, false)
}

func (v *VPS) issueCert(dir string, s *sshxtest.Session) int {
	script, ok := v.File(dir + "/issue-cert.sh")
	if !ok {
		sayln(s.Stderr, "./issue-cert.sh: No such file or directory")
		return 127
	}
	m := domainLine.FindSubmatch(script)
	if m == nil {
		sayln(s.Stderr, "issue-cert.sh: no DOMAIN")
		return 1
	}
	domain := string(m[1])
	cert := dir + "/certbot/conf/live/" + domain + "/fullchain.pem"
	if _, ok := v.File(cert); ok {
		say(s.Stdout, "A certificate for %s already exists.\n", domain)
		return 0
	}
	say(s.Stdout, "Issuing Let's Encrypt certificate for %s...\n", domain)
	if v.CertbotRateLimited {
		sayln(s.Stderr, "An unexpected error occurred:\nThere were too many requests of a given type :: Error creating new order :: too many certificates (5) already issued for this exact set of identifiers in the last 168 hours")
		say(s.Stdout, "Failed to issue the certificate. Check that the A record of %s points to this server and port 80 is open and free.\n", domain)
		return 1
	}
	v.PutFile(cert, []byte("-----BEGIN CERTIFICATE-----\nfake\n-----END CERTIFICATE-----\n"))
	return 0
}

func (v *VPS) composeUp(dir string, s *sshxtest.Session) int {
	if v.ComposeUpFails != "" {
		sayln(s.Stderr, v.ComposeUpFails)
		return 1
	}
	raw, ok := v.File(dir + "/compose.yaml")
	if !ok {
		sayln(s.Stderr, "no configuration file provided: not found")
		return 1
	}
	var doc struct {
		Services map[string]any `yaml:"services"`
	}
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		sayln(s.Stderr, "yaml: "+err.Error())
		return 1
	}
	v.lock(func() {
		for name := range doc.Services {
			if v.services[name] == "" || v.services[name] == "exited" {
				v.services[name] = "running"
			}
			if v.images[name] == "" {
				v.imageSeq++
				v.images[name] = fmt.Sprintf("sha256:%064d", v.imageSeq)
			}
		}
	})
	return 0
}

// --- full module harness

func StubProxy() Option { return func(h *Harness) { h.stubbed = true } }
func WithModules(f func(*servers.Module) []module.Module) Option {
	return func(h *Harness) { h.extra = f }
}
func (h *Harness) lock(fn func()) { h.mu.Lock(); defer h.mu.Unlock(); fn() }

func NewHarness(t *testing.T, opts ...Option) *Harness {
	t.Helper()
	mod := servers.New()
	h := &Harness{
		Mod: mod, dnsVisible: true,
		refused: map[string]bool{}, blocked: map[string]bool{}, routes: map[string]string{}, byHand: map[string][]netip.Addr{},
	}
	for _, o := range opts {
		o(h)
	}
	mods := []module.Module{mod}
	if h.extra != nil {
		mods = append(mods, h.extra(mod)...)
	}
	h.Site = sitetest.New(t, sitetest.Options{Modules: mods})
	ctx := context.Background()

	h.CF = cloudflaretest.New(t, CFToken, "proxier.test")
	mod.CloudflareClient = h.CF.ClientFor
	fatalIf(t, h.App.Settings.Set(ctx, "admin", "cloudflare", map[string]string{"cloudflare.api_token": CFToken, "cloudflare.zones": "proxier.test"}))
	ref := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }))
	t.Cleanup(ref.Close)
	fatalIf(t, h.App.Settings.Set(ctx, "admin", "servers", map[string]string{
		"servers.hostname_pattern": HostnamePattern, "servers.ip_country_url": "",
		"servers.reference_domestic": ref.URL + "/dom", "servers.reference_foreign": ref.URL + "/for",
	}))

	mod.Waiter = dns.Waiter{
		Resolvers: dns.DefaultResolvers, Every: time.Millisecond, Timeout: 3 * time.Second, AuthEvery: time.Millisecond, Settle: time.Millisecond,
		Lookup: func(_ context.Context, _ dns.Resolver, name string) ([]netip.Addr, string, error) {
			if !locked(&h.mu, func() bool { return h.dnsVisible }) {
				return nil, "doh", nil
			}
			return h.resolve(name), "doh", nil
		},
		FindZone: func(context.Context, string) (dns.Zone, error) {
			return dns.Zone{Servers: []dns.NameServer{{Name: "ns.fake", Addr: netip.MustParseAddrPort("127.0.0.1:53")}}}, nil
		},
		Ask: func(_ context.Context, _ dns.NameServer, name string) ([]netip.Addr, error) {
			if locked(&h.mu, func() bool { return h.nsDown }) {
				return nil, errors.New("i/o timeout")
			}
			return h.resolve(name), nil
		},
	}

	h.VPS, h.CH = NewVPS(t), checkhosttest.New(t)
	mod.Health.CheckHost = h.CH.Client
	p := mod.Provision
	p.SmokeGap = 5 * time.Millisecond
	p.RemoteEnv = func(log *jobs.Logger) remote.Env { return remote.Env{Log: log, Poll: time.Millisecond} }
	if h.stubbed {
		p.ProxyTest = func(_ context.Context, e endpoint.Endpoint, o proxy.Options) proxy.Result {
			return locked(&h.mu, func() proxy.Result {
				if h.stall || h.blocked[h.targetIP(e, o)] {
					return proxy.Result{Class: proxy.Stalled, Error: "no data for 5s after 16 KB received"}
				}
				if h.accepts != nil && !h.accepts(e) {
					return proxy.Result{Class: proxy.HTTPError, Error: "EOF"}
				}
				return proxy.Result{OK: true, FirstByteMS: 1, ThroughputKbps: 1000}
			})
		}
	} else {
		h.Proxy = proxytest.New(t)
		p.ProxyOptions = func(_ context.Context, e endpoint.Endpoint, o proxy.Options) proxy.Options {
			h.Proxy.Rotate(e.Credential, e.Params["path"])
			o.URL, o.PinCert = h.Proxy.ObjectURL(), h.Proxy.CertSHA256
			o.Resolve = map[string]string{net.JoinHostPort(e.Host, strconv.Itoa(e.Port)): net.JoinHostPort("127.0.0.1", strconv.Itoa(h.Proxy.Port))}
			o.Stall, o.Timeout = 400*time.Millisecond, 4*time.Second
			return o
		}
		p.ProxyTest = func(ctx context.Context, e endpoint.Endpoint, o proxy.Options) proxy.Result {
			if !locked(&h.mu, func() bool { return h.accepts == nil || h.accepts(e) }) {
				return proxy.Result{Class: proxy.HTTPError, Error: "EOF"}
			}
			return proxy.Test(ctx, e, o)
		}
	}
	mod.Deploy.RebootPoll, mod.Deploy.RebootTimeout, mod.Deploy.CheckGap = time.Millisecond, 3*time.Second, time.Millisecond
	mod.Retire.ConnectTimeout, mod.Retire.WaitPoll = time.Second, 5*time.Millisecond
	mod.Health.ChangeDelay = time.Millisecond

	h.App.SSH.Dial = func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, port, _ := net.SplitHostPort(addr)
		var refused bool
		var route string
		h.lock(func() { refused, route = h.refused[host], h.routes[host] })
		if refused {
			return nil, &net.OpError{Op: "dial", Net: network, Err: syscall.ECONNREFUSED}
		}
		return (&net.Dialer{}).DialContext(ctx, network, cmp.Or(route, net.JoinHostPort("127.0.0.1", port)))
	}
	h.StartJobs()
	h.App.Dispatcher.Poll = func() time.Duration { return 25 * time.Millisecond }
	h.StartDispatcher()

	h.Login, h.Country = h.SignIn(""), "NL"
	tpls, err := mod.Templates.List(ctx, false)
	fatalIf(t, err)
	for _, tp := range tpls {
		if tp.Slug == seed.Slug {
			h.TemplateID = tp.ID
		}
	}
	if h.TemplateID == 0 {
		t.Fatal("the seed template is missing")
	}
	return h
}

func NewActive(t *testing.T, opts ...Option) (*Harness, int64) {
	t.Helper()
	h := NewHarness(t, append([]Option{StubProxy()}, opts...)...)
	id := h.Provisioned()
	if s := h.Server(id); s.State != "active" {
		t.Fatalf("server %s not active: %s %s: %s", s.Name, s.State, s.FailedStep, s.FailedError)
	}
	return h, id
}

func (h *Harness) Log(id int64) string                         { return h.JobLog(id) }
func (h *Harness) ProxyAccepts(f func(endpoint.Endpoint) bool) { h.lock(func() { h.accepts = f }) }
func (h *Harness) StallSmoke(stalls bool)                      { h.lock(func() { h.stall = stalls }) }
func (h *Harness) NameserversDown(down bool)                   { h.lock(func() { h.nsDown = down }) }
func (h *Harness) HideDNS(hidden bool)                         { h.lock(func() { h.dnsVisible = !hidden }) }
func (h *Harness) Unreachable(ip string, refused bool)         { h.lock(func() { h.refused[ip] = refused }) }
func (h *Harness) BlockIP(ip string, blocked bool)             { h.lock(func() { h.blocked[ip] = blocked }) }
func (h *Harness) RouteSSH(ip, addr string)                    { h.lock(func() { h.routes[ip] = addr }) }

func (h *Harness) Events(typ string) []events.Event {
	h.T.Helper()
	l := h.Site.Events(typ)
	slices.Reverse(l)
	return l
}

func (h *Harness) SetRecord(name string, ips ...string) {
	a := make([]netip.Addr, len(ips))
	for i, ip := range ips {
		a[i] = netip.MustParseAddr(ip)
	}
	h.lock(func() { h.byHand[name] = a })
}

func (h *Harness) resolve(name string) (out []netip.Addr) {
	var a []netip.Addr
	var ok bool
	h.lock(func() { a, ok = h.byHand[name] })
	if ok {
		return a
	}
	for _, r := range h.CF.Records("proxier.test") {
		if r.Name == name {
			if ip, err := netip.ParseAddr(r.Content); err == nil {
				out = append(out, ip)
			}
		}
	}
	return out
}

func (h *Harness) targetIP(e endpoint.Endpoint, o proxy.Options) string {
	if to, ok := o.Resolve[net.JoinHostPort(e.Host, strconv.Itoa(e.Port))]; ok {
		host, _, _ := net.SplitHostPort(to)
		return host
	}
	for _, r := range h.CF.Records("proxier.test") {
		if r.Name == e.Host {
			return r.Content
		}
	}
	return e.Host
}

func (h *Harness) JobSecrets(jobID int64) map[string]string {
	h.T.Helper()
	var blob []byte
	fatalIf(h.T, h.App.DB.R.Get(&blob, `SELECT secrets FROM jobs WHERE id = ?`, jobID))
	out := map[string]string{}
	if len(blob) > 0 {
		b, err := h.App.Vault.Open(blob, "job:"+strconv.FormatInt(jobID, 10)+":payload")
		fatalIf(h.T, err)
		fatalIf(h.T, json.Unmarshal(b, &out))
	}
	return out
}

func (h *Harness) PublishVersion(change func(files map[string][]byte), makeDefault bool) int {
	h.T.Helper()
	ctx := context.Background()
	d, err := h.Mod.Templates.EditDraft(ctx, h.TemplateID, "admin")
	fatalIf(h.T, err)
	files := maps.Clone(d.Files)
	change(files)
	rev, err := h.Mod.Templates.SaveDraft(ctx, h.TemplateID, d.Revision, files, "member", "admin")
	fatalIf(h.T, err)
	v, err := h.Mod.Templates.Publish(ctx, h.TemplateID, rev, "test", true, "admin")
	fatalIf(h.T, err)
	if makeDefault {
		fatalIf(h.T, h.Mod.Templates.MakeDefault(ctx, h.TemplateID, v, "admin"))
	}
	return v
}

func ReplaceFile(path, from, to string) func(map[string][]byte) {
	return func(files map[string][]byte) {
		if !strings.Contains(string(files[path]), from) {
			panic("template has no " + from + " in " + path)
		}
		files[path] = []byte(strings.Replace(string(files[path]), from, to, 1))
	}
}

func (h *Harness) Form() provision.Form {
	_, port, _ := net.SplitHostPort(h.VPS.Addr)
	n, _ := strconv.Atoi(port)
	return provision.Form{IP: "127.0.0.1", SSHPort: n, RootPassword: DefaultRootPassword, Country: h.Country, TemplateID: h.TemplateID, Params: map[string]string{}}
}
func (h *Harness) Create(f provision.Form) int64 {
	id, err := h.Mod.Provision.Create(context.Background(), f, "admin")
	fatalIf(h.T, err)
	return id
}
func (h *Harness) Server(id int64) store.Server {
	s, err := store.GetServer(context.Background(), h.App.DB.R, id)
	fatalIf(h.T, err)
	return s
}
func (h *Harness) Job(serverID int64) jobs.Job {
	j, err := h.App.Jobs.Job(context.Background(), h.Server(serverID).ProvisionJobID.Int64)
	fatalIf(h.T, err)
	return j
}
func (h *Harness) MustJobState(id int64, want jobs.State) jobs.Job {
	h.T.Helper()
	j, err := h.App.Jobs.Job(context.Background(), id)
	fatalIf(h.T, err)
	if j.State != want {
		h.T.Fatalf("job #%d (%s): state %s (step %s: %s), want %s\n%s", id, j.Type, j.State, j.ErrorStep, j.Error, want, h.Log(id))
	}
	return j
}
func (h *Harness) Generated(serverID int64) (values, pending map[string]string) {
	h.T.Helper()
	rows, err := store.GeneratedValues(context.Background(), h.App.DB.R, serverID)
	fatalIf(h.T, err)
	values, err = sealed.OpenGenerated(h.App.Vault, serverID, rows)
	fatalIf(h.T, err)
	pending, err = sealed.OpenPending(h.App.Vault, serverID, rows)
	fatalIf(h.T, err)
	return
}
func (h *Harness) PinnedCount(serverID int64) (n int) {
	hosts, err := h.App.SSH.KnownHosts(context.Background())
	fatalIf(h.T, err)
	sub := store.ServerSubject(serverID).String()
	for _, k := range hosts {
		if k.Subject == sub {
			n++
		}
	}
	return
}
func (h *Harness) Provisioned() int64 { h.T.Helper(); id := h.Create(h.Form()); h.Drain(); return id }
func (h *Harness) LastJob(typ string) (id int64) {
	fatalIf(h.T, h.App.DB.R.Get(&id, `SELECT COALESCE(MAX(id), 0) FROM jobs WHERE type = ?`, typ))
	return
}
func (h *Harness) AddServer(ip string) int64 {
	h.T.Helper()
	h.VPS.Unharden()
	f := h.Form()
	f.IP = ip
	id := h.Create(f)
	h.Drain()
	if s := h.Server(id); s.State != "active" {
		h.T.Fatalf("server %s on %s: %s %s: %s", s.Name, ip, s.State, s.FailedStep, s.FailedError)
	}
	return id
}

func NewSSHEnv(t testing.TB) *SSHEnv {
	t.Helper()
	h := jobstest.New(t)
	fatalIf(t, h.Events.Declare(sshx.Events...))
	fatalIf(t, h.Settings.Register(sshx.Section))
	s := sshx.New(h.DB, h.Vault, h.Events, h.Settings, nil, dbtest.Discard)
	fatalIf(t, s.EnsureIdentity(context.Background(), "Proxier"))
	line, _, err := s.PublicKey(context.Background())
	fatalIf(t, err)
	pub, _, _, _, err := ssh.ParseAuthorizedKey([]byte(line))
	fatalIf(t, err)
	return &SSHEnv{T: t, SSH: s, Jobs: h, Key: pub, KeyLine: line}
}

func (e *SSHEnv) Access(v *VPS) *sshx.Client {
	e.T.Helper()
	v.AddUser("proxier", e.KeyLine)
	v.SetSudoers("proxier ALL=(ALL) NOPASSWD:ALL\n")
	v.AuthorizeKey("proxier", e.Key)
	c, err := e.SSH.Connect(context.Background(), sshx.Target{Hop: sshx.Hop{Address: v.Addr, User: "proxier", Subject: "server:1"}}, nil)
	fatalIf(e.T, err)
	e.T.Cleanup(func() { _ = c.Close() })
	return c
}
