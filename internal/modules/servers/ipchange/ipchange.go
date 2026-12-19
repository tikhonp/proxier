// Package ipchange moves an active server to another IP of the same VPS and
// keeps its previous IPs (docs/processes/servers/ip-change.md): the new IP
// must pass SSH (same host key) and proxy test from home before DNS moves.
package ipchange

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/tikhonp/proxier/internal/modules/servers/conf"
	"github.com/tikhonp/proxier/internal/modules/servers/dns"
	"github.com/tikhonp/proxier/internal/modules/servers/endpoint"
	"github.com/tikhonp/proxier/internal/modules/servers/provision"
	"github.com/tikhonp/proxier/internal/modules/servers/proxy"
	"github.com/tikhonp/proxier/internal/modules/servers/sealed"
	"github.com/tikhonp/proxier/internal/modules/servers/store"
	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/jobs"
	"github.com/tikhonp/proxier/internal/platform/settings"
	"github.com/tikhonp/proxier/internal/platform/sshx"
	"github.com/tikhonp/proxier/internal/platform/vault"
)

const (
	JobType       = "servers.change_ip"
	StepConnect   = "connect"
	StepProxyTest = "proxy-test"
	StepDNS       = "dns"
	StepWaitDNS   = "wait-dns"
	maxError      = 2000
)

var (
	ErrNotActive = errors.New("ipchange: the server is not active")
	ErrNotFound  = errors.New("ipchange: no such previous IP")
)

type (
	FieldErrors = provision.FieldErrors
	Msg         = provision.Msg
)

type Seams struct {
	ProxyTest    func(ctx context.Context, e endpoint.Endpoint, o proxy.Options) proxy.Result
	ProxyOptions func(ctx context.Context, e endpoint.Endpoint, o proxy.Options) proxy.Options
	Attempts     int
	Gap          time.Duration
}

type Health interface {
	ResetForIPChange(ctx context.Context, tx *sqlx.Tx, id int64, actor string) error
	QueueAfterIPChange(ctx context.Context, tx *sqlx.Tx, id int64, actor string) error
}

type Deps struct {
	DB           *db.DB
	Events       *events.Catalog
	Vault        *vault.Vault
	Jobs         *jobs.System
	SSH          *sshx.SSH
	Settings     *settings.Store
	Log          *slog.Logger
	Health       Health
	ProxyTestURL func(ctx context.Context, serverID int64) (string, error)
	StackNamesIP func(ctx context.Context, serverID int64, ip string) (bool, error)
	DNS          func() dns.Driver
	Waiter       func() dns.Waiter
	Seams        func() Seams
}

type Service struct {
	Deps
	Now func() time.Time
}

func New(d Deps) *Service { return &Service{Deps: d, Now: time.Now} }

type Form struct {
	IP          string
	Keep, Force bool
}

type payload struct {
	ServerID int64  `json:"server_id"`
	From     string `json:"from"`
	To       string `json:"to"`
	Keep     bool   `json:"keep,omitempty"`
	Force    bool   `json:"force,omitempty"`
}

func serverKey(id int64) string { return "server:" + strconv.FormatInt(id, 10) }

// Check validates f for srv and returns the canonical IPv4 target.
func (s *Service) Check(ctx context.Context, srv store.Server, f Form) (string, error) {
	if srv.State != "active" || srv.Retiring() {
		return "", ErrNotActive
	}
	ip := strings.TrimSpace(f.IP)
	addr, err := netip.ParseAddr(ip)
	switch {
	case ip == "":
		return "", FieldErrors{"ip": {Key: "servers.err.ip_required"}}
	case err != nil || !addr.Is4() || addr.Is4In6():
		return "", FieldErrors{"ip": {Key: "servers.err.ip_v4"}}
	}
	ip = addr.String()
	if ip == srv.IP {
		return "", FieldErrors{"ip": {Key: "servers.ip.err.same", Args: map[string]any{"name": srv.Name}}}
	}
	if name, taken, err := store.AddressHolder(ctx, s.DB.R, ip); err != nil {
		return "", err
	} else if taken && name == srv.Name {
		return "", FieldErrors{"ip": {Key: "servers.ip.err.additional", Args: map[string]any{"name": srv.Name}}}
	}
	other, ok, err := store.HolderOfIP(ctx, s.DB.R, ip)
	switch {
	case err != nil:
		return "", err
	case ok && other.ServerID != srv.ID && other.Previous:
		return "", FieldErrors{"ip": {Key: "servers.err.ip_previous", Args: map[string]any{"name": other.Name}}}
	case ok && other.ServerID != srv.ID:
		return "", FieldErrors{"ip": {Key: "servers.err.ip_used", Args: map[string]any{"name": other.Name}}}
	}
	return ip, nil
}

