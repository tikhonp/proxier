// Package provision builds a server from a template: the new-server form with
// its checks and live summary, Create, and the servers.provision job with its
// retry and Activate anyway (docs/processes/servers/server-provisioning.md).
package provision

import (
	"cmp"
	"context"
	"errors"
	"fmt"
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
	"github.com/tikhonp/proxier/internal/modules/servers/manifest"
	"github.com/tikhonp/proxier/internal/modules/servers/remote"
	"github.com/tikhonp/proxier/internal/modules/servers/render"
	"github.com/tikhonp/proxier/internal/modules/servers/sealed"
	"github.com/tikhonp/proxier/internal/modules/servers/store"
	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/geoip"
	"github.com/tikhonp/proxier/internal/platform/i18n"
	"github.com/tikhonp/proxier/internal/platform/jobs"
)

// FormAddress is one additional address row of the new-server form.
type FormAddress struct {
	IP, Hostname string
	row          int
}

// Form is what the new-server form posts.
type Form struct {
	IP, RootPassword, SSHIP string
	SSHPort                 int
	AccessMode, SSHUser     string
	Setup, Country          string
	TemplateID              int64
	Version                 int
	Params                  map[string]string
	Notes, Hostname         string
	CheckDNS, SkipDNS       bool
	Addresses               []FormAddress
}

// Msg is a refusal: an i18n key and its arguments.
type Msg struct {
	Key  string
	Args i18n.Args
}

// FieldErrors maps a form field to why it was refused.
type FieldErrors map[string]Msg

func (fe FieldErrors) Error() string {
	parts := make([]string, 0, len(fe))
	for k, v := range fe {
		parts = append(parts, k+": "+v.Key)
	}
	return "invalid: " + strings.Join(parts, "; ")
}

// Summary is what the live summary shows while the admin types.
type Summary struct {
	Name, ManagementHostname, ProxyHostname, SSHIP string
	DNSRecord                                      string
	ManualDNS                                      bool
	DNSFound                                       string
	Addresses, Endpoints                           []string
	Suggested                                      string
	Errors                                         FieldErrors
}

const geoTTL = 10 * time.Minute

type geoEntry struct {
	country string
	at      time.Time
}

type geoCache struct {
	mu sync.Mutex
	m  map[string]geoEntry
}

type checked struct {
	form           Form
	prefix         string
	tpl            store.Template
	version        int
	man            *manifest.Manifest
	number         int
	hostname       string
	manualDNS      bool
	found          string
	public, secret map[string]string
}

func fe(errs FieldErrors, field, key string, args ...any) {
	m := Msg{Key: key}
	if len(args) > 0 {
		m.Args = i18n.Args{}
		for i := 0; i+1 < len(args); i += 2 {
			m.Args[args[i].(string)] = args[i+1]
		}
	}
	errs[field] = m
}

var sshUserRE = regexp.MustCompile(`^[a-z_][a-z0-9_-]{0,31}$`)

// ValidSSHUser reports whether user can be the account Proxier logs in as.
func ValidSSHUser(user string) bool { return sshUserRE.MatchString(user) }

// NormalizeHostname trims, lowercases, and drops any trailing dot.
func NormalizeHostname(h string) string {
	return strings.TrimSuffix(strings.ToLower(strings.TrimSpace(h)), ".")
}

func parseIPv4(raw string) (string, string) {
	if raw == "" {
		return "", "servers.err.ip_required"
	}
	addr, err := netip.ParseAddr(raw)
	if err != nil || !addr.Is4() || addr.Is4In6() {
		return "", "servers.err.ip_v4"
	}
	return addr.String(), ""
}

// Defaults is what Settings → Servers starts a new server's form with.
func (s *Service) Defaults(ctx context.Context) (access, setup string) {
	access, setup = store.AccessPassword, store.SetupFull
	if v, err := s.Settings.Get(ctx, conf.DefaultAccessKey); err == nil && v == store.AccessKey {
		access = store.AccessKey
	}
	if v, err := s.Settings.Get(ctx, conf.DefaultSetupKey); err == nil && v == store.SetupMinimal {
		setup = store.SetupMinimal
	}
	return access, setup
}

