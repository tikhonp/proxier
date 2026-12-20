// Command proxier is the whole of Proxier in one binary (ADR 0001):
//
//	proxier serve                     the HTTP server, the scheduler and every worker pool
//	proxier manage <command> [args]   one-off admin commands, run in the container's shell
//	proxier healthcheck               exit 0 when /healthz answers, 1 otherwise (compose's healthcheck)
//	proxier version
package main

import (
	"bufio"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"
	_ "time/tzdata" // the image has no zoneinfo

	"github.com/tikhonp/proxier/internal/modules/routerscripts"
	"github.com/tikhonp/proxier/internal/modules/routing"
	"github.com/tikhonp/proxier/internal/modules/servers"
	"github.com/tikhonp/proxier/internal/modules/subscriptions"
	"github.com/tikhonp/proxier/internal/platform"
	"github.com/tikhonp/proxier/internal/platform/auth"
	"github.com/tikhonp/proxier/internal/platform/config"
	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/module"
	"github.com/tikhonp/proxier/internal/platform/obs"
	"golang.org/x/term"
)

func modules() []module.Module {
	srv := servers.New()
	subs := subscriptions.New(subscriptions.Ports{Catalog: srv.EndpointCatalog(), Rotator: srv.Rotator()})
	srv.SetUsage(subs.Usage())
	rt := routing.New(routing.Ports{Hostnames: srv.ServerHostnames(), Catalog: srv.EndpointCatalog(), Dialer: srv.ProxyDialer(), Links: subs.LinkIssuer()})
	srv.SetRouting(rt.Guard())
	return []module.Module{srv, subs, rt, routerscripts.New(routerscripts.Ports{Links: subs.LinkIssuer(), Routers: rt.RouterRegistrar()})}
}

const usage = `Usage:
  proxier serve
  proxier manage migrate up                 apply pending migrations of every module
  proxier manage migrate down <module>      roll back the last migration of one module
  proxier manage migrate status             list every module's migrations
  proxier manage create-admin               create the first member (asks for a username and a password)
  proxier manage reset-password <username>  set a new password for a member and end their sessions
  proxier manage reset-2fa <username>       turn a member's authenticator app off, remove their passkeys, end their sessions
  proxier healthcheck                       exit 0 when the running server is healthy, 1 otherwise
  proxier version
`

func main() { os.Exit(run(os.Args[1:], os.Stdout, os.Stderr)) }

func run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		say(stderr, usage)
		return 2
	}
	switch args[0] {
	case "serve":
		return serve()
	case "manage":
		return manage(args[1:], stdout, stderr)
	case "healthcheck":
		return healthcheck(os.Getenv, stderr)
	case "version", "-v", "--version":
		sayln(stdout, obs.AppVersion)
		return 0
	case "help", "-h", "--help":
		say(stdout, usage)
		return 0
	}
	sayf(stderr, "unknown command %q\n\n%s", args[0], usage)
	return 2
}

