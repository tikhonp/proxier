package servers

import (
	"cmp"
	"context"
	"errors"
	"io"
	"net"
	"slices"
	"time"

	"github.com/tikhonp/proxier/internal/modules/servers/country"
	"github.com/tikhonp/proxier/internal/modules/servers/deploy"
	"github.com/tikhonp/proxier/internal/modules/servers/endpoint"
	"github.com/tikhonp/proxier/internal/modules/servers/pages"
	"github.com/tikhonp/proxier/internal/modules/servers/provision"
	"github.com/tikhonp/proxier/internal/modules/servers/proxy"
	"github.com/tikhonp/proxier/internal/modules/servers/sealed"
	"github.com/tikhonp/proxier/internal/modules/servers/store"
	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/jobs"
)

type ServerEndpoints struct {
	ServerID    int64
	Name, Flag  string
	Health      string
	HealthSince time.Time
	Endpoints   []endpoint.Endpoint
	Scores      map[string]map[string]float64
}
type ServerHostname struct {
	ServerID  int64
	Name, IP  string
	Hostnames []string
}
type (
	EndpointCatalog interface {
		Active(ctx context.Context) ([]ServerEndpoints, error)
		Server(ctx context.Context, id int64) (ServerEndpoints, bool, error)
	}
	ServerHostnames interface {
		Servers(ctx context.Context) ([]ServerHostname, error)
	}
	ProxyDialer interface {
		Dial(ctx context.Context, serverID int64) (DialFunc, io.Closer, error)
	}
	Rotator interface {
		RotationRequest(ctx context.Context, serverID int64, actor string) (jobs.Request, error)
	}
	RoutedName   = provision.RoutedName
	RoutingGuard = provision.RoutingGuard
	UsageReader  = pages.UsageReader
	DialFunc     func(ctx context.Context, network, addr string) (net.Conn, error)
)

var (
	ErrNotActive       = deploy.ErrNotActive
	ErrNothingToRotate = deploy.ErrNothingToRotate
)

func (m *Module) EndpointCatalog() EndpointCatalog { return port{m} }
func (m *Module) ServerHostnames() ServerHostnames { return port{m} }
func (m *Module) ProxyDialer() ProxyDialer         { return port{m} }
func (m *Module) Rotator() Rotator                 { return port{m} }
func (m *Module) SetRouting(g RoutingGuard)        { m.routing = g }
func (m *Module) SetUsage(u UsageReader)           { m.usage = u }

type port struct{ m *Module }

func (p port) Active(ctx context.Context) (out []ServerEndpoints, err error) {
	all, err := store.ListServers(ctx, p.m.deps.DB.R)
	if err != nil {
		return nil, err
	}
	slices.SortFunc(all, func(a, b store.Server) int { return cmp.Compare(a.ID, b.ID) })
	for _, s := range all {
		if s.State != "active" || s.Retiring() {
			continue
		}
		se, err := p.build(ctx, s)
		if err != nil {
			return nil, err
		}
		if len(se.Endpoints) > 0 {
			out = append(out, se)
		}
	}
	return out, nil
}

func (p port) Server(ctx context.Context, id int64) (ServerEndpoints, bool, error) {
	s, err := store.GetServer(ctx, p.m.deps.DB.R, id)
	if errors.Is(err, store.ErrNotFound) || (err == nil && (s.State != "active" || s.Retiring())) {
		return ServerEndpoints{}, false, nil
	}
	if err != nil {
		return ServerEndpoints{}, false, err
	}
	se, err := p.build(ctx, s)
	return se, err == nil, err
}

func (p port) build(ctx context.Context, s store.Server) (ServerEndpoints, error) {
	rows, err := store.Endpoints(ctx, p.m.deps.DB.R, s.ID)
	if err != nil {
		return ServerEndpoints{}, err
	}
	eps, err := sealed.OpenEndpoints(p.m.deps.Vault, rows)
	if err != nil {
		return ServerEndpoints{}, err
	}
	scores, err := p.m.AI.ScoresFor(ctx, s, rows)
	if err != nil {
		return ServerEndpoints{}, err
	}
	return ServerEndpoints{ServerID: s.ID, Name: s.Name, Flag: country.Flag(s.Country), Health: s.Health, HealthSince: s.HealthSince.Time, Endpoints: eps, Scores: scores}, nil
}

func (p port) RotationRequest(ctx context.Context, serverID int64, actor string) (jobs.Request, error) {
	req, err := p.m.Deploy.RotationRequest(ctx, serverID, actor)
	if errors.Is(err, store.ErrNotFound) {
		return req, ErrNotActive
	}
	return req, err
}

func (p port) Servers(ctx context.Context) (out []ServerHostname, err error) {
	all, err := store.ListServers(ctx, p.m.deps.DB.R)
	if err != nil {
		return nil, err
	}
	slices.SortFunc(all, func(a, b store.Server) int { return cmp.Compare(a.ID, b.ID) })
	extra, err := db.Select[struct {
		ServerID int64  `db:"server_id"`
		Hostname string `db:"hostname"`
	}](ctx, p.m.deps.DB.R, `SELECT server_id, hostname FROM servers_addresses ORDER BY server_id, position`)
	if err != nil {
		return nil, err
	}
	byServer := make(map[int64][]string, len(extra))
	for _, a := range extra {
		byServer[a.ServerID] = append(byServer[a.ServerID], a.Hostname)
	}
	for _, s := range all {
		if s.State == "retired" {
			continue
		}
		sh := ServerHostname{ServerID: s.ID, Name: s.Name, IP: s.IP}
		for _, n := range append([]string{s.ManagementHostname, s.ProxyHostname}, byServer[s.ID]...) {
			if n != "" && !slices.Contains(sh.Hostnames, n) {
				sh.Hostnames = append(sh.Hostnames, n)
			}
		}
		out = append(out, sh)
	}
	return out, nil
}

func (p port) Dial(ctx context.Context, serverID int64) (DialFunc, io.Closer, error) {
	se, ok, err := p.Server(ctx, serverID)
	if err != nil {
		return nil, nil, err
	}
	if !ok || len(se.Endpoints) == 0 {
		return nil, nil, store.ErrNotFound
	}
	dial, closer, err := proxy.Dialer(ctx, se.Endpoints[0], proxy.Options{})
	return DialFunc(dial), closer, err
}