func (s *Service) check(ctx context.Context, f Form, withPassword bool) (*checked, FieldErrors) {
	errs := FieldErrors{}
	c := &checked{form: f}
	c.form.SSHPort = cmp.Or(f.SSHPort, 22)
	c.form.IP, c.form.SSHIP = strings.TrimSpace(f.IP), strings.TrimSpace(f.SSHIP)
	if c.form.SSHIP != "" {
		if ip, err := netip.ParseAddr(c.form.SSHIP); err != nil || ip.Zone() != "" || ip.IsUnspecified() || ip.IsMulticast() {
			fe(errs, "ssh_ip", "servers.err.ssh_ip")
		} else {
			c.form.SSHIP = ip.Unmap().String()
		}
	}
	ipOK := false
	if norm, key := parseIPv4(c.form.IP); key != "" {
		fe(errs, "ip", key)
	} else {
		c.form.IP, ipOK = norm, true
		switch other, ok, qerr := store.HolderOfIP(ctx, s.DB.R, c.form.IP); {
		case qerr != nil || !ok:
		case other.Previous:
			fe(errs, "ip", "servers.err.ip_previous", "name", other.Name)
		default:
			fe(errs, "ip", "servers.err.ip_used", "name", other.Name)
		}
	}
	if c.form.SSHIP == c.form.IP {
		c.form.SSHIP = ""
	}
	if c.form.SSHPort < 1 || c.form.SSHPort > 65535 {
		fe(errs, "ssh_port", "servers.err.ssh_port")
	}

	defAccess, defSetup := s.Defaults(ctx)
	c.form.AccessMode = cmp.Or(strings.TrimSpace(f.AccessMode), defAccess)
	if c.form.AccessMode != store.AccessPassword && c.form.AccessMode != store.AccessKey {
		fe(errs, "access", "servers.err.access_unknown")
	}
	c.form.Setup = cmp.Or(strings.TrimSpace(f.Setup), defSetup)
	if c.form.Setup != store.SetupFull && c.form.Setup != store.SetupMinimal {
		fe(errs, "setup", "servers.err.setup_unknown")
	}
	if c.form.AccessMode == store.AccessKey {
		c.form.SSHUser = cmp.Or(strings.TrimSpace(f.SSHUser), "root")
		if !ValidSSHUser(c.form.SSHUser) {
			fe(errs, "ssh_user", "servers.err.ssh_user_invalid")
		}
		if c.form.SSHUser == "root" && c.form.Setup == store.SetupFull {
			fe(errs, "setup", "servers.err.root_key_full_setup")
		}
	} else {
		c.form.SSHUser = remote.DeployUser
	}
	if c.form.AccessMode == store.AccessPassword && withPassword && f.RootPassword == "" {
		fe(errs, "root_password", "servers.err.password_required")
	}
	if utf8.RuneCountInString(f.Notes) > 10000 {
		fe(errs, "notes", "servers.err.notes_long")
	}

	switch c.form.Country = strings.TrimSpace(f.Country); {
	case c.form.Country == "":
		fe(errs, "country", "servers.err.country_required")
	case !country.Valid(c.form.Country):
		fe(errs, "country", "servers.err.country_unknown")
	default:
		c.prefix = country.Prefix(c.form.Country)
	}

	switch tpl, err := store.GetTemplate(ctx, s.DB.R, f.TemplateID); {
	case err != nil:
		fe(errs, "template", "servers.err.template_missing")
	case !tpl.ArchivedAt.IsZero():
		fe(errs, "template", "servers.err.template_archived")
	default:
		c.tpl, c.version = tpl, cmp.Or(f.Version, tpl.DefaultVersion)
		if c.version == 0 {
			fe(errs, "template", "servers.err.no_version")
		} else if v, err := s.Templates.Version(ctx, tpl.ID, c.version); err != nil {
			fe(errs, "version", "servers.err.version_missing", "version", c.version)
		} else if m, fs := manifest.Parse(v.Files[manifest.Name]); m == nil || !(finding.Report{Findings: fs}).OK() {
			fe(errs, "template", "servers.err.manifest_broken")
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
	if typed {
		if render.ValidHostname(c.form.Hostname) != nil {
			fe(errs, "hostname", "servers.err.hostname_invalid")
		} else {
			c.hostname = c.form.Hostname
		}
		if c.prefix != "" {
			c.number, _ = store.NextNumber(ctx, s.DB.R, c.prefix)
		}
	} else {
		pattern, perr := s.Settings.Get(ctx, conf.HostnamePatternKey)
		if perr == nil && pattern == "" {
			fe(errs, "hostname", "servers.err.no_hostname_pattern")
		} else if c.prefix != "" && perr == nil {
			if n, err := store.NextNumber(ctx, s.DB.R, c.prefix); err == nil {
				c.number = n
				if h, herr := render.Hostname(pattern, c.prefix, n); herr != nil {
					fe(errs, "hostname", "servers.err.hostname_pattern")
				} else {
					c.hostname = h
				}
			}
		}
	}
	if c.hostname != "" {
		if name, ok, err := store.HolderOfHostname(ctx, s.DB.R, c.hostname); err == nil && ok && (typed || name != fmt.Sprintf("%s-%d", c.prefix, c.number)) {
			fe(errs, "hostname", "servers.err.hostname_used", "host", c.hostname, "name", name)
		}
		if s.Routing != nil {
			if g := s.Routing(); g != nil {
				switch hits, err := g.Covering(ctx, []string{c.hostname}); {
				case err != nil:
					fe(errs, "routing", "servers.err.routing_check", "error", err.Error())
				case len(hits) > 0:
					r := hits[0]
					fe(errs, "routing", "servers.err.routed", "host", r.Hostname, "domain", r.Domain, "service", r.Service, "list", r.List)
				}
			}
		}
	}
	token, terr := s.Settings.Get(ctx, cloudflare.TokenKey)
	switch noCF := terr == nil && token == ""; {
	case noCF && typed:
		c.manualDNS = c.hostname != ""
	case noCF:
		fe(errs, "dns", "servers.err.no_cloudflare")
	case c.hostname != "":
		switch _, ok, err := s.DNS().Covers(ctx, c.hostname); {
		case (errors.Is(err, dns.ErrNotConfigured) || (err == nil && !ok)) && typed:
			c.manualDNS = true
		case errors.Is(err, dns.ErrNotConfigured):
			fe(errs, "dns", "servers.err.no_cloudflare")
		case err != nil:
			fe(errs, "dns", "servers.err.dns_check", "error", err.Error())
		case !ok:
			fe(errs, "dns", "servers.err.not_covered", "host", c.hostname)
		}
	}
	c.form.Addresses = s.checkAddresses(ctx, f.Addresses, c.form.IP, c.hostname, errs)
	if c.manualDNS && !f.SkipDNS && (withPassword || f.CheckDNS) && ipOK {
		switch found, err := s.Waiter().Check(ctx, c.hostname, c.form.IP); {
		case err != nil:
			fe(errs, "dns", "servers.err.dns_manual_check", "host", c.hostname, "error", err.Error())
		case !found.OK:
			fe(errs, "dns", "servers.err.dns_manual_missing", "host", c.hostname, "ip", c.form.IP, "said", found.Said)
		default:
			c.found = found.Said
		}
	}
}

func (s *Service) checkAddresses(ctx context.Context, rows []FormAddress, primaryIP, primaryHost string, errs FieldErrors) []FormAddress {
	out := make([]FormAddress, 0, len(rows))
	used := NewAddressSet(primaryIP, primaryHost)
	for i, row := range rows {
		ip, host := strings.TrimSpace(row.IP), NormalizeHostname(row.Hostname)
		if ip == "" && host == "" {
			continue
		}
		nip, nhost, rowErrs := CheckAddress(ctx, s.DB.R, 0, used, ip, host)
		rowFieldErrors(errs, i, rowErrs)
		if len(rowErrs) == 0 {
			out = append(out, FormAddress{IP: nip, Hostname: nhost, row: i})
		}
	}
	return out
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
		field := "param." + p.Key
		if raw == "" {
			if p.Required {
				fe(errs, field, "servers.err.param_required", "label", p.Label)
			}
			continue
		}
		if key := render.ParamProblem(p, raw); key != "" {
			fe(errs, field, key, "label", p.Label)
			continue
		}
		if p.Secret {
			secret[p.Key] = raw
		} else {
			public[p.Key] = raw
		}
	}
	return public, secret
}

// Summarize is the live summary shown while the admin types.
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
	sum.Name = fmt.Sprintf("%s-%d", c.prefix, c.number)
	sum.ManagementHostname, sum.ProxyHostname = c.hostname, c.hostname
	sum.DNSRecord = fmt.Sprintf("A %s → %s, DNS only, TTL 60", c.hostname, c.form.IP)
	if c.manualDNS {
		sum.ManualDNS, sum.DNSFound = true, c.found
		sum.DNSRecord = fmt.Sprintf("A %s → %s", c.hostname, c.form.IP)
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
			sum.Endpoints = append(sum.Endpoints, endpoint.DisplayName(country.Flag(c.form.Country), country.Name(c.form.Country, "en"), c.number, k, len(keys) > 1))
		}
	}
	return sum
}

