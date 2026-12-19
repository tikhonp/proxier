// Package serverstest provides a fake VPS and a full servers-module harness.
package serverstest

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tikhonp/proxier/internal/modules/servers/remote"
	"github.com/tikhonp/proxier/internal/platform/sshx/sshxtest"
	"go.yaml.in/yaml/v3"
	"golang.org/x/crypto/ssh"
)

const DefaultRootPassword = "hunter2-root-pw"

var (
	sudoerRe   = regexp.MustCompile(`^[a-z_][a-z0-9_-]* ALL=\(ALL\) NOPASSWD:ALL$`)
	procRe     = regexp.MustCompile(`^(\S+)(?: \(pid (\d+)\))?$`)
	domainLine = regexp.MustCompile(`DOMAIN='([^']+)'`)
)

type VPS struct {
	*sshxtest.Server
	t testing.TB

	OS, Arch     string
	PortsInUse   map[int]string
	Docker       bool
	DiskFreePct  float64
	CertDaysLeft int
	PSArray      bool
	HTTPStatus   map[string]string

	BreakKeyLoginAfterSSHD, BreakAuthorizedKeys, VisudoFails, RequireTTY bool
	ComposeUpFails                                                       string
	CertbotRateLimited, DockerInstallFails, NoBBR, RebootNeverReturns    bool

	RunHooks       map[string]func(v *VPS, dir string, stdout, stderr io.Writer) int
	RebootDowntime time.Duration

	mu                   sync.Mutex
	images, services     map[string]string
	newImages            map[string]bool
	imageSeq, reboots    int
	aptRuns              int
	holds                map[remote.Op]*hold
	fails                map[remote.Op]*failure
	rootPass, sudoers    string
	dropin               string
	users                map[string]*user
	ufwAllowed, commands []string
	ufwOn, bbr, hardened bool
}

type (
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
)

func NewVPS(t testing.TB) *VPS {
	t.Helper()
	v := &VPS{
		Server: sshxtest.NewServer(t, nil), t: t,
		OS: "debian-12", Arch: "amd64", DiskFreePct: 60, CertDaysLeft: 89,
		PortsInUse: map[int]string{}, HTTPStatus: map[string]string{},
		RunHooks: map[string]func(*VPS, string, io.Writer, io.Writer) int{},
		rootPass: DefaultRootPassword, users: map[string]*user{"root": {locked: true}},
		services: map[string]string{}, images: map[string]string{}, newImages: map[string]bool{},
		holds: map[remote.Op]*hold{}, fails: map[remote.Op]*failure{},
		RebootDowntime: 30 * time.Millisecond,
	}
	v.AllowPassword("root", v.rootPass)
	v.HandleFunc(func(string, string) bool { return true }, v.exec)
	return v
}

func (v *VPS) Fail(op remote.Op, msg string, times int) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if times == 0 {
		delete(v.fails, op)
	} else {
		v.fails[op] = &failure{msg: msg, times: times}
	}
}

func (v *VPS) Hold(op remote.Op) (reached <-chan struct{}, release func()) {
	h := &hold{reached: make(chan struct{}), gate: make(chan struct{})}
	v.mu.Lock()
	v.holds[op] = h
	v.mu.Unlock()
	var once sync.Once
	release = func() {
		once.Do(func() {
			v.mu.Lock()
			delete(v.holds, op)
			v.mu.Unlock()
			close(h.gate)
		})
	}
	v.t.Cleanup(release)
	return h.reached, release
}

func (v *VPS) Unharden() {
	v.mu.Lock()
	v.dropin, v.hardened = "", false
	pw := v.rootPass
	v.mu.Unlock()
	v.AllowPassword("root", pw)
	v.BlockLogins("root", false)
}

