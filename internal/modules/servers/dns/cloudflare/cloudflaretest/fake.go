// Package cloudflaretest is an in-memory Cloudflare API on an httptest server.
package cloudflaretest

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tikhonp/proxier/internal/modules/servers/dns"
	"github.com/tikhonp/proxier/internal/modules/servers/dns/cloudflare"
	"github.com/tikhonp/proxier/internal/platform/db/dbtest"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/settings"
	"github.com/tikhonp/proxier/internal/platform/vault"
)

type (
	Record struct {
		ID      string `json:"id"`
		Zone    string `json:"-"`
		Name    string `json:"name"`
		Content string `json:"content"`
		Comment string `json:"comment"`
		TTL     int    `json:"ttl"`
		Proxied bool   `json:"proxied"`
	}
	wireRecord struct {
		Type string `json:"type"`
		Record
	}
	step struct {
		status     int
		retryAfter string
	}
	Fake struct {
		t        *testing.T
		srv      *httptest.Server
		token    string
		mu       sync.Mutex
		zones    []string
		records  []Record
		next     int
		calls    []string
		script   map[string][]step
		slept    []time.Duration
		rejected bool
		EchoAuth bool
		PerPage  int
	}
)

func New(t *testing.T, token string, zones ...string) *Fake {
	t.Helper()
	f := &Fake{t: t, token: token, zones: zones, script: map[string][]step{}, PerPage: 50}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /user/tokens/verify", f.handle(func(w http.ResponseWriter, _ *http.Request) {
		ok(w, map[string]any{"id": "tok", "status": "active"}, nil)
	}))
	mux.HandleFunc("GET /zones", f.handle(f.listZones))
	mux.HandleFunc("GET /zones/{zone}/dns_records", f.handle(f.findRecords))
	mux.HandleFunc("POST /zones/{zone}/dns_records", f.handle(f.create))
	mux.HandleFunc("GET /zones/{zone}/dns_records/{id}", f.handle(func(w http.ResponseWriter, r *http.Request) {
		f.withRecord(w, r, func(i int) { ok(w, wireRecord{Type: "A", Record: f.records[i]}, nil) })
	}))
	mux.HandleFunc("PUT /zones/{zone}/dns_records/{id}", f.handle(f.update))
	mux.HandleFunc("DELETE /zones/{zone}/dns_records/{id}", f.handle(func(w http.ResponseWriter, r *http.Request) {
		f.withRecord(w, r, func(i int) {
			id := f.records[i].ID
			f.records = slices.Delete(f.records, i, i+1)
			ok(w, map[string]any{"id": id}, nil)
		})
	}))
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	return f
}

func (f *Fake) lock(fn func())             { f.mu.Lock(); defer f.mu.Unlock(); fn() }
func (f *Fake) URL() string                { return f.srv.URL }
func (f *Fake) Client() *cloudflare.Client { return f.ClientFor(f.token) }
func (f *Fake) RejectToken()               { f.lock(func() { f.rejected = true }) }
func (f *Fake) Calls() (out []string)      { f.lock(func() { out = slices.Clone(f.calls) }); return }
func (f *Fake) Slept() (out []time.Duration) {
	f.lock(func() { out = slices.Clone(f.slept) })
	return
}

func (f *Fake) ZoneID(name string) string {
	i := slices.Index(f.zones, name)
	if i < 0 {
		f.t.Fatalf("cloudflaretest: no zone %q", name)
	}
	return "zone-" + strconv.Itoa(i+1)
}

func (f *Fake) AddRecord(zone, name, content, comment string) (id string) {
	f.lock(func() {
		f.next++
		id = "rec-" + strconv.Itoa(f.next)
		f.records = append(f.records, Record{ID: id, Zone: zone, Name: name, Content: content, Comment: comment, TTL: 1})
	})
	return id
}

func (f *Fake) Records(zone string) (out []Record) {
	f.lock(func() {
		for _, r := range f.records {
			if zone == "" || r.Zone == zone {
				out = append(out, r)
			}
		}
	})
	return out
}

func (f *Fake) Change(id string, fn func(*Record)) {
	f.lock(func() {
		i := slices.IndexFunc(f.records, func(r Record) bool { return r.ID == id })
		if i < 0 {
			f.t.Fatalf("cloudflaretest: no record %s", id)
		}
		fn(&f.records[i])
	})
}

func (f *Fake) Drop(id string) {
	f.lock(func() { f.records = slices.DeleteFunc(f.records, func(r Record) bool { return r.ID == id }) })
}

func (f *Fake) Count(route string) (n int) {
	for _, c := range f.Calls() {
		if c == route {
			n++
		}
	}
	return n
}

func (f *Fake) Fail(route string, statuses ...int) {
	f.lock(func() {
		for _, s := range statuses {
			f.script[route] = append(f.script[route], step{status: s})
		}
	})
}

func (f *Fake) RateLimit(route, retryAfter string, n int) {
	f.lock(func() {
		for range n {
			f.script[route] = append(f.script[route], step{status: 429, retryAfter: retryAfter})
		}
	})
}

func (f *Fake) ClientFor(token string) *cloudflare.Client {
	c := cloudflare.New(token)
	c.BaseURL = f.srv.URL
	c.Sleep = func(ctx context.Context, d time.Duration) error {
		f.lock(func() { f.slept = append(f.slept, d) })
		return ctx.Err()
	}
	return c
}

