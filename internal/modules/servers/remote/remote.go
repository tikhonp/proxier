// Package remote builds, parses, and executes all SSH commands on managed servers.
package remote

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/tikhonp/proxier/internal/modules/servers/manifest"
	"github.com/tikhonp/proxier/internal/platform/jobs"
	"github.com/tikhonp/proxier/internal/platform/sshx"
)

type Op string

const (
	OpOSRelease      Op = "os-release"
	OpArch           Op = "arch"
	OpListeners      Op = "listeners"
	OpEnsureUser     Op = "proxier-ensure-user"
	OpInstallSudoer  Op = "proxier-install-sudoers"
	OpInstallKeys    Op = "proxier-install-keys"
	OpSudoCheck      Op = "sudo-check"
	OpSSHDDropin     Op = "proxier-sshd-dropin"
	OpSSHDReload     Op = "proxier-sshd-reload"
	OpSSHDRollback   Op = "proxier-sshd-rollback"
	OpHushlogin      Op = "hushlogin"
	OpApt            Op = "proxier-apt"
	OpBBR            Op = "proxier-bbr"
	OpDockerCheck    Op = "docker-check"
	OpDockerInstall  Op = "proxier-install-docker"
	OpFirewall       Op = "proxier-ufw"
	OpPrepareDirs    Op = "prepare-dirs"
	OpRemove         Op = "remove"
	OpRemoveDir      Op = "remove-dir"
	OpRun            Op = "run"
	OpComposePull    Op = "compose-pull"
	OpComposeUp      Op = "compose-up"
	OpComposeDown    Op = "compose-down"
	OpComposePS      Op = "compose-ps"
	OpComposeRestart Op = "compose-restart"
	OpComposeImages  Op = "compose-images"
	OpComposeLogs    Op = "compose-logs"
	OpReboot         Op = "reboot"
	OpBootID         Op = "boot-id"
	OpHTTP           Op = "http"
	OpCertExpiry     Op = "proxier-cert-expiry"
	OpDisk           Op = "disk"
	OpStats          Op = "proxier-stats"

	DeployUser         = "proxier"
	SudoersLine        = DeployUser + " ALL=(ALL) NOPASSWD:ALL\n"
	SSHDDropinPath     = "/etc/ssh/sshd_config.d/00-proxier.conf"
	SSHDDropin         = "PasswordAuthentication no\nKbdInteractiveAuthentication no\nPermitRootLogin no\n"
	BBRConfPath        = "/etc/sysctl.d/90-proxier-bbr.conf"
	aptLock            = "-o DPkg::Lock::Timeout=300"
	defaultRunTimeout  = 10 * time.Minute
	defaultWaitTimeout = 2 * time.Minute
	composeTimeout     = 10 * time.Minute
)

var (
	_                 Conn = (*sshx.Client)(nil)
	DefaultThresholds      = Thresholds{CertWarnDays: 14, DiskWarnPct: 10, DiskFailPct: 2}
	usersField             = regexp.MustCompile(`users:\(\("([^"]*)",pid=(\d+)`)

	plainCmds = map[Op]struct {
		sudo, exact bool
		words       []string
	}{
		OpOSRelease:   {false, true, []string{"cat", "/etc/os-release"}},
		OpArch:        {false, true, []string{"uname", "-m"}},
		OpBootID:      {false, true, []string{"cat", "/proc/sys/kernel/random/boot_id"}},
		OpListeners:   {false, true, []string{"ss", "-ltnpH"}},
		OpSudoCheck:   {true, true, []string{"true"}},
		OpHushlogin:   {false, false, []string{"touch", ".hushlogin"}},
		OpDisk:        {false, false, []string{"df", "-P", "/"}},
		OpReboot:      {true, true, []string{"systemctl", "reboot"}},
		OpDockerCheck: {true, false, []string{"docker", "compose", "version"}},
	}
	scriptCmds = map[Op]struct {
		sudo bool
		body string
	}{
		OpEnsureUser:    {false, `if ! id -u ` + DeployUser + ` >/dev/null 2>&1; then useradd -m -s /bin/bash ` + DeployUser + ` && passwd -l ` + DeployUser + ` >/dev/null; fi`},
		OpInstallSudoer: {false, `set -e; if ! command -v visudo >/dev/null 2>&1; then export DEBIAN_FRONTEND=noninteractive; apt-get ` + aptLock + ` update && apt-get ` + aptLock + ` install -y sudo; fi; tmp=$(mktemp); trap 'rm -f "$tmp"' EXIT; cat > "$tmp"; visudo -cf "$tmp"; install -m 0440 -o root -g root "$tmp" /etc/sudoers.d/` + DeployUser},
		OpInstallKeys:   {false, `set -e; home=$(getent passwd ` + DeployUser + ` | cut -d: -f6); install -d -m 700 -o ` + DeployUser + ` -g ` + DeployUser + ` "$home/.ssh"; f="$home/.ssh/authorized_keys"; touch "$f"; if [ -s "$f" ] && [ -n "$(tail -c1 "$f")" ]; then echo >> "$f"; fi; while IFS= read -r line; do [ -n "$line" ] || continue; grep -qxF -- "$line" "$f" || printf '%s\n' "$line" >> "$f"; done; chown ` + DeployUser + `:` + DeployUser + ` "$f"; chmod 600 "$f"`},
		OpSSHDDropin:    {true, `install -d -m 755 /etc/ssh/sshd_config.d && cat > ` + SSHDDropinPath},
		OpSSHDReload:    {true, `/usr/sbin/sshd -t && { systemctl reload ssh || systemctl reload sshd; }`},
		OpSSHDRollback:  {true, `rm -f ` + SSHDDropinPath + `; systemctl reload ssh || systemctl reload sshd`},
		OpApt:           {true, `export DEBIAN_FRONTEND=noninteractive NEEDRESTART_MODE=a; apt-get ` + aptLock + ` update && apt-get ` + aptLock + ` install -y curl ca-certificates openssl ufw`},
		OpBBR:           {true, `if sysctl -w net.ipv4.tcp_congestion_control=bbr >/dev/null 2>&1; then sysctl -w net.core.default_qdisc=fq >/dev/null 2>&1 || true; printf 'net.core.default_qdisc = fq\nnet.ipv4.tcp_congestion_control = bbr\n' > ` + BBRConfPath + `; else rm -f ` + BBRConfPath + `; fi; cat /proc/sys/net/ipv4/tcp_congestion_control`},
		OpDockerInstall: {true, `curl -fsSL https://get.docker.com | sh`},
		OpFirewall:      {true, `set -e; ufw --force reset; ufw default deny incoming; ufw default allow outgoing; for p in "$@"; do ufw allow "$p"; done; ufw --force enable`},
		OpCertExpiry:    {true, `test -s "$1" || { echo missing >&2; exit 3; }; openssl x509 -enddate -noout -in "$1"`},
		OpStats:         {true, `echo '##loadavg'; cat /proc/loadavg; echo '##stat'; head -n1 /proc/stat; echo '##meminfo'; grep -E '^(MemTotal|MemAvailable):' /proc/meminfo; echo '##df'; df -P -B1 /; echo '##route'; ip route show default; echo '##netdev'; cat /proc/net/dev; echo '##uptime'; cat /proc/uptime; echo '##docker'; ids=$(docker ps -aq --filter "label=com.docker.compose.project.working_dir=$1" 2>/dev/null); [ -z "$ids" ] || docker inspect --format '{{.Name}}|{{.State.Status}}|{{.RestartCount}}|{{.Config.Image}}' $ids 2>/dev/null; true`},
	}
	composeOps = map[string]Op{"pull": OpComposePull, "up": OpComposeUp, "ps": OpComposePS, "restart": OpComposeRestart, "images": OpComposeImages}
)