func (v *VPS) SetRootPassword(pw string) {
	v.mu.Lock()
	v.rootPass = pw
	v.mu.Unlock()
	v.AllowPassword("root", pw)
}
func (v *VPS) AddUser(name string, keys ...string) {
	v.mu.Lock()
	v.users[name] = &user{locked: true, keys: slices.Clone(keys)}
	v.mu.Unlock()
}
func (v *VPS) AuthorizedKeys(name string) []string {
	v.mu.Lock()
	defer v.mu.Unlock()
	if u := v.users[name]; u != nil {
		return slices.Clone(u.keys)
	}
	return nil
}
func (v *VPS) HasUser(name string) (exists, locked bool) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if u := v.users[name]; u != nil {
		return true, u.locked
	}
	return false, false
}
func (v *VPS) Sudoers() string               { v.mu.Lock(); defer v.mu.Unlock(); return v.sudoers }
func (v *VPS) SetSudoers(s string)           { v.mu.Lock(); v.sudoers = s; v.mu.Unlock() }
func (v *VPS) SSHDDropin() string            { v.mu.Lock(); defer v.mu.Unlock(); return v.dropin }
func (v *VPS) Hardened() bool                { v.mu.Lock(); defer v.mu.Unlock(); return v.hardened }
func (v *VPS) BBR() bool                     { v.mu.Lock(); defer v.mu.Unlock(); return v.bbr }
func (v *VPS) AptRuns() int                  { v.mu.Lock(); defer v.mu.Unlock(); return v.aptRuns }
func (v *VPS) Reboots() int                  { v.mu.Lock(); defer v.mu.Unlock(); return v.reboots }
func (v *VPS) Commands() []string            { v.mu.Lock(); defer v.mu.Unlock(); return slices.Clone(v.commands) }
func (v *VPS) SetService(name, state string) { v.mu.Lock(); v.services[name] = state; v.mu.Unlock() }
func (v *VPS) Services() map[string]string {
	v.mu.Lock()
	defer v.mu.Unlock()
	return maps.Clone(v.services)
}
func (v *VPS) NewImage(service string) { v.mu.Lock(); v.newImages[service] = true; v.mu.Unlock() }
func (v *VPS) Firewall() ([]string, bool) {
	v.mu.Lock()
	defer v.mu.Unlock()
	return slices.Clone(v.ufwAllowed), v.ufwOn
}
func (v *VPS) HasOp(op remote.Op) bool { return slices.Contains(v.Ops(), op) }
func (v *VPS) real(p string) string {
	return filepath.Join(v.Dir(), filepath.FromSlash(filepath.Clean("/"+p)))
}
func (v *VPS) File(path string) ([]byte, bool) {
	b, err := os.ReadFile(v.real(path))
	return b, err == nil
}

func (v *VPS) Ops() []remote.Op {
	var out []remote.Op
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
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		v.t.Fatal(err)
	}
	if err := os.WriteFile(p, data, 0o644); err != nil {
		v.t.Fatal(err)
	}
}