// Change queues the IP change job without altering the server yet.
func (s *Service) Change(ctx context.Context, serverID int64, f Form, actor string) (int64, error) {
	var id int64
	err := s.DB.Write(ctx, func(tx *sqlx.Tx) error {
		srv, err := store.GetServer(ctx, tx, serverID)
		if err != nil {
			return err
		}
		ip, err := s.Check(ctx, srv, f)
		if err != nil {
			return err
		}
		e, err := s.Jobs.Enqueue(ctx, tx, jobs.Request{
			Type: JobType, ResourceKey: serverKey(srv.ID), CreatedBy: actor,
			Payload: payload{ServerID: srv.ID, From: srv.IP, To: ip, Keep: f.Keep, Force: f.Force},
		})
		id = e.ID
		return err
	})
	if err == nil {
		s.Jobs.Kick()
	}
	return id, err
}

func (s *Service) JobType() jobs.Type {
	return jobs.Type{
		Name: JobType, Queue: jobs.Provisioning, MaxAttempts: 1,
		Steps: []jobs.Step{
			jobs.CancellableStep(StepConnect, s.connect),
			jobs.CancellableStep(StepProxyTest, s.proxyTest),
			jobs.CancellableStep(StepDNS, s.dnsStep),
			jobs.CancellableStep(StepWaitDNS, s.waitDNS),
		},
		OnSucceeded: s.onSucceeded,
		OnFailed: func(ctx context.Context, tx *sqlx.Tx, j jobs.Info, cause error) error {
			return s.stopped(ctx, tx, j, cause.Error(), false)
		},
		OnCancelled: func(ctx context.Context, tx *sqlx.Tx, j jobs.Info, _ string) error {
			return s.stopped(ctx, tx, j, "cancelled", true)
		},
	}
}

func (s *Service) load(ctx context.Context, r *jobs.Run) (payload, store.Server, error) {
	var p payload
	if err := r.Payload(&p); err != nil {
		return p, store.Server{}, err
	}
	srv, err := store.GetServer(ctx, s.DB.R, p.ServerID)
	if err != nil {
		return p, srv, err
	}
	if srv.State != "active" || srv.Retiring() {
		return p, srv, jobs.Permanent(errors.New("the server is not active any more"))
	}
	if srv.IP != p.From && srv.IP != p.To {
		return p, srv, jobs.Permanent(fmt.Errorf("%s moved to %s meanwhile", srv.Name, srv.IP))
	}
	return p, srv, nil
}

func (s *Service) connect(ctx context.Context, r *jobs.Run) error {
	p, srv, err := s.load(ctx, r)
	if err != nil {
		return err
	}
	port := strconv.Itoa(srv.SSHPort)
	target := sshx.Target{
		Hop:          sshx.Hop{Address: net.JoinHostPort(p.To, port), User: srv.LoginUser(), Subject: serverKey(srv.ID)},
		FirstContact: sshx.PinOnFirstContact,
		SameKeyAs:    net.JoinHostPort(p.From, port),
	}
	if srv.SSHIP != "" {
		target.Address, target.SameKeyAs = net.JoinHostPort(srv.ConnectIP(), port), ""
	}
	c, err := s.SSH.Connect(ctx, target, r.Log())
	if err != nil {
		if srv.SSHIP != "" {
			return fmt.Errorf("no SSH to %s at its SSH connection IP %s: %w", srv.Name, srv.ConnectIP(), err)
		}
		var other *sshx.OtherHostError
		if errors.As(err, &other) {
			return jobs.Permanent(fmt.Errorf("%s answers with another host key (%s) than %s (%s): it is another machine; nothing was changed", p.To, other.Got, srv.Name, other.Want))
		}
		return fmt.Errorf("no SSH to %s at %s: %w; is the IP set up on the VPS?", srv.Name, target.Address, err)
	}
	_ = c.Close()
	if srv.SSHIP != "" {
		r.Log().Info("SSH access through %s is unchanged; the new IP %s is checked by the proxy test", srv.ConnectIP(), p.To)
	} else {
		r.Log().Info("%s answers at %s with its own host key", srv.Name, p.To)
	}
	return nil
}

