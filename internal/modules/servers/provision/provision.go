package provision

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net"
	"strconv"
	"strings"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/tikhonp/proxier/internal/modules/servers/conf"
	"github.com/tikhonp/proxier/internal/modules/servers/country"
	"github.com/tikhonp/proxier/internal/modules/servers/dns"
	"github.com/tikhonp/proxier/internal/modules/servers/endpoint"
	"github.com/tikhonp/proxier/internal/modules/servers/gen"
	"github.com/tikhonp/proxier/internal/modules/servers/manifest"
	"github.com/tikhonp/proxier/internal/modules/servers/proxy"
	"github.com/tikhonp/proxier/internal/modules/servers/remote"
	"github.com/tikhonp/proxier/internal/modules/servers/render"
	"github.com/tikhonp/proxier/internal/modules/servers/sealed"
	"github.com/tikhonp/proxier/internal/modules/servers/store"
	"github.com/tikhonp/proxier/internal/modules/servers/templates"
	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/jobs"
	"github.com/tikhonp/proxier/internal/platform/settings"
	"github.com/tikhonp/proxier/internal/platform/sshx"
	"github.com/tikhonp/proxier/internal/platform/vault"
)

const (
	// JobType is the provisioning job.
	JobType            = "servers.provision"
	rootPasswordSecret = "root_password"
	maxFailedError     = 2000
	secretMask         = "•••"

	StepPreflight     = "preflight"
	StepInstallAccess = "install-access"
	StepBootstrap     = "base-bootstrap"
	StepDNS           = "dns"
	StepGenerated     = "generated-values"
	StepUpload        = "upload-files"
	StepInstall       = "install"
	StepEndpoints     = "endpoints"
	StepSelfCheck     = "self-check"
	StepSmokeTest     = "smoke-test"
	StepActivate      = "activate"
)

// ErrNotAllowed is returned for an action the server's state does not allow.
var ErrNotAllowed = errors.New("provision: not allowed in this state")

// Deps is what provisioning needs of the platform and the module.
type Deps struct {
	DB        *db.DB
	Events    *events.Catalog
	Vault     *vault.Vault
	Jobs      *jobs.System
	SSH       *sshx.SSH
	Settings  *settings.Store
	Store     *store.Store
	Templates *templates.Service
	DNS       func() dns.Driver
	Waiter    func() dns.Waiter
	Routing   func() RoutingGuard
	Log       *slog.Logger
}

// RoutedName is a hostname a routing list covers.
type RoutedName struct{ Hostname, Domain, Service, List string }

// RoutingGuard tells which hostnames a routing list covers.
type RoutingGuard interface {
	Covering(ctx context.Context, hostnames []string) ([]RoutedName, error)
}

// Service provisions servers.
type Service struct {
	Deps
	Now           func() time.Time
	ProxyTest     func(ctx context.Context, e endpoint.Endpoint, o proxy.Options) proxy.Result
	ProxyOptions  func(ctx context.Context, e endpoint.Endpoint, o proxy.Options) proxy.Options
	RemoteEnv     func(log *jobs.Logger) remote.Env
	SmokeAttempts int
	SmokeGap      time.Duration

	geo geoCache
}

// New returns the service.
func New(d Deps) *Service {
	return &Service{Deps: d, Now: time.Now, ProxyTest: proxy.Test, SmokeAttempts: 3, SmokeGap: 20 * time.Second}
}

func (s *Service) env(log *jobs.Logger, srv store.Server) remote.Env {
	e := remote.Env{Log: log}
	if s.RemoteEnv != nil {
		e = s.RemoteEnv(log)
	}
	e.User, e.NoSudo = srv.LoginUser(), !srv.NeedsSudo()
	return e
}

