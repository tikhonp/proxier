// Package cdp drives the headless Chromium sidecar over DevTools (chromedp).
package cdp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/chromedp/cdproto/cdp"
	"github.com/chromedp/cdproto/emulation"
	"github.com/chromedp/cdproto/network"
	"github.com/chromedp/cdproto/page"
	"github.com/chromedp/cdproto/target"
	"github.com/chromedp/chromedp"
	"github.com/chromedp/chromedp/remote"
	"github.com/tikhonp/proxier/internal/modules/routing/discovery"
)

const (
	idleFor     = time.Second
	idleAtMost  = 10 * time.Second
	afterScroll = time.Second
)

type Browser struct {
	host, port string
	client     *http.Client
}

var _ discovery.Browser = (*Browser)(nil)

func New(raw string) (*Browser, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" {
		return nil, fmt.Errorf("cdp: %q is not a URL", raw)
	}
	port := u.Port()
	if port == "" {
		port = "9222"
	}
	return &Browser{host: u.Hostname(), port: port, client: &http.Client{Timeout: 10 * time.Second}}, nil
}

func (b *Browser) Peer() string { return net.JoinHostPort(b.host, b.port) }

type version struct {
	Browser   string `json:"Browser"`
	WebSocket string `json:"webSocketDebuggerUrl"`
}

func (b *Browser) endpoint(ctx context.Context) (version, string, error) {
	ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip", b.host)
	if err != nil || len(ips) == 0 {
		return version{}, "", fmt.Errorf("cdp: resolve %s: %w", b.host, err)
	}
	addr := net.JoinHostPort(ips[0].Unmap().String(), b.port)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+addr+"/json/version", nil)
	if err != nil {
		return version{}, "", err
	}
	resp, err := b.client.Do(req)
	if err != nil {
		return version{}, "", fmt.Errorf("cdp: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return version{}, "", fmt.Errorf("cdp: /json/version answered %s", resp.Status)
	}
	var v version
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<16)).Decode(&v); err != nil {
		return version{}, "", fmt.Errorf("cdp: /json/version: %w", err)
	}
	ws, err := url.Parse(v.WebSocket)
	if v.WebSocket == "" || err != nil {
		return version{}, "", fmt.Errorf("cdp: webSocketDebuggerUrl: %v", err)
	}
	ws.Host = addr
	return v, ws.String(), nil
}

func (b *Browser) Version(ctx context.Context) (string, error) {
	v, _, err := b.endpoint(ctx)
	return v.Browser, err
}

func (b *Browser) Visit(ctx context.Context, v discovery.Visit) (discovery.Result, error) {
	_, ws, err := b.endpoint(ctx)
	if err != nil {
		return discovery.Result{}, err
	}
	alloc, cancelAlloc := remote.NewAllocator(ctx, ws, remote.NoModifyURL)
	defer cancelAlloc()
	tab, cancel := chromedp.NewContext(alloc, chromedp.WithNewBrowserContext(func(p *target.CreateBrowserContextParams) { p.ProxyServer = v.Proxy }))
	defer cancel()
	timeout := v.PageTimeout
	if timeout <= 0 {
		timeout = discovery.PageTimeout
	}
	home, err := b.open(tab, v.URL, 0, v.MaxHosts, timeout)
	if err != nil {
		return discovery.Result{}, err
	}
	pages := []loaded{home}
	if home.page.Loaded {
		links := sameSiteLinks(home.links, v.URL, v.Site, v.Links)
		rest, errs := make([]loaded, len(links)), make([]error, len(links))
		if _, err := chromedp.Call(tab, page.Navigate, page.NavigateParams{URL: "about:blank"}); err != nil {
			return discovery.Result{}, fmt.Errorf("cdp: leave the page: %w", err)
		}
		var wg sync.WaitGroup
		for i, l := range links {
			wg.Go(func() {
				t, cancel := chromedp.NewContext(tab)
				defer cancel()
				rest[i], errs[i] = b.open(t, l, i+1, v.MaxHosts, timeout)
			})
		}
		wg.Wait()
		if err := errors.Join(errs...); err != nil {
			return discovery.Result{}, err
		}
		pages = append(pages, rest...)
	}
	return combine(pages, v.MaxHosts), nil
}

