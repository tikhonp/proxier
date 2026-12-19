// Package discoverytest is a fake discovery.Browser for tests.
package discoverytest

import (
	"context"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/tikhonp/proxier/internal/modules/routing/discovery"
	"golang.org/x/net/proxy"
)

var ErrUnreachable = errors.New("cdp: dial tcp 10.89.251.3:9222: connect: connection refused")

type Browser struct {
	mu         sync.Mutex
	sites      map[string]discovery.Result
	visits     []discovery.Visit
	gate       chan struct{}
	fail       error
	probe, ver string
	probes     []string
	entered    chan struct{}
}

func New() *Browser {
	return &Browser{sites: map[string]discovery.Result{}, ver: "HeadlessChrome/131.0.6778.85", entered: make(chan struct{}, 64)}
}

func (b *Browser) Site(url, through string, r discovery.Result) {
	b.mu.Lock()
	b.sites[url+"|"+through] = r
	b.mu.Unlock()
}
func (b *Browser) Fail(err error)   { b.mu.Lock(); b.fail = err; b.mu.Unlock() }
func (b *Browser) Probe(url string) { b.mu.Lock(); b.probe = url; b.mu.Unlock() }
func (b *Browser) Probes() []string { b.mu.Lock(); defer b.mu.Unlock(); return slices.Clone(b.probes) }
func (b *Browser) Visits() []discovery.Visit {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.Clone(b.visits)
}

func (b *Browser) Block() (release func()) {
	gate := make(chan struct{})
	b.mu.Lock()
	b.gate = gate
	b.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			b.mu.Lock()
			if b.gate == gate {
				b.gate = nil
			}
			b.mu.Unlock()
			close(gate)
		})
	}
}

func (b *Browser) Entered(timeout time.Duration) bool {
	select {
	case <-b.entered:
		return true
	case <-time.After(timeout):
		return false
	}
}

func (b *Browser) Visit(ctx context.Context, v discovery.Visit) (discovery.Result, error) {
	b.mu.Lock()
	b.visits = append(b.visits, v)
	gate, probe := b.gate, b.probe
	b.mu.Unlock()
	select {
	case b.entered <- struct{}{}:
	default:
	}
	if gate != nil {
		select {
		case <-gate:
		case <-ctx.Done():
			return discovery.Result{}, ctx.Err()
		}
	}
	b.mu.Lock()
	err := b.fail
	b.fail = nil
	b.mu.Unlock()
	if err != nil {
		return discovery.Result{}, err
	}
	if v.Proxy != "" && probe != "" {
		b.mu.Lock()
		b.probes = append(b.probes, fetch(ctx, v.Proxy, probe))
		b.mu.Unlock()
	}
	through := ""
	if v.Proxy != "" {
		through = v.Path
	}
	b.mu.Lock()
	r, ok := b.sites[v.URL+"|"+through]
	b.mu.Unlock()
	if !ok {
		return discovery.Result{Pages: []discovery.Page{{URL: v.URL, Error: "net::ERR_NAME_NOT_RESOLVED"}}}, nil
	}
	seen := map[string]bool{}
	var reqs []discovery.Request
	for _, q := range r.Requests {
		if !seen[q.Host] && len(seen) >= v.MaxHosts {
			r.Capped = true
			continue
		}
		seen[q.Host] = true
		reqs = append(reqs, q)
	}
	r.Requests = reqs
	return r, nil
}

func (b *Browser) Version(context.Context) (string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.fail != nil {
		return "", b.fail
	}
	return b.ver, nil
}

func fetch(ctx context.Context, proxyURL, target string) string {
	d, err := proxy.SOCKS5("tcp", strings.TrimPrefix(proxyURL, "socks5://"), nil, proxy.Direct)
	if err != nil {
		return err.Error()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return err.Error()
	}
	resp, err := (&http.Client{Timeout: 5 * time.Second, Transport: &http.Transport{DialContext: d.(proxy.ContextDialer).DialContext}}).Do(req)
	if err != nil {
		return err.Error()
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(resp.Body)
	return resp.Status[:3] + " " + string(body)
}

var _ discovery.Browser = (*Browser)(nil)