// JobType returns the job type to register.
func (s *Service) JobType() jobs.Type {
	step := func(name string, fn func(context.Context, *jobs.Run, *data) error) jobs.Step {
		return jobs.CancellableStep(name, func(ctx context.Context, r *jobs.Run) error {
			d, err := s.load(ctx, r)
			if err != nil {
				return err
			}
			return fn(ctx, r, d)
		})
	}
	return jobs.Type{
		Name: JobType, Queue: jobs.Provisioning, MaxAttempts: 1,
		Steps: []jobs.Step{
			step(StepPreflight, s.preflight),
			step(StepInstallAccess, s.installAccess),
			step(StepBootstrap, s.baseBootstrap),
			step(StepDNS, s.dnsStep),
			step(StepGenerated, s.generatedValues),
			step(StepUpload, s.uploadFiles),
			step(StepInstall, s.install),
			step(StepEndpoints, s.endpointsStep),
			step(StepSelfCheck, s.selfCheck),
			step(StepSmokeTest, s.smokeTest),
			step(StepActivate, s.activate),
		},
		OnFailed: func(ctx context.Context, tx *sqlx.Tx, j jobs.Info, cause error) error {
			return s.stopped(ctx, tx, j, j.Step, cause.Error(), false)
		},
		OnCancelled: func(ctx context.Context, tx *sqlx.Tx, j jobs.Info, _ string) error {
			return s.stopped(ctx, tx, j, j.Step, "cancelled", true)
		},
	}
}

type data struct {
	Payload jobPayload
	Server  store.Server
	Slug    string
	Files   map[string][]byte
	Man     *manifest.Manifest
	Params  map[string]string // public and secret
	Secret  map[string]string
	Gen     map[string]string
	Addrs   []render.Address
}

func (s *Service) loadServerState(ctx context.Context, serverID int64) (srv store.Server, addrs []render.Address, public, secret, genVals map[string]string, err error) {
	if srv, err = store.GetServer(ctx, s.DB.R, serverID); err != nil {
		return
	}
	extra, err := store.ServerAddresses(ctx, s.DB.R, srv.ID)
	if err != nil {
		return
	}
	addrs = RenderAddresses(srv, extra)
	public = store.ParseParams(srv.Params)
	if secret, err = sealed.OpenParams(s.Vault, srv.ID, srv.ParamsSecret); err != nil {
		return
	}
	rows, err := store.GeneratedValues(ctx, s.DB.R, srv.ID)
	if err != nil {
		return
	}
	genVals, err = sealed.OpenGenerated(s.Vault, srv.ID, rows)
	return
}

func (s *Service) load(ctx context.Context, r *jobs.Run) (*data, error) {
	d := &data{}
	if err := r.Payload(&d.Payload); err != nil {
		return nil, err
	}
	srv, addrs, public, secret, genVals, err := s.loadServerState(ctx, d.Payload.ServerID)
	if err != nil {
		return nil, fmt.Errorf("load server %d: %w", d.Payload.ServerID, err)
	}
	tpl, err := store.GetTemplate(ctx, s.DB.R, srv.TemplateID)
	if err != nil {
		return nil, err
	}
	v, err := s.Templates.Version(ctx, srv.TemplateID, srv.TemplateVersion)
	if err != nil {
		return nil, fmt.Errorf("load template version %d: %w", srv.TemplateVersion, err)
	}
	m, fs := manifest.Parse(v.Files[manifest.Name])
	if m == nil {
		return nil, fmt.Errorf("the manifest of version %d does not parse: %v", srv.TemplateVersion, fs)
	}
	for _, val := range secret {
		r.Log().Redact(val)
	}
	for _, val := range genVals {
		r.Log().Redact(val)
	}
	maps.Copy(public, secret)
	d.Server, d.Addrs, d.Slug, d.Files, d.Man, d.Params, d.Secret, d.Gen = srv, addrs, tpl.Slug, v.Files, m, public, secret, genVals
	return d, nil
}

func renderServer(srv store.Server) render.Server {
	ctry, loc := render.Where(srv.Country, srv.Prefix())
	return render.Server{
		Name: srv.Name, Number: srv.Number, IP: srv.IP, SSHIP: srv.ConnectIP(), SSHPort: srv.SSHPort,
		Country: ctry, Location: loc, ManagementHostname: srv.ManagementHostname, ProxyHostname: srv.ProxyHostname,
	}
}

func (d *data) render() (*render.Rendered, error) {
	params := map[string]any{}
	for _, p := range d.Man.Parameters {
		if raw, ok := d.Params[p.Key]; ok {
			params[p.Key] = render.ParamValue(p, raw)
		}
	}
	out, fs := render.Render(d.Man, d.Files, render.Context{
		Server: renderServer(d.Server), Addresses: d.Addrs, Params: params, Gen: d.Gen,
		Template: render.Template{Slug: d.Slug, Version: d.Server.TemplateVersion},
	})
	for _, f := range fs {
		if f.Severity == "error" {
			return nil, fmt.Errorf("rendering the template: %s", f)
		}
	}
	return out, nil
}

