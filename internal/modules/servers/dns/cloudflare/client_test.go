package cloudflare_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tikhonp/proxier/internal/modules/servers/dns"
	"github.com/tikhonp/proxier/internal/modules/servers/dns/cloudflare"
	"github.com/tikhonp/proxier/internal/modules/servers/dns/cloudflare/cloudflaretest"
	"github.com/tikhonp/proxier/internal/platform/jobs"
)

const (
	token = "cf-token-SECRET-123"
	zone  = "proxier.test"
	name  = "nl-1.hosts.proxier.test"
)

func TestEnsureCreatesReusesAndShape(t *testing.T) {
	f := cloudflaretest.New(t, token, zone, "example.org")
	drv, _ := f.Driver(t, zone)

	rec, err := drv.Ensure(t.Context(), name, "198.51.100.7", "nl-1", false)
	if err != nil {
		t.Fatal(err)
	}
	if rec.Provider != "cloudflare" || rec.Zone != zone || rec.ZoneID != f.ZoneID(zone) || rec.Name != name || rec.Type != "A" || rec.Content != "198.51.100.7" || rec.RecordID == "" {
		t.Errorf("record: %+v", rec)
	}
	r := f.Records(zone)[0]
	if r.ID != rec.RecordID || r.Proxied || r.TTL != 60 || r.Comment != "proxier:nl-1" {
		t.Fatalf("stored: %+v", r)
	}

	// Retry of own unchanged record writes nothing more.
	again, err := drv.Ensure(t.Context(), name, "198.51.100.7", "nl-1", false)
	if err != nil || again.RecordID != rec.RecordID || len(f.Records(zone)) != 1 ||
		f.Count("POST /zones/{zone}/dns_records") != 1 || f.Count("PUT /zones/{zone}/dns_records/{id}") != 0 {
		t.Fatalf("retry: %+v %v calls=%v", again, err, f.Calls())
	}

	// Proxied / changed TTL on own record is restored to DNS-only TTL 60.
	f.Change(r.ID, func(r *cloudflaretest.Record) { r.Proxied, r.TTL = true, 1 })
	if _, err := drv.Ensure(t.Context(), name, "198.51.100.7", "nl-1", false); err != nil {
		t.Fatal(err)
	}
	if got := f.Records(zone)[0]; got.Proxied || got.TTL != 60 {
		t.Errorf("not restored: %+v", got)
	}

	// Moving IP updates own record in place.
	moved, err := drv.Ensure(t.Context(), name, "198.51.100.9", "nl-1", false)
	if err != nil || moved.RecordID != rec.RecordID || len(f.Records(zone)) != 1 || f.Records(zone)[0].Content != "198.51.100.9" {
		t.Fatalf("move: %+v %v %+v", moved, err, f.Records(zone))
	}
}

func TestEnsureConflictAndOverwrite(t *testing.T) {
	f := cloudflaretest.New(t, token, zone)
	drv, _ := f.Driver(t, zone)
	id := f.AddRecord(zone, name, "203.0.113.5", "my own record")

	_, err := drv.Ensure(t.Context(), name, "198.51.100.7", "nl-1", false)
	var conflict *dns.ConflictError
	if !errors.As(err, &conflict) || conflict.Content != "203.0.113.5" || conflict.Comment != "my own record" || conflict.Name != name {
		t.Fatalf("conflict: %v", err)
	}
	if got := f.Records(zone)[0]; got.Content != "203.0.113.5" || got.Comment != "my own record" {
		t.Fatalf("foreign record touched: %+v", got)
	}

	// Another server's record is foreign too.
	f.Change(id, func(r *cloudflaretest.Record) { r.Comment = "proxier:de-2" })
	if _, err := drv.Ensure(t.Context(), name, "198.51.100.7", "nl-1", false); !errors.As(err, &conflict) || conflict.Comment != "proxier:de-2" {
		t.Errorf("another server's record: %v", err)
	}

	// Overwrite updates in place and claims it.
	rec, err := drv.Ensure(t.Context(), name, "198.51.100.7", "nl-1", true)
	if err != nil || rec.RecordID != id {
		t.Fatalf("overwrite: %+v %v", rec, err)
	}
	if got := f.Records(zone); len(got) != 1 || got[0].Content != "198.51.100.7" || got[0].Comment != "proxier:nl-1" {
		t.Errorf("overwritten: %+v", got)
	}

	// Multiple foreign records: both listed; overwrite deletes extras.
	f2 := cloudflaretest.New(t, token, zone)
	drv2, _ := f2.Driver(t, zone)
	f2.AddRecord(zone, name, "203.0.113.5", "")
	f2.AddRecord(zone, name, "203.0.113.6", "")
	if _, err := drv2.Ensure(t.Context(), name, "198.51.100.7", "nl-1", false); !errors.As(err, &conflict) || conflict.Content != "203.0.113.5, 203.0.113.6" {
		t.Errorf("two records: %v", err)
	}
	if _, err := drv2.Ensure(t.Context(), name, "198.51.100.7", "nl-1", true); err != nil {
		t.Fatal(err)
	}
	if got := f2.Records(zone); len(got) != 1 || got[0].Content != "198.51.100.7" {
		t.Errorf("overwriting two: %+v", got)
	}
}