type loaded struct {
	page   discovery.Page
	title  string
	links  []string
	reqs   []discovery.Request
	capped bool
}

func combine(pages []loaded, maxHosts int) discovery.Result {
	res, hosts := discovery.Result{Title: pages[0].title}, map[string]bool{}
	for _, l := range pages {
		res.Pages, res.Capped = append(res.Pages, l.page), res.Capped || l.capped
		for _, q := range l.reqs {
			if !hosts[q.Host] {
				if len(hosts) >= maxHosts {
					res.Capped = true
					continue
				}
				hosts[q.Host] = true
			}
			res.Requests = append(res.Requests, q)
		}
	}
	return res
}

func (b *Browser) open(tab context.Context, u string, n, maxHosts int, timeout time.Duration) (loaded, error) {
	rec := newRecorder(maxHosts, n)
	rec.listen(tab)
	if _, err := chromedp.Call(tab, network.Enable, network.EnableParams{}); err != nil {
		return loaded{}, fmt.Errorf("cdp: open a tab: %w", err)
	}
	if _, err := chromedp.Call(tab, emulation.SetDeviceMetricsOverride, emulation.SetDeviceMetricsOverrideParams{Width: 1280, Height: 800, DeviceScaleFactor: 1}); err != nil {
		return loaded{}, fmt.Errorf("cdp: open a tab: %w", err)
	}
	pg, title, links, err := b.page(tab, u, timeout, rec)
	if err != nil {
		return loaded{}, err
	}
	reqs, capped := rec.result()
	return loaded{page: pg, title: title, links: links, reqs: reqs, capped: capped}, nil
}

func sameSiteLinks(links []string, home, site string, n int) []string {
	var out []string
	base, _, _ := strings.Cut(home, "#")
	for _, l := range links {
		if len(out) >= n {
			break
		}
		lu, err := url.Parse(l)
		if err != nil || (lu.Scheme != "http" && lu.Scheme != "https") {
			continue
		}
		if h := strings.ToLower(lu.Hostname()); h != site && !strings.HasSuffix(h, "."+site) {
			continue
		}
		lu.Fragment = ""
		if s := lu.String(); s != base && !slices.Contains(out, s) {
			out = append(out, s)
		}
	}
	return out
}

func (b *Browser) page(tab context.Context, u string, timeout time.Duration, rec *recorder) (discovery.Page, string, []string, error) {
	pg := discovery.Page{URL: u}
	nav, cancel := context.WithTimeout(tab, timeout)
	defer cancel()
	nr, err := chromedp.Call(nav, page.Navigate, page.NavigateParams{URL: u})
	switch {
	case errors.Is(err, context.DeadlineExceeded) || (nav.Err() != nil && tab.Err() == nil):
		pg.Error = "timeout"
		return pg, "", nil, nil
	case err != nil:
		return pg, "", nil, fmt.Errorf("cdp: navigate: %w", err)
	case nr.ErrorText != "":
		pg.Error = nr.ErrorText
		return pg, "", nil, nil
	}
	pg.Loaded = true
	rec.waitIdle(nav)
	var title string
	var links []string
	var shot []byte
	err = chromedp.Do(nav,
		chromedp.Evaluate[chromedp.Void](`window.scrollTo({top: document.body ? document.body.scrollHeight : 0, behavior: 'instant'})`),
		chromedp.Sleep(afterScroll),
		chromedp.Evaluate[chromedp.Void](`window.scrollTo({top: 0, behavior: 'instant'})`),
		chromedp.Func(func(ctx context.Context, t *chromedp.Target) error {
			res, err := cdp.Call(ctx, t, page.CaptureScreenshot, page.CaptureScreenshotParams{
				Format: page.CaptureScreenshotFormatJpeg, Quality: new(int64(60)), CaptureBeyondViewport: new(true),
				Clip: &page.Viewport{Width: 1280, Height: 800, Scale: 1},
			})
			if err != nil {
				return err
			}
			shot = res.Data
			if title, err = chromedp.Title()(ctx, t); err != nil {
				return err
			}
			links, err = chromedp.Evaluate[[]string](`Array.from(document.querySelectorAll('a[href]')).map(a => a.href)`)(ctx, t)
			return err
		}),
	)
	if err != nil && nav.Err() == nil {
		return pg, title, nil, fmt.Errorf("cdp: read the page: %w", err)
	}
	pg.Screenshot, pg.Status = shot, rec.status(network.RequestID(nr.LoaderID))
	return pg, title, links, nil
}