func serve() int {
	cfg, err := config.LoadFromEnv()
	if err != nil {
		obs.SetupLogging(slog.LevelInfo).Error("invalid configuration", "problems", strings.Split(err.Error(), "\n"))
		return 1
	}
	log := obs.SetupLogging(cfg.LogLevel)
	for _, w := range cfg.Warnings() {
		log.Warn(w)
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	app, err := platform.Open(cfg, log, modules()...)
	if err != nil {
		log.Error("start", "error", err)
		return 1
	}
	defer func() { _ = app.Close() }()
	if err = app.Migrate(ctx); err != nil {
		log.Error("migrate", "error", err)
		return 1
	}
	log.Info("starting", "version", obs.AppVersion, "listen", cfg.Listen, "base_url", cfg.BaseURL.String(), "modules", len(app.Modules))
	if err = app.Serve(ctx, func(a net.Addr) { log.Info("listening", "addr", a.String()) }); err != nil {
		log.Error("serve", "error", err)
		return 1
	}
	log.Info("stopped")
	return 0
}

func healthcheck(getenv func(string) string, stderr io.Writer) int {
	listen := cmp.Or(strings.TrimSpace(getenv("PROXIER_LISTEN")), ":8080")
	_, port, err := net.SplitHostPort(listen)
	if err != nil {
		sayf(stderr, "PROXIER_LISTEN %q: %v\n", listen, err)
		return 1
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+net.JoinHostPort("127.0.0.1", port)+"/healthz", nil); err != nil {
		sayln(stderr, err)
	} else if resp, err := http.DefaultClient.Do(req); err != nil {
		sayln(stderr, err)
	} else {
		_ = resp.Body.Close()
		if resp.StatusCode == http.StatusOK {
			return 0
		}
		sayf(stderr, "healthz answered %s\n", resp.Status)
	}
	return 1
}

func manage(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		say(stderr, usage)
		return 2
	}
	cfg, err := config.LoadFromEnv()
	if err != nil {
		sayf(stderr, "invalid configuration:\n%v\n", err)
		return 1
	}
	log := slog.New(slog.NewTextHandler(stderr, &slog.HandlerOptions{Level: cfg.LogLevel}))
	app, err := platform.Open(cfg, log, modules()...)
	if err != nil {
		sayln(stderr, err)
		return 1
	}
	defer func() { _ = app.Close() }()
	ctx := context.Background()
	withTTY := func(fn func(Prompter) error) error {
		p, err := newTTYPrompter(os.Stdin, stdout)
		if err == nil {
			if err = app.Migrate(ctx); err == nil {
				return fn(p)
			}
		}
		return err
	}
	switch {
	case len(args) == 2 && args[0] == "migrate" && args[1] == "up":
		err = app.Migrate(ctx)
	case len(args) == 3 && args[0] == "migrate" && args[1] == "down":
		if m, ok := app.Module(args[2]); !ok {
			err = fmt.Errorf("no module %q", args[2])
		} else {
			err = db.MigrateDown(ctx, app.DB, log, m)
		}
	case len(args) == 2 && args[0] == "migrate" && args[1] == "status":
		if st, serr := app.MigrationStatus(ctx); serr != nil {
			err = serr
		} else {
			printStatus(stdout, st)
		}
	case len(args) == 1 && args[0] == "create-admin":
		err = withTTY(func(p Prompter) error { return createAdmin(ctx, app.Auth, p, stdout) })
	case len(args) == 2 && args[0] == "reset-password":
		err = withTTY(func(p Prompter) error { return resetPassword(ctx, app.Auth, args[1], p, stdout) })
	case len(args) == 2 && args[0] == "reset-2fa":
		if err = app.Migrate(ctx); err == nil {
			err = resetSecondFactor(ctx, app.Auth, args[1], stdout)
		}
	default:
		sayf(stderr, "unknown manage command\n\n%s", usage)
		return 2
	}
	if err != nil {
		sayln(stderr, err)
		return 1
	}
	return 0
}

func say(w io.Writer, a ...any)                 { _, _ = fmt.Fprint(w, a...) }
func sayln(w io.Writer, a ...any)               { _, _ = fmt.Fprintln(w, a...) }
func sayf(w io.Writer, format string, a ...any) { _, _ = fmt.Fprintf(w, format, a...) }

func printStatus(w io.Writer, st []db.MigrationStatus) {
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	sayln(tw, "MODULE\tVERSION\tSTATE\tFILE")
	for _, s := range st {
		sayf(tw, "%s\t%d\t%s\t%s\n", s.Module, s.Version, map[bool]string{true: "applied", false: "pending"}[s.Applied], s.Path)
	}
	_ = tw.Flush()
}

// Prompter reads from the terminal; tests use a scripted one.
type Prompter interface {
	Line(prompt string) (string, error)
	Password(prompt string) (string, error)
}

var (
	errMembersExist = errors.New("a member already exists")
	errNoTerminal   = errors.New("no terminal: run it with docker exec -it proxier /bin/proxier manage <command>")
)