func (s *Service) proxyTest(ctx context.Context, r *jobs.Run) error {
	p, srv, err := s.load(ctx, r)
	if err != nil {
		return err
	}
	rows, err := store.Endpoints(ctx, s.DB.R, srv.ID)
	if err != nil {
		return err
	}
	eps, err := sealed.OpenEndpoints(s.Vault, rows)
	if err != nil {
		return err
	}
	addrs, err := store.ServerAddresses(ctx, s.DB.R, srv.ID)
	if err != nil {
		return err
	}
	tplURL, err := s.ProxyTestURL(ctx, srv.ID)
	if err != nil {
		return err
	}
	url, timeout, stall, err := conf.ProxyTest(ctx, s.Settings, tplURL)
	if err != nil {
		return err
	}
	sm := s.seams()
	for _, e := range eps {
		if slices.ContainsFunc(addrs, func(a store.Address) bool { return a.Hostname == e.Host }) {
			r.Log().Info("Skipped %s: it is on an additional address, which this change leaves as it is", e.Key)
			continue
		}
		opts := proxy.Options{URL: url, Timeout: timeout, Stall: stall, Resolve: map[string]string{
			net.JoinHostPort(e.Host, strconv.Itoa(e.Port)): net.JoinHostPort(p.To, strconv.Itoa(e.Port)),
		}}
		if sm.ProxyOptions != nil {
			opts = sm.ProxyOptions(ctx, e, opts)
		}
		var last proxy.Result
		for attempt := 1; attempt <= sm.Attempts; attempt++ {
			r.Log().Info("Proxy test through %s at %s, attempt %d of %d", e.Key, p.To, attempt, sm.Attempts)
			if last = sm.ProxyTest(ctx, e, opts); last.OK {
				r.Log().Info("Proxy test passed: first byte after %d ms, %d kbit/s", last.FirstByteMS, last.ThroughputKbps)
				break
			}
			r.Log().Warn("Proxy test failed (%s): %s", last.Class, last.Error)
			if attempt < sm.Attempts {
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-time.After(sm.Gap):
				}
			}
		}
		if last.OK {
			continue
		}
		if !p.Force {
			return jobs.Permanent(fmt.Errorf("the proxy test through %s at %s failed from home too (%s: %s); nothing was changed", e.Key, p.To, last.Class, last.Error))
		}
		r.Log().Warn("Switching anyway, as asked")
	}
	return nil
}

func (s *Service) seams() Seams {
	var sm Seams
	if s.Seams != nil {
		sm = s.Seams()
	}
	if sm.ProxyTest == nil {
		sm.ProxyTest = proxy.Test
	}
	sm.Attempts = cmp.Or(sm.Attempts, 3)
	sm.Gap = cmp.Or(sm.Gap, 20*time.Second)
	return sm
}

func hostnames(srv store.Server) []string {
	if srv.ProxyHostname != srv.ManagementHostname {
		return []string{srv.ManagementHostname, srv.ProxyHostname}
	}
	return []string{srv.ManagementHostname}
}

func (s *Service) dnsStep(ctx context.Context, r *jobs.Run) error {
	p, srv, err := s.load(ctx, r)
	if err != nil {
		return err
	}
	if srv.IP == p.To {
		r.Log().Info("%s is at %s already", srv.Name, p.To)
		return nil
	}
	var recs []dns.Record
	if srv.ManualDNS {
		w := s.Waiter()
		for _, name := range hostnames(srv) {
			found, err := w.Check(ctx, name, p.To)
			if err != nil {
				return fmt.Errorf("check the record of %s: %w", name, err)
			}
			if !found.OK {
				return jobs.Permanent(fmt.Errorf("%s is in none of the Cloudflare zones, so its record is made by hand, and it does not point to %s yet (%s). Change it to A %s → %s at your DNS provider, then change the IP again; nothing was changed", name, p.To, found.Said, name, p.To))
			}
			r.Log().Info("%s points to %s (%s)", name, p.To, found.Said)
		}
	} else {
		drv := s.DNS()
		for _, name := range hostnames(srv) {
			rec, err := drv.Ensure(ctx, name, p.To, srv.Name, false)
			var conflict *dns.ConflictError
			if errors.As(err, &conflict) {
				return jobs.Permanent(fmt.Errorf("%s points to %s in a record Proxier did not create; nothing was changed", conflict.Name, conflict.Content))
			}
			if err != nil {
				return err
			}
			recs = append(recs, rec)
			r.Log().Info("DNS record %s → %s is in place", name, p.To)
		}
	}
	actor, at := r.Info().Actor(), db.At(s.Now())
	if err := s.DB.Write(ctx, func(tx *sqlx.Tx) error {
		for _, rec := range recs {
			if err := store.UpsertDNSRecord(ctx, tx, store.DNSRecord{
				ServerID: srv.ID, Provider: rec.Provider, ZoneID: rec.ZoneID, Zone: rec.Zone, Name: rec.Name, Type: rec.Type, Content: rec.Content, RecordID: rec.RecordID,
			}, at); err != nil {
				return err
			}
		}
		back, err := store.DeletePreviousIP(ctx, tx, srv.ID, p.To)
		if err != nil {
			return err
		}
		if err := store.SetServerIP(ctx, tx, srv.ID, p.To, at); err != nil {
			return err
		}
		if p.Keep {
			if err := store.AddPreviousIP(ctx, tx, srv.ID, p.From, at); err != nil {
				return err
			}
		}
		if _, err := s.Events.Record(ctx, tx, events.Event{
			Type: "server.ip_changed", Subject: store.ServerSubject(srv.ID), Actor: actor,
			Payload: map[string]any{"from": p.From, "to": p.To, "kept": p.Keep, "back": back, "forced": p.Force},
		}); err != nil {
			return err
		}
		return s.Health.ResetForIPChange(ctx, tx, srv.ID, actor)
	}); err != nil {
		return err
	}
	if !p.Keep {
		s.forgetPin(ctx, srv, p.From, actor)
	}
	r.Log().Info("%s is at %s now", srv.Name, p.To)
	if p.Keep {
		r.Log().Info("%s stays as a previous IP, tested from home", p.From)
	}
	if names, err := s.StackNamesIP(ctx, srv.ID, p.From); err != nil {
		r.Log().Warn("Could not tell whether the stack names the IP: %v", err)
	} else if names {
		r.Log().Warn("The stack's files name the IP: redeploy %s to bring them to %s", srv.Name, p.To)
	}
	return nil
}

