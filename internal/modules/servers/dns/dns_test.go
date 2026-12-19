package dns_test

import (
	"testing"

	"github.com/tikhonp/proxier/internal/modules/servers/dns"
	"github.com/tikhonp/proxier/internal/modules/servers/dns/cloudflare/cloudflaretest"
)

func TestZoneByLongestSuffix(t *testing.T) {
	zones := []string{"proxier.test", "hosts.proxier.test", "example.org"}
	for name, want := range map[string]string{
		"nl-1.hosts.proxier.test":  "hosts.proxier.test",
		"panel.proxier.test":       "proxier.test",
		"proxier.test":             "proxier.test",
		"NL-1.Hosts.Proxier.Test.": "hosts.proxier.test",
		"deep.sub.example.org":     "example.org",
		"notproxier.test":          "",
		"proxier.test.evil.net":    "",
		"other.net":                "",
		"":                         "",
	} {
		if got, ok := dns.ZoneFor(name, zones); got != want || ok != (want != "") {
			t.Errorf("ZoneFor(%q) = %q, %v; want %q", name, got, ok, want)
		}
	}
	if z, ok := dns.ZoneFor("a.example.org", nil); ok || z != "" {
		t.Errorf("empty zones: %q %v", z, ok)
	}
	if got := dns.SplitZones(" a.com, ,b.org ,"); len(got) != 2 || got[0] != "a.com" || got[1] != "b.org" {
		t.Errorf("SplitZones: %q", got)
	}

	f := cloudflaretest.New(t, "tok", "proxier.test", "example.org")
	drv, _ := f.Driver(t, "proxier.test")
	if z, ok, err := drv.Covers(t.Context(), "nl-1.hosts.proxier.test"); err != nil || !ok || z != "proxier.test" {
		t.Errorf("Covers allowed: %q %v %v", z, ok, err)
	}
	if _, ok, err := drv.Covers(t.Context(), "nl-1.example.org"); err != nil || ok {
		t.Errorf("Covers disallowed: %v %v", ok, err)
	}
	if len(f.Calls()) != 0 {
		t.Errorf("Covers called API: %v", f.Calls())
	}
}

func TestRemoveOnlyOwnRecords(t *testing.T) {
	const zone, name, ip = "proxier.test", "nl-1.hosts.proxier.test", "198.51.100.7"
	f := cloudflaretest.New(t, "tok", zone)
	drv, _ := f.Driver(t, zone)
	ensure := func() dns.Record {
		t.Helper()
		rec, err := drv.Ensure(t.Context(), name, ip, "nl-1", true)
		if err != nil {
			t.Fatal(err)
		}
		return rec
	}

	// Own unchanged -> deleted; second remove (404) -> still removed.
	rec := ensure()
	if removed, kept, err := drv.Remove(t.Context(), rec, "nl-1", ip); err != nil || !removed || kept.Reason != "" || len(f.Records(zone)) != 0 {
		t.Fatalf("own: %v %+v %v", removed, kept, err)
	}
	if removed, _, err := drv.Remove(t.Context(), rec, "nl-1", ip); err != nil || !removed {
		t.Errorf("gone: %v %v", removed, err)
	}

	// Moved / recommented / another server's -> kept with reason.
	rec = ensure()
	for _, tc := range []struct {
		mut  func(*cloudflaretest.Record)
		want string
	}{
		{func(r *cloudflaretest.Record) { r.Content = "203.0.113.99" }, "points to 203.0.113.99"},
		{func(r *cloudflaretest.Record) { r.Content, r.Comment = ip, "mine now" }, "comment changed"},
		{func(r *cloudflaretest.Record) { r.Comment = "proxier:de-2" }, "comment changed"},
	} {
		f.Change(rec.RecordID, tc.mut)
		if removed, kept, err := drv.Remove(t.Context(), rec, "nl-1", ip); err != nil || removed || kept.Reason != tc.want || len(f.Records(zone)) != 1 {
			t.Errorf("kept %q: got %v %+v %v", tc.want, removed, kept, err)
		}
	}

	// DELETE 404 race still succeeds.
	f.Change(rec.RecordID, func(r *cloudflaretest.Record) { r.Comment = "proxier:nl-1" })
	f.Fail("DELETE /zones/{zone}/dns_records/{id}", 404)
	if removed, _, err := drv.Remove(t.Context(), rec, "nl-1", ip); err != nil || !removed {
		t.Errorf("delete 404: %v %v", removed, err)
	}
}