func (s *Service) target(srv store.Server, user, password string) sshx.Target {
	return sshx.Target{
		Hop: sshx.Hop{
			Address: net.JoinHostPort(srv.ConnectIP(), strconv.Itoa(srv.SSHPort)), User: user, Password: password,
			Subject: "server:" + strconv.FormatInt(srv.ID, 10),
		},
		FirstContact: sshx.PinOnFirstContact,
	}
}

func (s *Service) connect(ctx context.Context, r *jobs.Run, srv store.Server) (*sshx.Client, error) {
	return s.SSH.Connect(ctx, s.target(srv, srv.LoginUser(), ""), r.Log())
}

func (s *Service) withSSH(ctx context.Context, r *jobs.Run, srv store.Server, fn func(*sshx.Client) error) error {
	c, err := s.connect(ctx, r, srv)
	if err != nil {
		return err
	}
	defer func() { _ = c.Close() }()
	return fn(c)
}

func rootErr(err error) error {
	if errors.Is(err, sshx.ErrAuth) {
		return jobs.Permanent(errors.New("authentication failed: the server refused the root password"))
	}
	return err
}

func keyErr(user string, err error) error {
	if errors.Is(err, sshx.ErrAuth) {
		return jobs.Permanent(fmt.Errorf("authentication failed: the server refused Proxier's key for %s; put Proxier's public key (Settings → SSH) into that account's authorized_keys", user))
	}
	return err
}

// --- the steps

func (s *Service) preflight(ctx context.Context, r *jobs.Run, d *data) error {
	if len(d.Man.Endpoints) == 0 {
		return jobs.Permanent(errors.New("the template declares no endpoint"))
	}
	env := s.env(r.Log(), d.Server)
	var c *sshx.Client
	var err error
	if d.Server.KeyAccess() {
		r.Log().Info("Connecting to %s:%d as %s with Proxier's key", d.Server.ConnectIP(), d.Server.SSHPort, d.Server.LoginUser())
		if c, err = s.connect(ctx, r, d.Server); err != nil {
			return keyErr(d.Server.LoginUser(), err)
		}
		defer func() { _ = c.Close() }()
		if err := remote.VerifyAccess(ctx, env, c); err != nil {
			return jobs.Permanent(fmt.Errorf("key login as %s works, but root commands do not: %w", d.Server.LoginUser(), err))
		}
	} else {
		pw, ok, _ := r.Secret(rootPasswordSecret)
		if !ok || pw == "" {
			return jobs.Permanent(errors.New("the root password is needed; use Retry and enter it"))
		}
		r.Log().Info("Connecting to %s:%d as root", d.Server.ConnectIP(), d.Server.SSHPort)
		if c, err = s.SSH.Connect(ctx, s.target(d.Server, "root", pw), r.Log()); err != nil {
			return rootErr(err)
		}
		defer func() { _ = c.Close() }()
	}
	_, err = remote.Preflight(ctx, env, c, d.Man.Requires, d.Man.Ports)
	return err
}

func (s *Service) installAccess(ctx context.Context, r *jobs.Run, d *data) error {
	env := s.env(r.Log(), d.Server)
	if d.Server.KeyAccess() {
		r.Log().Info("Access for %s is the account's own: Proxier's key is already installed", d.Server.LoginUser())
		return nil
	}
	switch c, err := s.connect(ctx, r, d.Server); {
	case err == nil:
		defer func() { _ = c.Close() }()
		if remote.VerifyAccess(ctx, env, c) == nil {
			r.Log().Info("Access for %s is already in place", remote.DeployUser)
			return r.DeleteSecret(ctx, rootPasswordSecret)
		}
	case !errors.Is(err, sshx.ErrAuth):
		return err
	}
	pw, ok, _ := r.Secret(rootPasswordSecret)
	if !ok || pw == "" {
		return jobs.Permanent(errors.New("the root password is needed again; use Retry and enter it"))
	}
	line, _, err := s.SSH.PublicKey(ctx)
	if err != nil {
		return err
	}
	personal, err := s.SSH.PersonalKeys(ctx)
	if err != nil {
		return err
	}
	root, err := s.SSH.Connect(ctx, s.target(d.Server, "root", pw), r.Log())
	if err != nil {
		return rootErr(err)
	}
	defer func() { _ = root.Close() }()
	if err := remote.InstallAccess(ctx, env, root, append([]string{line}, personal...)); err != nil {
		return err
	}
	c, err := s.connect(ctx, r, d.Server)
	if err != nil {
		return fmt.Errorf("key login as %s failed after the keys were installed: %w", remote.DeployUser, err)
	}
	defer func() { _ = c.Close() }()
	if err := remote.VerifyAccess(ctx, env, c); err != nil {
		return err
	}
	return r.DeleteSecret(ctx, rootPasswordSecret)
}

