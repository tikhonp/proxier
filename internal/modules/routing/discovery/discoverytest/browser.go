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
	"github.com/tikhonp/proxier/internal/modules/routing/store"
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

func (b *Browser) lock(fn func()) { b.mu.Lock(); defer b.mu.Unlock(); fn() }
func (b *Browser) Site(url, through string, r discovery.Result) {
	b.lock(func() { b.sites[url+"|"+through] = r })
}
func (b *Browser) Fail(err error)         { b.lock(func() { b.fail = err }) }
func (b *Browser) Probe(url string)       { b.lock(func() { b.probe = url }) }
func (b *Browser) Probes() (out []string) { b.lock(func() { out = slices.Clone(b.probes) }); return }
func (b *Browser) Visits() (out []discovery.Visit) {
	b.lock(func() { out = slices.Clone(b.visits) })
	return
}

func (b *Browser) Block() (release func()) {
	gate := make(chan struct{})
	b.lock(func() { b.gate = gate })
	var once sync.Once
	return func() {
		once.Do(func() {
			b.lock(func() {
				if b.gate == gate {
					b.gate = nil
				}
			})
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
	var gate chan struct{}
	var probe string
	b.lock(func() { b.visits, gate, probe = append(b.visits, v), b.gate, b.probe })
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
	var err error
	b.lock(func() { err, b.fail = b.fail, nil })
	if err != nil {
		return discovery.Result{}, err
	}
	if v.Proxy != "" && probe != "" {
		res := fetch(ctx, v.Proxy, probe)
		b.lock(func() { b.probes = append(b.probes, res) })
	}
	var r discovery.Result
	var ok bool
	b.lock(func() { r, ok = b.sites[v.URL+"|"+store.Pick(v.Proxy != "", v.Path, "")] })
	if !ok {
		return discovery.Result{Pages: []discovery.Page{{URL: v.URL, Error: "net::ERR_NAME_NOT_RESOLVED"}}}, nil
	}
	seen, reqs := map[string]bool{}, []discovery.Request(nil)
	for _, q := range r.Requests {
		if !seen[q.Host] && len(seen) >= v.MaxHosts {
			r.Capped = true
			continue
		}
		seen[q.Host], reqs = true, append(reqs, q)
	}
	r.Requests = reqs
	return r, nil
}

func (b *Browser) Version(context.Context) (v string, err error) {
	b.lock(func() { v, err = store.Pick(b.fail == nil, b.ver, ""), b.fail })
	return v, err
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
