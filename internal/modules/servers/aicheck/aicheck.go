// Package aicheck measures service exit IPs through endpoints and looks up
// their reputation without changing server health.
package aicheck

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/tikhonp/proxier/internal/modules/servers/conf"
	"github.com/tikhonp/proxier/internal/modules/servers/country"
	"github.com/tikhonp/proxier/internal/modules/servers/endpoint"
	"github.com/tikhonp/proxier/internal/modules/servers/provision"
	"github.com/tikhonp/proxier/internal/modules/servers/proxy"
	"github.com/tikhonp/proxier/internal/modules/servers/sealed"
	"github.com/tikhonp/proxier/internal/modules/servers/store"
	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/jobs"
	"github.com/tikhonp/proxier/internal/platform/settings"
	"github.com/tikhonp/proxier/internal/platform/vault"
)

const (
	Claude         = "claude"
	ChatGPT        = "chatgpt"
	OpenAIAPI      = "openai_api"
	ReputationMode = "ip"
	CacheAge       = 24 * time.Hour
	FreshAge       = 48 * time.Hour
	JobCheck       = "servers.ai_check"
	JobRound       = "servers.ai_round"
)

var (
	ErrDisabled  = errors.New("AI checks are disabled")
	ErrNotActive = errors.New("AI checks require an active server")
	allServices  = []string{Claude, ChatGPT, OpenAIAPI}
	restrictedCC = []string{"CN", "HK", "MO", "RU", "KP", "IR", "SY", "CU", "BY", "VE"}
	nonPublic    []netip.Prefix
)

func init() {
	for _, s := range strings.Fields("0.0.0.0/8 100.64.0.0/10 192.0.0.0/24 192.0.2.0/24 198.18.0.0/15 198.51.100.0/24 203.0.113.0/24 240.0.0.0/4 2001:db8::/32 2001:2::/48") {
		nonPublic = append(nonPublic, netip.MustParsePrefix(s))
	}
}

type (
	Reputation struct {
		IP          string   `json:"ip"`
		CIDR        string   `json:"cidr,omitempty"`
		Score       *float64 `json:"trust_score"`
		Country     string   `json:"countryCode"`
		Datacenter  *bool    `json:"is_datacenter"`
		Residential *bool    `json:"isResidential"`
		VPN         *bool    `json:"is_vpn"`
		Proxy       *bool    `json:"is_proxy"`
		Tor         *bool    `json:"is_tor"`
		Crawler     *bool    `json:"is_crawler"`
		Abuser      *bool    `json:"is_abuser"`
		Mobile      *bool    `json:"is_mobile"`
	}
	Deps struct {
		DB       *db.DB
		Events   *events.Catalog
		Jobs     *jobs.System
		Settings *settings.Store
		Vault    *vault.Vault
	}
	Service struct {
		Deps
		Now       func() time.Time
		Dial      func(context.Context, endpoint.Endpoint) (proxy.DialFunc, io.Closer, error)
		HTTP      *http.Client
		BaseURL   string
		TraceURLs map[string]string
		APIURL    string
		mu        sync.Mutex
	}
	Snapshot struct {
		EndpointKey, Service, CurrentIP string
		Attempt                         store.AIResult
		Success                         *store.AIResult
		Fresh, Invalidated              bool
	}
)

func New(d Deps) *Service {
	// Force HTTP/1.1: HTTP/2 lookups to ip.net.coffee stall on the production network.
	protocols := new(http.Protocols)
	protocols.SetHTTP1(true)
	return &Service{
		Deps: d, Now: time.Now, BaseURL: "https://ip.net.coffee", APIURL: "https://api.openai.com/",
		TraceURLs: map[string]string{Claude: "https://claude.ai/cdn-cgi/trace", ChatGPT: "https://chatgpt.com/cdn-cgi/trace"},
		HTTP: &http.Client{Timeout: 20 * time.Second, CheckRedirect: noRedirect, Transport: &http.Transport{
			Proxy: http.ProxyFromEnvironment, Protocols: protocols,
			TLSHandshakeTimeout: 10 * time.Second, ResponseHeaderTimeout: 15 * time.Second, IdleConnTimeout: 90 * time.Second,
		}},
		Dial: func(ctx context.Context, e endpoint.Endpoint) (proxy.DialFunc, io.Closer, error) {
			return proxy.Dialer(ctx, e, proxy.Options{})
		},
	}
}

