// Package provision builds a server from a template: the new-server form with
// its checks and live summary, Create, and the servers.provision job with its
// retry and Activate anyway.
package provision

import (
	"cmp"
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
	"net/netip"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/jmoiron/sqlx"
	"github.com/tikhonp/proxier/internal/modules/servers/conf"
	"github.com/tikhonp/proxier/internal/modules/servers/country"
	"github.com/tikhonp/proxier/internal/modules/servers/dns"
	"github.com/tikhonp/proxier/internal/modules/servers/dns/cloudflare"
	"github.com/tikhonp/proxier/internal/modules/servers/endpoint"
	"github.com/tikhonp/proxier/internal/modules/servers/finding"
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
	"github.com/tikhonp/proxier/internal/platform/geoip"
	"github.com/tikhonp/proxier/internal/platform/i18n"
	"github.com/tikhonp/proxier/internal/platform/jobs"
	"github.com/tikhonp/proxier/internal/platform/settings"
	"github.com/tikhonp/proxier/internal/platform/sshx"
	"github.com/tikhonp/proxier/internal/platform/vault"
)

const (
	JobType            = "servers.provision"
	rootPasswordSecret = "root_password"
	maxFailedError     = 2000
	secretMask         = "•••"
	geoTTL             = 10 * time.Minute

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

var (
	ErrNotAllowed = errors.New("provision: not allowed in this state")
	sshUserRE     = regexp.MustCompile(`^[a-z_][a-z0-9_-]{0,31}$`)
)

type (
	FormAddress struct {
		IP, Hostname string
		row          int
	}
	Form struct {
		IP, RootPassword, SSHIP, AccessMode, SSHUser, Setup, Country, Notes, Hostname string
		SSHPort, Version                                                              int
		TemplateID                                                                    int64
		Params                                                                        map[string]string
		CheckDNS, SkipDNS                                                             bool
		Addresses                                                                     []FormAddress
	}
	Msg struct {
		Key  string
		Args i18n.Args
	}
	FieldErrors map[string]Msg
	Summary     struct {
		Name, ManagementHostname, ProxyHostname, SSHIP, DNSRecord, DNSFound, Suggested string
		ManualDNS                                                                      bool
		Addresses, Endpoints                                                           []string
		Errors                                                                         FieldErrors
	}
	RoutedName   struct{ Hostname, Domain, Service, List string }
	RoutingGuard interface {
		Covering(ctx context.Context, hostnames []string) ([]RoutedName, error)
	}
	AddressSet  struct{ IPs, Hosts map[string]bool }
	ServerState struct {
		Server              store.Server
		Addrs               []render.Address
		Public, Secret, Gen map[string]string
		GenRows             []store.GeneratedValue
	}
	Deps struct {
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
	Service struct {
		Deps
		Now           func() time.Time
		ProxyTest     func(ctx context.Context, e endpoint.Endpoint, o proxy.Options) proxy.Result
		ProxyOptions  func(ctx context.Context, e endpoint.Endpoint, o proxy.Options) proxy.Options
		RemoteEnv     func(log *jobs.Logger) remote.Env
		SmokeAttempts int
		SmokeGap      time.Duration
		geoMu         sync.Mutex
		geo           map[string]geoEntry
	}
	geoEntry struct {
		country string
		at      time.Time
	}
	checked struct {
		form           Form
		prefix, found  string
		tpl            store.Template
		version, num   int
		man            *manifest.Manifest
		hostname       string
		manualDNS      bool
		public, secret map[string]string
	}
	jobPayload struct {
		ServerID     int64                  `json:"server_id"`
		OverwriteDNS bool                   `json:"overwrite_dns,omitempty"`
		SkipDNS      bool                   `json:"skip_dns,omitempty"`
		ProxyTest    map[string]proxyTiming `json:"proxy_test,omitempty"`
	}
	proxyTiming struct {
		FirstByteMS int `json:"first_byte_ms"`
		Kbps        int `json:"kbps"`
	}
	data struct {
		Payload jobPayload
		ServerState
		Slug  string
		Files map[string][]byte
		Man   *manifest.Manifest
	}
)

func (fe FieldErrors) Error() string {
	parts := make([]string, 0, len(fe))
	for k, v := range fe {
		parts = append(parts, k+": "+v.Key)
	}
	return "invalid: " + strings.Join(parts, "; ")
}

func (fe FieldErrors) add(field, key string, args ...any) {
	m := Msg{Key: key}
	if len(args) > 0 {
		m.Args = i18n.Args{}
		for i := 0; i+1 < len(args); i += 2 {
			m.Args[args[i].(string)] = args[i+1]
		}
	}
	fe[field] = m
}

func New(d Deps) *Service {
	return &Service{Deps: d, Now: time.Now, ProxyTest: proxy.Test, SmokeAttempts: 3, SmokeGap: 20 * time.Second}
}

func ServerKey(id int64) string     { return "server:" + strconv.FormatInt(id, 10) }
func ValidSSHUser(user string) bool { return sshUserRE.MatchString(user) }
func NormalizeHostname(h string) string {
	return strings.TrimSuffix(strings.ToLower(strings.TrimSpace(h)), ".")
}
func NeedsPassword(srv store.Server) bool {
	return !srv.KeyAccess() && (srv.FailedStep == StepPreflight || srv.FailedStep == StepInstallAccess)
}

// --- shared lifecycle primitives (also used by deploy / ipchange / retire / health)

func Hostnames(srv store.Server) []string {
	if srv.ProxyHostname != srv.ManagementHostname {
		return []string{srv.ManagementHostname, srv.ProxyHostname}
	}
	return []string{srv.ManagementHostname}
}

func SSHTarget(srv store.Server, user, password string) sshx.Target {
	return sshx.Target{
		Hop:          sshx.Hop{Address: net.JoinHostPort(srv.ConnectIP(), strconv.Itoa(srv.SSHPort)), User: user, Password: password, Subject: ServerKey(srv.ID)},
		FirstContact: sshx.PinOnFirstContact,
	}
}

func RemoteEnv(log *jobs.Logger, srv store.Server, custom func(*jobs.Logger) remote.Env) remote.Env {
	e := remote.Env{Log: log}
	if custom != nil {
		e = custom(log)
	}
	e.User, e.NoSudo = srv.LoginUser(), !srv.NeedsSudo()
	return e
}

func WriteKick(ctx context.Context, d *db.DB, js *jobs.System, fn func(*sqlx.Tx) error) error {
	if err := d.Write(ctx, fn); err != nil {
		return err
	}
	js.Kick()
	return nil
}

func RenderServer(srv store.Server) render.Server {
	ctry, loc := render.Where(srv.Country, srv.Prefix())
	return render.Server{
		Name: srv.Name, Number: srv.Number, IP: srv.IP, SSHIP: srv.ConnectIP(), SSHPort: srv.SSHPort,
		Country: ctry, Location: loc, ManagementHostname: srv.ManagementHostname, ProxyHostname: srv.ProxyHostname,
	}
}

func MarshalParams(m map[string]string) string {
	if len(m) == 0 {
		return "{}"
	}
	b, _ := json.Marshal(m)
	return string(b)
}

func ParseIPv4(raw string) (string, string) {
	if raw == "" {
		return "", "servers.err.ip_required"
	}
	addr, err := netip.ParseAddr(raw)
	if err != nil || !addr.Is4() || addr.Is4In6() {
		return "", "servers.err.ip_v4"
	}
	return addr.String(), ""
}

func ToRemoteFiles(in []render.RenderedFile) []remote.File {
	out := make([]remote.File, len(in))
	for i, f := range in {
		out[i] = remote.File{Path: f.Path, Mode: f.Mode, Content: f.Content}
	}
	return out
}

func LoadServerState(ctx context.Context, q sqlx.QueryerContext, v *vault.Vault, srv store.Server) (st ServerState, err error) {
	st.Server = srv
	extra, err := store.ServerAddresses(ctx, q, srv.ID)
	if err != nil {
		return st, err
	}
	st.Addrs, st.Public = RenderAddresses(srv, extra), store.ParseParams(srv.Params)
	if st.Secret, err = sealed.OpenParams(v, srv.ID, srv.ParamsSecret); err != nil {
		return st, err
	}
	if st.GenRows, err = store.GeneratedValues(ctx, q, srv.ID); err != nil {
		return st, err
	}
	st.Gen, err = sealed.OpenGenerated(v, srv.ID, st.GenRows)
	return st, err
}

func (s *Service) loadServerState(ctx context.Context, serverID int64) (ServerState, error) {
	srv, err := store.GetServer(ctx, s.DB.R, serverID)
	if err != nil {
		return ServerState{}, err
	}
	return LoadServerState(ctx, s.DB.R, s.Vault, srv)
}

func OpenEndpoints(ctx context.Context, q sqlx.QueryerContext, v *vault.Vault, serverID int64) ([]endpoint.Endpoint, error) {
	rows, err := store.Endpoints(ctx, q, serverID)
	if err != nil {
		return nil, err
	}
	return sealed.OpenEndpoints(v, rows)
}

func StoreDNSRecord(ctx context.Context, tx *sqlx.Tx, serverID int64, rec dns.Record, at db.Time) error {
	return store.UpsertDNSRecord(ctx, tx, store.DNSRecord{
		ServerID: serverID, Provider: rec.Provider, ZoneID: rec.ZoneID, Zone: rec.Zone, Name: rec.Name, Type: rec.Type, Content: rec.Content, RecordID: rec.RecordID,
	}, at)
}

func ParseTemplateVersion(ctx context.Context, tpls *templates.Service, templateID int64, n int) (*manifest.Manifest, map[string][]byte, error) {
	v, err := tpls.Version(ctx, templateID, n)
	if err != nil {
		return nil, nil, fmt.Errorf("load template version %d: %w", n, err)
	}
	m, fs := manifest.Parse(v.Files[manifest.Name])
	if m == nil {
		return nil, nil, fmt.Errorf("the manifest of version %d does not parse: %v", n, fs)
	}
	return m, v.Files, nil
}

func OpenDeployment(ctx context.Context, d *db.DB, v *vault.Vault, now time.Time, serverID int64, kind string, version int, params string, jobID int64, secrets sealed.DeploymentSecrets, checkOwner bool) (int64, error) {
	if dep, ok, err := store.RunningDeployment(ctx, d.R, serverID, kind); err != nil || ok {
		if err == nil && checkOwner && dep.JobID.Int64 != jobID {
			return 0, jobs.Permanent(errors.New("another job has an unfinished deployment on this server"))
		}
		return dep.ID, err
	}
	var id int64
	err := d.Write(ctx, func(tx *sqlx.Tx) error {
		var err error
		if id, err = store.InsertDeployment(ctx, tx, store.Deployment{
			ServerID: serverID, Kind: kind, TemplateVersion: version, Params: params, JobID: sql.NullInt64{Int64: jobID, Valid: true},
		}, db.At(now)); err != nil {
			return err
		}
		if blob := sealed.SealDeploymentSecrets(v, id, secrets); blob != nil {
			return store.SetDeploymentParamsSecret(ctx, tx, id, blob)
		}
		return nil
	})
	return id, err
}

func SaveDeployedFiles(ctx context.Context, d *db.DB, v *vault.Vault, depID int64, files []remote.File, changed int) error {
	return d.Write(ctx, func(tx *sqlx.Tx) error {
		rows := make([]store.DeployedFile, len(files))
		for i, f := range files {
			h := sha256.Sum256(f.Content)
			rows[i] = store.DeployedFile{DeploymentID: depID, Path: f.Path, Mode: int(f.Mode.Perm()), SHA256: hex.EncodeToString(h[:]), Content: sealed.SealFile(v, depID, f.Path, f.Content)}
		}
		if err := store.ReplaceDeployedFiles(ctx, tx, depID, rows); err != nil {
			return err
		}
		return store.SetDeploymentUploaded(ctx, tx, depID, changed)
	})
}

func StoreGenerated(ctx context.Context, d *db.DB, v *vault.Vault, now time.Time, serverID int64, created []string, all map[string]string) error {
	return d.Write(ctx, func(tx *sqlx.Tx) error {
		for _, k := range created {
			if err := store.PutGenerated(ctx, tx, serverID, k, sealed.SealGen(v, serverID, k, all[k]), db.At(now)); err != nil {
				return err
			}
		}
		return nil
	})
}

func StoreEndpoints(ctx context.Context, d *db.DB, v *vault.Vault, now time.Time, serverID int64, eps []endpoint.Endpoint, log *jobs.Logger) error {
	rows := sealed.SealEndpoints(v, serverID, eps)
	for _, row := range rows {
		log.Info("Endpoint %s: %s:%d (%s)", row.Key, row.Host, row.Port, row.DisplayName)
	}
	return d.Write(ctx, func(tx *sqlx.Tx) error { return store.ReplaceEndpoints(ctx, tx, serverID, rows, db.At(now)) })
}

func RunManifestSteps(ctx context.Context, env remote.Env, conn remote.Conn, dir string, log *jobs.Logger, raw []manifest.Step) error {
	var steps []manifest.Step
	for _, st := range raw {
		if st.Kind != "base-bootstrap" && st.Kind != "upload-files" {
			steps = append(steps, st)
		}
	}
	for i, st := range steps {
		log.Info("Template step %d of %d: %s", i+1, len(steps), st.Kind)
		if err := remote.RunStep(ctx, env, conn, dir, st); err != nil {
			return err
		}
	}
	return nil
}

func RunProxyTests(ctx context.Context, st *settings.Store, tplURL string, eps []endpoint.Endpoint, attempts int, gap time.Duration, log *jobs.Logger,
	testFn func(context.Context, endpoint.Endpoint, proxy.Options) proxy.Result,
	optFn func(context.Context, endpoint.Endpoint, proxy.Options) proxy.Options,
) (map[string]proxy.Result, error) {
	if testFn == nil {
		testFn = proxy.Test
	}
	url, timeout, stall, err := conf.ProxyTest(ctx, st, tplURL)
	if err != nil {
		return nil, err
	}
	base, out := proxy.Options{URL: url, Timeout: timeout, Stall: stall}, make(map[string]proxy.Result, len(eps))
	for _, e := range eps {
		opts := base
		if optFn != nil {
			opts = optFn(ctx, e, opts)
		}
		last, err := proxy.TestWithRetry(ctx, cmp.Or(attempts, 3), gap, e.Key, log, func() proxy.Result { return testFn(ctx, e, opts) })
		if err != nil {
			return nil, err
		}
		if !last.OK {
			return nil, fmt.Errorf("the proxy test through %s failed: %s: %s", e.Key, last.Class, last.Error)
		}
		out[e.Key] = last
	}
	return out, nil
}

func renderParams(m *manifest.Manifest, public, secret map[string]string, reveal bool) map[string]any {
	params := map[string]any{}
	for _, p := range m.Parameters {
		raw, ok := public[p.Key]
		if sv, isSec := secret[p.Key]; isSec {
			raw, ok = sv, true
			if !reveal {
				raw = secretMask
			}
		}
		if ok {
			params[p.Key] = render.ParamValue(p, raw)
		}
	}
	return params
}

// --- form, summary and Create

func (s *Service) Defaults(ctx context.Context) (access, setup string) {
	access, setup = store.AccessPassword, store.SetupFull
	if v, err := s.Settings.Get(ctx, conf.DefaultAccessKey); err == nil && v == store.AccessKey {
		access = store.AccessKey
	}
	if v, err := s.Settings.Get(ctx, conf.DefaultSetupKey); err == nil && v == store.SetupMinimal {
		setup = store.SetupMinimal
	}
	return
}

func (s *Service) check(ctx context.Context, f Form, withPassword bool) (*checked, FieldErrors) {
	errs, c := FieldErrors{}, &checked{form: f}
	c.form.SSHPort = cmp.Or(f.SSHPort, 22)
	c.form.IP, c.form.SSHIP = strings.TrimSpace(f.IP), strings.TrimSpace(f.SSHIP)
	if c.form.SSHIP != "" {
		if ip, err := netip.ParseAddr(c.form.SSHIP); err != nil || ip.Zone() != "" || ip.IsUnspecified() || ip.IsMulticast() {
			errs.add("ssh_ip", "servers.err.ssh_ip")
		} else {
			c.form.SSHIP = ip.Unmap().String()
		}
	}
	ipOK := false
	if norm, key := ParseIPv4(c.form.IP); key != "" {
		errs.add("ip", key)
	} else {
		c.form.IP, ipOK = norm, true
		if other, ok, err := store.HolderOfIP(ctx, s.DB.R, c.form.IP); err == nil && ok {
			k := "servers.err.ip_used"
			if other.Previous {
				k = "servers.err.ip_previous"
			}
			errs.add("ip", k, "name", other.Name)
		}
	}
	if c.form.SSHIP == c.form.IP {
		c.form.SSHIP = ""
	}
	if c.form.SSHPort < 1 || c.form.SSHPort > 65535 {
		errs.add("ssh_port", "servers.err.ssh_port")
	}
	defAccess, defSetup := s.Defaults(ctx)
	c.form.AccessMode, c.form.Setup = cmp.Or(strings.TrimSpace(f.AccessMode), defAccess), cmp.Or(strings.TrimSpace(f.Setup), defSetup)
	if c.form.AccessMode != store.AccessPassword && c.form.AccessMode != store.AccessKey {
		errs.add("access", "servers.err.access_unknown")
	}
	if c.form.Setup != store.SetupFull && c.form.Setup != store.SetupMinimal {
		errs.add("setup", "servers.err.setup_unknown")
	}
	if c.form.AccessMode == store.AccessKey {
		c.form.SSHUser = cmp.Or(strings.TrimSpace(f.SSHUser), "root")
		if !ValidSSHUser(c.form.SSHUser) {
			errs.add("ssh_user", "servers.err.ssh_user_invalid")
		}
		if c.form.SSHUser == "root" && c.form.Setup == store.SetupFull {
			errs.add("setup", "servers.err.root_key_full_setup")
		}
	} else {
		c.form.SSHUser = remote.DeployUser
		if c.form.AccessMode == store.AccessPassword && withPassword && f.RootPassword == "" {
			errs.add("root_password", "servers.err.password_required")
		}
	}
	if utf8.RuneCountInString(f.Notes) > 10000 {
		errs.add("notes", "servers.err.notes_long")
	}
	switch c.form.Country = strings.TrimSpace(f.Country); {
	case c.form.Country == "":
		errs.add("country", "servers.err.country_required")
	case !country.Valid(c.form.Country):
		errs.add("country", "servers.err.country_unknown")
	default:
		c.prefix = country.Prefix(c.form.Country)
	}
	switch tpl, err := store.GetTemplate(ctx, s.DB.R, f.TemplateID); {
	case err != nil:
		errs.add("template", "servers.err.template_missing")
	case !tpl.ArchivedAt.IsZero():
		errs.add("template", "servers.err.template_archived")
	default:
		c.tpl, c.version = tpl, cmp.Or(f.Version, tpl.DefaultVersion)
		if c.version == 0 {
			errs.add("template", "servers.err.no_version")
		} else if v, err := s.Templates.Version(ctx, tpl.ID, c.version); err != nil {
			errs.add("version", "servers.err.version_missing", "version", c.version)
		} else if m, fs := manifest.Parse(v.Files[manifest.Name]); m == nil || !(finding.Report{Findings: fs}).OK() {
			errs.add("template", "servers.err.manifest_broken")
		} else {
			c.man = m
			c.public, c.secret = checkParams(m, f.Params, errs)
		}
	}
	s.checkHostnameAndDNS(ctx, c, f, ipOK, withPassword, errs)
	return c, errs
}

func (s *Service) checkHostnameAndDNS(ctx context.Context, c *checked, f Form, ipOK, withPassword bool, errs FieldErrors) {
	c.form.Hostname = NormalizeHostname(f.Hostname)
	typed := c.form.Hostname != ""
	if c.prefix != "" {
		c.num, _ = store.NextNumber(ctx, s.DB.R, c.prefix)
	}
	if typed {
		if render.ValidHostname(c.form.Hostname) != nil {
			errs.add("hostname", "servers.err.hostname_invalid")
		} else {
			c.hostname = c.form.Hostname
		}
	} else if pattern, err := s.Settings.Get(ctx, conf.HostnamePatternKey); err == nil && pattern == "" {
		errs.add("hostname", "servers.err.no_hostname_pattern")
	} else if c.prefix != "" && err == nil {
		if h, herr := render.Hostname(pattern, c.prefix, c.num); herr != nil {
			errs.add("hostname", "servers.err.hostname_pattern")
		} else {
			c.hostname = h
		}
	}
	if c.hostname != "" {
		if name, ok, err := store.HolderOfHostname(ctx, s.DB.R, c.hostname); err == nil && ok && (typed || name != fmt.Sprintf("%s-%d", c.prefix, c.num)) {
			errs.add("hostname", "servers.err.hostname_used", "host", c.hostname, "name", name)
		}
		if s.Routing != nil {
			if g := s.Routing(); g != nil {
				if hits, err := g.Covering(ctx, []string{c.hostname}); err != nil {
					errs.add("routing", "servers.err.routing_check", "error", err.Error())
				} else if len(hits) > 0 {
					r := hits[0]
					errs.add("routing", "servers.err.routed", "host", r.Hostname, "domain", r.Domain, "service", r.Service, "list", r.List)
				}
			}
		}
	}
	token, terr := s.Settings.Get(ctx, cloudflare.TokenKey)
	switch noCF := terr == nil && token == ""; {
	case noCF && typed:
		c.manualDNS = c.hostname != ""
	case noCF:
		errs.add("dns", "servers.err.no_cloudflare")
	case c.hostname != "":
		switch _, ok, err := s.DNS().Covers(ctx, c.hostname); {
		case (errors.Is(err, dns.ErrNotConfigured) || (err == nil && !ok)) && typed:
			c.manualDNS = true
		case errors.Is(err, dns.ErrNotConfigured):
			errs.add("dns", "servers.err.no_cloudflare")
		case err != nil:
			errs.add("dns", "servers.err.dns_check", "error", err.Error())
		case !ok:
			errs.add("dns", "servers.err.not_covered", "host", c.hostname)
		}
	}
	c.form.Addresses = nil
	used := NewAddressSet(c.form.IP, c.hostname)
	for i, row := range f.Addresses {
		ip, host := strings.TrimSpace(row.IP), NormalizeHostname(row.Hostname)
		if ip == "" && host == "" {
			continue
		}
		nip, nhost, rowErrs := CheckAddress(ctx, s.DB.R, 0, used, ip, host)
		rowFieldErrors(errs, i, rowErrs)
		if len(rowErrs) == 0 {
			c.form.Addresses = append(c.form.Addresses, FormAddress{IP: nip, Hostname: nhost, row: i})
		}
	}
	if c.manualDNS && !f.SkipDNS && (withPassword || f.CheckDNS) && ipOK {
		if found, err := s.Waiter().Check(ctx, c.hostname, c.form.IP); err != nil {
			errs.add("dns", "servers.err.dns_manual_check", "host", c.hostname, "error", err.Error())
		} else if !found.OK {
			errs.add("dns", "servers.err.dns_manual_missing", "host", c.hostname, "ip", c.form.IP, "said", found.Said)
		} else {
			c.found = found.Said
		}
	}
}

func rowFieldErrors(errs FieldErrors, row int, rowErrs FieldErrors) {
	if m, bad := rowErrs["ip"]; bad {
		errs[fmt.Sprintf("addr_ip_%d", row)] = m
	}
	if m, bad := rowErrs["hostname"]; bad {
		errs[fmt.Sprintf("addr_host_%d", row)] = m
	}
}

func checkParams(m *manifest.Manifest, given map[string]string, errs FieldErrors) (public, secret map[string]string) {
	public, secret = map[string]string{}, map[string]string{}
	for _, p := range m.Parameters {
		raw := strings.TrimSpace(given[p.Key])
		if raw == "" && p.Default != nil {
			raw = *p.Default
		}
		if raw == "" {
			if p.Required {
				errs.add("param."+p.Key, "servers.err.param_required", "label", p.Label)
			}
			continue
		}
		if key := render.ParamProblem(p, raw); key != "" {
			errs.add("param."+p.Key, key, "label", p.Label)
			continue
		}
		if p.Secret {
			secret[p.Key] = raw
		} else {
			public[p.Key] = raw
		}
	}
	return
}

func (s *Service) Summarize(ctx context.Context, f Form, suggest bool) Summary {
	c, errs := s.check(ctx, f, false)
	sum := Summary{SSHIP: c.form.SSHIP, Errors: errs}
	if suggest {
		if cc := s.country(ctx, c.form.IP); country.Valid(cc) {
			sum.Suggested = cc
		}
	}
	if c.prefix == "" || c.hostname == "" {
		return sum
	}
	sum.Name, sum.ManagementHostname, sum.ProxyHostname = fmt.Sprintf("%s-%d", c.prefix, c.num), c.hostname, c.hostname
	if c.manualDNS {
		sum.ManualDNS, sum.DNSFound, sum.DNSRecord = true, c.found, fmt.Sprintf("A %s → %s", c.hostname, c.form.IP)
	} else {
		sum.DNSRecord = fmt.Sprintf("A %s → %s, DNS only, TTL 60", c.hostname, c.form.IP)
	}
	for _, a := range c.form.Addresses {
		sum.Addresses = append(sum.Addresses, a.IP+" → "+a.Hostname)
	}
	if c.man != nil {
		var keys []string
		for _, e := range c.man.Endpoints {
			if e.Address == 0 || e.Address <= 1+len(c.form.Addresses) {
				keys = append(keys, e.Key)
			}
		}
		for _, k := range keys {
			sum.Endpoints = append(sum.Endpoints, endpoint.DisplayName(country.Flag(c.form.Country), country.Name(c.form.Country, "en"), c.num, k, len(keys) > 1))
		}
	}
	return sum
}

func (s *Service) country(ctx context.Context, ip string) string {
	if _, err := netip.ParseAddr(ip); err != nil {
		return ""
	}
	s.geoMu.Lock()
	e, ok := s.geo[ip]
	s.geoMu.Unlock()
	if ok && s.Now().Sub(e.at) < geoTTL {
		return e.country
	}
	pattern, err := s.Settings.Get(ctx, conf.IPCountryURLKey)
	if err != nil || pattern == "" {
		return ""
	}
	cc := geoip.Lookup(ctx, pattern, ip)
	s.geoMu.Lock()
	if s.geo == nil {
		s.geo = map[string]geoEntry{}
	}
	s.geo[ip] = geoEntry{country: cc, at: s.Now()}
	s.geoMu.Unlock()
	return cc
}

func (s *Service) Create(ctx context.Context, f Form, actor string) (id int64, err error) {
	c, errs := s.check(ctx, f, true)
	if len(errs) > 0 {
		return 0, errs
	}
	err = WriteKick(ctx, s.DB, s.Jobs, func(tx *sqlx.Tx) error {
		number, err := store.NextNumber(ctx, tx, c.prefix)
		if err != nil {
			return err
		}
		host := c.form.Hostname
		if host == "" {
			pattern, err := s.Settings.Get(ctx, conf.HostnamePatternKey)
			if err == nil {
				host, err = render.Hostname(pattern, c.prefix, number)
			}
			if err != nil {
				return err
			}
		}
		if name, ok, err := store.HolderOfHostname(ctx, tx, host); err != nil {
			return err
		} else if ok {
			return FieldErrors{"hostname": {Key: "servers.err.hostname_used", Args: i18n.Args{"host": host, "name": name}}}
		}
		now := db.At(s.Now())
		id, err = store.InsertServer(ctx, tx, store.NewServer{
			Country: c.form.Country, Number: number, Name: fmt.Sprintf("%s-%d", c.prefix, number), IP: c.form.IP, SSHPort: c.form.SSHPort,
			AccessMode: c.form.AccessMode, SSHUser: c.form.SSHUser, Setup: c.form.Setup, SSHIP: c.form.SSHIP,
			ManagementHostname: host, ProxyHostname: host, TemplateID: c.tpl.ID, TemplateVersion: c.version,
			Params: MarshalParams(c.public), Notes: f.Notes, ManualDNS: c.manualDNS,
		}, now, func(id int64) []byte { return sealed.SealParams(s.Vault, id, c.secret) })
		if errors.Is(err, store.ErrIPInUse) {
			return FieldErrors{"ip": {Key: "servers.err.ip_used", Args: i18n.Args{"name": "?"}}}
		}
		if err != nil {
			return err
		}
		used := NewAddressSet(c.form.IP, host)
		for _, a := range c.form.Addresses {
			if _, _, rowErrs := CheckAddress(ctx, tx, id, used, a.IP, a.Hostname); len(rowErrs) > 0 {
				out := FieldErrors{}
				rowFieldErrors(out, a.row, rowErrs)
				return out
			}
			if _, err := store.InsertAddress(ctx, tx, id, a.IP, a.Hostname, now); err != nil {
				return err
			}
		}
		secrets := map[string]string{}
		if c.form.AccessMode == store.AccessPassword {
			secrets[rootPasswordSecret] = f.RootPassword
		}
		job, err := s.Jobs.Enqueue(ctx, tx, jobs.Request{
			Type: JobType, Payload: jobPayload{ServerID: id, SkipDNS: f.SkipDNS}, Secrets: secrets, ResourceKey: ServerKey(id), CreatedBy: actor,
		})
		if err != nil {
			return err
		}
		if err := store.SetProvisionJob(ctx, tx, id, job.ID); err != nil {
			return err
		}
		_, err = s.Events.Record(ctx, tx, events.Event{Type: "server.created", Subject: store.ServerSubject(id), Actor: actor,
			Payload: map[string]any{"ip": c.form.IP, "ssh_ip": c.form.SSHIP, "country": c.form.Country, "hostname": host, "manual_dns": c.manualDNS, "template_version": c.version, "access": c.form.AccessMode, "setup": c.form.Setup}})
		return err
	})
	return id, err
}

// --- addresses

func RenderAddresses(srv store.Server, extra []store.Address) []render.Address {
	out := make([]render.Address, 0, 1+len(extra))
	out = append(out, render.Address{IP: srv.IP, Hostname: srv.ProxyHostname, Number: 1, Primary: true})
	for _, a := range extra {
		out = append(out, render.Address{IP: a.IP, Hostname: a.Hostname, Number: a.Position})
	}
	return out
}

func NewAddressSet(primaryIP string, hosts ...string) *AddressSet {
	a := &AddressSet{IPs: map[string]bool{}, Hosts: map[string]bool{}}
	if _, err := netip.ParseAddr(primaryIP); err == nil {
		a.IPs[primaryIP] = true
	}
	for _, h := range hosts {
		if h != "" {
			a.Hosts[h] = true
		}
	}
	return a
}

func CheckAddress(ctx context.Context, q sqlx.QueryerContext, selfID int64, used *AddressSet, ip, host string) (nip, nhost string, errs FieldErrors) {
	errs, nip, nhost = FieldErrors{}, ip, NormalizeHostname(host)
	if norm, key := ParseIPv4(ip); key != "" {
		errs.add("ip", key)
	} else if nip = norm; used.IPs[nip] {
		errs.add("ip", "servers.err.addr_ip_dup", "ip", nip)
	} else if holder, taken, err := store.HolderOfIP(ctx, q, nip); err != nil {
		errs.add("ip", "servers.err.addr_check", "error", err.Error())
	} else if taken && selfID != 0 && holder.ServerID == selfID {
		errs.add("ip", "servers.err.addr_ip_dup", "ip", nip)
	} else if taken {
		errs.add("ip", "servers.err.addr_ip_used", "name", holder.Name)
	} else if name, taken, err := store.AddressHolder(ctx, q, nip); err != nil {
		errs.add("ip", "servers.err.addr_check", "error", err.Error())
	} else if taken {
		errs.add("ip", "servers.err.addr_ip_used", "name", name)
	} else {
		used.IPs[nip] = true
	}
	switch {
	case nhost == "":
		errs.add("hostname", "servers.err.hostname_required")
	case render.ValidHostname(nhost) != nil:
		errs.add("hostname", "servers.err.hostname_invalid")
	case used.Hosts[nhost]:
		errs.add("hostname", "servers.err.addr_host_dup", "host", nhost)
	default:
		name, taken, err := store.HolderOfHostname(ctx, q, nhost)
		if err == nil && !taken {
			name, taken, err = store.AddressHostnameHolder(ctx, q, nhost)
		}
		if err != nil {
			errs.add("hostname", "servers.err.addr_check", "error", err.Error())
		} else if taken {
			errs.add("hostname", "servers.err.addr_host_used", "name", name)
		} else {
			used.Hosts[nhost] = true
		}
	}
	return
}

// --- provisioning job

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
	rstep := func(name string, fn func(context.Context, *jobs.Run, *data, *render.Rendered) error) jobs.Step {
		return step(name, func(ctx context.Context, r *jobs.Run, d *data) error {
			ren, err := d.render()
			if err != nil {
				return err
			}
			return fn(ctx, r, d, ren)
		})
	}
	return jobs.Type{
		Name: JobType, Queue: jobs.Provisioning, MaxAttempts: 1,
		Steps: []jobs.Step{
			step(StepPreflight, s.preflight),
			step(StepInstallAccess, s.installAccess),
			step(StepBootstrap, func(ctx context.Context, r *jobs.Run, d *data) error {
				return s.withSSH(ctx, r, d.Server, func(c *sshx.Client, env remote.Env) error {
					if d.Server.MinimalSetup() {
						r.Log().Info("Server setup is deploy-only: no SSH hardening, firewall or TCP BBR")
						return remote.MinimalBootstrap(ctx, env, c)
					}
					return remote.BaseBootstrap(ctx, env, c, func(ctx context.Context) (remote.Conn, error) { return s.connect(ctx, r, d.Server) }, d.Server.SSHPort, d.Man.Ports)
				})
			}),
			step(StepDNS, s.dnsStep),
			step(StepGenerated, s.generatedValues),
			rstep(StepUpload, s.uploadFiles),
			rstep(StepInstall, func(ctx context.Context, r *jobs.Run, d *data, ren *render.Rendered) error {
				return s.withSSH(ctx, r, d.Server, func(c *sshx.Client, env remote.Env) error {
					return RunManifestSteps(ctx, env, c, d.Man.Dir, r.Log(), ren.Install)
				})
			}),
			rstep(StepEndpoints, func(ctx context.Context, r *jobs.Run, d *data, ren *render.Rendered) error {
				eps, err := sealed.Endpoints(ren.Endpoints, country.Flag(d.Server.Country), country.Name(d.Server.Country, "en"), d.Server.Number)
				if err != nil {
					return err
				}
				return StoreEndpoints(ctx, s.DB, s.Vault, s.Now(), d.Server.ID, eps, r.Log())
			}),
			rstep(StepSelfCheck, func(ctx context.Context, r *jobs.Run, d *data, ren *render.Rendered) error {
				return s.withSSH(ctx, r, d.Server, func(c *sshx.Client, env remote.Env) error {
					return remote.SelfCheckReport(ctx, env, c, d.Man.Dir, ren.Checks, remote.DefaultThresholds)
				})
			}),
			rstep(StepSmokeTest, s.smokeTest),
			step(StepActivate, func(ctx context.Context, r *jobs.Run, d *data) error {
				return s.DB.Write(ctx, func(tx *sqlx.Tx) error {
					return s.activateTx(ctx, tx, d.Server, r.Info().Actor(), map[string]any{"proxy_test": d.Payload.ProxyTest, "forced": false})
				})
			}),
		},
		OnFailed: func(ctx context.Context, tx *sqlx.Tx, j jobs.Info, cause error) error {
			return s.stopped(ctx, tx, j, cause.Error(), false)
		},
		OnCancelled: func(ctx context.Context, tx *sqlx.Tx, j jobs.Info, _ string) error {
			return s.stopped(ctx, tx, j, "cancelled", true)
		},
	}
}

func (s *Service) load(ctx context.Context, r *jobs.Run) (*data, error) {
	d := &data{}
	if err := r.Payload(&d.Payload); err != nil {
		return nil, err
	}
	st, err := s.loadServerState(ctx, d.Payload.ServerID)
	if err != nil {
		return nil, fmt.Errorf("load server %d: %w", d.Payload.ServerID, err)
	}
	tpl, err := store.GetTemplate(ctx, s.DB.R, st.Server.TemplateID)
	if err != nil {
		return nil, err
	}
	m, files, err := ParseTemplateVersion(ctx, s.Templates, st.Server.TemplateID, st.Server.TemplateVersion)
	if err != nil {
		return nil, err
	}
	for _, mp := range []map[string]string{st.Secret, st.Gen} {
		for _, val := range mp {
			r.Log().Redact(val)
		}
	}
	maps.Copy(st.Public, st.Secret)
	d.ServerState, d.Slug, d.Files, d.Man = st, tpl.Slug, files, m
	return d, nil
}

func (d *data) render() (*render.Rendered, error) {
	out, fs := render.Render(d.Man, d.Files, render.Context{
		Server: RenderServer(d.Server), Addresses: d.Addrs, Params: renderParams(d.Man, d.Public, nil, true), Gen: d.Gen,
		Template: render.Template{Slug: d.Slug, Version: d.Server.TemplateVersion},
	})
	for _, f := range fs {
		if f.Severity == "error" {
			return nil, fmt.Errorf("rendering the template: %s", f)
		}
	}
	return out, nil
}

func (s *Service) connect(ctx context.Context, r *jobs.Run, srv store.Server) (*sshx.Client, error) {
	return s.SSH.Connect(ctx, SSHTarget(srv, srv.LoginUser(), ""), r.Log())
}

func (s *Service) connectRoot(ctx context.Context, r *jobs.Run, srv store.Server, missingMsg string) (*sshx.Client, error) {
	pw, ok, _ := r.Secret(rootPasswordSecret)
	if !ok || pw == "" {
		return nil, jobs.Permanent(errors.New(missingMsg))
	}
	c, err := s.SSH.Connect(ctx, SSHTarget(srv, "root", pw), r.Log())
	if errors.Is(err, sshx.ErrAuth) {
		return nil, jobs.Permanent(errors.New("authentication failed: the server refused the root password"))
	}
	return c, err
}

func (s *Service) withSSH(ctx context.Context, r *jobs.Run, srv store.Server, fn func(*sshx.Client, remote.Env) error) error {
	c, err := s.connect(ctx, r, srv)
	if err != nil {
		return err
	}
	defer func() { _ = c.Close() }()
	return fn(c, RemoteEnv(r.Log(), srv, s.RemoteEnv))
}

func (s *Service) preflight(ctx context.Context, r *jobs.Run, d *data) error {
	if len(d.Man.Endpoints) == 0 {
		return jobs.Permanent(errors.New("the template declares no endpoint"))
	}
	env := RemoteEnv(r.Log(), d.Server, s.RemoteEnv)
	var c *sshx.Client
	var err error
	if d.Server.KeyAccess() {
		r.Log().Info("Connecting to %s:%d as %s with Proxier's key", d.Server.ConnectIP(), d.Server.SSHPort, d.Server.LoginUser())
		if c, err = s.connect(ctx, r, d.Server); err != nil {
			if errors.Is(err, sshx.ErrAuth) {
				return jobs.Permanent(fmt.Errorf("authentication failed: the server refused Proxier's key for %s; put Proxier's public key (Settings → SSH) into that account's authorized_keys", d.Server.LoginUser()))
			}
			return err
		}
		defer func() { _ = c.Close() }()
		if err := remote.VerifyAccess(ctx, env, c); err != nil {
			return jobs.Permanent(fmt.Errorf("key login as %s works, but root commands do not: %w", d.Server.LoginUser(), err))
		}
	} else {
		r.Log().Info("Connecting to %s:%d as root", d.Server.ConnectIP(), d.Server.SSHPort)
		if c, err = s.connectRoot(ctx, r, d.Server, "the root password is needed; use Retry and enter it"); err != nil {
			return err
		}
		defer func() { _ = c.Close() }()
	}
	_, err = remote.Preflight(ctx, env, c, d.Man.Requires, d.Man.Ports)
	return err
}

func (s *Service) installAccess(ctx context.Context, r *jobs.Run, d *data) error {
	env := RemoteEnv(r.Log(), d.Server, s.RemoteEnv)
	if d.Server.KeyAccess() {
		r.Log().Info("Access for %s is the account's own: Proxier's key is already installed", d.Server.LoginUser())
		return nil
	}
	if c, err := s.connect(ctx, r, d.Server); err == nil {
		defer func() { _ = c.Close() }()
		if remote.VerifyAccess(ctx, env, c) == nil {
			r.Log().Info("Access for %s is already in place", remote.DeployUser)
			return r.DeleteSecret(ctx, rootPasswordSecret)
		}
	} else if !errors.Is(err, sshx.ErrAuth) {
		return err
	}
	root, err := s.connectRoot(ctx, r, d.Server, "the root password is needed again; use Retry and enter it")
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	line, _, err := s.SSH.PublicKey(ctx)
	if err != nil {
		return err
	}
	personal, err := s.SSH.PersonalKeys(ctx)
	if err != nil {
		return err
	}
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

func (s *Service) dnsStep(ctx context.Context, r *jobs.Run, d *data) error {
	srv, w, zones := d.Server, s.Waiter(), map[string]string{}
	names := Hostnames(srv)
	if srv.ManualDNS && d.Payload.SkipDNS {
		r.Log().Info("The DNS check is skipped: %s is a record made by hand, and the member checks it", srv.ManagementHostname)
		return nil
	}
	if !srv.ManualDNS {
		drv := s.DNS()
		for _, name := range names {
			rec, err := drv.Ensure(ctx, name, srv.IP, srv.Name, d.Payload.OverwriteDNS)
			var conflict *dns.ConflictError
			if errors.As(err, &conflict) {
				return jobs.Permanent(fmt.Errorf("%s already points to %s and Proxier did not create that record; retry and choose Overwrite to replace it", conflict.Name, conflict.Content))
			}
			if err != nil {
				return err
			}
			if err := s.DB.Write(ctx, func(tx *sqlx.Tx) error { return StoreDNSRecord(ctx, tx, srv.ID, rec, db.At(s.Now())) }); err != nil {
				return err
			}
			zones[name] = rec.Zone
			r.Log().Info("DNS record %s → %s is in place (DNS only, TTL 60)", name, srv.IP)
		}
	}
	for _, name := range names {
		zone := zones[name]
		if srv.ManualDNS {
			r.Log().Info("%s is in none of the Cloudflare zones: its record is made by hand. Waiting for resolvers to show %s", name, name)
			zone = w.Apex(ctx, name)
		} else {
			r.Log().Info("Waiting for resolvers to show %s", name)
		}
		if err := w.Wait(ctx, zone, name, srv.IP, r.Log()); errors.Is(err, dns.ErrNotVisible) {
			if srv.ManualDNS {
				return fmt.Errorf("%s does not point to %s on every resolver. Make sure the record A %s → %s exists at your DNS provider, then retry: %w", name, srv.IP, name, srv.IP, err)
			}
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
	if err := StoreGenerated(ctx, s.DB, s.Vault, s.Now(), d.Server.ID, created, all); err != nil {
		return err
	}
	for _, k := range created {
		r.Log().Redact(all[k])
	}
	r.Log().Info("Generated %d values: %s", len(created), strings.Join(created, ", "))
	return nil
}

func (s *Service) uploadFiles(ctx context.Context, r *jobs.Run, d *data, rendered *render.Rendered) error {
	srv := d.Server
	if _, err := sealed.Endpoints(rendered.Endpoints, country.Flag(srv.Country), country.Name(srv.Country, "en"), srv.Number); err != nil {
		return jobs.Permanent(err)
	}
	dep, err := OpenDeployment(ctx, s.DB, s.Vault, s.Now(), srv.ID, "provision", srv.TemplateVersion, srv.Params, r.Info().ID, sealed.DeploymentSecrets{Params: d.Secret, Gen: d.Gen}, false)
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
	files := ToRemoteFiles(rendered.Files)
	if err := s.withSSH(ctx, r, srv, func(c *sshx.Client, env remote.Env) error {
		_, err := remote.UploadFiles(ctx, env, c, d.Man.Dir, files, previous)
		return err
	}); err != nil {
		return err
	}
	return SaveDeployedFiles(ctx, s.DB, s.Vault, dep, files, len(files))
}

func (s *Service) smokeTest(ctx context.Context, r *jobs.Run, d *data, rendered *render.Rendered) error {
	eps, err := OpenEndpoints(ctx, s.DB.R, s.Vault, d.Server.ID)
	if err != nil {
		return err
	}
	res, err := RunProxyTests(ctx, s.Settings, rendered.ProxyTestURL, eps, s.SmokeAttempts, s.SmokeGap, r.Log(), s.ProxyTest, s.ProxyOptions)
	if err != nil {
		return err
	}
	d.Payload.ProxyTest = make(map[string]proxyTiming, len(res))
	for k, v := range res {
		d.Payload.ProxyTest[k] = proxyTiming{FirstByteMS: v.FirstByteMS, Kbps: v.ThroughputKbps}
	}
	return r.SavePayload(ctx, d.Payload)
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

func (s *Service) stopped(ctx context.Context, tx *sqlx.Tx, j jobs.Info, errText string, cancelled bool) error {
	id, err := strconv.ParseInt(strings.TrimPrefix(j.ResourceKey, "server:"), 10, 64)
	if err != nil {
		return fmt.Errorf("job %d has no server: %w", j.ID, err)
	}
	errText = errText[:min(len(errText), maxFailedError)]
	if err := store.MarkFailed(ctx, tx, id, j.Step, errText); err != nil {
		return err
	}
	if err := store.FailRunningDeployments(ctx, tx, j.ID, errText, db.At(s.Now())); err != nil {
		return err
	}
	pl := map[string]any{"step": j.Step, "error": errText}
	if cancelled {
		pl["cancelled"] = true
	}
	_, err = s.Events.Record(ctx, tx, events.Event{Type: "server.provisioning_failed", Subject: store.ServerSubject(id), Actor: j.Actor(), Payload: pl})
	return err
}

func (s *Service) Retry(ctx context.Context, serverID int64, rootPassword string, overwriteDNS bool, actor string) (newID int64, err error) {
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
	err = WriteKick(ctx, s.DB, s.Jobs, func(tx *sqlx.Tx) error {
		if newID, err = s.Jobs.RetryWithTx(ctx, tx, srv.ProvisionJobID.Int64, actor, opts); err != nil {
			return err
		}
		if err := store.MarkProvisioning(ctx, tx, serverID, newID); err != nil {
			return err
		}
		return store.ReopenDeployment(ctx, tx, serverID, newID, "provision")
	})
	return newID, err
}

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

func (s *Service) PreviewContext(ctx context.Context, serverID int64, reveal bool) (func(m *manifest.Manifest, slug string) (render.Context, error), error) {
	st, err := s.loadServerState(ctx, serverID)
	if err != nil {
		return nil, err
	}
	rSrv := RenderServer(st.Server)
	return func(m *manifest.Manifest, slug string) (render.Context, error) {
		all, _, err := gen.Ensure(m.Generated, st.Gen)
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
		return render.Context{
			Server: rSrv, Addresses: st.Addrs, Params: renderParams(m, st.Public, st.Secret, reveal), Gen: genValues,
			Template: render.Template{Slug: slug, Version: st.Server.TemplateVersion},
		}, nil
	}, nil
}