func (s *Service) country(ctx context.Context, ip string) string {
	if _, err := netip.ParseAddr(ip); err != nil {
		return ""
	}
	g := &s.geo
	g.mu.Lock()
	if e, ok := g.m[ip]; ok && s.Now().Sub(e.at) < geoTTL {
		g.mu.Unlock()
		return e.country
	}
	g.mu.Unlock()
	pattern, err := s.Settings.Get(ctx, conf.IPCountryURLKey)
	if err != nil || pattern == "" {
		return ""
	}
	cc := geoip.Lookup(ctx, pattern, ip)
	g.mu.Lock()
	if g.m == nil {
		g.m = map[string]geoEntry{}
	}
	g.m[ip] = geoEntry{country: cc, at: s.Now()}
	g.mu.Unlock()
	return cc
}

type jobPayload struct {
	ServerID     int64                  `json:"server_id"`
	OverwriteDNS bool                   `json:"overwrite_dns,omitempty"`
	SkipDNS      bool                   `json:"skip_dns,omitempty"`
	ProxyTest    map[string]proxyTiming `json:"proxy_test,omitempty"`
}

type proxyTiming struct {
	FirstByteMS int `json:"first_byte_ms"`
	Kbps        int `json:"kbps"`
}

// Create validates the form, stores the server, queues provisioning, and records server.created.
func (s *Service) Create(ctx context.Context, f Form, actor string) (int64, error) {
	c, errs := s.check(ctx, f, true)
	if len(errs) > 0 {
		return 0, errs
	}
	var id int64
	err := s.DB.Write(ctx, func(tx *sqlx.Tx) error {
		number, err := store.NextNumber(ctx, tx, c.prefix)
		if err != nil {
			return err
		}
		host := c.form.Hostname
		if host == "" {
			pattern, err := s.Settings.Get(ctx, conf.HostnamePatternKey)
			if err != nil {
				return err
			}
			if host, err = render.Hostname(pattern, c.prefix, number); err != nil {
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
			Params: marshalStrings(c.public), Notes: f.Notes, ManualDNS: c.manualDNS,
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
			Type: JobType, Payload: jobPayload{ServerID: id, SkipDNS: f.SkipDNS}, Secrets: secrets,
			ResourceKey: "server:" + strconv.FormatInt(id, 10), CreatedBy: actor,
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
	if err != nil {
		return 0, err
	}
	s.Jobs.Kick()
	return id, nil
}

// --- addresses

// RenderAddresses is the primary address followed by the additional ones.
func RenderAddresses(srv store.Server, extra []store.Address) []render.Address {
	out := make([]render.Address, 0, 1+len(extra))
	out = append(out, render.Address{IP: srv.IP, Hostname: srv.ProxyHostname, Number: 1, Primary: true})
	for _, a := range extra {
		out = append(out, render.Address{IP: a.IP, Hostname: a.Hostname, Number: a.Position})
	}
	return out
}

// AddressSet tracks IPs and hostnames already claimed within one server.
type AddressSet struct{ IPs, Hosts map[string]bool }

// NewAddressSet starts a set with a server's primary IP and hostnames.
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

// CheckAddress validates one additional address and returns it normalised.
func CheckAddress(ctx context.Context, q sqlx.QueryerContext, selfID int64, used *AddressSet, ip, host string) (nip, nhost string, errs FieldErrors) {
	errs = FieldErrors{}
	nip, nhost = ip, NormalizeHostname(host)
	if norm, key := parseIPv4(ip); key != "" {
		fe(errs, "ip", key)
	} else {
		nip = norm
		if used.IPs[nip] {
			fe(errs, "ip", "servers.err.addr_ip_dup", "ip", nip)
		} else {
			holder, taken, err := store.HolderOfIP(ctx, q, nip)
			if err == nil && !taken {
				if name, ok, aerr := store.AddressHolder(ctx, q, nip); aerr != nil {
					err = aerr
				} else if ok {
					holder, taken = store.IPHolder{Name: name}, true
				}
			}
			switch {
			case err != nil:
				fe(errs, "ip", "servers.err.addr_check", "error", err.Error())
			case taken && selfID != 0 && holder.ServerID == selfID:
				fe(errs, "ip", "servers.err.addr_ip_dup", "ip", nip)
			case taken:
				fe(errs, "ip", "servers.err.addr_ip_used", "name", holder.Name)
			default:
				used.IPs[nip] = true
			}
		}
	}
	switch {
	case nhost == "":
		fe(errs, "hostname", "servers.err.hostname_required")
	case render.ValidHostname(nhost) != nil:
		fe(errs, "hostname", "servers.err.hostname_invalid")
	case used.Hosts[nhost]:
		fe(errs, "hostname", "servers.err.addr_host_dup", "host", nhost)
	default:
		name, taken, err := store.HolderOfHostname(ctx, q, nhost)
		if err == nil && !taken {
			name, taken, err = store.AddressHostnameHolder(ctx, q, nhost)
		}
		switch {
		case err != nil:
			fe(errs, "hostname", "servers.err.addr_check", "error", err.Error())
		case taken:
			fe(errs, "hostname", "servers.err.addr_host_used", "name", name)
		default:
			used.Hosts[nhost] = true
		}
	}
	return nip, nhost, errs
}