type (
	Call struct {
		Op   Op
		Args []string
		Sudo bool
	}
	Conn interface {
		Run(ctx context.Context, cmd string, o sshx.RunOptions) (sshx.Result, error)
		Upload(ctx context.Context, path string, data []byte, mode fs.FileMode, o sshx.TransferOptions) error
	}
	Env struct {
		Log    *jobs.Logger
		Poll   time.Duration
		Sleep  func(ctx context.Context, d time.Duration) error
		User   string
		NoSudo bool
	}
	ExitError struct {
		What, Tail string
		Code       int
	}
	runOpts struct {
		timeout time.Duration
		stdin   string
		stream  bool
	}
	Listener struct {
		Port, PID int
		Process   string
	}
	Facts struct {
		OS, Arch  string
		Listeners []Listener
	}
	Reconnect func(ctx context.Context) (Conn, error)
	File      struct {
		Path    string
		Mode    fs.FileMode
		Content []byte
	}
	Image struct {
		Container  string `json:"ContainerName"`
		Repository string `json:"Repository"`
		Tag        string `json:"Tag"`
		ID         string `json:"ID"`
	}
	Thresholds struct {
		CertWarnDays             int
		DiskWarnPct, DiskFailPct float64
		Now                      func() time.Time
	}
	CheckResult struct {
		Kind, Message          string
		Pass, Low, HasDaysLeft bool
		ExpiringDays, DaysLeft int
		FreePct                float64
	}
	Container struct {
		Name     string `json:"name"`
		State    string `json:"state"`
		Restarts int    `json:"restarts"`
		Image    string `json:"image"`
	}
	StatsReading struct {
		Load1, Uptime                          float64
		CPUBusy, CPUTotal, RXBytes, TXBytes    uint64
		MemUsed, MemTotal, DiskUsed, DiskTotal int64
		Iface                                  string
		Containers                             []Container
	}
)

// --- command builder & parser

