// Package checkhosttest is a fake check-host.net that speaks the observed API.
package checkhosttest

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tikhonp/proxier/internal/modules/servers/checkhost"
)

// Answer is what a node says about a host.
type Answer struct {
	MS      int    // connect time when Error is empty
	Error   string // "Connection timed out", "Connection refused"
	Pending bool   // never answers (stays null)
}

// Check is a recorded request.
type Check struct {
	HostPort string
	Nodes    []string
}

// Fake is the service.
type Fake struct {
	URL string

	mu      sync.Mutex
	nodes   []checkhost.Node
	answers map[string]Answer // "host|node"
	polls   int               // result polls answering null before answering
	status  int
	checks  []Check
	reqs    map[string]*request
	nextID  int
	blocked bool
}

type request struct {
	check Check
	polls int
}

// New starts the fake with a few Russian nodes and a few abroad.
func New(t testing.TB) *Fake {
	f := &Fake{
		answers: map[string]Answer{},
		reqs:    map[string]*request{},
		nodes: []checkhost.Node{
			{Name: "ru1.node.check-host.net", Country: "ru", City: "Moscow"},
			{Name: "ru2.node.check-host.net", Country: "ru", City: "Moscow"},
			{Name: "ru3.node.check-host.net", Country: "ru", City: "Saint Petersburg"},
			{Name: "de1.node.check-host.net", Country: "de", City: "Nuremberg"},
			{Name: "de2.node.check-host.net", Country: "de", City: "Langen"},
			{Name: "nl1.node.check-host.net", Country: "nl", City: "Amsterdam"},
			{Name: "se1.node.check-host.net", Country: "se", City: "Stockholm"},
			{Name: "us1.node.check-host.net", Country: "us", City: "Los Angeles"},
		},
	}
	srv := httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(srv.Close)
	f.URL = srv.URL
	return f
}

// Client is a client for the fake with fast polling; direct dials fail while Blocked.
func (f *Fake) Client() *checkhost.Client {
	dialer := &net.Dialer{}
	direct := &http.Transport{DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
		f.mu.Lock()
		blocked := f.blocked
		f.mu.Unlock()
		if blocked {
			return nil, errors.New("net/http: TLS handshake timeout")
		}
		return dialer.DialContext(ctx, network, addr)
	}}
	return &checkhost.Client{BaseURL: f.URL, HTTP: &http.Client{Transport: direct}, Poll: time.Millisecond, Wait: 60 * time.Millisecond}
}

// Addr is the fake's listening address, where a route around the block dials.
func (f *Fake) Addr() string { return strings.TrimPrefix(f.URL, "http://") }

// Block makes direct dials fail (true) or succeed (false).
func (f *Fake) Block(on bool) { f.mu.Lock(); f.blocked = on; f.mu.Unlock() }

// Set makes node answer a for hostPort.
func (f *Fake) Set(hostPort, node string, a Answer) {
	f.mu.Lock()
	f.answers[hostPort+"|"+node] = a
	f.mu.Unlock()
}

// PollsBeforeAnswer makes the first n result polls answer null.
func (f *Fake) PollsBeforeAnswer(n int) { f.mu.Lock(); f.polls = n; f.mu.Unlock() }

// Fail makes every request answer with status; 0 lifts it.
func (f *Fake) Fail(status int) { f.mu.Lock(); f.status = status; f.mu.Unlock() }

// Checks lists the TCP checks asked for, in order.
func (f *Fake) Checks() []Check {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]Check(nil), f.checks...)
}

func (f *Fake) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.status != 0 {
		http.Error(w, "unavailable", f.status)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	switch {
	case r.URL.Path == "/nodes/hosts":
		nodes := make(map[string]any, len(f.nodes))
		for _, n := range f.nodes {
			nodes[n.Name] = map[string]any{"asn": "AS1", "ip": "192.0.2.1", "location": []string{n.Country, strings.ToUpper(n.Country), n.City}}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"nodes": nodes})
	case r.URL.Path == "/check-tcp":
		q := r.URL.Query()
		c := Check{HostPort: q.Get("host"), Nodes: q["node"]}
		f.checks = append(f.checks, c)
		f.nextID++
		id := fmt.Sprintf("req%d", f.nextID)
		f.reqs[id] = &request{check: c}
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": 1, "request_id": id, "permanent_link": "https://check-host.net/check-report/" + id})
	case strings.HasPrefix(r.URL.Path, "/check-result/"):
		req := f.reqs[strings.TrimPrefix(r.URL.Path, "/check-result/")]
		if req == nil {
			http.NotFound(w, r)
			return
		}
		req.polls++
		out := make(map[string]any, len(req.check.Nodes))
		for _, n := range req.check.Nodes {
			a, ok := f.answers[req.check.HostPort+"|"+n]
			if !ok {
				a = Answer{MS: 20}
			}
			switch {
			case a.Pending || req.polls <= f.polls:
				out[n] = nil
			case a.Error != "":
				out[n] = []map[string]any{{"error": a.Error}}
			default:
				out[n] = []map[string]any{{"address": "192.0.2.1", "time": float64(a.MS) / 1000}}
			}
		}
		_ = json.NewEncoder(w).Encode(out)
	default:
		http.NotFound(w, r)
	}
}