func noRedirect(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
func isActive(srv store.Server) bool                  { return srv.State == "active" && !srv.Retiring() }

func publicIP(v string) (netip.Addr, error) {
	ip, err := netip.ParseAddr(v)
	if err != nil || ip.Zone() != "" {
		return netip.Addr{}, errors.New("invalid public IP")
	}
	if ip = ip.Unmap(); !ip.IsGlobalUnicast() || ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast() ||
		slices.ContainsFunc(nonPublic, func(p netip.Prefix) bool { return p.Contains(ip) }) {
		return netip.Addr{}, errors.New("invalid public IP")
	}
	return ip, nil
}

func readBody(resp *http.Response, limit int64) ([]byte, error) {
	defer func() { _ = resp.Body.Close() }()
	b, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil || int64(len(b)) > limit {
		return nil, errors.New("response unreadable or too large")
	}
	return b, nil
}

func observe(ctx context.Context, hc *http.Client, address string) (ip netip.Addr, status int, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil {
		return ip, 0, errors.New("invalid trace address")
	}
	resp, err := hc.Do(req)
	if err != nil {
		return ip, 0, errors.New("trace request failed")
	}
	status = resp.StatusCode
	b, err := readBody(resp, 8192)
	if err != nil {
		return ip, status, err
	}
	if status != http.StatusOK {
		return ip, status, fmt.Errorf("trace HTTP %d", status)
	}
	found := false
	for _, line := range strings.Split(string(b), "\n") {
		if k, v, ok := strings.Cut(strings.TrimSpace(line), "="); ok && k == "ip" {
			if found {
				return netip.Addr{}, status, errors.New("duplicate trace IP")
			}
			found = true
			if ip, err = publicIP(strings.TrimSpace(v)); err != nil {
				return netip.Addr{}, status, err
			}
		}
	}
	if !found {
		return ip, status, errors.New("trace has no public IP")
	}
	return ip, status, nil
}

func Eligibility(code string) string {
	if !country.Valid(code) {
		return "unknown"
	}
	if slices.Contains(restrictedCC, code) {
		return "restricted"
	}
	return "not_restricted"
}

func retryAfter(value string, now time.Time) time.Time {
	if seconds, err := strconv.ParseInt(value, 10, 32); err == nil && seconds >= 0 {
		return now.Add(time.Duration(seconds) * time.Second)
	}
	if at, err := http.ParseTime(value); err == nil && at.After(now) {
		return at
	}
	return now.Add(time.Hour)
}

func lookup(ctx context.Context, hc *http.Client, base string, ip netip.Addr, now func() time.Time) (r Reputation, wait time.Time, err error) {
	u := strings.TrimRight(base, "/") + "/api/iprisk/" + ip.String()
	for attempt := range 2 {
		if attempt > 0 {
			t := time.NewTimer(250 * time.Millisecond)
			select {
			case <-ctx.Done():
				t.Stop()
				return r, wait, ctx.Err()
			case <-t.C:
			}
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if err != nil {
			return r, wait, errors.New("invalid reputation address")
		}
		resp, err := hc.Do(req)
		if err != nil {
			if attempt == 0 && ctx.Err() == nil {
				continue
			}
			return r, wait, errors.New("reputation request failed")
		}
		if resp.StatusCode == http.StatusTooManyRequests {
			_ = resp.Body.Close()
			return r, retryAfter(resp.Header.Get("Retry-After"), now()), errors.New("reputation rate limited")
		}
		if resp.StatusCode >= 500 && attempt == 0 {
			_ = resp.Body.Close()
			continue
		}
		b, err := readBody(resp, 64<<10)
		if err != nil {
			return r, wait, err
		}
		if resp.StatusCode != http.StatusOK {
			return r, wait, fmt.Errorf("reputation HTTP %d", resp.StatusCode)
		}
		if json.NewDecoder(bytes.NewReader(b)).Decode(&r) != nil || !json.Valid(b) || r.Score == nil || *r.Score < 0 || *r.Score > 100 {
			return Reputation{}, wait, errors.New("invalid reputation response")
		}
		returned, err := publicIP(r.IP)
		if err != nil {
			return Reputation{}, wait, errors.New("reputation IP mismatch")
		}
		if r.CIDR != "" {
			if p, err := netip.ParsePrefix(r.CIDR); err != nil || p.Bits() == 0 || p != p.Masked() || !p.Contains(ip) || !p.Contains(returned) {
				return Reputation{}, wait, errors.New("reputation IP mismatch")
			}
		} else if returned != ip {
			return Reputation{}, wait, errors.New("reputation IP mismatch")
		}
		r.IP, r.Country = ip.String(), strings.ToUpper(strings.TrimSpace(r.Country))
		if !country.Valid(r.Country) {
			r.Country = ""
		}
		return r, wait, nil
	}
	return Reputation{}, wait, errors.New("reputation request failed")
}

func (s *Service) Enabled(ctx context.Context) (bool, error) {
	return s.Settings.GetBool(ctx, conf.AIEnabled)
}
func (s *Service) Schedule() jobs.Schedule {
	return jobs.Periodic(JobRound, 24*time.Hour, 15*time.Minute, JobRound)
}

func (s *Service) requireEnabled(ctx context.Context) error {
	if on, err := s.Enabled(ctx); err != nil || !on {
		return cmp.Or(err, ErrDisabled)
	}
	return nil
}

func (s *Service) activeServer(ctx context.Context, q sqlx.QueryerContext, id int64) (store.Server, error) {
	srv, err := store.GetServer(ctx, q, id)
	if err == nil && !isActive(srv) {
		return srv, ErrNotActive
	}
	return srv, err
}

func generation(srv store.Server, row store.EndpointRow, addresses []store.Address) string {
	b, _ := json.Marshal(struct {
		IP        string
		Changed   db.Time
		Endpoint  store.EndpointRow
		Addresses []store.Address
	}{srv.IP, srv.IPChangedAt, row, addresses})
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

func (r Snapshot) Score(mode string) (float64, bool) {
	if !r.Fresh || r.Success == nil || r.Success.RawScore == nil {
		return 0, false
	}
	if mode == ReputationMode && r.Service == Claude {
		return *r.Success.RawScore, true
	}
	if mode != r.Service || (mode != Claude && mode != ChatGPT) {
		return 0, false
	}
	switch Eligibility(r.Success.Country) {
	case "unknown":
		return 0, false
	case "restricted":
		return 0, true
	default:
		return *r.Success.RawScore, true
	}
}

func (s *Service) Read(ctx context.Context, id int64) ([]Snapshot, error) {
	if on, err := s.Enabled(ctx); err != nil || !on {
		return nil, err
	}
	srv, err := s.activeServer(ctx, s.DB.R, id)
	if errors.Is(err, ErrNotActive) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	rows, err := store.Endpoints(ctx, s.DB.R, id)
	if err != nil {
		return nil, err
	}
	return s.read(ctx, srv, rows)
}

func (s *Service) read(ctx context.Context, srv store.Server, rows []store.EndpointRow) (out []Snapshot, err error) {
	addresses, err := store.ServerAddresses(ctx, s.DB.R, srv.ID)
	if err != nil {
		return nil, err
	}
	results, err := store.AIResults(ctx, s.DB.R, srv.ID)
	if err != nil {
		return nil, err
	}
	now := s.Now()
	for _, row := range rows {
		gen := generation(srv, row, addresses)
		for _, service := range allServices {
			r, sawDiffIP := Snapshot{EndpointKey: row.Key, Service: service}, false
			for _, attempt := range results {
				if attempt.EndpointKey != row.Key || attempt.Generation != gen || attempt.Service != service {
					continue
				}
				if r.Attempt.ID == 0 {
					r.Attempt = attempt
				}
				if attempt.IP != "" {
					if r.CurrentIP == "" {
						r.CurrentIP = attempt.IP
					} else if attempt.IP != r.CurrentIP {
						sawDiffIP = true
					}
				}
				if attempt.RawScore != nil {
					cp := attempt
					r.Success = &cp
					r.Invalidated = sawDiffIP || (r.CurrentIP != "" && r.CurrentIP != cp.IP)
					r.Fresh = !r.Invalidated && r.CurrentIP == cp.IP && !cp.ObservedAt.After(now) && now.Sub(cp.ObservedAt.Time) < FreshAge && !cp.LookupAt.After(now) && now.Sub(cp.LookupAt.Time) < FreshAge
					break
				}
			}
			out = append(out, r)
		}
	}
	return out, nil
}

func (s *Service) Scores(ctx context.Context, id int64) (map[string]map[string]float64, error) {
	rows, err := s.Read(ctx, id)
	return scoresOf(rows), err
}

func (s *Service) ScoresFor(ctx context.Context, srv store.Server, eps []store.EndpointRow) (map[string]map[string]float64, error) {
	if on, err := s.Enabled(ctx); err != nil || !on {
		return nil, err
	}
	rows, err := s.read(ctx, srv, eps)
	return scoresOf(rows), err
}

func scoresOf(rows []Snapshot) map[string]map[string]float64 {
	if len(rows) == 0 {
		return nil
	}
	out := map[string]map[string]float64{}
	for _, r := range rows {
		for _, mode := range []string{ReputationMode, Claude, ChatGPT} {
			if score, ok := r.Score(mode); ok {
				if out[r.EndpointKey] == nil {
					out[r.EndpointKey] = map[string]float64{}
				}
				out[r.EndpointKey][mode] = score
			}
		}
	}
	return out
}

func (s *Service) Check(ctx context.Context, id int64, actor string) error {
	if err := s.requireEnabled(ctx); err != nil {
		return err
	}
	srv, err := s.activeServer(ctx, s.DB.R, id)
	if err != nil {
		return err
	}
	rows, err := store.Endpoints(ctx, s.DB.R, id)
	if err != nil {
		return err
	}
	addresses, err := store.ServerAddresses(ctx, s.DB.R, id)
	if err != nil {
		return err
	}
	eps, err := sealed.OpenEndpoints(s.Vault, rows)
	if err != nil {
		return err
	}
	for i, e := range eps {
		if _, err := s.activeServer(ctx, s.DB.R, id); errors.Is(err, ErrNotActive) {
			return nil
		} else if err != nil {
			return err
		}
		dial, closer, dialErr := s.Dial(ctx, e)
		if dialErr == nil && (dial == nil || closer == nil) {
			dialErr = errors.New("proxy dialer unavailable")
		}
		if err := s.checkEndpoint(ctx, id, e.Key, generation(srv, rows[i], addresses), dial, closer, dialErr, actor); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) checkEndpoint(ctx context.Context, id int64, key, gen string, dial proxy.DialFunc, closer io.Closer, dialErr error, actor string) error {
	if closer != nil {
		defer func() { _ = closer.Close() }()
	}
	tr := &http.Transport{DialContext: dial, TLSHandshakeTimeout: 10 * time.Second, ResponseHeaderTimeout: 15 * time.Second}
	defer tr.CloseIdleConnections()
	hc := &http.Client{Transport: tr, Timeout: 20 * time.Second, CheckRedirect: noRedirect}
	for _, service := range allServices {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := s.requireEnabled(ctx); err != nil {
			return err
		}
		if _, err := s.activeServer(ctx, s.DB.R, id); errors.Is(err, ErrNotActive) {
			return nil
		} else if err != nil {
			return err
		}
		r := store.AIResult{ServerID: id, EndpointKey: key, Generation: gen, Service: service, AttemptedAt: db.At(s.Now()), Flags: "{}"}
		switch {
		case dialErr != nil:
			r.Error = "proxy dialer failed"
		case service == OpenAIAPI:
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.APIURL, nil)
			if err != nil {
				return err
			}
			if resp, err := hc.Do(req); err != nil {
				r.Error = "API request failed"
			} else {
				r.HTTPStatus, r.Reachable = resp.StatusCode, resp.StatusCode >= 200 && resp.StatusCode < 500
				_ = resp.Body.Close()
				if !r.Reachable {
					r.Error = "API HTTP " + strconv.Itoa(resp.StatusCode)
				}
			}
		default:
			ip, status, err := observe(ctx, hc, s.TraceURLs[service])
			r.HTTPStatus = status
			if err != nil {
				r.Error = err.Error()
			} else {
				r.Reachable, r.IP, r.ObservedAt, r.Family = true, ip.String(), db.At(s.Now()), 6
				if ip.Is4() {
					r.Family = 4
				}
				if err := s.reputation(ctx, r, ip, actor); err != nil {
					return err
				}
				continue
			}
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := s.save(ctx, r, nil, time.Time{}, actor); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) reputation(ctx context.Context, r store.AIResult, ip netip.Addr, actor string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := s.requireEnabled(ctx); err != nil {
		return err
	}
	var cache *store.AICache
	var cooldown time.Time
	var rep Reputation
	cached, ok, err := store.GetAICache(ctx, s.DB.R, r.IP)
	if err != nil {
		return err
	}
	if ok && !cached.FetchedAt.After(s.Now()) && s.Now().Sub(cached.FetchedAt.Time) < CacheAge {
		if err := json.Unmarshal([]byte(cached.Reputation), &rep); err != nil {
			return err
		}
		r.LookupAt = cached.FetchedAt
	} else if until, err := store.AIBackoff(ctx, s.DB.R); err != nil {
		return err
	} else if until.After(s.Now()) {
		r.Error = "reputation rate limited"
	} else if rep, cooldown, err = lookup(ctx, s.HTTP, s.BaseURL, ip, s.Now); err != nil {
		r.Error = err.Error()
	} else {
		r.LookupAt = db.At(s.Now())
		b, _ := json.Marshal(rep)
		cache = &store.AICache{IP: r.IP, FetchedAt: r.LookupAt, Reputation: string(b)}
	}
	if r.Error == "" {
		b, _ := json.Marshal(rep)
		r.RawScore, r.Country, r.Flags = rep.Score, rep.Country, string(b)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return s.save(ctx, r, cache, cooldown, actor)
}

func (s *Service) save(ctx context.Context, r store.AIResult, cache *store.AICache, cooldown time.Time, actor string) error {
	return s.DB.Write(ctx, func(tx *sqlx.Tx) error {
		srv, err := store.GetServer(ctx, tx, r.ServerID)
		if err != nil {
			return err
		}
		discarded := !isActive(srv)
		if discarded && cache == nil && cooldown.IsZero() {
			return nil
		}
		if !discarded {
			err = store.InsertAIResult(ctx, tx, r)
		}
		if err == nil && cache != nil {
			err = store.PutAICache(ctx, tx, *cache)
		}
		if err == nil && !cooldown.IsZero() {
			err = store.SetAIBackoff(ctx, tx, db.At(cooldown))
		}
		if err != nil {
			return err
		}
		_, err = s.Events.Record(ctx, tx, events.Event{
			Time: db.At(s.Now()), Type: "server.ai_check_completed", Subject: store.ServerSubject(r.ServerID), Actor: actor,
			Payload: map[string]any{"endpoint": r.EndpointKey, "service": r.Service, "reachable": r.Reachable, "score_available": r.RawScore != nil, "error": r.Error, "discarded": discarded},
		})
		return err
	})
}

func request(id int64, actor string) jobs.Request {
	key := provision.ServerKey(id)
	return jobs.Request{Type: JobCheck, ResourceKey: key, CoalescingKey: key, CreatedBy: actor, Payload: map[string]any{"server_id": id}}
}

func (s *Service) Queue(ctx context.Context, id int64, actor string) (int64, error) {
	if err := s.requireEnabled(ctx); err != nil {
		return 0, err
	}
	var job jobs.Enqueued
	err := provision.WriteKick(ctx, s.DB, s.Jobs, func(tx *sqlx.Tx) error {
		if _, err := s.activeServer(ctx, tx, id); err != nil {
			return err
		}
		var err error
		job, err = s.Jobs.Enqueue(ctx, tx, request(id, actor))
		return err
	})
	return job.ID, err
}

func (s *Service) JobTypes() []jobs.Type {
	return []jobs.Type{
		{Name: JobCheck, Queue: jobs.Checks, MaxAttempts: 1, Quiet: true, NoResume: true, Steps: []jobs.Step{
			jobs.CancellableStep("check", func(ctx context.Context, r *jobs.Run) error {
				var p struct {
					ServerID int64 `json:"server_id"`
				}
				if err := r.Payload(&p); err != nil {
					return err
				}
				if err := s.Check(ctx, p.ServerID, r.Info().Actor()); !errors.Is(err, ErrDisabled) && !errors.Is(err, ErrNotActive) {
					return err
				}
				return nil
			}),
		}},
		jobs.MaintenanceJob(JobRound, jobs.Step{Name: "enqueue", Run: func(ctx context.Context, r *jobs.Run) error { return s.Round(ctx, r.Info().Actor()) }}),
	}
}

func (s *Service) Round(ctx context.Context, actor string) error {
	if err := s.DB.Write(ctx, func(tx *sqlx.Tx) error {
		n, err := store.PruneAI(ctx, tx, db.At(s.Now().Add(-30*24*time.Hour)))
		if err != nil || n == 0 {
			return err
		}
		_, err = s.Events.Record(ctx, tx, events.Event{
			Time: db.At(s.Now()), Type: "server.ai_history_pruned",
			Subject: events.Subject{Type: "home", ID: "1"}, Actor: actor, Payload: map[string]any{"rows": n},
		})
		return err
	}); err != nil {
		return err
	}
	if on, err := s.Enabled(ctx); err != nil || !on {
		return err
	}
	if daily, err := s.Settings.GetBool(ctx, conf.AIDaily); err != nil || !daily {
		return err
	}
	all, err := store.ListServers(ctx, s.DB.R)
	if err != nil {
		return err
	}
	for _, srv := range all {
		if !isActive(srv) {
			continue
		}
		if err := s.DB.Write(ctx, func(tx *sqlx.Tx) error {
			req := request(srv.ID, actor)
			req.SkipIfBusy = true
			_, err := s.Jobs.Enqueue(ctx, tx, req)
			return err
		}); err != nil && !errors.Is(err, jobs.ErrSkipped) {
			return err
		}
	}
	s.Jobs.Kick()
	return nil
}