func (v *VPS) Files(dir string) []string {
	root := v.real(dir)
	var out []string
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
	v.mu.Lock()
	v.commands = append(v.commands, s.User+": "+s.Command)
	v.mu.Unlock()
	call, ok := remote.Parse(s.Command)
	if !ok {
		say(s.Stderr, "serverstest: not a command of package remote: %s\n", s.Command)
		return 127
	}
	v.mu.Lock()
	h := v.holds[call.Op]
	v.mu.Unlock()
	if h != nil {
		h.once.Do(func() { close(h.reached) })
		<-h.gate
	}
	v.mu.Lock()
	if f := v.fails[call.Op]; f != nil {
		msg := f.msg
		if f.times > 0 {
			if f.times--; f.times == 0 {
				delete(v.fails, call.Op)
			}
		}
		v.mu.Unlock()
		sayln(s.Stderr, msg)
		return 1
	}
	v.mu.Unlock()

	root := s.User == "root"
	if call.Sudo && !root {
		v.mu.Lock()
		has, tty := v.sudoers != "", v.RequireTTY
		v.mu.Unlock()
		if tty {
			sayln(s.Stderr, "sudo: a terminal is required to read the password; either use the -S option to read from standard input or configure an askpass helper")
			return 1
		}
		if !has {
			sayln(s.Stderr, "sudo: a password is required")
			return 1
		}
	}
	needRoot := func() bool {
		if root || call.Sudo {
			return true
		}
		sayln(s.Stderr, "Permission denied")
		return false
	}

	switch call.Op {
	case remote.OpOSRelease:
		id, ver, _ := strings.Cut(v.OS, "-")
		say(s.Stdout, "PRETTY_NAME=\"%s %s\"\nNAME=\"%s\"\nVERSION_ID=\"%s\"\nID=%s\n", id, ver, id, ver, id)
	case remote.OpArch:
		out := v.Arch
		if out == "arm64" {
			out = "aarch64"
		} else if out == "amd64" {
			out = "x86_64"
		}
		sayln(s.Stdout, out)
	case remote.OpBootID:
		sayln(s.Stdout, fmt.Sprintf("00000000-0000-4000-8000-%012d", v.Reboots()))
	case remote.OpListeners:
		for _, p := range slices.Sorted(maps.Keys(v.PortsInUse)) {
			name, pid := splitProcess(v.PortsInUse[p])
			say(s.Stdout, "LISTEN 0      511          0.0.0.0:%d        0.0.0.0:*    users:((\"%s\",pid=%d,fd=6))\n", p, name, pid)
		}
	case remote.OpEnsureUser:
		if !needRoot() {
			return 1
		}
		v.mu.Lock()
		if v.users[remote.DeployUser] == nil {
			v.users[remote.DeployUser] = &user{locked: true}
		}
		v.mu.Unlock()
	case remote.OpInstallSudoer:
		if !needRoot() {
			return 1
		}
		body, _ := io.ReadAll(s.Stdin)
		if v.VisudoFails || !sudoerRe.MatchString(strings.TrimSpace(string(body))) {
			sayln(s.Stderr, "visudo: >>> /tmp/tmp.x: syntax error near line 1 <<<")
			return 1
		}
		v.SetSudoers(string(body))
	case remote.OpInstallKeys:
		if !needRoot() {
			return 1
		}
		body, _ := io.ReadAll(s.Stdin)
		v.installKeys(string(body))
	case remote.OpSudoCheck, remote.OpHushlogin:
	case remote.OpSSHDDropin:
		if !needRoot() {
			return 1
		}
		body, _ := io.ReadAll(s.Stdin)
		v.mu.Lock()
		v.dropin = string(body)
		v.mu.Unlock()
	case remote.OpSSHDReload:
		v.reloadSSHD()
	case remote.OpSSHDRollback:
		v.mu.Lock()
		v.dropin = ""
		v.mu.Unlock()
		v.reloadSSHD()
	case remote.OpApt:
		v.mu.Lock()
		v.aptRuns++
		v.mu.Unlock()
	case remote.OpBBR:
		v.mu.Lock()
		v.bbr = !v.NoBBR
		v.mu.Unlock()
		if v.NoBBR {
			sayln(s.Stdout, "cubic")
		} else {
			sayln(s.Stdout, "bbr")
		}
	case remote.OpDockerCheck:
		if !v.Docker {
			sayln(s.Stderr, "docker: 'compose' is not a docker command.")
			return 1
		}
	case remote.OpDockerInstall:
		if v.DockerInstallFails {
			sayln(s.Stderr, "curl: (6) Could not resolve host: get.docker.com")
			return 6
		}
		v.Docker = true
	case remote.OpFirewall:
		v.mu.Lock()
		v.ufwAllowed, v.ufwOn = slices.Clone(call.Args), true
		v.mu.Unlock()
	case remote.OpPrepareDirs:
		for _, d := range call.Args {
			if err := os.MkdirAll(v.real(d), 0o755); err != nil {
				sayln(s.Stderr, err)
				return 1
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
		v.mu.Lock()
		for svc := range v.newImages {
			v.imageSeq++
			v.images[svc] = fmt.Sprintf("sha256:%064d", v.imageSeq)
		}
		v.newImages = map[string]bool{}
		v.mu.Unlock()
	case remote.OpComposeRestart:
		v.mu.Lock()
		n := len(v.services)
		for name := range v.services {
			v.services[name] = "running"
		}
		v.mu.Unlock()
		if n == 0 {
			sayln(s.Stderr, "no container to restart")
			return 1
		}
	case remote.OpComposeImages:
		v.mu.Lock()
		type img struct{ ContainerName, Repository, Tag, ID string }
		var items []img
		for _, n := range slices.Sorted(maps.Keys(v.services)) {
			items = append(items, img{"stack-" + n + "-1", n, "latest", v.images[n]})
		}
		arr := v.PSArray
		v.mu.Unlock()
		writeComposeJSON(s.Stdout, items, arr)
	case remote.OpComposeLogs:
		for i := 1; i <= 200; i++ {
			say(s.Stdout, "%s-1  | log line %d of %s\n", call.Args[1], i, call.Args[1])
		}
	case remote.OpReboot:
		v.reboot()
	case remote.OpComposeUp:
		return v.composeUp(call.Args[0], s)
	case remote.OpComposeDown:
		v.mu.Lock()
		v.services = map[string]string{}
		v.mu.Unlock()
	case remote.OpComposePS:
		v.mu.Lock()
		type ps struct{ Service, Name, State, Health string }
		var items []ps
		for _, n := range slices.Sorted(maps.Keys(v.services)) {
			items = append(items, ps{n, "stack-" + n + "-1", v.services[n], ""})
		}
		arr := v.PSArray
		v.mu.Unlock()
		writeComposeJSON(s.Stdout, items, arr)
	case remote.OpHTTP:
		sayln(s.Stdout, v.httpStatus(call.Args[0]))
	case remote.OpCertExpiry:
		return v.certExpiry(call.Args[0], s)
	case remote.OpStats:
		v.stats(s.Stdout)
	case remote.OpDisk:
		const total = 10_000_000
		avail := int(total * v.DiskFreePct / 100)
		say(s.Stdout, "Filesystem     1024-blocks    Used Available Capacity Mounted on\n/dev/vda1         %d %d %d %d%% /\n",
			total, total-avail, avail, 100-int(v.DiskFreePct))
	default:
		say(s.Stderr, "serverstest: no behaviour for %s\n", call.Op)
		return 127
	}
	return 0
}

func writeComposeJSON[T any](w io.Writer, items []T, array bool) {
	if array {
		b, _ := json.Marshal(items)
		sayln(w, string(b))
		return
	}
	for _, it := range items {
		b, _ := json.Marshal(it)
		sayln(w, string(b))
	}
}

func splitProcess(s string) (string, int) {
	m := procRe.FindStringSubmatch(s)
	if m == nil {
		return s, 1
	}
	pid, _ := strconv.Atoi(m[2])
	return m[1], max(pid, 1)
}

func (v *VPS) installKeys(body string) {
	v.mu.Lock()
	defer v.mu.Unlock()
	u := v.users[remote.DeployUser]
	if u == nil {
		return
	}
	for _, line := range strings.Split(body, "\n") {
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
}

func (v *VPS) reloadSSHD() {
	v.mu.Lock()
	has, pw := v.dropin != "", v.rootPass
	v.hardened = has
	v.mu.Unlock()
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
	v.mu.Lock()
	defer v.mu.Unlock()
	for name := range doc.Services {
		if v.services[name] == "" || v.services[name] == "exited" {
			v.services[name] = "running"
		}
		if v.images[name] == "" {
			v.imageSeq++
			v.images[name] = fmt.Sprintf("sha256:%064d", v.imageSeq)
		}
	}
	return 0
}

func (v *VPS) reboot() {
	v.mu.Lock()
	v.reboots++
	down, never := v.RebootDowntime, v.RebootNeverReturns
	v.mu.Unlock()
	v.BlockLogins(remote.DeployUser, true)
	if never {
		return
	}
	timer := time.AfterFunc(down, func() {
		v.mu.Lock()
		broken := v.hardened && v.BreakKeyLoginAfterSSHD
		v.mu.Unlock()
		v.BlockLogins(remote.DeployUser, broken)
	})
	v.t.Cleanup(func() { timer.Stop() })
}

func (v *VPS) httpStatus(url string) string {
	v.mu.Lock()
	defer v.mu.Unlock()
	if st, ok := v.HTTPStatus[url]; ok {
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
}

func (v *VPS) certExpiry(path string, s *sshxtest.Session) int {
	if b, ok := v.File(path); !ok || len(bytes.TrimSpace(b)) == 0 {
		sayln(s.Stderr, "missing")
		return 3
	}
	say(s.Stdout, "notAfter=%s\n", time.Now().UTC().Add(time.Duration(v.CertDaysLeft)*24*time.Hour+12*time.Hour).Format("Jan _2 15:04:05 2006 GMT"))
	return 0
}

func (v *VPS) stats(w io.Writer) {
	svcs := v.Services()
	say(w, "##loadavg\n0.20 0.30 0.25 1/200 1234\n##stat\ncpu  1000 0 0 9000 0 0 0 0 0 0\n##meminfo\nMemTotal:        2097152 kB\nMemAvailable:    1048576 kB\n"+
		"##df\nFilesystem        1-blocks       Used  Available Capacity Mounted on\n/dev/vda1 21474836480 5368709120 16106127360 25%% /\n"+
		"##route\ndefault via 10.0.0.1 dev eth0 proto dhcp src 10.0.0.5 metric 100\n"+
		"##netdev\nInter-|   Receive |  Transmit\n face |bytes packets errs drop fifo frame compressed multicast|bytes packets errs drop fifo colls carrier compressed\n"+
		"    lo: 111111 100 0 0 0 0 0 0 111111 100 0 0 0 0 0 0\n  eth0: 1048576 4000 0 0 0 0 0 0 1048576 3000 0 0 0 0 0 0\ndocker0: 349532 500 0 0 0 0 0 0 349532 500 0 0 0 0 0 0\n"+
		"##uptime\n100000.00 5000.00\n##docker\n")
	for _, n := range slices.Sorted(maps.Keys(svcs)) {
		say(w, "/stack-%s-1|%s|0|img/%s:latest\n", n, svcs[n], n)
	}
}

func say(w io.Writer, format string, args ...any) { _, _ = fmt.Fprintf(w, format, args...) }
func sayln(w io.Writer, args ...any)              { _, _ = fmt.Fprintln(w, args...) }
