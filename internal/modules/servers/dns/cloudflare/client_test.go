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

func ok(t *testing.T, cond bool, format string, args ...any) {
	t.Helper()
	if !cond {
		t.Fatalf(format, args...)
	}
}

func TestCloudflareDriverAndClient(t *testing.T) {
	// Ensure create, idempotent retry, shape restore, move, conflicts, overwrite.
	f := cloudflaretest.New(t, token, zone, "example.org")
	drv, _ := f.Driver(t, zone)
	rec, err := drv.Ensure(t.Context(), name, "198.51.100.7", "nl-1", false)
	r := f.Records(zone)[0]
	again, err2 := drv.Ensure(t.Context(), name, "198.51.100.7", "nl-1", false)
	ok(t, err == nil && err2 == nil && rec.Provider == "cloudflare" && rec.ZoneID == f.ZoneID(zone) && r.ID == rec.RecordID && !r.Proxied && r.TTL == 60 && r.Comment == "proxier:nl-1" &&
		again.RecordID == rec.RecordID && f.Count("POST /zones/{zone}/dns_records") == 1 && f.Count("PUT /zones/{zone}/dns_records/{id}") == 0, "create/retry")
	f.Change(r.ID, func(r *cloudflaretest.Record) { r.Proxied, r.TTL = true, 1 })
	_, err = drv.Ensure(t.Context(), name, "198.51.100.7", "nl-1", false)
	moved, err2 := drv.Ensure(t.Context(), name, "198.51.100.9", "nl-1", false)
	ok(t, err == nil && err2 == nil && !f.Records(zone)[0].Proxied && f.Records(zone)[0].TTL == 60 && moved.RecordID == rec.RecordID && f.Records(zone)[0].Content == "198.51.100.9", "restore/move")

	for _, multi := range []bool{false, true} {
		fx := cloudflaretest.New(t, token, zone)
		dx, _ := fx.Driver(t, zone)
		id := fx.AddRecord(zone, name, "203.0.113.5", "my own record")
		wantContent := "203.0.113.5"
		if multi {
			fx.Change(id, func(r *cloudflaretest.Record) { r.Comment = "" })
			fx.AddRecord(zone, name, "203.0.113.6", "")
			wantContent = "203.0.113.5, 203.0.113.6"
		}
		var conflict *dns.ConflictError
		_, err = dx.Ensure(t.Context(), name, "198.51.100.7", "nl-1", false)
		ok(t, errors.As(err, &conflict) && conflict.Content == wantContent, "conflict %v", multi)
		if !multi {
			ok(t, conflict.Comment == "my own record", "comment")
			fx.Change(id, func(r *cloudflaretest.Record) { r.Comment = "proxier:de-2" })
			_, err = dx.Ensure(t.Context(), name, "198.51.100.7", "nl-1", false)
			ok(t, errors.As(err, &conflict) && conflict.Comment == "proxier:de-2", "other server")
		}
		rec2, err := dx.Ensure(t.Context(), name, "198.51.100.7", "nl-1", true)
		ok(t, err == nil && rec2.RecordID == id && len(fx.Records(zone)) == 1 && fx.Records(zone)[0].Content == "198.51.100.7" && fx.Records(zone)[0].Comment == "proxier:nl-1", "overwrite")
	}

	// Auth errors, 429/5xx retries, cancel, scrub, pagination.
	fa := cloudflaretest.New(t, token, zone)
	fa.RejectToken()
	drva, _ := fa.Driver(t, zone)
	_, err = drva.Ensure(t.Context(), name, "198.51.100.7", "nl-1", false)
	_, _, err2 = drva.Remove(t.Context(), dns.Record{ZoneID: fa.ZoneID(zone), Zone: zone, RecordID: "x"}, "nl-1", "198.51.100.7")
	f401 := cloudflaretest.New(t, token, zone)
	f401.Fail("GET /zones", 401)
	_, err3 := f401.Client().Zones(t.Context())
	ok(t, errors.Is(err, cloudflare.ErrTokenRejected) && jobs.IsPermanent(err) && errors.Is(err2, cloudflare.ErrTokenRejected) && jobs.IsPermanent(err2) &&
		errors.Is(fa.Client().VerifyToken(t.Context()), cloudflare.ErrTokenRejected) && len(fa.Slept()) == 0 && errors.Is(err3, cloudflare.ErrTokenRejected), "auth")

	for _, tc := range []struct {
		wantErr   string
		setup     func(*cloudflaretest.Fake)
		wantCalls int
		wantSlept []time.Duration
	}{
		{"", func(f *cloudflaretest.Fake) { f.RateLimit("GET /zones", "7", 2) }, 3, []time.Duration{7 * time.Second, 7 * time.Second}},
		{"", func(f *cloudflaretest.Fake) { f.RateLimit("GET /zones", "", 1); f.RateLimit("GET /zones", "3600", 1) }, 3, []time.Duration{10 * time.Second, 10 * time.Second}},
		{"rate limited", func(f *cloudflaretest.Fake) { f.RateLimit("GET /zones", "1", 50) }, 6, []time.Duration{time.Second, time.Second, time.Second, time.Second, time.Second}},
		{"HTTP 500", func(f *cloudflaretest.Fake) { f.Fail("GET /zones", 502, 500, 503, 500) }, 4, []time.Duration{time.Second, 3 * time.Second, 9 * time.Second}},
		{"", func(f *cloudflaretest.Fake) { f.Fail("GET /zones", 500, 500) }, 3, []time.Duration{time.Second, 3 * time.Second}},
	} {
		fr := cloudflaretest.New(t, token, zone)
		tc.setup(fr)
		zs, err := fr.Client().Zones(t.Context())
		ok(t, ((tc.wantErr == "" && err == nil && len(zs) == 1) || (tc.wantErr != "" && err != nil && strings.Contains(err.Error(), tc.wantErr))) &&
			fr.Count("GET /zones") == tc.wantCalls && slices.Equal(fr.Slept(), tc.wantSlept), "retry %q: %v", tc.wantErr, err)
	}
	fc := cloudflaretest.New(t, token, zone)
	fc.Fail("GET /zones", 500)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = fc.Client().Zones(ctx)
	ok(t, errors.Is(err, context.Canceled), "cancel")

	fs := cloudflaretest.New(t, token, zone)
	fs.EchoAuth = true
	fs.Fail("GET /zones", 400)
	_, e400 := fs.Client().Zones(t.Context())
	fs.Fail("GET /zones", 500, 500, 500, 500)
	_, e500 := fs.Client().Zones(t.Context())
	c2 := cloudflaretest.New(t, token, zone).Client()
	c2.BaseURL = "http://127.0.0.1:1/" + token
	_, eNet := c2.Zones(t.Context())
	ok(t, e400 != nil && !strings.Contains(e400.Error(), token) && strings.Contains(e400.Error(), "scripted failure") &&
		e500 != nil && !strings.Contains(e500.Error(), token) && eNet != nil && !strings.Contains(eNet.Error(), token), "scrub")

	fp := cloudflaretest.New(t, token, "a.com", "b.com", "c.com", "d.com", "e.com")
	fp.PerPage = 2
	zs, err := fp.Client().Zones(t.Context())
	ok(t, err == nil && len(zs) == 5 && zs[4].Name == "e.com" && fp.Count("GET /zones") == 3, "pagination")
}