func (s *Service) baseBootstrap(ctx context.Context, r *jobs.Run, d *data) error {
	return s.withSSH(ctx, r, d.Server, func(c *sshx.Client) error {
		env := s.env(r.Log(), d.Server)
		if d.Server.MinimalSetup() {
			r.Log().Info("Server setup is deploy-only: no SSH hardening, firewall or TCP BBR")
			return remote.MinimalBootstrap(ctx, env, c)
		}
		reconnect := func(ctx context.Context) (remote.Conn, error) { return s.connect(ctx, r, d.Server) }
		return remote.BaseBootstrap(ctx, env, c, reconnect, d.Server.SSHPort, d.Man.Ports)
	})
}

func (s *Service) dnsStep(ctx context.Context, r *jobs.Run, d *data) error {
	srv := d.Server
	names := []string{srv.ManagementHostname}
	if srv.ProxyHostname != srv.ManagementHostname {
		names = append(names, srv.ProxyHostname)
	}
	w := s.Waiter()
	if srv.ManualDNS {
		if d.Payload.SkipDNS {
			r.Log().Info("The DNS check is skipped: %s is a record made by hand, and the member checks it", srv.ManagementHostname)
			return nil
		}
		for _, name := range names {
			r.Log().Info("%s is in none of the Cloudflare zones: its record is made by hand. Waiting for resolvers to show %s", name, name)
			if err := w.Wait(ctx, w.Apex(ctx, name), name, srv.IP, r.Log()); errors.Is(err, dns.ErrNotVisible) {
				return fmt.Errorf("%s does not point to %s on every resolver. Make sure the record A %s → %s exists at your DNS provider, then retry: %w", name, srv.IP, name, srv.IP, err)
			} else if err != nil {
				return err
			}
		}
		return nil
	}
	drv, zones := s.DNS(), map[string]string{}
	for _, name := range names {
		rec, err := drv.Ensure(ctx, name, srv.IP, srv.Name, d.Payload.OverwriteDNS)
		var conflict *dns.ConflictError
		if errors.As(err, &conflict) {
			return jobs.Permanent(fmt.Errorf("%s already points to %s and Proxier did not create that record; retry and choose Overwrite to replace it", conflict.Name, conflict.Content))
		}
		if err != nil {
			return err
		}
		if err := s.DB.Write(ctx, func(tx *sqlx.Tx) error {
			return store.UpsertDNSRecord(ctx, tx, store.DNSRecord{
				ServerID: srv.ID, Provider: rec.Provider, ZoneID: rec.ZoneID, Zone: rec.Zone, Name: rec.Name, Type: rec.Type,
				Content: rec.Content, RecordID: rec.RecordID,
			}, db.At(s.Now()))
		}); err != nil {
			return err
		}
		zones[name] = rec.Zone
		r.Log().Info("DNS record %s → %s is in place (DNS only, TTL 60)", name, srv.IP)
	}
	for _, name := range names {
		r.Log().Info("Waiting for resolvers to show %s", name)
		if err := w.Wait(ctx, zones[name], name, srv.IP, r.Log()); errors.Is(err, dns.ErrNotVisible) {
			return fmt.Errorf("%s is not visible on every resolver: %w", name, err)
		} else if err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) generatedValues(ctx context.Context, r *jobs.Run, d *data) error {
	all, created, err := gen.Ensure(d.Man.Generated, d.Gen)
	if err != nil {
		return err
	}
	if len(created) == 0 {
		r.Log().Info("All %d generated values exist already", len(d.Gen))
		return nil
	}
	if err := s.DB.Write(ctx, func(tx *sqlx.Tx) error {
		for _, k := range created {
			if err := store.PutGenerated(ctx, tx, d.Server.ID, k, sealed.SealGen(s.Vault, d.Server.ID, k, all[k]), db.At(s.Now())); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return err
	}
	for _, k := range created {
		r.Log().Redact(all[k])
	}
	r.Log().Info("Generated %d values: %s", len(created), strings.Join(created, ", "))
	return nil
}

func (s *Service) uploadFiles(ctx context.Context, r *jobs.Run, d *data) error {
	rendered, err := d.render()
	if err != nil {
		return err
	}
	srv := d.Server
	if _, err := sealed.Endpoints(rendered.Endpoints, country.Flag(srv.Country), country.Name(srv.Country, "en"), srv.Number); err != nil {
		return jobs.Permanent(err)
	}
	dep, err := s.provisionDeployment(ctx, r, d)
	if err != nil {
		return err
	}
	var previous []string
	if cur, ok, err := store.CurrentDeployment(ctx, s.DB.R, srv.ID); err != nil {
		return err
	} else if ok {
		rows, err := store.DeployedFiles(ctx, s.DB.R, cur.ID)
		if err != nil {
			return err
		}
		for _, f := range rows {
			previous = append(previous, f.Path)
		}
	}
	files := make([]remote.File, len(rendered.Files))
	for i, f := range rendered.Files {
		files[i] = remote.File{Path: f.Path, Mode: f.Mode, Content: f.Content}
	}
	if err := s.withSSH(ctx, r, srv, func(c *sshx.Client) error {
		_, err := remote.UploadFiles(ctx, s.env(r.Log(), srv), c, d.Man.Dir, files, previous)
		return err
	}); err != nil {
		return err
	}
	return s.DB.Write(ctx, func(tx *sqlx.Tx) error {
		rows := make([]store.DeployedFile, len(files))
		for i, f := range files {
			h := sha256.Sum256(f.Content)
			rows[i] = store.DeployedFile{DeploymentID: dep, Path: f.Path, Mode: int(f.Mode.Perm()), SHA256: hex.EncodeToString(h[:]),
				Content: sealed.SealFile(s.Vault, dep, f.Path, f.Content)}
		}
		if err := store.ReplaceDeployedFiles(ctx, tx, dep, rows); err != nil {
			return err
		}
		return store.SetDeploymentUploaded(ctx, tx, dep, len(rows))
	})
}

func (s *Service) provisionDeployment(ctx context.Context, r *jobs.Run, d *data) (int64, error) {
	srv := d.Server
	if dep, ok, err := store.RunningDeployment(ctx, s.DB.R, srv.ID, "provision"); err != nil {
		return 0, err
	} else if ok {
		return dep.ID, nil
	}
	var id int64
	err := s.DB.Write(ctx, func(tx *sqlx.Tx) error {
		var err error
		id, err = store.InsertDeployment(ctx, tx, store.Deployment{
			ServerID: srv.ID, Kind: "provision", TemplateVersion: srv.TemplateVersion, Params: srv.Params,
			JobID: sql.NullInt64{Int64: r.Info().ID, Valid: true},
		}, db.At(s.Now()))
		if err != nil {
			return err
		}
		if blob := sealed.SealDeploymentSecrets(s.Vault, id, sealed.DeploymentSecrets{Params: d.Secret, Gen: d.Gen}); blob != nil {
			return store.SetDeploymentParamsSecret(ctx, tx, id, blob)
		}
		return nil
	})
	return id, err
}

func (s *Service) install(ctx context.Context, r *jobs.Run, d *data) error {
	rendered, err := d.render()
	if err != nil {
		return err
	}
	var steps []manifest.Step
	for _, st := range rendered.Install {
		if st.Kind != "base-bootstrap" && st.Kind != "upload-files" {
			steps = append(steps, st)
		}
	}
	return s.withSSH(ctx, r, d.Server, func(c *sshx.Client) error {
		for i, st := range steps {
			r.Log().Info("Template step %d of %d: %s", i+1, len(steps), st.Kind)
			if err := remote.RunStep(ctx, s.env(r.Log(), d.Server), c, d.Man.Dir, st); err != nil {
				return err
			}
		}
		return nil
	})
}

func (s *Service) endpointsStep(ctx context.Context, r *jobs.Run, d *data) error {
	rendered, err := d.render()
	if err != nil {
		return err
	}
	srv := d.Server
	rows, err := sealed.EndpointRows(s.Vault, srv.ID, rendered.Endpoints, country.Flag(srv.Country), country.Name(srv.Country, "en"), srv.Number)
	if err != nil {
		return err
	}
	for _, row := range rows {
		r.Log().Info("Endpoint %s: %s:%d (%s)", row.Key, row.Host, row.Port, row.DisplayName)
	}
	return s.DB.Write(ctx, func(tx *sqlx.Tx) error {
		return store.ReplaceEndpoints(ctx, tx, srv.ID, rows, db.At(s.Now()))
	})
}

func (s *Service) selfCheck(ctx context.Context, r *jobs.Run, d *data) error {
	rendered, err := d.render()
	if err != nil {
		return err
	}
	return s.withSSH(ctx, r, d.Server, func(c *sshx.Client) error {
		return remote.SelfCheckReport(ctx, s.env(r.Log(), d.Server), c, d.Man.Dir, rendered.Checks, remote.DefaultThresholds)
	})
}

func (s *Service) smokeTest(ctx context.Context, r *jobs.Run, d *data) error {
	rendered, err := d.render()
	if err != nil {
		return err
	}
	rows, err := store.Endpoints(ctx, s.DB.R, d.Server.ID)
	if err != nil {
		return err
	}
	eps, err := sealed.OpenEndpoints(s.Vault, rows)
	if err != nil {
		return err
	}
	url, timeout, stall, err := conf.ProxyTest(ctx, s.Settings, rendered.ProxyTestURL)
	if err != nil {
		return err
	}
	base := proxy.Options{URL: url, Timeout: timeout, Stall: stall}
	timings := map[string]proxyTiming{}
	for _, e := range eps {
		opts := base
		if s.ProxyOptions != nil {
			opts = s.ProxyOptions(ctx, e, opts)
		}
		var last proxy.Result
		for attempt := 1; attempt <= s.SmokeAttempts; attempt++ {
			r.Log().Info("Proxy test through %s, attempt %d of %d", e.Key, attempt, s.SmokeAttempts)
			if last = s.ProxyTest(ctx, e, opts); last.OK {
				r.Log().Info("Proxy test passed: first byte after %d ms, %d kbit/s", last.FirstByteMS, last.ThroughputKbps)
				timings[e.Key] = proxyTiming{FirstByteMS: last.FirstByteMS, Kbps: last.ThroughputKbps}
				break
			}
			r.Log().Warn("Proxy test failed (%s): %s", last.Class, last.Error)
			if attempt < s.SmokeAttempts {
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-time.After(s.SmokeGap):
				}
			}
		}
		if !last.OK {
			return fmt.Errorf("the proxy test through %s failed: %s: %s", e.Key, last.Class, last.Error)
		}
	}
	d.Payload.ProxyTest = timings
	return r.SavePayload(ctx, d.Payload)
}

func (s *Service) activate(ctx context.Context, r *jobs.Run, d *data) error {
	return s.DB.Write(ctx, func(tx *sqlx.Tx) error {
		return s.activateTx(ctx, tx, d.Server, r.Info().Actor(), map[string]any{"proxy_test": d.Payload.ProxyTest, "forced": false})
	})
}

func (s *Service) activateTx(ctx context.Context, tx *sqlx.Tx, srv store.Server, actor string, payload map[string]any) error {
	now := db.At(s.Now())
	if err := store.MarkActive(ctx, tx, srv.ID, srv.TemplateVersion, now); err != nil {
		return err
	}
	if dep, ok, err := store.RunningDeployment(ctx, tx, srv.ID, "provision"); err != nil {
		return err
	} else if ok {
		if err := store.FinishDeployment(ctx, tx, dep.ID, "succeeded", "", now); err != nil {
			return err
		}
	} else if dep, ok, err := store.FailedDeployment(ctx, tx, srv.ID, "provision"); err != nil {
		return err
	} else if ok {
		if _, err := tx.ExecContext(ctx, `UPDATE servers_deployments SET state = 'succeeded', error = NULL WHERE id = ?`, dep.ID); err != nil {
			return err
		}
	}
	_, err := s.Events.Record(ctx, tx, events.Event{Type: "server.activated", Subject: store.ServerSubject(srv.ID), Actor: actor, Payload: payload})
	return err
}

func (s *Service) stopped(ctx context.Context, tx *sqlx.Tx, j jobs.Info, step, errText string, cancelled bool) error {
	id, err := strconv.ParseInt(strings.TrimPrefix(j.ResourceKey, "server:"), 10, 64)
	if err != nil {
		return fmt.Errorf("job %d has no server: %w", j.ID, err)
	}
	if len(errText) > maxFailedError {
		errText = errText[:maxFailedError]
	}
	if err := store.MarkFailed(ctx, tx, id, step, errText); err != nil {
		return err
	}
	if err := store.FailRunningDeployments(ctx, tx, j.ID, errText, db.At(s.Now())); err != nil {
		return err
	}
	payload := map[string]any{"step": step, "error": errText}
	if cancelled {
		payload["cancelled"] = true
	}
	_, err = s.Events.Record(ctx, tx, events.Event{Type: "server.provisioning_failed", Subject: store.ServerSubject(id), Actor: j.Actor(), Payload: payload})
	return err
}

// --- retry and activate anyway

// NeedsPassword reports whether Retry of srv needs the root password again.
func NeedsPassword(srv store.Server) bool {
	return !srv.KeyAccess() && (srv.FailedStep == StepPreflight || srv.FailedStep == StepInstallAccess)
}

// Retry resumes provisioning of a failed server at the step that failed.
func (s *Service) Retry(ctx context.Context, serverID int64, rootPassword string, overwriteDNS bool, actor string) (int64, error) {
	srv, err := store.GetServer(ctx, s.DB.R, serverID)
	if err != nil {
		return 0, err
	}
	if srv.State != "failed" || !srv.ProvisionJobID.Valid || srv.Retiring() {
		return 0, ErrNotAllowed
	}
	opts := jobs.RetryOptions{Payload: map[string]any{"overwrite_dns": overwriteDNS}}
	if NeedsPassword(srv) {
		if rootPassword == "" {
			return 0, FieldErrors{"root_password": {Key: "servers.err.password_required"}}
		}
		opts.Secrets = map[string]string{rootPasswordSecret: rootPassword}
	}
	var newID int64
	err = s.DB.Write(ctx, func(tx *sqlx.Tx) error {
		var err error
		if newID, err = s.Jobs.RetryWithTx(ctx, tx, srv.ProvisionJobID.Int64, actor, opts); err != nil {
			return err
		}
		if err := store.MarkProvisioning(ctx, tx, serverID, newID); err != nil {
			return err
		}
		return store.ReopenDeployment(ctx, tx, serverID, newID, "provision")
	})
	if err != nil {
		return 0, err
	}
	s.Jobs.Kick()
	return newID, nil
}

// ActivateAnyway makes a server active whose provisioning stopped only at the smoke test.
func (s *Service) ActivateAnyway(ctx context.Context, serverID int64, actor string) error {
	return s.DB.Write(ctx, func(tx *sqlx.Tx) error {
		srv, err := store.GetServer(ctx, tx, serverID)
		if err != nil {
			return err
		}
		if srv.State != "failed" || srv.FailedStep != StepSmokeTest || srv.Retiring() {
			return ErrNotAllowed
		}
		return s.activateTx(ctx, tx, srv, actor, map[string]any{"forced": true, "proxy_test": map[string]any{"error": srv.FailedError}})
	})
}

// --- preview and helpers

func marshalStrings(m map[string]string) string {
	if len(m) == 0 {
		return "{}"
	}
	b, _ := json.Marshal(m)
	return string(b)
}

// PreviewContext builds the render context of a template draft for a real server.
func (s *Service) PreviewContext(ctx context.Context, serverID int64, reveal bool) (func(m *manifest.Manifest, slug string) (render.Context, error), error) {
	srv, addrs, public, secret, have, err := s.loadServerState(ctx, serverID)
	if err != nil {
		return nil, err
	}
	rSrv := renderServer(srv)
	return func(m *manifest.Manifest, slug string) (render.Context, error) {
		all, _, err := gen.Ensure(m.Generated, have)
		if err != nil {
			return render.Context{}, err
		}
		genValues := make(map[string]string, len(all))
		for k, val := range all {
			if !reveal {
				val = secretMask
			}
			genValues[k] = val
		}
		params := map[string]any{}
		for _, p := range m.Parameters {
			raw, ok := public[p.Key]
			if sv, isSecret := secret[p.Key]; isSecret {
				raw, ok = sv, true
				if !reveal {
					raw = secretMask
				}
			}
			if ok {
				params[p.Key] = render.ParamValue(p, raw)
			}
		}
		return render.Context{
			Server: rSrv, Addresses: addrs, Params: params, Gen: genValues,
			Template: render.Template{Slug: slug, Version: srv.TemplateVersion},
		}, nil
	}, nil
}