func safeChar(r rune) bool {
	return (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || strings.ContainsRune("@%+=:,./_-", r)
}
func quote(s string) string {
	if s != "" && !strings.ContainsFunc(s, func(r rune) bool { return !safeChar(r) }) {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
func joinCmd(words ...string) string {
	q := make([]string, len(words))
	for i, w := range words {
		q[i] = quote(w)
	}
	return strings.Join(q, " ")
}
func splitCmd(cmd string) (words []string, err error) {
	for i := 0; i < len(cmd); {
		if cmd[i] == ' ' {
			i++
			continue
		}
		var w strings.Builder
		for i < len(cmd) && cmd[i] != ' ' {
			switch {
			case cmd[i] == '\'':
				end := strings.IndexByte(cmd[i+1:], '\'')
				if end < 0 {
					return nil, errors.New("remote: unterminated quote")
				}
				w.WriteString(cmd[i+1 : i+1+end])
				i += end + 2
			case cmd[i] == '\\' && i+1 < len(cmd) && cmd[i+1] == '\'':
				w.WriteByte('\'')
				i += 2
			case safeChar(rune(cmd[i])):
				w.WriteByte(cmd[i])
				i++
			default:
				return nil, errors.New("remote: not a command of ours: " + cmd)
			}
		}
		words = append(words, w.String())
	}
	return words, nil
}
func plain(sudo bool, words ...string) string {
	if sudo {
		words = append([]string{"sudo", "-n"}, words...)
	}
	return joinCmd(words...)
}
func cmdPlain(op Op) string { fc := plainCmds[op]; return plain(fc.sudo, fc.words...) }
func cmdScript(op Op, args ...string) string {
	sp := scriptCmds[op]
	return plain(sp.sudo, append([]string{"sh", "-c", sp.body, string(op)}, args...)...)
}
func cmdCompose(dir string, sub ...string) string {
	return plain(true, append([]string{"docker", "compose", "--project-directory", dir}, sub...)...)
}
func cmdRun(dir, command string) string {
	return plain(true, "sh", "-c", "cd "+quote(dir)+" && "+command)
}
func cmdHTTP(rawURL, resolve string) (string, error) {
	words := []string{"curl", "-sk", "-o", "/dev/null", "-w", "%{http_code}", "--max-time", "10"}
	if resolve != "" {
		u, err := url.Parse(rawURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
			return "", errors.New("remote: only http and https URLs: " + rawURL)
		}
		if u.Hostname() == "" {
			return "", errors.New("remote: no host in " + rawURL)
		}
		port := cmp.Or(u.Port(), map[string]string{"http": "80", "https": "443"}[u.Scheme])
		words = append(words, "--resolve", u.Hostname()+":"+port+":"+resolve)
	}
	return plain(false, append(words, "--", rawURL)...), nil
}

func Parse(cmd string) (Call, bool) {
	words, err := splitCmd(cmd)
	if err != nil || len(words) == 0 {
		return Call{}, false
	}
	var c Call
	if len(words) >= 2 && words[0] == "sudo" && words[1] == "-n" {
		c.Sudo, words = true, words[2:]
	}
	if len(words) == 0 {
		return Call{}, false
	}
	has := func(p ...string) bool { return len(words) >= len(p) && slices.Equal(words[:len(p)], p) }
	ret := func(op Op, args ...string) (Call, bool) { c.Op, c.Args = op, args; return c, true }

	for op, fc := range plainCmds {
		if fc.exact && c.Sudo == fc.sudo && slices.Equal(words, fc.words) || !fc.exact && has(fc.words...) {
			return ret(op)
		}
	}
	switch {
	case has("docker", "compose", "--project-directory") && len(words) >= 5:
		dir, rest := words[3], words[4:]
		if op, ok := composeOps[rest[0]]; ok {
			return ret(op, dir)
		}
		if rest[0] == "down" {
			return ret(OpComposeDown, dir, strconv.FormatBool(len(rest) > 1 && rest[1] == "-v"))
		}
		if rest[0] == "logs" && len(rest) >= 5 && rest[1] == "--no-color" && rest[2] == "--tail" {
			return ret(OpComposeLogs, dir, rest[4])
		}
	case has("install", "-d"):
		if i := slices.Index(words, "--"); i > 0 {
			return ret(OpPrepareDirs, words[i+1:]...)
		}
	case has("rm", "-f", "--"):
		return ret(OpRemove, words[3:]...)
	case has("rm", "-rf", "--") && len(words) == 4:
		return ret(OpRemoveDir, words[3])
	case has("curl", "-sk") && len(words) >= 4 && words[len(words)-2] == "--":
		resolve := ""
		if i := slices.Index(words, "--resolve"); i > 0 && i+1 < len(words) {
			if parts := strings.Split(words[i+1], ":"); len(parts) == 3 {
				resolve = parts[2]
			}
		}
		return ret(OpHTTP, words[len(words)-1], resolve)
	case has("sh", "-c") && len(words) == 3 && strings.HasPrefix(words[2], "cd "):
		if dir, command, ok := strings.Cut(strings.TrimPrefix(words[2], "cd "), " && "); ok {
			if parts, err := splitCmd(dir); err == nil && len(parts) == 1 {
				return ret(OpRun, parts[0], command)
			}
		}
	case has("sh", "-c") && len(words) >= 4:
		return ret(Op(words[3]), words[4:]...)
	}
	return Call{}, false
}

// --- execution helpers

func (e Env) login() string       { return cmp.Or(e.User, DeployUser) }
func (e Env) poll() time.Duration { return cmp.Or(e.Poll, 3*time.Second) }
func (e Env) elevated(c string) string {
	if e.NoSudo {
		return strings.TrimPrefix(c, "sudo -n ")
	}
	return c
}
func (e Env) info(f string, a ...any) {
	if e.Log != nil {
		e.Log.Info(f, a...)
	}
}
func (e Env) warn(f string, a ...any) {
	if e.Log != nil {
		e.Log.Warn(f, a...)
	}
}
func (e Env) sleep(ctx context.Context, d time.Duration) error {
	if e.Sleep != nil {
		return e.Sleep(ctx, d)
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}
func (e *ExitError) Error() string {
	if e.Tail == "" {
		return fmt.Sprintf("%s failed (exit %d)", e.What, e.Code)
	}
	return fmt.Sprintf("%s failed (exit %d): %s", e.What, e.Code, e.Tail)
}
func isExit(err error) bool { _, ok := errors.AsType[*ExitError](err); return ok }
func mustAtoi(s string) int { n, _ := strconv.Atoi(s); return n }
func tailLines(n int, outs ...[]byte) string {
	var lines []string
	for _, o := range outs {
		for l := range strings.SplitSeq(strings.TrimSpace(string(o)), "\n") {
			if l = strings.TrimRight(l, " \r"); l != "" {
				lines = append(lines, l)
			}
		}
	}
	return strings.Join(lines[max(0, len(lines)-n):], "\n")
}
func (e Env) run(ctx context.Context, c Conn, what, cmd string, o runOpts) (string, error) {
	ro := sshx.RunOptions{Timeout: o.timeout}
	if o.stdin != "" {
		ro.Stdin = strings.NewReader(o.stdin)
	}
	if o.stream {
		ro.Log = e.Log
	}
	res, err := c.Run(ctx, e.elevated(cmd), ro)
	if err != nil {
		if errors.Is(err, sshx.ErrTimeout) {
			return "", fmt.Errorf("%s timed out", what)
		}
		return "", fmt.Errorf("%s: %w", what, err)
	}
	if res.ExitCode != 0 {
		return string(res.Stdout), &ExitError{What: what, Code: res.ExitCode, Tail: tailLines(20, res.Stderr, res.Stdout)}
	}
	return string(res.Stdout), nil
}
func runOp(ctx context.Context, env Env, c Conn, msg, what, cmd string, timeout time.Duration, stream bool) error {
	env.info("%s", msg)
	_, err := env.run(ctx, c, what, cmd, runOpts{timeout: timeout, stream: stream})
	return err
}

// --- preflight, access & bootstrap

func parseOS(osRelease string) string {
	var id, ver string
	for line := range strings.SplitSeq(osRelease, "\n") {
		if k, v, ok := strings.Cut(strings.TrimSpace(line), "="); ok {
			switch k {
			case "ID":
				id = strings.Trim(v, `"'`)
			case "VERSION_ID":
				ver = strings.Trim(v, `"'`)
			}
		}
	}
	if id == "" || ver == "" {
		return id
	}
	return id + "-" + ver
}
func parseArch(uname string) string {
	a := strings.TrimSpace(uname)
	return cmp.Or(map[string]string{"x86_64": "amd64", "aarch64": "arm64"}[a], a)
}
func osAllowed(found string, allowed []string) bool {
	if len(allowed) == 0 {
		return true
	}
	fd, fv, fok := strings.Cut(found, "-")
	for _, a := range allowed {
		if a == found {
			return true
		}
		if base, plus := strings.CutSuffix(a, "+"); plus {
			if ad, av, ok := strings.Cut(base, "-"); ok && fok && ad == fd && cmpVer(fv, av) >= 0 {
				return true
			}
		}
	}
	return false
}
func cmpVer(a, b string) int {
	pa, pb := strings.Split(a, "."), strings.Split(b, ".")
	at := func(p []string, i int) int {
		if i < len(p) {
			return mustAtoi(p[i])
		}
		return 0
	}
	for i := range max(len(pa), len(pb)) {
		if c := cmp.Compare(at(pa, i), at(pb, i)); c != 0 {
			return c
		}
	}
	return 0
}
func parseListeners(out string) (res []Listener) {
	for line := range strings.SplitSeq(out, "\n") {
		if f := strings.Fields(line); len(f) >= 4 {
			if i := strings.LastIndexByte(f[3], ':'); i >= 0 {
				if port, err := strconv.Atoi(f[3][i+1:]); err == nil {
					l := Listener{Port: port}
					if m := usersField.FindStringSubmatch(line); m != nil {
						l.Process, l.PID = m[1], mustAtoi(m[2])
					}
					res = append(res, l)
				}
			}
		}
	}
	return res
}
func (l Listener) Describe() string {
	if l.Process == "" {
		return "an unknown process"
	}
	if l.PID > 0 {
		return fmt.Sprintf("%s (pid %d)", l.Process, l.PID)
	}
	return l.Process
}

func Preflight(ctx context.Context, env Env, c Conn, req manifest.Requires, ports []manifest.Port) (f Facts, err error) {
	out, err := env.run(ctx, c, "read /etc/os-release", cmdPlain(OpOSRelease), runOpts{})
	if err != nil {
		return f, err
	}
	f.OS = parseOS(out)
	if out, err = env.run(ctx, c, "read the architecture", cmdPlain(OpArch), runOpts{}); err != nil {
		return f, err
	}
	f.Arch = parseArch(out)
	env.info("Operating system %s, architecture %s", cmp.Or(f.OS, "unknown"), cmp.Or(f.Arch, "unknown"))
	if !osAllowed(f.OS, req.OS) {
		return f, fmt.Errorf("unsupported operating system %s: the template supports %s", cmp.Or(f.OS, "unknown"), strings.Join(req.OS, ", "))
	}
	if len(req.Arch) > 0 && !slices.Contains(req.Arch, f.Arch) {
		return f, fmt.Errorf("unsupported architecture %s: the template supports %s", cmp.Or(f.Arch, "unknown"), strings.Join(req.Arch, ", "))
	}
	if out, err = env.run(ctx, c, "list listening ports", cmdPlain(OpListeners), runOpts{}); err != nil {
		return f, err
	}
	f.Listeners = parseListeners(out)
	for _, p := range ports {
		if p.Proto == "tcp" {
			if i := slices.IndexFunc(f.Listeners, func(l Listener) bool { return l.Port == p.Number }); i >= 0 {
				return f, fmt.Errorf("port %d is in use by %s", p.Number, f.Listeners[i].Describe())
			}
		}
	}
	return f, nil
}
func InstallAccess(ctx context.Context, env Env, root Conn, keys []string) error {
	if err := runOp(ctx, env, root, "Creating the "+DeployUser+" user", "create the "+DeployUser+" user", cmdScript(OpEnsureUser), 0, true); err != nil {
		return err
	}
	env.info("Installing passwordless sudo for %s", DeployUser)
	if _, err := env.run(ctx, root, "install sudoers", cmdScript(OpInstallSudoer), runOpts{stdin: SudoersLine, stream: true}); err != nil {
		return err
	}
	var lines []string
	for _, k := range keys {
		if k = strings.TrimSpace(k); k != "" && !slices.Contains(lines, k) {
			lines = append(lines, k)
		}
	}
	if len(lines) == 0 {
		return errors.New("no SSH key to install")
	}
	env.info("Installing %d SSH key(s) for %s", len(lines), DeployUser)
	_, err := env.run(ctx, root, "install SSH keys", cmdScript(OpInstallKeys), runOpts{stdin: strings.Join(lines, "\n") + "\n", stream: true})
	return err
}
func VerifyAccess(ctx context.Context, env Env, c Conn) error {
	if env.NoSudo {
		env.info("Key login as %s works; it is root, so no sudo is needed", env.login())
		return nil
	}
	if _, err := env.run(ctx, c, "sudo -n true", cmdPlain(OpSudoCheck), runOpts{}); err != nil {
		return err
	}
	env.info("Key login as %s works and sudo needs no password", env.login())
	return nil
}
func installApt(ctx context.Context, env Env, c Conn) error {
	return runOp(ctx, env, c, "Installing prerequisites (curl, ca-certificates, openssl, ufw)", "install prerequisites", cmdScript(OpApt), 10*time.Minute, true)
}
func BaseBootstrap(ctx context.Context, env Env, c Conn, reconnect Reconnect, sshPort int, ports []manifest.Port) error {
	if err := hardenSSH(ctx, env, c, reconnect); err != nil {
		return err
	}
	if _, err := env.run(ctx, c, "silence the login banner", cmdPlain(OpHushlogin), runOpts{}); err != nil {
		return err
	}
	if err := installApt(ctx, env, c); err != nil {
		return err
	}
	if out, err := env.run(ctx, c, "turn on TCP BBR", cmdScript(OpBBR), runOpts{}); err != nil {
		return err
	} else if cc := strings.TrimSpace(out); cc != "bbr" {
		env.warn("The kernel has no TCP BBR: TCP stays on %s", cmp.Or(cc, "unknown"))
	} else {
		env.info("TCP congestion control: bbr")
	}
	if err := ensureDocker(ctx, env, c); err != nil {
		return err
	}
	allow := []string{strconv.Itoa(sshPort) + "/tcp"}
	for _, p := range ports {
		allow = append(allow, fmt.Sprintf("%d/%s", p.Number, p.Proto))
	}
	return runOp(ctx, env, c, fmt.Sprintf("Firewall: allowing %v", allow), "configure the firewall", cmdScript(OpFirewall, allow...), 0, true)
}
func MinimalBootstrap(ctx context.Context, env Env, c Conn) error {
	if err := installApt(ctx, env, c); err != nil {
		return err
	}
	return ensureDocker(ctx, env, c)
}
func hardenSSH(ctx context.Context, env Env, c Conn, reconnect Reconnect) error {
	env.info("Turning off password and root login over SSH")
	if _, err := env.run(ctx, c, "write the sshd drop-in", cmdScript(OpSSHDDropin), runOpts{stdin: SSHDDropin}); err != nil {
		return err
	}
	_, err := env.run(ctx, c, "reload sshd", cmdScript(OpSSHDReload), runOpts{stream: true})
	if err == nil {
		if fresh, rerr := reconnect(ctx); rerr != nil {
			err = rerr
		} else {
			err = VerifyAccess(ctx, env, fresh)
			if cl, ok := fresh.(interface{ Close() error }); ok {
				_ = cl.Close()
			}
		}
	}
	if err == nil {
		return nil
	}
	env.warn("The SSH change broke key login (%v): reverting", err)
	if _, rerr := env.run(context.WithoutCancel(ctx), c, "revert the sshd change", cmdScript(OpSSHDRollback), runOpts{stream: true}); rerr != nil {
		return errors.Join(fmt.Errorf("SSH hardening broke key login and could not be reverted: %w", rerr), err)
	}
	return fmt.Errorf("SSH hardening broke key login and was reverted: %w", err)
}
func ensureDocker(ctx context.Context, env Env, c Conn) error {
	if _, err := env.run(ctx, c, "check Docker", cmdPlain(OpDockerCheck), runOpts{}); err == nil {
		env.info("Docker already installed, skipped")
		return nil
	} else if !isExit(err) {
		return err
	}
	if err := runOp(ctx, env, c, "Installing Docker", "install Docker", cmdScript(OpDockerInstall), 10*time.Minute, true); err != nil {
		return err
	}
	if _, err := env.run(ctx, c, "check Docker", cmdPlain(OpDockerCheck), runOpts{}); err != nil {
		return fmt.Errorf("docker is not usable after its installation: %w", err)
	}
	return nil
}

// --- upload, stack ops & steps

func safeRel(p string) bool {
	return p != "" && !strings.HasPrefix(p, "/") && !strings.Contains(p, "\\") && path.Clean(p) == p &&
		!slices.ContainsFunc(strings.Split(p, "/"), func(s string) bool { return s == ".." || s == "." || s == "" })
}
func stackDirOK(dir string) bool {
	return strings.HasPrefix(dir, "/") && path.Clean(dir) == dir && len(strings.Split(strings.Trim(dir, "/"), "/")) >= 2
}
func UploadFiles(ctx context.Context, env Env, c Conn, dir string, files []File, previous []string) (removed []string, err error) {
	if !strings.HasPrefix(dir, "/") || path.Clean(dir) != dir {
		return nil, fmt.Errorf("the stack directory %q is not a clean absolute path", dir)
	}
	dirs, keep := map[string]bool{dir: true}, map[string]bool{}
	for _, f := range files {
		if !safeRel(f.Path) {
			return nil, fmt.Errorf("refusing to upload %q: not a plain relative path", f.Path)
		}
		keep[f.Path] = true
		for d := path.Dir(f.Path); d != "."; d = path.Dir(d) {
			dirs[path.Join(dir, d)] = true
		}
	}
	if _, err := env.run(ctx, c, "create directories", plain(true, append([]string{"install", "-d", "-o", env.login(), "-m", "755", "--"}, slices.Sorted(maps.Keys(dirs))...)...), runOpts{}); err != nil {
		return nil, err
	}
	for _, f := range files {
		if err := c.Upload(ctx, path.Join(dir, f.Path), f.Content, f.Mode, sshx.TransferOptions{}); err != nil {
			return nil, fmt.Errorf("upload %s: %w", f.Path, err)
		}
		env.info("Uploaded %s (%04o)", f.Path, f.Mode.Perm())
	}
	for _, p := range previous {
		if !keep[p] {
			if !safeRel(p) {
				return nil, fmt.Errorf("refusing to remove %q: not a plain relative path", p)
			}
			removed = append(removed, p)
		}
	}
	if len(removed) > 0 {
		slices.Sort(removed)
		gone := make([]string, len(removed))
		for i, p := range removed {
			gone[i] = path.Join(dir, p)
		}
		if _, err := env.run(ctx, c, "remove old files", plain(true, append([]string{"rm", "-f", "--"}, gone...)...), runOpts{}); err != nil {
			return nil, err
		}
		for _, p := range removed {
			env.info("Removed %s (not in this version)", p)
		}
	}
	return removed, nil
}
func RestartStack(ctx context.Context, env Env, c Conn, dir string) error {
	return runOp(ctx, env, c, "Restarting the stack", "docker compose restart", cmdCompose(dir, "restart"), composeTimeout, true)
}

// Compose writes layer progress to stderr, which the job log treats as warnings.
// Both pull and up can download images.
func PullImages(ctx context.Context, env Env, c Conn, dir string) error {
	return runOp(ctx, env, c, "Pulling images", "docker compose pull", cmdCompose(dir, "pull", "--quiet"), composeTimeout, true)
}
func StartStack(ctx context.Context, env Env, c Conn, dir string) error {
	return runOp(ctx, env, c, "Starting the stack", "docker compose up", cmdCompose(dir, "up", "-d", "--remove-orphans", "--quiet-pull"), composeTimeout, true)
}
func ServiceLogs(ctx context.Context, env Env, c Conn, dir, svc string) error {
	return runOp(ctx, env, c, "Last 200 lines of "+svc, "docker compose logs "+svc, cmdCompose(dir, "logs", "--no-color", "--tail", "200", svc), 2*time.Minute, true)
}
func Reboot(ctx context.Context, env Env, c Conn) error {
	err := runOp(ctx, env, c, "Rebooting", "reboot", cmdPlain(OpReboot), 30*time.Second, false)
	if err == nil || isExit(err) {
		return err
	}
	env.info("The connection ended (%v), as expected", err)
	return nil
}
func BootID(ctx context.Context, env Env, c Conn) (string, error) {
	out, err := env.run(ctx, c, "read the boot id", cmdPlain(OpBootID), runOpts{timeout: 30 * time.Second})
	return strings.TrimSpace(out), err
}
func RemoveStack(ctx context.Context, env Env, c Conn, dir string) error {
	if !stackDirOK(dir) {
		return fmt.Errorf("refusing to delete %q: not an absolute path at least two levels deep", dir)
	}
	return runOp(ctx, env, c, "Deleting "+dir, "rm -rf "+dir, plain(true, "rm", "-rf", "--", dir), time.Minute, false)
}

func decodeComposeJSON[T any](out string) (items []T, err error) {
	if out = strings.TrimSpace(out); strings.HasPrefix(out, "[") {
		err = json.Unmarshal([]byte(out), &items)
		return items, err
	}
	for line := range strings.SplitSeq(out, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			var it T
			if err := json.Unmarshal([]byte(line), &it); err != nil {
				return nil, err
			}
			items = append(items, it)
		}
	}
	return items, nil
}
func composeJSON[T any](ctx context.Context, env Env, c Conn, what, cmd string) ([]T, error) {
	out, err := env.run(ctx, c, what, cmd, runOpts{})
	if err != nil {
		return nil, err
	}
	items, err := decodeComposeJSON[T](out)
	if err != nil {
		return nil, fmt.Errorf("cannot read %s: %w", what, err)
	}
	return items, nil
}
func ComposeServices(ctx context.Context, env Env, c Conn, dir string) ([]string, error) {
	items, err := composeJSON[struct{ Service, Name string }](ctx, env, c, "docker compose ps", cmdCompose(dir, "ps", "--all", "--format", "json"))
	seen := map[string]bool{}
	for _, it := range items {
		if n := cmp.Or(it.Service, it.Name); n != "" {
			seen[n] = true
		}
	}
	return slices.Sorted(maps.Keys(seen)), err
}
func (i Image) Name() string {
	if i.Tag == "" {
		return i.Repository
	}
	return i.Repository + ":" + i.Tag
}
func ComposeImages(ctx context.Context, env Env, c Conn, dir string) (map[string]Image, error) {
	items, err := composeJSON[Image](ctx, env, c, "docker compose images", cmdCompose(dir, "images", "--format", "json"))
	m := make(map[string]Image, len(items))
	for _, it := range items {
		m[it.Container] = it
	}
	return m, err
}
func ChangedImages(before, after map[string]Image) []string {
	seen := map[string]bool{}
	for k, a := range after {
		if b, ok := before[k]; !ok || b.ID != a.ID {
			seen[a.Name()] = true
		}
	}
	if len(seen) == 0 {
		return []string{}
	}
	return slices.Sorted(maps.Keys(seen))
}

func RunStep(ctx context.Context, env Env, c Conn, dir string, st manifest.Step) error {
	switch st.Kind {
	case "run":
		cmd, _ := st.Args["run"].(string)
		return runOp(ctx, env, c, "Running "+cmd, "run "+firstWord(cmd), cmdRun(dir, cmd), durationArg(st.Args, "timeout", defaultRunTimeout), true)
	case "compose-up":
		if pull, _ := st.Args["pull"].(bool); pull {
			if err := PullImages(ctx, env, c, dir); err != nil {
				return err
			}
		}
		return StartStack(ctx, env, c, dir)
	case "compose-down":
		sub := []string{"down"}
		if volumes, _ := st.Args["volumes"].(bool); volumes {
			sub = append(sub, "-v")
		}
		return runOp(ctx, env, c, "Stopping the stack", "docker compose down", cmdCompose(dir, sub...), composeTimeout, true)
	case "wait-http":
		return waitHTTP(ctx, env, c, st)
	}
	return fmt.Errorf("unknown step kind %q", st.Kind)
}
func firstWord(s string) string {
	if f := strings.Fields(s); len(f) > 0 {
		return f[0]
	}
	return s
}
func durationArg(args map[string]any, key string, def time.Duration) time.Duration {
	if s, ok := args[key].(string); ok {
		if d, err := time.ParseDuration(s); err == nil && d > 0 {
			return d
		}
	}
	return def
}
func statusArg(args map[string]any) int {
	if v, ok := args["status"]; ok {
		if n, err := strconv.Atoi(fmt.Sprint(v)); err == nil {
			return n
		}
	}
	return 200
}
func waitHTTP(ctx context.Context, env Env, c Conn, st manifest.Step) error {
	u, _ := st.Args["url"].(string)
	resolve, _ := st.Args["resolve"].(string)
	want, timeout := statusArg(st.Args), durationArg(st.Args, "timeout", defaultWaitTimeout)
	cmd, err := cmdHTTP(u, resolve)
	if err != nil {
		return err
	}
	env.info("Waiting for %s to answer %d (up to %s)", u, want, timeout)
	for deadline, last := time.Now().Add(timeout), ""; ; {
		out, err := env.run(ctx, c, "request "+u, cmd, runOpts{})
		code := strings.TrimSpace(out)
		switch {
		case err != nil:
			if ctx.Err() != nil {
				return ctx.Err()
			}
			code = "no answer (" + err.Error() + ")"
		case code == strconv.Itoa(want):
			env.info("%s answered %d", u, want)
			return nil
		case code == "000":
			code = "no answer"
		}
		if code != last {
			env.info("%s: %s", u, code)
			last = code
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("%s did not answer %d within %s (last: %s)", u, want, timeout, last)
		}
		if err := env.sleep(ctx, env.poll()); err != nil {
			return err
		}
	}
}

// --- self-checks & stats

func SelfCheck(ctx context.Context, env Env, c Conn, dir string, checks []manifest.Check, th Thresholds) (out []CheckResult, err error) {
	if th.Now == nil {
		th.Now = time.Now
	}
	for _, ch := range checks {
		r, err := runCheck(ctx, env, c, dir, ch, th)
		if err != nil {
			return out, err
		}
		out = append(out, r)
	}
	return out, nil
}
func SelfCheckReport(ctx context.Context, env Env, c Conn, dir string, checks []manifest.Check, th Thresholds) error {
	results, err := SelfCheck(ctx, env, c, dir, checks, th)
	if err != nil {
		return err
	}
	var bad []string
	for _, res := range results {
		if res.Pass {
			env.info("Check %s passed: %s", res.Kind, res.Message)
		} else {
			if env.Log != nil {
				env.Log.Error("Check %s failed: %s", res.Kind, res.Message)
			}
			bad = append(bad, res.Kind+": "+res.Message)
		}
	}
	if len(bad) > 0 {
		return fmt.Errorf("the self-check failed: %s", strings.Join(bad, "; "))
	}
	return nil
}
func runCheck(ctx context.Context, env Env, c Conn, dir string, ch manifest.Check, th Thresholds) (r CheckResult, err error) {
	r.Kind = ch.Kind
	run := func(what, cmd string, o runOpts) (string, bool) {
		out, rerr := env.run(ctx, c, what, cmd, o)
		if rerr == nil {
			return out, true
		}
		if isExit(rerr) {
			r.Message = rerr.Error()
		} else {
			err = rerr
		}
		return "", false
	}
	switch ch.Kind {
	case "compose-running":
		if out, ok := run("docker compose ps", cmdCompose(dir, "ps", "--all", "--format", "json"), runOpts{}); ok {
			if items, perr := decodeComposeJSON[struct{ Service, Name, State, Health string }](out); perr != nil {
				r.Message = "cannot read docker compose ps: " + perr.Error()
			} else if len(items) == 0 {
				r.Message = "no containers are running"
			} else {
				var bad []string
				for _, it := range items {
					if it.State != "running" {
						bad = append(bad, cmp.Or(it.Service, it.Name)+": "+it.State)
					} else if it.Health != "" && it.Health != "healthy" {
						bad = append(bad, cmp.Or(it.Service, it.Name)+": "+it.Health)
					}
				}
				if r.Pass = len(bad) == 0; r.Pass {
					r.Message = fmt.Sprintf("%d containers running", len(items))
				} else {
					r.Message = strings.Join(bad, ", ")
				}
			}
		}
	case "http-local":
		u, _ := ch.Args["url"].(string)
		want := statusArg(ch.Args)
		cmd, cerr := cmdHTTP(u, "127.0.0.1")
		if cerr != nil {
			r.Message = cerr.Error()
			return r, nil
		}
		out, rerr := env.run(ctx, c, "request "+u, cmd, runOpts{})
		if rerr != nil && !isExit(rerr) {
			return r, rerr
		}
		if code := strings.TrimSpace(out); code == strconv.Itoa(want) {
			r.Pass, r.Message = true, u+" answered "+code
		} else {
			if code == "" || code == "000" {
				code = "no answer"
			}
			r.Message = fmt.Sprintf("%s answered %s, expected %d", u, code, want)
		}
	case "cert-expiry":
		file, _ := ch.Args["file"].(string)
		if !strings.HasPrefix(file, "/") {
			file = path.Join(dir, file)
		}
		res, rerr := c.Run(ctx, env.elevated(cmdScript(OpCertExpiry, file)), sshx.RunOptions{})
		if rerr != nil {
			return r, rerr
		}
		switch res.ExitCode {
		case 3:
			r.Message = "the certificate " + file + " is missing"
		case 0:
			raw := strings.TrimSpace(string(res.Stdout))
			_, v, ok := strings.Cut(raw, "notAfter=")
			end, perr := time.Parse("Jan _2 15:04:05 2006 MST", strings.TrimSpace(v))
			if !ok || perr != nil {
				r.Message = fmt.Sprintf("cannot read the certificate's end date from %q", raw)
			} else if left := end.Sub(th.Now()); left <= 0 {
				r.DaysLeft, r.HasDaysLeft, r.Message = int(left.Hours()/24), true, "the certificate expired on "+end.Format("2006-01-02")
			} else if r.DaysLeft, r.HasDaysLeft, r.Pass = int(left.Hours()/24), true, true; r.DaysLeft < th.CertWarnDays {
				r.ExpiringDays, r.Message = r.DaysLeft, fmt.Sprintf("the certificate expires in %d days", r.DaysLeft)
			} else {
				r.Message = fmt.Sprintf("the certificate is valid for %d more days", r.DaysLeft)
			}
		default:
			r.Message = "cannot read the certificate: " + tailLines(3, res.Stderr, res.Stdout)
		}
	case "disk-free":
		if out, ok := run("df", cmdPlain(OpDisk), runOpts{}); ok {
			if lines := strings.Split(strings.TrimSpace(out), "\n"); len(lines) >= 2 {
				if f := strings.Fields(lines[len(lines)-1]); len(f) >= 4 {
					used, e1 := strconv.ParseFloat(f[2], 64)
					avail, e2 := strconv.ParseFloat(f[3], 64)
					if e1 == nil && e2 == nil && used+avail > 0 {
						if free := avail / (used + avail) * 100; free < th.DiskFailPct {
							r.FreePct, r.Message = free, fmt.Sprintf("only %.0f%% of the disk is free", free)
						} else {
							r.FreePct, r.Pass, r.Low, r.Message = free, true, free < th.DiskWarnPct, fmt.Sprintf("%.0f%% of the disk is free", free)
						}
						return r, nil
					}
				}
			}
			r.Message = "cannot read df output"
		}
	case "run":
		cmd, _ := ch.Args["run"].(string)
		if _, ok := run("run "+firstWord(cmd), cmdRun(dir, cmd), runOpts{timeout: durationArg(ch.Args, "timeout", defaultRunTimeout)}); ok {
			r.Pass, r.Message = true, cmd+" exited 0"
		}
	default:
		r.Message = "unknown check " + ch.Kind
	}
	return r, err
}

func Stats(ctx context.Context, env Env, c Conn, dir string) (StatsReading, error) {
	out, err := env.run(ctx, c, "read stats", cmdScript(OpStats, dir), runOpts{})
	if err != nil {
		return StatsReading{}, err
	}
	return parseStats(out)
}
func parseStats(out string) (r StatsReading, err error) {
	sec, cur := map[string][]string{}, ""
	for line := range strings.SplitSeq(out, "\n") {
		if line = strings.TrimRight(line, "\r"); strings.HasPrefix(line, "##") {
			cur, sec[line[2:]] = line[2:], nil
		} else if cur != "" && strings.TrimSpace(line) != "" {
			sec[cur] = append(sec[cur], line)
		}
	}
	for _, req := range []string{"loadavg", "stat", "meminfo", "df", "netdev", "uptime"} {
		if len(sec[req]) == 0 {
			return r, fmt.Errorf("stats: no %s section", req)
		}
	}
	for name, dst := range map[string]*float64{"loadavg": &r.Load1, "uptime": &r.Uptime} {
		if f := strings.Fields(sec[name][0]); len(f) > 0 {
			if *dst, err = strconv.ParseFloat(f[0], 64); err != nil {
				return r, fmt.Errorf("stats: %s: %w", name, err)
			}
		}
	}
	f := strings.Fields(sec["stat"][0])
	if len(f) < 5 || f[0] != "cpu" {
		return r, errors.New("stats: cannot read /proc/stat")
	}
	var total, idle uint64
	for i, w := range f[1:min(len(f), 9)] {
		n, err := strconv.ParseUint(w, 10, 64)
		if err != nil {
			return r, fmt.Errorf("stats: /proc/stat: %w", err)
		}
		total += n
		if i == 3 || i == 4 {
			idle += n
		}
	}
	r.CPUTotal, r.CPUBusy = total, total-idle
	var avail int64
	memDst := map[string]*int64{"MemTotal:": &r.MemTotal, "MemAvailable:": &avail}
	for _, line := range sec["meminfo"] {
		if f := strings.Fields(line); len(f) >= 2 && memDst[f[0]] != nil {
			if kb, err := strconv.ParseInt(f[1], 10, 64); err == nil {
				*memDst[f[0]] = kb * 1024
			}
		}
	}
	if r.MemTotal == 0 {
		return r, errors.New("stats: cannot read /proc/meminfo")
	}
	r.MemUsed = r.MemTotal - avail
	df := strings.Fields(sec["df"][len(sec["df"])-1])
	var e1, e2 error
	if len(df) >= 4 {
		r.DiskTotal, e1 = strconv.ParseInt(df[1], 10, 64)
		r.DiskUsed, e2 = strconv.ParseInt(df[2], 10, 64)
	}
	if len(df) < 4 || e1 != nil || e2 != nil {
		return r, errors.New("stats: cannot read df")
	}
	if len(sec["route"]) > 0 {
		if rf := strings.Fields(sec["route"][0]); len(rf) > 0 {
			if i := slices.Index(rf, "dev"); i >= 0 && i+1 < len(rf) {
				r.Iface = rf[i+1]
			}
		}
	}
	for _, line := range sec["netdev"] {
		if name, rest, ok := strings.Cut(line, ":"); ok && r.Iface != "" && strings.TrimSpace(name) == r.Iface {
			nf := strings.Fields(rest)
			if len(nf) < 9 {
				return r, errors.New("stats: cannot read /proc/net/dev")
			}
			r.RXBytes, _ = strconv.ParseUint(nf[0], 10, 64)
			r.TXBytes, _ = strconv.ParseUint(nf[8], 10, 64)
		}
	}
	for _, line := range sec["docker"] {
		if p := strings.SplitN(line, "|", 4); len(p) == 4 {
			r.Containers = append(r.Containers, Container{strings.TrimPrefix(p[0], "/"), p[1], mustAtoi(p[2]), p[3]})
		}
	}
	return r, nil
}
