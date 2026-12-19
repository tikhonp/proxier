// Package remote builds, parses, and executes all SSH commands on managed servers.
package remote

import (
	"errors"
	"net/url"
	"slices"
	"strconv"
	"strings"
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

	DeployUser     = "proxier"
	SudoersLine    = DeployUser + " ALL=(ALL) NOPASSWD:ALL\n"
	SSHDDropinPath = "/etc/ssh/sshd_config.d/00-proxier.conf"
	SSHDDropin     = "PasswordAuthentication no\nKbdInteractiveAuthentication no\nPermitRootLogin no\n"
	BBRConfPath    = "/etc/sysctl.d/90-proxier-bbr.conf"
	aptLock        = "-o DPkg::Lock::Timeout=300"
)

type Call struct {
	Op   Op
	Args []string
	Sudo bool
}

func safe(r rune) bool {
	return (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || strings.ContainsRune("@%+=:,./_-", r)
}

func Quote(s string) string {
	if s != "" && !strings.ContainsFunc(s, func(r rune) bool { return !safe(r) }) {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func Join(words ...string) string {
	q := make([]string, len(words))
	for i, w := range words {
		q[i] = Quote(w)
	}
	return strings.Join(q, " ")
}

func Split(cmd string) (words []string, err error) {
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
			case safe(rune(cmd[i])):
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
	return Join(words...)
}
func script(sudo bool, body string, tag Op, args ...string) string {
	return plain(sudo, append([]string{"sh", "-c", body, string(tag)}, args...)...)
}
func composeCmd(dir string, sub ...string) string {
	return plain(true, append([]string{"docker", "compose", "--project-directory", dir}, sub...)...)
}

func CmdOSRelease() string   { return "cat /etc/os-release" }
func CmdArch() string        { return "uname -m" }
func CmdListeners() string   { return "ss -ltnpH" }
func CmdSudoCheck() string   { return plain(true, "true") }
func CmdHushlogin() string   { return plain(false, "touch", ".hushlogin") }
func CmdDockerCheck() string { return plain(true, "docker", "compose", "version") }
func CmdReboot() string      { return plain(true, "systemctl", "reboot") }
func CmdBootID() string      { return "cat /proc/sys/kernel/random/boot_id" }
func CmdDisk() string        { return plain(false, "df", "-P", "/") }
func CmdEnsureUser() string {
	return script(false, `if ! id -u `+DeployUser+` >/dev/null 2>&1; then useradd -m -s /bin/bash `+DeployUser+` && passwd -l `+DeployUser+` >/dev/null; fi`, OpEnsureUser)
}
func CmdInstallSudoers() string {
	return script(false, `set -e; if ! command -v visudo >/dev/null 2>&1; then export DEBIAN_FRONTEND=noninteractive; apt-get `+aptLock+` update && apt-get `+aptLock+` install -y sudo; fi; tmp=$(mktemp); trap 'rm -f "$tmp"' EXIT; cat > "$tmp"; visudo -cf "$tmp"; install -m 0440 -o root -g root "$tmp" /etc/sudoers.d/`+DeployUser, OpInstallSudoer)
}
func CmdInstallKeys() string {
	return script(false, `set -e; home=$(getent passwd `+DeployUser+` | cut -d: -f6); install -d -m 700 -o `+DeployUser+` -g `+DeployUser+` "$home/.ssh"; f="$home/.ssh/authorized_keys"; touch "$f"; if [ -s "$f" ] && [ -n "$(tail -c1 "$f")" ]; then echo >> "$f"; fi; while IFS= read -r line; do [ -n "$line" ] || continue; grep -qxF -- "$line" "$f" || printf '%s\n' "$line" >> "$f"; done; chown `+DeployUser+`:`+DeployUser+` "$f"; chmod 600 "$f"`, OpInstallKeys)
}
func CmdSSHDDropin() string {
	return script(true, `install -d -m 755 /etc/ssh/sshd_config.d && cat > `+SSHDDropinPath, OpSSHDDropin)
}
func CmdSSHDReload() string {
	return script(true, `/usr/sbin/sshd -t && { systemctl reload ssh || systemctl reload sshd; }`, OpSSHDReload)
}
func CmdSSHDRollback() string {
	return script(true, `rm -f `+SSHDDropinPath+`; systemctl reload ssh || systemctl reload sshd`, OpSSHDRollback)
}
func CmdApt() string {
	return script(true, `export DEBIAN_FRONTEND=noninteractive NEEDRESTART_MODE=a; apt-get `+aptLock+` update && apt-get `+aptLock+` install -y curl ca-certificates openssl ufw`, OpApt)
}
func CmdBBR() string {
	return script(true, `if sysctl -w net.ipv4.tcp_congestion_control=bbr >/dev/null 2>&1; then sysctl -w net.core.default_qdisc=fq >/dev/null 2>&1 || true; printf 'net.core.default_qdisc = fq\nnet.ipv4.tcp_congestion_control = bbr\n' > `+BBRConfPath+`; else rm -f `+BBRConfPath+`; fi; cat /proc/sys/net/ipv4/tcp_congestion_control`, OpBBR)
}
func CmdDockerInstall() string {
	return script(true, `curl -fsSL https://get.docker.com | sh`, OpDockerInstall)
}
func CmdFirewall(ports []string) string {
	return script(true, `set -e; ufw --force reset; ufw default deny incoming; ufw default allow outgoing; for p in "$@"; do ufw allow "$p"; done; ufw --force enable`, OpFirewall, ports...)
}
func CmdPrepareDirs(user string, dirs []string) string {
	return plain(true, append([]string{"install", "-d", "-o", user, "-m", "755", "--"}, dirs...)...)
}
func CmdRemove(paths []string) string {
	return plain(true, append([]string{"rm", "-f", "--"}, paths...)...)
}
func CmdRemoveDir(dir string) string { return plain(true, "rm", "-rf", "--", dir) }
func CmdRun(dir, command string) string {
	return plain(true, "sh", "-c", "cd "+Quote(dir)+" && "+command)
}
func CmdComposePull(dir string) string    { return composeCmd(dir, "pull") }
func CmdComposeUp(dir string) string      { return composeCmd(dir, "up", "-d", "--remove-orphans") }
func CmdComposePS(dir string) string      { return composeCmd(dir, "ps", "--all", "--format", "json") }
func CmdComposeRestart(dir string) string { return composeCmd(dir, "restart") }
func CmdComposeImages(dir string) string  { return composeCmd(dir, "images", "--format", "json") }
func CmdComposeLogs(dir, svc string) string {
	return composeCmd(dir, "logs", "--no-color", "--tail", "200", svc)
}
func CmdComposeDown(dir string, volumes bool) string {
	if volumes {
		return composeCmd(dir, "down", "-v")
	}
	return composeCmd(dir, "down")
}
func CmdCertExpiry(path string) string {
	return script(true, `test -s "$1" || { echo missing >&2; exit 3; }; openssl x509 -enddate -noout -in "$1"`, OpCertExpiry, path)
}
func CmdStats(dir string) string {
	return script(true, `echo '##loadavg'; cat /proc/loadavg; echo '##stat'; head -n1 /proc/stat; echo '##meminfo'; grep -E '^(MemTotal|MemAvailable):' /proc/meminfo; echo '##df'; df -P -B1 /; echo '##route'; ip route show default; echo '##netdev'; cat /proc/net/dev; echo '##uptime'; cat /proc/uptime; echo '##docker'; ids=$(docker ps -aq --filter "label=com.docker.compose.project.working_dir=$1" 2>/dev/null); [ -z "$ids" ] || docker inspect --format '{{.Name}}|{{.State.Status}}|{{.RestartCount}}|{{.Config.Image}}' $ids 2>/dev/null; true`, OpStats, dir)
}

func CmdHTTP(rawURL, resolve string) (string, error) {
	words := []string{"curl", "-sk", "-o", "/dev/null", "-w", "%{http_code}", "--max-time", "10"}
	if resolve != "" {
		u, err := url.Parse(rawURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") {
			return "", errors.New("remote: only http and https URLs: " + rawURL)
		}
		if u.Hostname() == "" {
			return "", errors.New("remote: no host in " + rawURL)
		}
		port := u.Port()
		if port == "" {
			port = map[string]string{"http": "80", "https": "443"}[u.Scheme]
		}
		words = append(words, "--resolve", u.Hostname()+":"+port+":"+resolve)
	}
	return plain(false, append(words, "--", rawURL)...), nil
}

var (
	fixedCmds = []struct {
		sudo  int
		exact bool
		words []string
		op    Op
	}{
		{0, true, []string{"cat", "/etc/os-release"}, OpOSRelease},
		{0, true, []string{"uname", "-m"}, OpArch},
		{0, true, []string{"cat", "/proc/sys/kernel/random/boot_id"}, OpBootID},
		{0, true, []string{"ss", "-ltnpH"}, OpListeners},
		{1, true, []string{"true"}, OpSudoCheck},
		{-1, false, []string{"touch", ".hushlogin"}, OpHushlogin},
		{-1, false, []string{"df", "-P", "/"}, OpDisk},
		{1, true, []string{"systemctl", "reboot"}, OpReboot},
		{-1, false, []string{"docker", "compose", "version"}, OpDockerCheck},
	}
	composeOps = map[string]Op{"pull": OpComposePull, "up": OpComposeUp, "ps": OpComposePS, "restart": OpComposeRestart, "images": OpComposeImages}
)

func Parse(cmd string) (Call, bool) {
	words, err := Split(cmd)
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

	for _, fc := range fixedCmds {
		if (fc.sudo == 0 && c.Sudo) || (fc.sudo == 1 && !c.Sudo) {
			continue
		}
		if fc.exact && slices.Equal(words, fc.words) || !fc.exact && has(fc.words...) {
			return ret(fc.op)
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
			if parts, err := Split(dir); err == nil && len(parts) == 1 {
				return ret(OpRun, parts[0], command)
			}
		}
	case has("sh", "-c") && len(words) >= 4:
		return ret(Op(words[3]), words[4:]...)
	}
	return Call{}, false
}