func TestTokenRejected(t *testing.T) {
	f := cloudflaretest.New(t, token, zone)
	f.RejectToken()
	drv, _ := f.Driver(t, zone)
	if _, err := drv.Ensure(t.Context(), name, "198.51.100.7", "nl-1", false); !errors.Is(err, cloudflare.ErrTokenRejected) || !strings.Contains(err.Error(), "on "+zone) || !jobs.IsPermanent(err) {
		t.Fatalf("Ensure: %v", err)
	}
	if _, _, err := drv.Remove(t.Context(), dns.Record{ZoneID: f.ZoneID(zone), Zone: zone, RecordID: "x"}, "nl-1", "198.51.100.7"); !errors.Is(err, cloudflare.ErrTokenRejected) || !jobs.IsPermanent(err) {
		t.Errorf("Remove: %v", err)
	}
	if err := f.Client().VerifyToken(t.Context()); !errors.Is(err, cloudflare.ErrTokenRejected) || len(f.Slept()) != 0 {
		t.Errorf("VerifyToken: %v slept=%v", err, f.Slept())
	}
	f2 := cloudflaretest.New(t, token, zone)
	f2.Fail("GET /zones", 401)
	if _, err := f2.Client().Zones(t.Context()); !errors.Is(err, cloudflare.ErrTokenRejected) {
		t.Errorf("401: %v", err)
	}
}

func TestRetries(t *testing.T) {
	cases := []struct {
		name      string
		setup     func(*cloudflaretest.Fake)
		wantErr   string
		wantCalls int
		wantSlept []time.Duration
	}{
		{"429 Retry-After", func(f *cloudflaretest.Fake) { f.RateLimit("GET /zones", "7", 2) }, "", 3, []time.Duration{7 * time.Second, 7 * time.Second}},
		{"429 default wait", func(f *cloudflaretest.Fake) { f.RateLimit("GET /zones", "", 1); f.RateLimit("GET /zones", "3600", 1) }, "", 3, []time.Duration{10 * time.Second, 10 * time.Second}},
		{"429 gives up after 5", func(f *cloudflaretest.Fake) { f.RateLimit("GET /zones", "1", 50) }, "rate limited", 6, []time.Duration{time.Second, time.Second, time.Second, time.Second, time.Second}},
		{"5xx backoff then fail", func(f *cloudflaretest.Fake) { f.Fail("GET /zones", 502, 500, 503, 500) }, "HTTP 500", 4, []time.Duration{time.Second, 3 * time.Second, 9 * time.Second}},
		{"5xx recovers", func(f *cloudflaretest.Fake) { f.Fail("GET /zones", 500, 500) }, "", 3, []time.Duration{time.Second, 3 * time.Second}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := cloudflaretest.New(t, token, zone)
			tc.setup(f)
			zs, err := f.Client().Zones(t.Context())
			if tc.wantErr == "" && (err != nil || len(zs) != 1) {
				t.Fatalf("got %v, %v", zs, err)
			}
			if tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)) {
				t.Fatalf("err = %v, want %q", err, tc.wantErr)
			}
			if got := f.Count("GET /zones"); got != tc.wantCalls {
				t.Errorf("calls = %d, want %d", got, tc.wantCalls)
			}
			if !slices.Equal(f.Slept(), tc.wantSlept) {
				t.Errorf("slept = %v, want %v", f.Slept(), tc.wantSlept)
			}
		})
	}
	// Cancel ends retry wait.
	f := cloudflaretest.New(t, token, zone)
	f.Fail("GET /zones", 500)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := f.Client().Zones(ctx); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled: %v", err)
	}
}

func TestErrorsHideTokenAndPagination(t *testing.T) {
	f := cloudflaretest.New(t, token, zone)
	f.EchoAuth = true
	c := f.Client()
	f.Fail("GET /zones", 400)
	if _, err := c.Zones(t.Context()); err == nil || strings.Contains(err.Error(), token) || !strings.Contains(err.Error(), "scripted failure") {
		t.Errorf("400 err: %v", err)
	}
	f.Fail("GET /zones", 500, 500, 500, 500)
	if _, err := c.Zones(t.Context()); err == nil || strings.Contains(err.Error(), token) {
		t.Errorf("5xx err: %v", err)
	}
	c2 := cloudflaretest.New(t, token, zone).Client()
	c2.BaseURL = "http://127.0.0.1:1/" + token
	if _, err := c2.Zones(t.Context()); err == nil || strings.Contains(err.Error(), token) {
		t.Errorf("unreachable err: %v", err)
	}

	fp := cloudflaretest.New(t, token, "a.com", "b.com", "c.com", "d.com", "e.com")
	fp.PerPage = 2
	if zs, err := fp.Client().Zones(t.Context()); err != nil || len(zs) != 5 || zs[4].Name != "e.com" || fp.Count("GET /zones") != 3 {
		t.Fatalf("pages: %v %v calls=%v", zs, err, fp.Calls())
	}
}