func createAdmin(ctx context.Context, a *auth.Service, p Prompter, out io.Writer) error {
	if ok, err := a.HasMembers(ctx); err != nil {
		return err
	} else if ok {
		sayln(out, "A member already exists; use reset-password <username> to get back in.")
		return errMembersExist
	}
	username, err := p.Line("Username: ")
	if err != nil {
		return err
	}
	if username = strings.TrimSpace(username); username == "" || len(username) > 64 {
		return errors.New("the username must be 1 to 64 characters")
	}
	if pw, err := askPassword(p, out); err != nil {
		return err
	} else if err = a.CreateFirstMember(ctx, username, pw); err != nil {
		return err
	}
	sayln(out, "First member created. Sign in at your base URL.")
	return nil
}

func member(ctx context.Context, a *auth.Service, username string, out io.Writer) (auth.Member, error) {
	m, err := a.MemberByUsername(ctx, username)
	if errors.Is(err, auth.ErrNoMember) {
		if ok, herr := a.HasMembers(ctx); herr == nil && !ok {
			sayln(out, "There are no members yet; use create-admin.")
		} else {
			sayf(out, "There is no member %q.\n", username)
		}
	}
	return m, err
}

func resetPassword(ctx context.Context, a *auth.Service, username string, p Prompter, out io.Writer) error {
	m, err := member(ctx, a, username, out)
	if err != nil {
		return err
	}
	if pw, err := askPassword(p, out); err != nil {
		return err
	} else if ended, err := a.ResetPassword(ctx, m.ID, pw); err != nil {
		return err
	} else {
		sayf(out, "Password changed. %d session(s) ended.\n", ended)
	}
	return nil
}

func resetSecondFactor(ctx context.Context, a *auth.Service, username string, out io.Writer) error {
	m, err := member(ctx, a, username, out)
	if err != nil {
		return err
	}
	if r, err := a.ResetSecondFactor(ctx, m.ID); err != nil {
		return err
	} else {
		sayf(out, "Authenticator app %s, %d passkey(s) removed, %d session(s) ended. Sign in with the password.\n",
			map[bool]string{true: "turned off", false: "was off"}[r.TOTP], r.Passkeys, r.Sessions)
	}
	return nil
}

func askPassword(p Prompter, out io.Writer) (string, error) {
	for range 3 {
		pw, err := p.Password("Password (at least 12 characters): ")
		if err != nil {
			return "", err
		}
		again, err := p.Password("Password again: ")
		if err != nil {
			return "", err
		}
		switch {
		case pw != again:
			sayln(out, "The passwords don't match.")
		case len([]rune(pw)) < auth.MinPasswordLen:
			sayln(out, "The password must be at least 12 characters.")
		case len(pw) > auth.MaxPasswordLen:
			sayln(out, "The password is too long.")
		default:
			return pw, nil
		}
	}
	return "", errors.New("too many bad passwords")
}

type ttyPrompter struct {
	in  *os.File
	out io.Writer
	r   *bufio.Reader
}

func newTTYPrompter(in *os.File, out io.Writer) (*ttyPrompter, error) {
	if !term.IsTerminal(int(in.Fd())) {
		return nil, errNoTerminal
	}
	return &ttyPrompter{in: in, out: out, r: bufio.NewReader(in)}, nil
}

func (t *ttyPrompter) Line(prompt string) (string, error) {
	say(t.out, prompt)
	s, err := t.r.ReadString('\n')
	if err != nil && s == "" {
		return "", err
	}
	return strings.TrimRight(s, "\r\n"), nil
}

func (t *ttyPrompter) Password(prompt string) (string, error) {
	say(t.out, prompt)
	b, err := term.ReadPassword(int(t.in.Fd()))
	sayln(t.out)
	if err != nil {
		return "", fmt.Errorf("read password: %w", err)
	}
	return string(b), nil
}
