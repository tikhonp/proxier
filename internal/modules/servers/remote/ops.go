package remote

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/tikhonp/proxier/internal/modules/servers/manifest"
	"github.com/tikhonp/proxier/internal/platform/sshx"
)

const (
	defaultRunTimeout  = 10 * time.Minute
	defaultWaitTimeout = 2 * time.Minute
	composeTimeout     = 10 * time.Minute
)

type Facts struct {
	OS, Arch  string
	Listeners []Listener
}

func Preflight(ctx context.Context, env Env, c Conn, req manifest.Requires, ports []manifest.Port) (f Facts, err error) {
	out, err := env.run(ctx, c, "read /etc/os-release", CmdOSRelease(), RunOpts{})
	if err != nil {
		return f, err
	}
	f.OS = ParseOS(out)
	if out, err = env.run(ctx, c, "read the architecture", CmdArch(), RunOpts{}); err != nil {
		return f, err
	}
	f.Arch = ParseArch(out)
	env.info("Operating system %s, architecture %s", cmp.Or(f.OS, "unknown"), cmp.Or(f.Arch, "unknown"))
	if !OSAllowed(f.OS, req.OS) {
		return f, fmt.Errorf("unsupported operating system %s: the template supports %s", cmp.Or(f.OS, "unknown"), strings.Join(req.OS, ", "))
	}
	if len(req.Arch) > 0 && !slices.Contains(req.Arch, f.Arch) {
		return f, fmt.Errorf("unsupported architecture %s: the template supports %s", cmp.Or(f.Arch, "unknown"), strings.Join(req.Arch, ", "))
	}
	if out, err = env.run(ctx, c, "list listening ports", CmdListeners(), RunOpts{}); err != nil {
		return f, err
	}
	f.Listeners = ParseListeners(out)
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
	if err := runOp(ctx, env, root, "Creating the "+DeployUser+" user", "create the "+DeployUser+" user", CmdEnsureUser(), 0, true); err != nil {
		return err
	}
	env.info("Installing passwordless sudo for %s", DeployUser)
	if _, err := env.run(ctx, root, "install sudoers", CmdInstallSudoers(), RunOpts{Stdin: SudoersLine, Stream: true}); err != nil {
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
	_, err := env.run(ctx, root, "install SSH keys", CmdInstallKeys(), RunOpts{Stdin: strings.Join(lines, "\n") + "\n", Stream: true})
	return err
}

func VerifyAccess(ctx context.Context, env Env, c Conn) error {
	if env.NoSudo {
		env.info("Key login as %s works; it is root, so no sudo is needed", env.login())
		return nil
	}
	if _, err := env.run(ctx, c, "sudo -n true", CmdSudoCheck(), RunOpts{}); err != nil {
		return err
	}
	env.info("Key login as %s works and sudo needs no password", env.login())
	return nil
}

type Reconnect func(ctx context.Context) (Conn, error)

func BaseBootstrap(ctx context.Context, env Env, c Conn, reconnect Reconnect, sshPort int, ports []manifest.Port) error {
	for _, step := range []func() error{
		func() error { return hardenSSH(ctx, env, c, reconnect) },
		func() error {
			_, err := env.run(ctx, c, "silence the login banner", CmdHushlogin(), RunOpts{})
			return err
		},
		func() error { return prerequisites(ctx, env, c) },
		func() error { return ensureBBR(ctx, env, c) },
		func() error { return ensureDocker(ctx, env, c) },
	} {
		if err := step(); err != nil {
			return err
		}
	}
	allow := []string{strconv.Itoa(sshPort) + "/tcp"}
	for _, p := range ports {
		allow = append(allow, fmt.Sprintf("%d/%s", p.Number, p.Proto))
	}
	return runOp(ctx, env, c, fmt.Sprintf("Firewall: allowing %v", allow), "configure the firewall", CmdFirewall(allow), 0, true)
}

func MinimalBootstrap(ctx context.Context, env Env, c Conn) error {
	if err := prerequisites(ctx, env, c); err != nil {
		return err
	}
	return ensureDocker(ctx, env, c)
}

func prerequisites(ctx context.Context, env Env, c Conn) error {
	return runOp(ctx, env, c, "Installing prerequisites (curl, ca-certificates, openssl, ufw)", "install prerequisites", CmdApt(), 10*time.Minute, true)
}

func hardenSSH(ctx context.Context, env Env, c Conn, reconnect Reconnect) error {
	env.info("Turning off password and root login over SSH")
	if _, err := env.run(ctx, c, "write the sshd drop-in", CmdSSHDDropin(), RunOpts{Stdin: SSHDDropin}); err != nil {
		return err
	}
	_, err := env.run(ctx, c, "reload sshd", CmdSSHDReload(), RunOpts{Stream: true})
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
	if _, rerr := env.run(context.WithoutCancel(ctx), c, "revert the sshd change", CmdSSHDRollback(), RunOpts{Stream: true}); rerr != nil {
		return errors.Join(fmt.Errorf("SSH hardening broke key login and could not be reverted: %w", rerr), err)
	}
	return fmt.Errorf("SSH hardening broke key login and was reverted: %w", err)
}

func ensureBBR(ctx context.Context, env Env, c Conn) error {
	out, err := env.run(ctx, c, "turn on TCP BBR", CmdBBR(), RunOpts{})
	if err != nil {
		return err
	}
	if cc := strings.TrimSpace(out); cc != "bbr" {
		env.warn("The kernel has no TCP BBR: TCP stays on %s", cmp.Or(cc, "unknown"))
	} else {
		env.info("TCP congestion control: bbr")
	}
	return nil
}

func ensureDocker(ctx context.Context, env Env, c Conn) error {
	if _, err := env.run(ctx, c, "check Docker", CmdDockerCheck(), RunOpts{}); err == nil {
		env.info("Docker already installed, skipped")
		return nil
	} else if !isExit(err) {
		return err
	}
	if err := runOp(ctx, env, c, "Installing Docker", "install Docker", CmdDockerInstall(), 10*time.Minute, true); err != nil {
		return err
	}
	if _, err := env.run(ctx, c, "check Docker", CmdDockerCheck(), RunOpts{}); err != nil {
		return fmt.Errorf("docker is not usable after its installation: %w", err)
	}
	return nil
}

type File struct {
	Path    string
	Mode    fs.FileMode
	Content []byte
}

func safeRel(p string) bool {
	return p != "" && !strings.HasPrefix(p, "/") && !strings.Contains(p, "\\") && path.Clean(p) == p &&
		!slices.ContainsFunc(strings.Split(p, "/"), func(s string) bool { return s == ".." || s == "." || s == "" })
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
	if _, err := env.run(ctx, c, "create directories", CmdPrepareDirs(env.login(), slices.Sorted(maps.Keys(dirs))), RunOpts{}); err != nil {
		return nil, err
	}
	for _, f := range files {
		if err := c.Upload(ctx, path.Join(dir, f.Path), f.Content, f.Mode, sshx.TransferOptions{}); err != nil {
			return nil, fmt.Errorf("upload %s: %w", f.Path, err)
		}
		env.info("Uploaded %s (%04o)", f.Path, f.Mode.Perm())
	}
	var gone []string
	for _, p := range previous {
		if !keep[p] {
			if !safeRel(p) {
				return nil, fmt.Errorf("refusing to remove %q: not a plain relative path", p)
			}
			gone, removed = append(gone, path.Join(dir, p)), append(removed, p)
		}
	}
	if len(gone) > 0 {
		slices.Sort(gone)
		slices.Sort(removed)
		if _, err := env.run(ctx, c, "remove old files", CmdRemove(gone), RunOpts{}); err != nil {
			return nil, err
		}
		for _, p := range removed {
			env.info("Removed %s (not in this version)", p)
		}
	}
	return removed, nil
}

func RestartStack(ctx context.Context, env Env, c Conn, dir string) error {
	return runOp(ctx, env, c, "Restarting the stack", "docker compose restart", CmdComposeRestart(dir), composeTimeout, true)
}
func PullImages(ctx context.Context, env Env, c Conn, dir string) error {
	return runOp(ctx, env, c, "Pulling images", "docker compose pull", CmdComposePull(dir), composeTimeout, true)
}
func StartStack(ctx context.Context, env Env, c Conn, dir string) error {
	return runOp(ctx, env, c, "Starting the stack", "docker compose up", CmdComposeUp(dir), composeTimeout, true)
}
func ServiceLogs(ctx context.Context, env Env, c Conn, dir, service string) error {
	return runOp(ctx, env, c, "Last 200 lines of "+service, "docker compose logs "+service, CmdComposeLogs(dir, service), 2*time.Minute, true)
}
func Reboot(ctx context.Context, env Env, c Conn) error {
	err := runOp(ctx, env, c, "Rebooting", "reboot", CmdReboot(), 30*time.Second, false)
	if err == nil || isExit(err) {
		return err
	}
	env.info("The connection ended (%v), as expected", err)
	return nil
}
func BootID(ctx context.Context, env Env, c Conn) (string, error) {
	out, err := env.run(ctx, c, "read the boot id", CmdBootID(), RunOpts{Timeout: 30 * time.Second})
	return strings.TrimSpace(out), err
}

func composeJSON[T any](ctx context.Context, env Env, c Conn, what, cmd string) ([]T, error) {
	out, err := env.run(ctx, c, what, cmd, RunOpts{})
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
	items, err := composeJSON[struct{ Service, Name string }](ctx, env, c, "docker compose ps", CmdComposePS(dir))
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	for _, it := range items {
		if n := cmp.Or(it.Service, it.Name); n != "" {
			seen[n] = true
		}
	}
	return slices.Sorted(maps.Keys(seen)), nil
}

type Image struct {
	Container  string `json:"ContainerName"`
	Repository string `json:"Repository"`
	Tag        string `json:"Tag"`
	ID         string `json:"ID"`
}

func (i Image) Name() string {
	if i.Tag == "" {
		return i.Repository
	}
	return i.Repository + ":" + i.Tag
}

func ComposeImages(ctx context.Context, env Env, c Conn, dir string) (map[string]Image, error) {
	items, err := composeJSON[Image](ctx, env, c, "docker compose images", CmdComposeImages(dir))
	if err != nil {
		return nil, err
	}
	m := make(map[string]Image, len(items))
	for _, it := range items {
		m[it.Container] = it
	}
	return m, nil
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

func StackDirOK(dir string) bool {
	return strings.HasPrefix(dir, "/") && path.Clean(dir) == dir && len(strings.Split(strings.Trim(dir, "/"), "/")) >= 2
}

func RemoveStack(ctx context.Context, env Env, c Conn, dir string) error {
	if !StackDirOK(dir) {
		return fmt.Errorf("refusing to delete %q: not an absolute path at least two levels deep", dir)
	}
	return runOp(ctx, env, c, "Deleting "+dir, "rm -rf "+dir, CmdRemoveDir(dir), time.Minute, false)
}

func RunStep(ctx context.Context, env Env, c Conn, dir string, st manifest.Step) error {
	switch st.Kind {
	case "run":
		cmd, _ := st.Args["run"].(string)
		return runOp(ctx, env, c, "Running "+cmd, "run "+firstWord(cmd), CmdRun(dir, cmd), durationArg(st.Args, "timeout", defaultRunTimeout), true)
	case "compose-up":
		if pull, _ := st.Args["pull"].(bool); pull {
			if err := PullImages(ctx, env, c, dir); err != nil {
				return err
			}
		}
		return StartStack(ctx, env, c, dir)
	case "compose-down":
		volumes, _ := st.Args["volumes"].(bool)
		return runOp(ctx, env, c, "Stopping the stack", "docker compose down", CmdComposeDown(dir, volumes), composeTimeout, true)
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
	switch v := args["status"].(type) {
	case int:
		return v
	case int64:
		return int(v)
	case float64:
		return int(v)
	case string:
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return 200
}

func waitHTTP(ctx context.Context, env Env, c Conn, st manifest.Step) error {
	url, _ := st.Args["url"].(string)
	resolve, _ := st.Args["resolve"].(string)
	want, timeout := statusArg(st.Args), durationArg(st.Args, "timeout", defaultWaitTimeout)
	cmd, err := CmdHTTP(url, resolve)
	if err != nil {
		return err
	}
	env.info("Waiting for %s to answer %d (up to %s)", url, want, timeout)
	deadline, last := time.Now().Add(timeout), ""
	for {
		out, err := env.run(ctx, c, "request "+url, cmd, RunOpts{})
		code := strings.TrimSpace(out)
		switch {
		case err != nil:
			if ctx.Err() != nil {
				return ctx.Err()
			}
			code = "no answer (" + err.Error() + ")"
		case code == strconv.Itoa(want):
			env.info("%s answered %d", url, want)
			return nil
		case code == "000":
			code = "no answer"
		}
		if code != last {
			env.info("%s: %s", url, code)
			last = code
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("%s did not answer %d within %s (last: %s)", url, want, timeout, last)
		}
		if err := env.sleep(ctx, env.poll()); err != nil {
			return err
		}
	}
}