type recorder struct {
	mu          sync.Mutex
	max, pageNo int
	hosts       map[string]bool
	capped      bool
	reqs        []discovery.Request
	byID, final map[network.RequestID]int
	failed      map[network.RequestID]string
	last        time.Time
}

func newRecorder(maxHosts, page int) *recorder {
	return &recorder{
		pageNo: page, max: maxHosts, hosts: map[string]bool{}, byID: map[network.RequestID]int{},
		final: map[network.RequestID]int{}, failed: map[network.RequestID]string{}, last: time.Now(),
	}
}

func (r *recorder) requestWillBeSent(e network.EventRequestWillBeSent) {
	if e.RedirectResponse != nil {
		if i, ok := r.byID[e.RequestID]; ok {
			r.reqs[i].Status = int(e.RedirectResponse.Status)
		}
	}
	if e.Request != nil {
		r.add(e.RequestID, e.Request.URL, string(e.Type))
	}
	r.last = time.Now()
}

func (r *recorder) listen(tab context.Context) {
	on(tab, r, network.RequestWillBeSent, r.requestWillBeSent)
	on(tab, r, network.ResponseReceived, func(e network.EventResponseReceived) {
		if e.Response != nil {
			r.final[e.RequestID] = int(e.Response.Status)
		}
	})
	on(tab, r, network.LoadingFinished, func(network.EventLoadingFinished) { r.last = time.Now() })
	on(tab, r, network.LoadingFailed, func(e network.EventLoadingFailed) {
		if !e.Canceled {
			r.failed[e.RequestID] = e.ErrorText
		}
		r.last = time.Now()
	})
	on(tab, r, network.WebSocketCreated, func(e network.EventWebSocketCreated) {
		r.add(e.RequestID, e.URL, "WebSocket")
		r.last = time.Now()
	})
	on(tab, r, network.WebSocketFrameError, func(e network.EventWebSocketFrameError) { r.failed[e.RequestID] = e.ErrorMessage })
}

func on[E any](tab context.Context, r *recorder, ev cdp.Event[E], f func(E)) {
	events := chromedp.Events(tab, ev)
	go func() {
		for e, err := range events {
			if err != nil {
				return
			}
			r.mu.Lock()
			f(e)
			r.mu.Unlock()
		}
	}()
}

func (r *recorder) add(id network.RequestID, rawURL, typ string) {
	u, err := url.Parse(rawURL)
	if err != nil || u.Hostname() == "" {
		return
	}
	host := strings.ToLower(u.Hostname())
	if !r.hosts[host] {
		if len(r.hosts) >= r.max {
			r.capped = true
			delete(r.byID, id)
			return
		}
		r.hosts[host] = true
	}
	r.byID[id], r.reqs = len(r.reqs), append(r.reqs, discovery.Request{URL: rawURL, Host: host, Type: typ, Page: r.pageNo})
}

func (r *recorder) waitIdle(ctx context.Context) {
	r.mu.Lock()
	r.last = time.Now()
	r.mu.Unlock()
	for deadline := time.Now().Add(idleAtMost); time.Now().Before(deadline) && ctx.Err() == nil; {
		r.mu.Lock()
		idle := time.Since(r.last) >= idleFor
		r.mu.Unlock()
		if idle {
			return
		}
		select {
		case <-ctx.Done():
		case <-time.After(100 * time.Millisecond):
		}
	}
}

func (r *recorder) status(loader network.RequestID) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	i, ok := r.byID[loader]
	if !ok {
		return 0
	}
	if st, ok := r.final[loader]; ok {
		return st
	}
	return r.reqs[i].Status
}

func (r *recorder) result() ([]discovery.Request, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	reqs := slices.Clone(r.reqs)
	for id, i := range r.byID {
		if st, ok := r.final[id]; ok {
			reqs[i].Status = st
		}
		if f, ok := r.failed[id]; ok {
			reqs[i].Failed = f
		}
	}
	return reqs, r.capped
}