func (s *Service) forgetPin(ctx context.Context, srv store.Server, ip, actor string) {
	if srv.SSHIP != "" && ip == srv.SSHIP {
		return
	}
	addr := net.JoinHostPort(ip, strconv.Itoa(srv.SSHPort))
	h, err := s.SSH.KnownHost(ctx, addr)
	if errors.Is(err, sshx.ErrNotFound) {
		return
	}
	if err == nil {
		err = s.SSH.Forget(ctx, h.ID, actor)
	}
	if err != nil {
		s.Log.Warn("servers: forget the host key of a former IP", "server", srv.Name, "address", addr, "error", err)
	}
}

func (s *Service) waitDNS(ctx context.Context, r *jobs.Run) error {
	_, srv, err := s.load(ctx, r)
	if err != nil {
		return err
	}
	recs, err := store.DNSRecords(ctx, s.DB.R, srv.ID)
	if err != nil {
		return err
	}
	zones := make(map[string]string, len(recs))
	for _, rec := range recs {
		zones[rec.Name] = rec.Zone
	}
	w := s.Waiter()
	for _, name := range hostnames(srv) {
		if srv.ManualDNS {
			zones[name] = w.Apex(ctx, name)
		}
		r.Log().Info("Waiting for resolvers to show %s → %s", name, srv.IP)
		if err := w.Wait(ctx, zones[name], name, srv.IP, r.Log()); errors.Is(err, dns.ErrNotVisible) {
			r.Log().Warn("%s is not visible on every resolver yet; clients follow once it is", name)
		} else if err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) onSucceeded(ctx context.Context, tx *sqlx.Tx, j jobs.Info) error {
	var p payload
	if err := j.DecodePayload(&p); err != nil {
		return err
	}
	if err := s.Health.QueueAfterIPChange(ctx, tx, p.ServerID, j.Actor()); err != nil {
		return err
	}
	s.Jobs.Kick()
	return s.Jobs.LogLine(ctx, tx, j.ID, "info", "Checks of the new IP are queued")
}

func (s *Service) stopped(ctx context.Context, tx *sqlx.Tx, j jobs.Info, errText string, cancelled bool) error {
	var p payload
	if err := j.DecodePayload(&p); err != nil {
		return err
	}
	if len(errText) > maxError {
		errText = errText[:maxError]
	}
	pl := map[string]any{"to": p.To, "step": j.Step, "error": errText}
	if cancelled {
		pl["cancelled"] = true
	}
	_, err := s.Events.Record(ctx, tx, events.Event{Type: "server.ip_change_failed", Subject: store.ServerSubject(p.ServerID), Actor: j.Actor(), Payload: pl})
	return err
}

// Forget removes a previous IP, its results, and its pinned host key.
func (s *Service) Forget(ctx context.Context, serverID, previousID int64, actor string) error {
	var srv store.Server
	var ip string
	if err := s.DB.Write(ctx, func(tx *sqlx.Tx) error {
		var err error
		if srv, err = store.GetServer(ctx, tx, serverID); err != nil {
			return err
		}
		if srv.State == "retired" || srv.Retiring() {
			return ErrNotActive
		}
		prev, err := store.GetPreviousIP(ctx, tx, serverID, previousID)
		if errors.Is(err, store.ErrNotFound) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		ip = prev.IP
		if _, err := store.DeletePreviousIP(ctx, tx, serverID, prev.IP); err != nil {
			return err
		}
		_, err = s.Events.Record(ctx, tx, events.Event{
			Type: "server.previous_ip_forgotten", Subject: store.ServerSubject(serverID), Actor: actor, Payload: map[string]any{"ip": prev.IP},
		})
		return err
	}); err != nil {
		return err
	}
	s.forgetPin(ctx, srv, ip, actor)
	return nil
}
