package remote

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/tikhonp/proxier/internal/platform/jobs"
	"github.com/tikhonp/proxier/internal/platform/sshx"
)

type Conn interface {
	Run(ctx context.Context, cmd string, o sshx.RunOptions) (sshx.Result, error)
	Upload(ctx context.Context, path string, data []byte, mode fs.FileMode, o sshx.TransferOptions) error
}

var _ Conn = (*sshx.Client)(nil)

type Env struct {
	Log    *jobs.Logger
	Poll   time.Duration
	Sleep  func(ctx context.Context, d time.Duration) error
	User   string
	NoSudo bool
}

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
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

type ExitError struct {
	What, Tail string
	Code       int
}

func (e *ExitError) Error() string {
	if e.Tail == "" {
		return fmt.Sprintf("%s failed (exit %d)", e.What, e.Code)
	}
	return fmt.Sprintf("%s failed (exit %d): %s", e.What, e.Code, e.Tail)
}

func isExit(err error) bool { var e *ExitError; return errors.As(err, &e) }

func TailLines(n int, outs ...[]byte) string {
	var lines []string
	for _, o := range outs {
		for _, l := range strings.Split(strings.TrimSpace(string(o)), "\n") {
			if l = strings.TrimRight(l, " \r"); l != "" {
				lines = append(lines, l)
			}
		}
	}
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return strings.Join(lines, "\n")
}

type RunOpts struct {
	Timeout time.Duration
	Stdin   string
	Stream  bool
}

func (e Env) run(ctx context.Context, c Conn, what, cmd string, o RunOpts) (string, error) {
	ro := sshx.RunOptions{Timeout: o.Timeout}
	if o.Stdin != "" {
		ro.Stdin = strings.NewReader(o.Stdin)
	}
	if o.Stream {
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
		return string(res.Stdout), &ExitError{What: what, Code: res.ExitCode, Tail: TailLines(20, res.Stderr, res.Stdout)}
	}
	return string(res.Stdout), nil
}

func runOp(ctx context.Context, env Env, c Conn, msg, what, cmd string, timeout time.Duration, stream bool) error {
	env.info("%s", msg)
	_, err := env.run(ctx, c, what, cmd, RunOpts{Timeout: timeout, Stream: stream})
	return err
}

func ParseOS(osRelease string) string {
	vals := map[string]string{}
	for _, line := range strings.Split(osRelease, "\n") {
		if k, v, ok := strings.Cut(strings.TrimSpace(line), "="); ok {
			vals[k] = strings.Trim(v, `"'`)
		}
	}
	if vals["ID"] == "" || vals["VERSION_ID"] == "" {
		return vals["ID"]
	}
	return vals["ID"] + "-" + vals["VERSION_ID"]
}

func ParseArch(uname string) string {
	switch a := strings.TrimSpace(uname); a {
	case "x86_64", "amd64":
		return "amd64"
	case "aarch64", "arm64":
		return "arm64"
	default:
		return a
	}
}

func OSAllowed(found string, allowed []string) bool {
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
	for i := range max(len(pa), len(pb)) {
		var x, y int
		if i < len(pa) {
			x, _ = strconv.Atoi(pa[i])
		}
		if i < len(pb) {
			y, _ = strconv.Atoi(pb[i])
		}
		if c := cmp.Compare(x, y); c != 0 {
			return c
		}
	}
	return 0
}

type Listener struct {
	Port, PID int
	Process   string
}

var usersField = regexp.MustCompile(`users:\(\("([^"]*)",pid=(\d+)`)

func ParseListeners(out string) (res []Listener) {
	for _, line := range strings.Split(out, "\n") {
		if f := strings.Fields(line); len(f) >= 4 {
			if i := strings.LastIndexByte(f[3], ':'); i >= 0 {
				if port, err := strconv.Atoi(f[3][i+1:]); err == nil {
					l := Listener{Port: port}
					if m := usersField.FindStringSubmatch(line); m != nil {
						l.Process = m[1]
						l.PID, _ = strconv.Atoi(m[2])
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