func (f *Fake) Driver(t *testing.T, allowed ...string) (dns.Driver, *settings.Store) {
	t.Helper()
	must := func(err error) {
		if err != nil {
			t.Fatal(err)
		}
	}
	d, cat := dbtest.Open(t), events.NewCatalog()
	v, err := vault.New(bytes.Repeat([]byte{3}, vault.KeySize))
	must(err)
	must(cat.Declare(settings.ChangedEvent))
	st := settings.New(d, v, cat)
	must(st.Register(cloudflare.Section))
	must(st.Set(context.Background(), "admin", "cloudflare", map[string]string{cloudflare.TokenKey: f.token, cloudflare.ZonesKey: strings.Join(allowed, ",")}))
	return cloudflare.NewDriver(st, func(string) *cloudflare.Client { return f.Client() }), st
}

func (f *Fake) handle(fn func(http.ResponseWriter, *http.Request)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		var s *step
		var token string
		var rejected bool
		f.lock(func() {
			f.calls = append(f.calls, r.Pattern)
			if q := f.script[r.Pattern]; len(q) > 0 {
				s, f.script[r.Pattern] = &q[0], q[1:]
			}
			token, rejected = f.token, f.rejected
		})
		if rejected || r.Header.Get("Authorization") != "Bearer "+token {
			f.fail(w, r, http.StatusForbidden, 9109, "Invalid access token")
			return
		}
		if s != nil {
			if s.retryAfter != "" {
				w.Header().Set("Retry-After", s.retryAfter)
			}
			f.fail(w, r, s.status, 1000, "scripted failure")
			return
		}
		fn(w, r)
	}
}

func (f *Fake) fail(w http.ResponseWriter, r *http.Request, status, code int, msg string) {
	if f.EchoAuth {
		msg += " [" + r.Header.Get("Authorization") + "]"
	}
	writeJSON(w, status, map[string]any{"success": false, "errors": []any{map[string]any{"code": code, "message": msg}}, "result": nil})
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func ok(w http.ResponseWriter, result any, info map[string]any) {
	body := map[string]any{"success": true, "errors": []any{}, "result": result}
	if info != nil {
		body["result_info"] = info
	}
	writeJSON(w, 200, body)
}

func (f *Fake) listZones(w http.ResponseWriter, r *http.Request) {
	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	page, per := max(page, 1), f.PerPage
	if n, err := strconv.Atoi(r.URL.Query().Get("per_page")); err == nil && n > 0 && n < per {
		per = n
	}
	all := make([]map[string]any, len(f.zones))
	for i, name := range f.zones {
		all[i] = map[string]any{"id": "zone-" + strconv.Itoa(i+1), "name": name, "status": "active"}
	}
	lo := min((page-1)*per, len(all))
	hi := min(lo+per, len(all))
	ok(w, all[lo:hi], map[string]any{"page": page, "per_page": per, "total_pages": max((len(all)+per-1)/per, 1), "count": hi - lo, "total_count": len(all)})
}

func (f *Fake) zoneName(w http.ResponseWriter, r *http.Request) (string, bool) {
	id := r.PathValue("zone")
	if n, err := strconv.Atoi(strings.TrimPrefix(id, "zone-")); err != nil || n < 1 || n > len(f.zones) {
		f.fail(w, r, 404, 7003, "Could not route to /zones/"+id)
		return "", false
	} else {
		return f.zones[n-1], true
	}
}

func (f *Fake) withRecord(w http.ResponseWriter, r *http.Request, fn func(idx int)) {
	zone, good := f.zoneName(w, r)
	if !good {
		return
	}
	f.lock(func() {
		id := r.PathValue("id")
		if i := slices.IndexFunc(f.records, func(rec Record) bool { return rec.Zone == zone && rec.ID == id }); i < 0 {
			f.fail(w, r, 404, 81044, "Record does not exist.")
		} else {
			fn(i)
		}
	})
}

func (f *Fake) findRecords(w http.ResponseWriter, r *http.Request) {
	zone, good := f.zoneName(w, r)
	if !good {
		return
	}
	name, out := r.URL.Query().Get("name"), []wireRecord{}
	f.lock(func() {
		for _, rec := range f.records {
			if rec.Zone == zone && (name == "" || strings.EqualFold(rec.Name, name)) {
				out = append(out, wireRecord{Type: "A", Record: rec})
			}
		}
	})
	ok(w, out, map[string]any{"page": 1, "total_pages": 1})
}

func (f *Fake) create(w http.ResponseWriter, r *http.Request) {
	zone, good := f.zoneName(w, r)
	if !good {
		return
	}
	var in wireRecord
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil || in.Type != "A" || in.Name == "" || in.Content == "" {
		f.fail(w, r, 400, 9005, "Content for A record is invalid.")
		return
	}
	f.lock(func() {
		f.next++
		in.ID, in.Zone = "rec-"+strconv.Itoa(f.next), zone
		f.records = append(f.records, in.Record)
	})
	ok(w, wireRecord{Type: "A", Record: in.Record}, nil)
}

func (f *Fake) update(w http.ResponseWriter, r *http.Request) {
	var in wireRecord
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		f.fail(w, r, 400, 9005, "bad body")
		return
	}
	f.withRecord(w, r, func(i int) {
		in.ID, in.Zone = f.records[i].ID, f.records[i].Zone
		f.records[i] = in.Record
		ok(w, wireRecord{Type: "A", Record: f.records[i]}, nil)
	})
}
