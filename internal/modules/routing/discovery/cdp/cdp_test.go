package cdp

import (
	"bytes"
	"cmp"
	"context"
	"net"
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/chromedp/cdproto/network"
	"github.com/tikhonp/proxier/internal/modules/routing/discovery"
	"github.com/tikhonp/proxier/internal/modules/routing/store"
)

func sent(id, u string, redirect int64) network.EventRequestWillBeSent {
	e := network.EventRequestWillBeSent{RequestID: network.RequestID(id), Request: &network.Request{URL: u}, Type: network.ResourceTypeDocument}
	if redirect != 0 {
		e.RedirectResponse = &network.Response{Status: redirect}
	}
	return e
}

func TestRecorderAndCombine(t *testing.T) {
	r := newRecorder(10, 0)
	r.final["doc"], r.failed["img"] = 200, "net::ERR_NAME_NOT_RESOLVED"
	for _, e := range []network.EventRequestWillBeSent{
		sent("doc", "http://a.test/", 0), sent("doc", "https://a.test/", 301), sent("doc", "https://www.a.test/", 302),
		sent("img", "http://gone.test/x.gif", 0), sent("js", "http://b.test/x.js", 0),
	} {
		r.requestWillBeSent(e)
	}
	if reqs, capped := r.result(); capped || len(reqs) != 5 || reqs[0].Status != 301 || reqs[1].Status != 302 || reqs[2].Status != 200 || reqs[3].Failed != "net::ERR_NAME_NOT_RESOLVED" || r.status("doc") != 200 {
		t.Fatalf("events: capped=%v reqs=%+v", capped, reqs)
	}

	r2 := newRecorder(10, 0)
	r2.requestWillBeSent(sent("frame", "https://challenges.test/turnstile", 0))
	ctx, cancel := context.WithTimeout(context.Background(), idleAtMost)
	defer cancel()
	start := time.Now()
	r2.waitIdle(ctx)
	if took := time.Since(start); took < idleFor || took > idleFor+time.Second {
		t.Fatalf("waited %v", took)
	}

	r3 := newRecorder(1, 0)
	r3.requestWillBeSent(sent("doc", "http://a.test/", 0))
	r3.requestWillBeSent(sent("doc", "http://b.test/", 302))
	r3.final["doc"] = 200
	if reqs, capped := r3.result(); !capped || len(reqs) != 1 || reqs[0].Status != 302 {
		t.Fatalf("budget redirect: %v %+v", capped, reqs)
	}

	mk := func(host string, page int) discovery.Request {
		return discovery.Request{URL: "https://" + host + "/", Host: host, Page: page}
	}
	pages := []loaded{
		{page: discovery.Page{URL: "https://a.test/", Loaded: true}, title: "Home", reqs: []discovery.Request{mk("a.test", 0), mk("b.test", 0)}},
		{page: discovery.Page{URL: "https://a.test/x", Loaded: true}, title: "X", reqs: []discovery.Request{mk("c.test", 1), mk("b.test", 1)}},
		{page: discovery.Page{URL: "https://a.test/y", Loaded: true}, reqs: []discovery.Request{mk("a.test", 2)}},
	}
	res := combine(pages, 2)
	hosts := store.Map(res.Requests, func(q discovery.Request) string { return q.Host })
	if res.Title != "Home" || !res.Capped || !slices.Equal(hosts, []string{"a.test", "b.test", "b.test", "a.test"}) {
		t.Errorf("combine(2): %+v %v", res, hosts)
	}
	if res := combine(pages, 3); res.Capped || len(res.Requests) != 5 {
		t.Errorf("combine(3): %v %d", res.Capped, len(res.Requests))
	}
}

func TestRealChromium(t *testing.T) {
	raw := os.Getenv("PROXIER_TEST_CHROMIUM_URL")
	if raw == "" {
		t.Skip("PROXIER_TEST_CHROMIUM_URL is not set")
	}
	pageHost := cmp.Or(os.Getenv("PROXIER_TEST_PAGE_HOST"), "127.0.0.1")
	ln, err := net.Listen("tcp", ":0")
	if err != nil {
		t.Fatal(err)
	}
	_, port, _ := net.SplitHostPort(ln.Addr().String())
	mux := http.NewServeMux()
	html := func(p, body string) {
		mux.HandleFunc(p, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/html")
			_, _ = w.Write([]byte("<!doctype html>" + body))
		})
	}
	html("/", `<title>Test page</title><img src="/pixel.gif"><img src="/moved.gif"><script src="http://no-such-host.invalid/x.js"></script><a href="/a">a</a><a href="/b#top">b</a><a href="/b">b</a><a href="http://elsewhere.invalid/">away</a>`)
	html("/a", `<title>a</title><img src="/pixel.gif?a">`)
	html("/b", `<title>b</title><img src="/pixel.gif?b">`)
	mux.HandleFunc("/moved.gif", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/pixel.gif?moved", http.StatusFound)
	})
	mux.HandleFunc("/pixel.gif", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/gif")
		_, _ = w.Write([]byte("GIF89a\x01\x00\x01\x00\x80\x00\x00\x00\x00\x00\xff\xff\xff!\xf9\x04\x01\x00\x00\x00\x00,\x00\x00\x00\x00\x01\x00\x01\x00\x00\x02\x02D\x01\x00;"))
	})
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = srv.Serve(ln) }()
	defer func() { _ = srv.Close() }()

	b, err := New(raw)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	if v, err := b.Version(ctx); err != nil || !strings.Contains(v, "Chrome") {
		t.Fatalf("version %q: %v", v, err)
	}
	page := "http://" + net.JoinHostPort(pageHost, port) + "/"
	res, err := b.Visit(ctx, discovery.Visit{URL: page, Path: "direct", Links: discovery.Links, MaxHosts: 300, Site: pageHost, PageTimeout: 30 * time.Second})
	if err != nil || res.Title != "Test page" || len(res.Pages) != 3 || res.Pages[1].URL != page+"a" || res.Pages[2].URL != page+"b" || !bytes.HasPrefix(res.Pages[0].Screenshot, []byte{0xff, 0xd8}) {
		t.Fatalf("result: %+v %v", res, err)
	}
	for _, pg := range res.Pages {
		if !pg.Loaded || pg.Status != 200 {
			t.Errorf("page %s: loaded=%v status=%d", pg.URL, pg.Loaded, pg.Status)
		}
	}
	var gif, moved, landed, failed bool
	for _, q := range res.Requests {
		for i, p := range []string{"", "a", "b"} {
			if q.URL == page+p && q.Page != i {
				t.Errorf("%s on page %d, want %d", q.URL, q.Page, i)
			}
		}
		gif = gif || strings.HasSuffix(q.URL, "/pixel.gif") && q.Status == 200 && q.Host == pageHost
		moved = moved || strings.HasSuffix(q.URL, "/moved.gif") && q.Status == 302
		landed = landed || strings.HasSuffix(q.URL, "/pixel.gif?moved") && q.Status == 200
		failed = failed || q.Host == "no-such-host.invalid" && strings.HasPrefix(q.Failed, "net::ERR_")
	}
	if !gif || !moved || !landed || !failed {
		t.Errorf("requests: %+v", res.Requests)
	}
}
