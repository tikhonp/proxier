package links_test

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/tikhonp/proxier/internal/modules/servers"
	"github.com/tikhonp/proxier/internal/modules/servers/endpoint"
	"github.com/tikhonp/proxier/internal/modules/subscriptions/links"
	"github.com/tikhonp/proxier/internal/modules/subscriptions/output"
	"github.com/tikhonp/proxier/internal/modules/subscriptions/subs"
	"github.com/tikhonp/proxier/internal/modules/subscriptions/substest"
	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/geoip"
	"github.com/tikhonp/proxier/internal/platform/i18n"
	"github.com/tikhonp/proxier/internal/platform/jobs"
	"github.com/tikhonp/proxier/internal/platform/sitetest"
	"go.yaml.in/yaml/v3"
)

const (
	day        = 24 * time.Hour
	iPhone     = "Mozilla/5.0 (iPhone; CPU iPhone OS 18_0 like Mac OS X) AppleWebKit/605.1.15 Mobile/15E148 Safari/604.1"
	android    = "Mozilla/5.0 (Linux; Android 14; Pixel 8) Chrome/129.0.0.0 Mobile Safari/537.36"
	windows    = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) Chrome/129.0.0.0 Safari/537.36"
	htmlAccept = "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8"
)

var (
	bg                                   = context.Background()
	apps                                 = []string{"Happ/1.6.1", "v2RayTun/4.0", "HiddifyNext/2.5", "Shadowrocket/2.2", "Streisand/1.6", "v2rayNG/1.9"}
	chk, mchk, must, has, no, code, fErr = substest.Check, substest.MustCheck, sitetest.Must, sitetest.MustContain, sitetest.MustNotContain, sitetest.ExpectCode, substest.WantFieldErr
	itoa                                 = func(n int64) string { return strconv.FormatInt(n, 10) }
	netIP                                = func(n int) string { return fmt.Sprintf("198.51.%d.7", n) }
	fetches                              = func(h *substest.Harness) int { return h.Count(`SELECT count(*) FROM subs_fetches`) }
	queued                               = func(h *substest.Harness) int {
		return h.Count(`SELECT count(*) FROM jobs WHERE type = ? AND state = 'queued'`, substest.FakeRotate)
	}
)

func expiring(t *testing.T, h *substest.Harness, sub int64, name string, d time.Duration) (int64, string) {
	id, err := h.Mod.Links.Create(bg, substest.Owner, links.New{Name: name, SubscriptionID: sub, Expires: h.Now.Add(d), Lang: i18n.EN}, "admin")
	must(t, err)
	return id, h.Token(id)
}
func threeServers(t *testing.T) (*substest.Harness, int64, int64) {
	h := substest.New(t)
	substest.CutOffRotates(t, h.App, true)
	h.Catalog.Put(substest.Server(3, "fi-1", "🇫🇮", "Finland", 1))
	sub := h.Subscription("Family", 1, 2, 3)
	id, _ := h.Link(sub, "Alex")
	return h, sub, id
}
func wantStates(t *testing.T, h *substest.Harness, linkID int64, want ...string) links.CutOff {
	c, ok, err := h.Mod.Links.LatestCutOff(bg, linkID)
	mchk(t, err == nil && ok, "cut-off")
	got := make([]string, len(c.Items))
	for i, it := range c.Items {
		if got[i] = it.State; it.Error != "" {
			got[i] += ":" + it.Error
		}
	}
	mchk(t, slices.Equal(got, want), "items %v != %v", got, want)
	return c
}
func stepRunning(t *testing.T, h *substest.Harness, linkID int64, failure string, want ...string) links.CutOffItem {
	c := wantStates(t, h, linkID, want...)
	i := slices.IndexFunc(c.Items, func(it links.CutOffItem) bool { return it.State == "running" })
	mchk(t, i >= 0, "nothing running")
	it := c.Items[i]
	h.Exec(`UPDATE jobs SET state = 'succeeded' WHERE id = ?`, it.JobID)
	if failure == "" {
		h.Rotated(it.JobID, it.ServerID)
	} else {
		h.RotationFailed(it.JobID, it.ServerID, failure)
	}
	return it
}
func mustStub(t *testing.T, h *substest.Harness, tok, text string) {
	rec := h.Fetch("GET", "/s/"+tok, "", "")
	mchk(t, rec.Code == 200 && rec.Body.String() == output.StubURI(text)+"\n", "stub %d %q", rec.Code, rec.Body.String())
}
func mustServe(t *testing.T, h *substest.Harness, tok string, names ...string) []string {
	rec := h.Fetch("GET", "/s/"+tok, "", "")
	code(t, rec, 200)
	ls := strings.Split(strings.TrimSuffix(rec.Body.String(), "\n"), "\n")
	mchk(t, len(ls) == len(names), "%d lines", len(ls))
	for i, n := range names {
		chk(t, strings.HasPrefix(ls[i], "vless://") && strings.HasSuffix(ls[i], "#"+output.Escape(n)), "line %d", i)
	}
	return ls
}
func expire(t *testing.T, h *substest.Harness, id int64, date string) {
	at, err := links.ParseExpiry("on", date, "", h.Mod.Links.Zone(bg), h.Now)
	must(t, err)
	h.SetExpiry(id, at)
}
func browse(h *substest.Harness, method, path, ua, accept string) *httptest.ResponseRecorder {
	hd := http.Header{"User-Agent": {ua}}
	if accept != "" {
		hd.Set("Accept", accept)
	}
	return h.Do(sitetest.Req{Method: method, Path: path, Addr: "198.51.100.23:5000", Header: hd})
}
func isPage(t *testing.T, rec *httptest.ResponseRecorder) string {
	mchk(t, rec.Code == 200 && rec.Header().Get("Content-Type") == "text/html; charset=utf-8" && rec.Header().Get("Vary") == "Accept, User-Agent" && rec.Header().Get("Cache-Control") == "no-store" && strings.Contains(rec.Header().Get("Content-Security-Policy"), "script-src 'self'"), "not page: %d", rec.Code)
	for _, k := range []string{"profile-title", "profile-update-interval", "subscription-userinfo", "content-disposition"} {
		chk(t, rec.Header()[k] == nil, "app header %s", k)
	}
	return rec.Body.String()
}
func lastFetch(t *testing.T, h *substest.Harness) (format, app, outcome string) {
	must(t, h.App.DB.R.QueryRowContext(bg, `SELECT format, app, outcome FROM subs_fetches ORDER BY id DESC LIMIT 1`).Scan(&format, &app, &outcome))
	return
}

func TestLinkLifecycleExpiryEditAndMove(t *testing.T) {
	h := substest.New(t)
	svc, sub, exp := h.Mod.Links, h.Subscription("Family", 1, 2), time.Date(2026, 12, 1, 21, 0, 0, 0, time.UTC)
	id, err := svc.Create(bg, substest.Owner, links.New{Name: "  Mom — iPhone ", SubscriptionID: sub, Expires: exp, Lang: "ru", Note: "her phone"}, "admin")
	must(t, err)
	l, tok, ev, rec := h.GetLink(id), h.Token(id), h.Events("link.created"), h.Fetch("GET", "/s/"+h.Token(id), "", "")
	blob, _ := db.Get[[]byte](bg, h.App.DB.R, `SELECT token FROM subs_links WHERE id = ?`, id)
	mchk(t, l.State == "active" && l.Name == "Mom — iPhone" && l.Lang == "ru" && l.Expires.Equal(exp) && len(tok) == 43 && svc.URL(tok) == "http://proxier.test/s/"+tok &&
		rec.Code == 200 && len(strings.Split(strings.TrimSpace(rec.Body.String()), "\n")) == 2 && len(ev) == 1 && ev[0].Payload["subscription"] == "Family" && ev[0].Payload["expiry"] == "2026-12-01T21:00:00.000Z" && len(blob) > 0 && !strings.Contains(string(blob), tok), "create/seal")
	_, err = svc.Create(bg, substest.Owner, links.New{Name: "", SubscriptionID: 99, Lang: "de", Expires: h.Now.Add(-time.Hour)}, "admin")
	for _, f := range []string{"name", "subscription", "language", "expiry"} {
		fErr(t, err, f, "")
	}
	_, err = svc.Create(bg, substest.Owner, links.New{Name: "Mom — iPhone", SubscriptionID: sub, Lang: "en"}, "admin")
	fErr(t, err, "name", "links.err.name_taken")
	id2, tok2 := h.Link(sub, "mom — iphone")
	must(t, svc.RegenerateToken(bg, id2, access.All, "admin"))
	fresh := h.Token(id2)
	mchk(t, fresh != tok2 && tok2 != tok && len(h.Events("link.token_regenerated")) == 1 && len(h.Events("link.token_regenerated")[0].Payload) == 0, "regen")
	code(t, h.Fetch("GET", "/s/"+tok2, "", ""), 404)
	code(t, h.Fetch("GET", "/s/"+fresh, "", ""), 200)
	for _, tk := range []string{tok, tok2, fresh} {
		for _, q := range []string{`SELECT count(*) FROM events WHERE instr(payload, ?) > 0`, `SELECT count(*) FROM jobs WHERE instr(payload, ?) > 0`, `SELECT count(*) FROM notifications WHERE instr(message, ?) > 0`} {
			chk(t, h.Count(q, tk) == 0, "leak")
		}
	}
	h.DeleteLink(id)
	id3, err := svc.Create(bg, substest.Owner, links.New{Name: "Mom — iPhone", SubscriptionID: sub, Lang: "en"}, "admin")
	must(t, err)
	h.DeleteLink(id3)
	solo, friends := h.Subscription("Solo", 1), h.Subscription("Friends", 2)
	lid, ltok := h.Link(solo, "Mom")
	h.Link(solo, "Dad")
	for range 2 {
		must(t, svc.ChangeSubscription(bg, lid, access.All, friends, "admin"))
	}
	body, sc, zone := h.Fetch("GET", "/s/"+ltok, "", "").Body.String(), h.Events("link.subscription_changed"), svc.Zone(bg)
	chk(t, strings.Contains(body, "de-1.hosts") && !strings.Contains(body, "nl-1.hosts") && len(sc) == 1 && sc[0].Payload["from"] == "Solo" && sc[0].Payload["to"] == "Friends", "sub change")
	for _, c := range [][3]string{{"2026-10-01", "", "links.err.expiry_past"}, {"1 Dec", "", "links.err.expiry_date"}, {"2026-12-01", "25:00", "links.err.expiry_time"}} {
		_, err := links.ParseExpiry("on", c[0], c[1], zone, h.Now)
		fErr(t, err, "expiry", c[2])
	}
	fErr(t, svc.SetExpiry(bg, lid, access.All, h.Now.Add(-time.Minute), "admin"), "expiry", "links.err.expiry_past")
	at0, err0 := links.ParseExpiry("never", "2026-12-01", "", zone, h.Now)
	at, err := links.ParseExpiry("on", "2026-12-01", "18:00", zone, h.Now)
	d, _ := links.ParseExpiry("on", "2026-12-01", "", zone, h.Now)
	mchk(t, err0 == nil && at0.IsZero() && err == nil && at.Equal(time.Date(2026, 12, 1, 15, 0, 0, 0, time.UTC)) && d.Equal(time.Date(2026, 12, 1, 21, 0, 0, 0, time.UTC)) && links.DateOnly(d, zone) && !links.DateOnly(at, zone), "parsed")
	h.SetExpiry(lid, at)
	h.Exec(`UPDATE subs_links SET expiry_warned_at = '2026-11-28T15:00:00.000Z', expired_at = '2026-12-01T15:00:00.000Z' WHERE id = ?`, lid)
	h.SetExpiry(lid, d)
	chk(t, h.Count(`SELECT count(*) FROM subs_links WHERE expiry_warned_at IS NULL AND expired_at IS NULL AND id = ?`, lid) == 1, "marks")
	for range 2 {
		h.SetExpiry(lid, time.Time{})
		must(t, svc.Edit(bg, lid, access.All, links.Edit{Name: "Mom — iPhone", Lang: "en", Format: "uri-base64"}, "admin"))
	}
	ee := h.Events("link.expiry_changed")
	chk(t, len(ee) == 3 && ee[0].Payload["from"] == "" && ee[2].Payload["to"] == "", "expiry events")
	must(t, svc.Edit(bg, lid, access.All, links.Edit{Name: "Mom — iPhone", Lang: "ru", Note: "new phone", Format: "uri-base64"}, "admin"))
	ce := h.Events("link.changed")
	chk(t, len(ce) == 2 && ce[0].Payload["fields"] == "name, format" && ce[1].Payload["fields"] == "note, language", "edit")
	for _, c := range []struct {
		e          links.Edit
		field, key string
	}{{links.Edit{Name: "Dad", Lang: "en"}, "name", "links.err.name_taken"}, {links.Edit{Name: "Mom", Lang: "en", Format: "sing-box"}, "format", "links.err.format"}, {links.Edit{Name: strings.Repeat("x", 81), Lang: "en"}, "name", "links.err.name_long"}} {
		fErr(t, svc.Edit(bg, lid, access.All, c.e, "admin"), c.field, c.key)
	}
	must(t, svc.Edit(bg, lid, access.All, links.Edit{Name: "Mom — iPhone", Lang: "ru", Note: "new phone", Format: "mihomo"}, "admin"))
	chk(t, h.GetLink(lid).Format == "mihomo", "mihomo format override")
	h.UpdateSub(friends, func(s *subs.Settings) { s.Formats = []string{"uri-plain", "uri-base64"} })
	fErr(t, svc.Edit(bg, lid, access.All, links.Edit{Name: "Mom — iPhone", Lang: "ru", Format: "mihomo"}, "admin"), "format", "links.err.format")
	h.UpdateSub(friends, func(s *subs.Settings) { s.Formats = output.Names() })
	h.Disable(lid)
	h.Disable(lid)
	chk(t, len(h.Events("link.disabled")) == 1, "double disable")
	h.DeleteLink(lid)
	_, tokErr := svc.Token(bg, lid, access.All)
	for name, err := range map[string]error{
		"dis": svc.Disable(bg, lid, access.All, "admin"), "en": svc.Enable(bg, lid, access.All, "admin"), "reg": svc.RegenerateToken(bg, lid, access.All, "admin"),
		"sub": svc.ChangeSubscription(bg, lid, access.All, solo, "admin"), "exp": svc.SetExpiry(bg, lid, access.All, h.Now.Add(time.Hour), "admin"),
		"edit": svc.Edit(bg, lid, access.All, links.Edit{Name: "X", Lang: "en"}, "admin"), "del": svc.Delete(bg, lid, access.All, "admin"), "tok": tokErr,
	} {
		chk(t, errors.Is(err, links.ErrDeleted), "%s", name)
	}

	fr2, fm2 := h.Subscription("MoveFrom", 1), h.Subscription("MoveTo", 2)
	for _, n := range []string{"Alex", "Sam", "Kim"} {
		h.Link(fr2, n)
	}
	frP := "/subscriptions/" + itoa(fr2)
	has(t, h.Login.MustGet(frP+"/delete"), "Move links to…", `action="`+frP+`/move-links"`, ">MoveTo</option>")
	h.Login.MustPost(frP+"/delete", nil, 409)
	h.Login.MustRedirect(frP+"/move-links", url.Values{"to": {itoa(fm2)}}, frP+"/delete")
	list, _ := svc.OfSubscription(bg, fm2, access.All)
	sc = h.Events("link.subscription_changed")
	chk(t, len(sc) == 4 && sc[3].Payload["to"] == "MoveTo" && len(list) == 3, "moved")
	h.Login.MustRedirect(frP+"/delete", nil, "/subscriptions")
	_, err = h.Mod.Subs.Get(bg, fr2, access.All)
	tid, ttok := h.Link(fm2, "Tomb")
	for _, r := range list {
		h.DeleteLink(r.ID)
	}
	h.DeleteLink(tid)
	h.Advance(8 * day)
	h.SetSetting("subscriptions", "subscriptions.tombstone", "168h0m0s")
	code(t, h.Fetch("GET", "/s/"+ttok, "", ""), 404)
	has(t, h.Login.MustGet("/links/"+itoa(tid)), "Its tombstone ended on 14 Oct 2026")
	h.SetSetting("subscriptions", "subscriptions.tombstone", "720h0m0s")
	mustStub(t, h, ttok, "⛔ Link removed")
	h.Advance(23 * day)
	must(t, h.Mod.Subs.Delete(bg, fm2, access.All, "admin"))
	h.SetSetting("subscriptions", "subscriptions.tombstone", "8760h0m0s")
	mchk(t, err != nil && h.GetLink(tid).SubscriptionID == 0, "deleted sub")
	code(t, h.Fetch("GET", "/s/"+ttok, "", ""), 200)
	h.Login.MustGet("/links/" + itoa(tid))
}

func TestExpiryScanTombstonesAndPrune(t *testing.T) {
	h := substest.New(t)
	sub := h.Subscription("Family", 1)
	adv := func(d time.Duration) {
		h.Advance(d)
		must(t, h.Mod.Links.ExpiryStep(bg, h.Now, "job:1"))
	}
	id, _ := expiring(t, h, sub, "Mom", 2*day)
	adv(0)
	evs := h.Events("link.expiring_soon")
	mchk(t, len(evs) == 1 && evs[0].Subject == links.Subject(id) && evs[0].Actor == "job:1" && evs[0].Payload["expiry"] == h.Now.Add(2*day).UTC().Format("2006-01-02T15:04:05.000Z"), "soon")
	for range 8 {
		adv(15 * time.Minute)
	}
	adv(2*day - 3*time.Hour)
	mchk(t, len(h.Events("link.expiring_soon")) == 1 && len(h.Events("link.expired")) == 0, "dup/early")
	h.SetExpiry(id, h.Now.Add(60*time.Hour))
	adv(0)
	h.SetExpiry(id, h.Now.Add(10*day))
	adv(0)
	adv(7*day + time.Hour)
	chk(t, len(h.Events("link.expiring_soon")) == 3, "re-armed")
	h.DeleteLink(id)
	id2, tok2 := expiring(t, h, sub, "Dad", time.Hour)
	id3, _ := expiring(t, h, sub, "Dis", time.Hour)
	h.Disable(id3)
	h.Advance(time.Hour + time.Second)
	has(t, h.Fetch("GET", "/s/"+tok2, "", "").Body.String(), "Expired")
	adv(0)
	ex := h.Events("link.expired")
	mchk(t, len(ex) == 1 && ex[0].Subject == links.Subject(id2) && len(h.Events("link.expiring_soon")) == 3, "expired/disabled")
	adv(10 * day)
	chk(t, len(h.Events("link.expired")) == 1, "no repeat")
	h.Enable(id3)
	adv(0)
	chk(t, len(h.Events("link.expired")) == 2, "re-enabled")
	id4, tok4 := h.Link(sub, "Alex")
	for _, ago := range []time.Duration{100 * day, 60 * day, 20 * day, day} {
		h.FetchAt(id4, h.Now.Add(-ago), "198.51.100.7", "Happ/1.0")
	}
	must(t, h.Mod.Links.PruneStep(bg, h.Now))
	chk(t, fetches(h) == 4, "90d")
	h.SetSetting("subscriptions", "subscriptions.fetch_retention", "720h")
	must(t, h.Mod.Links.PruneStep(bg, h.Now))
	chk(t, fetches(h) == 3, "30d")
	h.DeleteLink(id4)
	tomb := func(d time.Duration) int {
		h.Advance(d)
		must(t, h.Mod.Links.TombstoneStep(bg, h.Now))
		return h.Count(`SELECT count(*) FROM subs_links WHERE id = ? AND token IS NOT NULL AND token_lookup IS NOT NULL`, id4)
	}
	mchk(t, tomb(29*day) == 1, "early")
	before := h.Count(`SELECT count(*) FROM events`)
	mchk(t, tomb(2*day) == 0 && h.Count(`SELECT count(*) FROM events`) == before, "31d")
	code(t, h.Fetch("GET", "/s/"+tok4, "", ""), 404)
	has(t, h.Login.MustGet("/links/"+itoa(id4)), ">Alex<")
	i := slices.IndexFunc(h.Mod.Schedules(), func(s jobs.Schedule) bool { return s.Name == links.JobExpiryScan })
	req, err := h.Mod.Schedules()[i].Request(bg)
	mchk(t, i >= 0 && h.Mod.Schedules()[i].Every == 15*time.Minute && err == nil && req.Type == links.JobExpiryScan, "schedule")
	expiring(t, h, sub, "JobLink", 2*day)
	h.StartJobs()
	e, err := h.App.Jobs.EnqueueNow(bg, jobs.Request{Type: links.JobExpiryScan, CreatedBy: "schedule:" + links.JobExpiryScan})
	must(t, err)
	h.Drain()
	j, err := h.App.Jobs.Job(bg, e.ID)
	steps, _ := h.App.Jobs.Steps(bg, e.ID)
	evs = h.Events("link.expiring_soon")
	mchk(t, err == nil && j.State == jobs.Succeeded && len(steps) == 3 && steps[0].Name+","+steps[1].Name+","+steps[2].Name == "expiry,tombstones,prune" && len(evs) == 4 && evs[3].Actor == events.JobActor(e.ID), "job")
}

func TestAlertThresholdsCooldownAndCountries(t *testing.T) {
	h := substest.New(t)
	sub := h.Subscription("Friends", 1)
	for idx, c := range []struct {
		name, mode                                string
		n, appMod, limNets, alerts, nets, appWant int
	}{
		{"same /24", "same", 10, 1, 0, 0, 1, 1}, {"10 quiet", "", 10, 1, 0, 0, 10, 1}, {"11 alert", "ev", 11, 1, 0, 1, 11, 1},
		{"previews excluded", "prev", 10, 5, 0, 0, 10, 5}, {"6 apps alert", "ev", 6, 6, 0, 1, 6, 6},
		{"override suppresses", "", 12, 1, 20, 0, 12, 1}, {"muted keeps counts", "mute", 20, 6, 0, 0, 20, 6},
		{"disabled alerts", "dis", 11, 1, 0, 1, 11, 1}, {"older than 24h", "old", 20, 6, 0, 0, 0, 0},
	} {
		id, _ := h.Link(sub, fmt.Sprintf("L%d", idx))
		if c.limNets > 0 || c.mode == "mute" {
			must(t, h.Mod.Links.SetAlertLimits(bg, id, access.All, c.limNets, 0, c.mode == "mute", "admin"))
		}
		if c.mode == "dis" {
			h.Disable(id)
		}
		for i := range c.n {
			at, ip := h.Now, netIP(i)
			switch c.mode {
			case "same":
				at, ip = h.Now.Add(-time.Duration(i)*time.Minute), "198.51.100."+strconv.Itoa(10+i)
			case "old":
				at = h.Now.Add(-25 * time.Hour)
			}
			h.FetchAt(id, at, ip, apps[i%c.appMod])
		}
		if c.mode == "prev" {
			h.FetchAt(id, h.Now, netIP(10), "Mozilla/5.0 Chrome/155 (compatible; Google-Read-Aloud)")
			h.FetchAt(id, h.Now, netIP(11), "TelegramBot (like TwitterBot)")
		}
		must(t, h.Mod.Links.ScanAlerts(bg, h.Now, "job:1"))
		evs := slices.DeleteFunc(h.Events("link.shared_suspected"), func(e events.Event) bool { return e.Subject != links.Subject(id) })
		mchk(t, len(evs) == c.alerts, "%s alerts=%d", c.name, len(evs))
		if c.mode == "ev" {
			e := evs[0]
			chk(t, e.Actor == "job:1" && events.Int(e.Payload, "networks") == c.nets && events.Int(e.Payload, "apps") == c.appWant && e.Payload["window"] == "24h" && !strings.Contains(fmt.Sprint(e.Payload), "198.51."), "%s ev", c.name)
		}
		got, err := h.Mod.Links.AlertCounts(bg, id, h.Now.Add(-links.AlertWindow))
		l := h.GetLink(id)
		chk(t, err == nil && len(got.Networks) == c.nets && len(got.Apps) == c.appWant && (c.alerts == 0 && l.AlertedAt.IsZero() || c.alerts > 0 && h.Mod.Links.HasAlert(l, h.Now)), "%s counts", c.name)
	}

	h2, start := substest.New(t), time.Date(2026, 10, 7, 10, 0, 0, 0, time.UTC)
	h2.Now = start
	sub2 := h2.Subscription("Friends", 1)
	id, _ := h2.Link(sub2, "Cool")
	for ; h2.Now.Before(start.Add(day)); h2.Advance(15 * time.Minute) {
		h2.Shared(id, 11)
	}
	mchk(t, len(h2.Events("link.shared_suspected")) == 1, "cooldown")
	h2.Now = start.Add(day)
	h2.Shared(id, 11)
	chk(t, len(h2.Events("link.shared_suspected")) == 2, "after 24h")
	h2.Exec(`DELETE FROM subs_fetches`)
	id2, _ := h2.Link(sub2, "Roll")
	maxSeen := 0
	for i := range 11 {
		h2.FetchAt(id2, start.Add(map[bool]time.Duration{false: time.Duration(5+5*i) * time.Minute, true: day + time.Duration(35+5*(i-6))*time.Minute}[i >= 6]), netIP(i), apps[0])
	}
	for h2.Now = start; !h2.Now.After(start.Add(25 * time.Hour)); h2.Advance(15 * time.Minute) {
		must(t, h2.Mod.Links.ScanAlerts(bg, h2.Now, "job:1"))
		if ws, _ := h2.Mod.Links.WindowCounts(bg, h2.Now); len(ws) > 0 {
			maxSeen = max(maxSeen, ws[0].Networks)
		}
	}
	id3, _ := h2.Link(sub2, "Bob")
	for _, ua := range []string{"okhttp/4.12", "Dalvik/2.1", "Dalvik/2.1"} {
		h2.FetchAt(id3, h2.Now, netIP(1), ua)
	}
	c, _ := h2.Mod.Links.AlertCounts(bg, id3, h2.Now.Add(-links.AlertWindow))
	chk(t, maxSeen == 6 && len(h2.Events("link.shared_suspected")) == 2 && len(c.Apps) == 2 && c.Apps[0].Key == "ua:Dalvik/2.1" && c.Apps[0].Fetches == 2 && c.Apps[1].Key == "ua:okhttp/4.12" && slices.ContainsFunc(h2.Mod.Schedules(), func(s jobs.Schedule) bool { return s.Name == links.JobSharedScan && s.Every == 15*time.Minute }), "rolling/UA")
	for i := range 11 {
		h2.FetchAt(id3, h2.Now, netIP(i), apps[0])
	}
	h2.StartJobs()
	e, err := h2.App.Jobs.EnqueueNow(bg, jobs.Request{Type: links.JobSharedScan, CreatedBy: "schedule:" + links.JobSharedScan})
	must(t, err)
	h2.Drain()
	j, err := h2.App.Jobs.Job(bg, e.ID)
	evs := h2.Events("link.shared_suspected")
	chk(t, err == nil && j.State == jobs.Succeeded && len(evs) == 3 && evs[2].Actor == events.JobActor(e.ID), "job")

	var mu sync.Mutex
	answers, asked := map[string]string{"198.51.100.0": "nl", "2001:db8:4f2::": "DE"}, []string{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ip := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/"), "/country")
		mu.Lock()
		asked = append(asked, ip)
		cc, ok := answers[ip]
		mu.Unlock()
		if !ok {
			w.WriteHeader(500)
		} else {
			_, _ = w.Write([]byte(cc + "\n"))
		}
	}))
	old := geoip.Client
	geoip.Client = srv.Client()
	t.Cleanup(func() { geoip.Client = old; srv.Close() })
	h3 := substest.New(t)
	h3.SetSetting("subscriptions", "subscriptions.network_country_url", srv.URL+"/{ip}/country")
	_, token := h3.Link(h3.Subscription("Friends", 1), "Alex")
	jobsCount := func() int { return h3.Count(`SELECT count(*) FROM jobs WHERE type = ?`, links.JobCountries) }
	countryOf := func(net string) string {
		v, ok, err := db.GetOpt[string](bg, h3.App.DB.R, `SELECT country FROM subs_network_countries WHERE network = ?`, net)
		must(t, err)
		if !ok {
			return "?"
		}
		return v
	}
	for _, r := range [][2]string{{"198.51.100.23:5000", "Happ/1.6"}, {"198.51.100.99:5000", "Happ/1.6"}, {"[2001:db8:4f2:7::9]:5000", "v2RayTun/4.0"}} {
		h3.Fetch("GET", "/s/"+token, r[0], r[1])
	}
	mchk(t, jobsCount() == 1, "coalescing")
	h3.StartJobs()
	h3.Drain()
	hit := func(addr string) {
		h3.Fetch("GET", "/s/"+token, addr, "Happ/1.6")
		h3.Drain()
	}
	hit("198.51.100.5:5000")
	mu.Lock()
	got := slices.Clone(asked)
	mu.Unlock()
	slices.Sort(got)
	chk(t, slices.Equal(got, []string{"198.51.100.0", "2001:db8:4f2::"}) && countryOf("198.51.100.0/24") == "NL" && countryOf("2001:db8:4f2::/48") == "DE" && jobsCount() == 1, "lookup")
	has(t, h3.Login.MustGet("/links/1"), "🇳🇱 NL", "🇩🇪 DE")
	hit("198.51.200.23:5000")
	hit("198.51.200.24:5000")
	mchk(t, countryOf("198.51.200.0/24") == "" && jobsCount() == 2, "failed")
	h3.Advance(23 * time.Hour)
	must(t, h3.Mod.Links.PruneStep(bg, h3.Now))
	ok1 := countryOf("198.51.200.0/24") != "?"
	h3.Advance(time.Hour)
	must(t, h3.Mod.Links.PruneStep(bg, h3.Now))
	ok2 := countryOf("198.51.200.0/24") != "?"
	mu.Lock()
	answers["198.51.200.0"] = "FR"
	mu.Unlock()
	hit("198.51.200.25:5000")
	cc := countryOf("198.51.200.0/24")
	h3.SetSetting("subscriptions", "subscriptions.network_country_url", "")
	hit("203.0.113.5:5000")
	chk(t, ok1 && !ok2 && jobsCount() == 3 && cc == "FR", "retry/off")
}

func TestCutOffChainFailureRetrySkipsAndPlan(t *testing.T) {
	h, sub, id := threeServers(t)
	co := func(x *substest.Harness, lid int64) {
		_, err := x.Mod.Links.CutOff(bg, lid, access.All, "admin")
		must(t, err)
	}
	co(h, id)
	p, c := h.Events("link.cut_off")[0].Payload, wantStates(t, h, id, "running", "waiting", "waiting")
	j, err := h.App.Jobs.Job(bg, c.Items[0].JobID)
	mchk(t, h.GetLink(id).State == "disabled" && len(h.Events("link.disabled")) == 1 && p["servers"] == "nl-1, de-1, fi-1" && p["skipped"] == "" && err == nil && queued(h) == 1 && j.ResourceKey == "server:1" && j.CreatedBy == "admin", "start")
	first := stepRunning(t, h, id, "", "running", "waiting", "waiting")
	c = wantStates(t, h, id, "done", "running", "waiting")
	j2, _ := h.App.Jobs.Job(bg, c.Items[1].JobID)
	chk(t, j2.ResourceKey == "server:2" && j2.CreatedBy[:6] == "event:", "job2")
	h.Rotated(first.JobID, first.ServerID)
	h.RotationFailed(first.JobID, first.ServerID, "late")
	h.Rotated(9999, 2)
	h.Feed(events.Event{Type: "server.redeploy_failed", Actor: events.JobActor(c.Items[1].JobID), Payload: map[string]any{"kind": "redeploy", "error": "x"}})
	h.Feed(events.Event{Type: "server.credentials_rotated", Actor: "admin"})
	stepRunning(t, h, id, "", "done", "running", "waiting")
	stepRunning(t, h, id, "", "done", "done", "running")
	wantStates(t, h, id, "done", "done", "done")
	chk(t, queued(h) == 0, "queued")
	id2, _ := h.Link(sub, "Fail")
	co(h, id2)
	stepRunning(t, h, id2, "", "running", "waiting", "waiting")
	stepRunning(t, h, id2, "ssh: connection refused", "done", "running", "waiting")
	wantStates(t, h, id2, "done", "failed:ssh: connection refused", "running")
	chk(t, errors.Is(h.Mod.Links.RetryCutOff(bg, id2, access.All, 1, "admin"), links.ErrNotRetryable), "retry done")
	must(t, h.Mod.Links.RetryCutOff(bg, id2, access.All, 2, "admin"))
	c2 := wantStates(t, h, id2, "done", "waiting", "running")
	chk(t, queued(h) == 1, "queued")
	h.Exec(`UPDATE jobs SET state = 'cancelled' WHERE id = ?`, c2.Items[2].JobID)
	h.Feed(events.Event{Type: "server.redeploy_failed", Actor: events.JobActor(c2.Items[2].JobID), Payload: map[string]any{"kind": "rotate", "error": "context canceled", "cancelled": true}})
	stepRunning(t, h, id2, "", "done", "running", "failed:cancelled")
	wantStates(t, h, id2, "done", "done", "failed:cancelled")
	off := "skipped:" + links.ReasonRotationOff
	id3, _ := h.Link(sub, "OffMid")
	co(h, id3)
	substest.CutOffRotates(t, h.App, false)
	stepRunning(t, h, id3, "", "running", "waiting", "waiting")
	wantStates(t, h, id3, "done", off, off)
	id4, _ := h.Link(sub, "OffAll")
	pl, err := h.Mod.Links.PlanCutOff(bg, id4, access.All)
	co(h, id4)
	wantStates(t, h, id4, off, off, off)
	chk(t, err == nil && pl.RotationOff && len(pl.Rotate) == 0 && len(pl.Skip) == 3 && pl.OtherLinks == 0 && queued(h) == 0, "off")
	substest.CutOffRotates(t, h.App, true)
	id5, _ := h.Link(sub, "Dis")
	h.Disable(id5)
	disBefore := len(h.Events("link.disabled"))
	co(h, id5)
	chk(t, len(h.Events("link.disabled")) == disBefore, "double disabled")
	h.Rotator.Refuse(2, servers.ErrNotActive)
	stepRunning(t, h, id5, "", "running", "waiting", "waiting")
	wantStates(t, h, id5, "done", "skipped:"+links.ReasonNotInService, "running")
	h.DeleteLink(id5)
	_, e1 := h.Mod.Links.CutOff(bg, id5, access.All, "admin")
	_, e2 := h.Mod.Links.PlanCutOff(bg, id5, access.All)
	chk(t, errors.Is(e1, links.ErrDeleted) && errors.Is(e2, links.ErrDeleted), "deleted")
	h2, sub6, id6 := threeServers(t)
	h2.Catalog.SetHealth(2, "blocked", substest.HealthySince)
	h2.Rotator.Refuse(3, servers.ErrNothingToRotate)
	h2.Link(h2.Subscription("Mine", 2), "Me")
	fam := h2.Subscription("Family 2", 1)
	h2.Link(fam, "Dad")
	dis, _ := h2.Link(fam, "Old")
	h2.Disable(dis)
	expiring(t, h2, fam, "Expired", 1)
	h2.Link(h2.Subscription("Other", 3), "Nobody")
	h2.Link(sub6, "Mom")
	h2.Advance(2)
	pl, err = h2.Mod.Links.PlanCutOff(bg, id6, access.All)
	mchk(t, err == nil && len(pl.Rotate) == 2 && pl.Rotate[0].Health == "healthy" && pl.Rotate[1].Health == "blocked" && len(pl.Skip) == 1 && pl.Skip[0].Reason == links.ReasonNothing && pl.OtherLinks == 3 && pl.OtherSubs == 3 && queued(h2) == 0, "plan")
	h2.Catalog.Drop(1)
	h2.Rotator.Refuse(1, servers.ErrNotActive)
	pl, _ = h2.Mod.Links.PlanCutOff(bg, id6, access.All)
	co(h2, id6)
	stepRunning(t, h2, id6, "", "skipped:"+links.ReasonNotInService, "running", "skipped:"+links.ReasonNothing)
	p = h2.Events("link.cut_off")[0].Payload
	wantStates(t, h2, id6, "skipped:"+links.ReasonNotInService, "done", "skipped:"+links.ReasonNothing)
	hNo := substest.New(t, true)
	noID, _ := hNo.Link(hNo.Subscription("Family", 1), "Alex")
	_, err = hNo.Mod.Links.PlanCutOff(bg, noID, access.All)
	chk(t, len(pl.Skip) == 2 && pl.Skip[0].Reason == links.ReasonNotInService && pl.Skip[0].Health == "" && p["servers"] == "de-1" && p["skipped"] == "nl-1, fi-1" && errors.Is(err, links.ErrNoRotator) && !hNo.Mod.Links.CanCutOff(), "skips/no rotator")
}

func TestDetectFetchLifecycleAndBrowserPage(t *testing.T) {
	for ua, want := range map[string]string{
		"Happ/3.2.1/ios CFNetwork/1568.100.1 Darwin/24.0.0": "Happ", "v2raytun/android 5.12.9": "v2RayTun", "HiddifyNext/2.5.7 (android) like ClashMeta v2ray sing-box": "Hiddify",
		"Shadowrocket/2370 CFNetwork/1498.700.2 Darwin/23.6.0": "Shadowrocket", "Streisand/2.3 CFNetwork/1568 Darwin/24.0.0": "Streisand", "v2rayNG/1.8.5": "v2rayNG", "v2rayN/6.42": "v2rayN",
		"FoXray/2.6 CFNetwork/1498 Darwin/23.6.0": "FoXray", "NekoBox/Android/1.3.1 (Prefer ClashMeta Format)": "NekoBox / NekoRay", "nekoray/3.26": "NekoBox / NekoRay",
		"karing/1.0.30.399 android": "Karing", "Throne/1.0.5 (Prefer ClashMeta Format)": "Throne", "Mozilla/5.0 (iPhone; CPU iPhone OS 18_0 like Mac OS X) AppleWebKit/605.1.15 INCY/1.2": "INCY",
		"Stash/2.6.0 Clash/1.9.0": "Stash", "SFI/1.9.3 (Build 1; sing-box 1.9.3)": "sing-box", "sing-box 1.10.1": "sing-box", "Mozilla/5.0 (Windows NT 10.0) Clash": "Clash / mihomo",
		"mihomo/1.18.5": "Clash / mihomo", "ClashMetaForAndroid/2.10.1.Meta": "Clash / mihomo", "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0 Safari/537.36": "Browser",
		"curl/8.4.0": "curl / scripts", "Wget/1.21.4": "curl / scripts", "python-requests/2.31.0": "curl / scripts", "Go-http-client/2.0": "curl / scripts",
		"Mozilla/5.0 (Linux; Android 10; K) Chrome/155.0.0.0 Mobile Safari/537.36 (compatible; Google-Read-Aloud; +https://support.google.com/webmasters/answer/1061943)": "Link preview",
		"TelegramBot (like TwitterBot)": "Link preview", "WhatsApp/2.23.20.0": "Link preview", "facebookexternalhit/1.1 (+http://www.facebook.com/externalhit_uatext.php)": "Link preview", "okhttp/4.12": "", "": "",
	} {
		chk(t, links.Detect(ua) == want, "%q", ua)
	}
	chk(t, len([]rune(links.TrimUA(string(make([]rune, 300))))) == links.MaxUA && links.Network(netip.Addr{}) == "", "TrimUA")
	for ip, want := range map[string]string{"198.51.100.23": "198.51.100.0/24", "::ffff:198.51.100.7": "198.51.100.0/24", "2001:db8:4f2:1::7": "2001:db8:4f2::/48", "2001:db8::1": "2001:db8::/48"} {
		chk(t, links.Network(netip.MustParseAddr(ip)) == want, "%s", ip)
	}

	h := substest.New(t)
	sub := h.Subscription("Family", 1, 2)
	id, token := h.Link(sub, "Mom")
	get := func(p string) *httptest.ResponseRecorder { return h.Fetch("GET", p, "", "") }
	want404 := get("/s/nope/extra")
	code(t, want404, 404)
	for _, p := range []string{"/s/" + strings.Repeat("A", 43), "/s/not%20a%20token!", "/s/short", "/s/", "/s"} {
		r := get(p)
		chk(t, r.Code == 404 && r.Body.String() == want404.Body.String() && r.Header().Get("Content-Type") == want404.Header().Get("Content-Type") && r.Header().Get("Set-Cookie") == "" && r.Header().Get("Location") == "", "%s", p)
	}
	chk(t, fetches(h) == 0, "404 logged")
	rec := h.Fetch("GET", "/s/"+token, "", "Happ/3.2.1")
	code(t, rec, 200)
	has(t, mustServe(t, h, token, "🇳🇱 Netherlands 1", "🇩🇪 Germany 1")[0], substest.Credential(1)+"@nl-1.hosts.proxier.test:443")
	hd := rec.Header()
	for k, w := range map[string]string{
		"Content-Type": "text/plain; charset=utf-8", "Cache-Control": "no-store", "X-Robots-Tag": "noindex, nofollow",
		"profile-title": "base64:" + base64.StdEncoding.EncodeToString([]byte("Family")), "profile-update-interval": "12",
		"subscription-userinfo": "upload=0; download=0; total=0; expire=0", "content-disposition": "inline; filename*=UTF-8''Family.txt",
	} {
		chk(t, (k[0] < 'a' && hd.Get(k) == w) || (k[0] >= 'a' && len(hd[k]) == 1 && hd[k][0] == w), "%s", k)
	}
	slash, wc := get("/s/"+token+"/"), h.Do(sitetest.Req{Path: "/s/" + token, Addr: "198.51.100.23:5000", Cookies: []*http.Cookie{h.Login.Cookie, {Name: "x", Value: "y"}}})
	flip := strings.ToUpper(token)
	if flip == token {
		flip = strings.ToLower(token)
	}
	code(t, get("/s/"+flip), 404)
	b64 := get("/s/" + token + "?format=uri-base64")
	f, _, _ := lastFetch(t, h)
	chk(t, slash.Code == 200 && slash.Body.String() == rec.Body.String() && wc.Code == 200 && wc.Body.String() == rec.Body.String() && len(wc.Result().Cookies()) == 0 && wc.Header().Get("Set-Cookie") == "" && b64.Code == 200 && b64.Body.String() == base64.StdEncoding.EncodeToString(rec.Body.Bytes()) && f == "uri-base64", "slash/b64")
	h.UpdateSub(sub, func(s *subs.Settings) { s.Title, s.Formats = "Семья", []string{"uri-plain"} })
	rawHdr := func(rec *httptest.ResponseRecorder, key string) []string { return rec.Header()[key] }
	got, before := rawHdr(get("/s/"+token), "profile-title"), fetches(h)
	for _, q := range []string{"sing-box", "mihomo", "uri-base64"} {
		code(t, get("/s/"+token+"?format="+q), 400)
	}
	chk(t, len(got) == 1 && got[0] == "base64:0KHQtdC80YzRjw==" && fetches(h) == before, "title/bad format")

	h.UpdateSub(sub, func(s *subs.Settings) { s.Formats = []string{"uri-plain", "uri-base64"} })
	h.Disable(id)
	mustStub(t, h, token, "⛔ Link disabled · @example_admin")
	h.SetSetting("general", "general.admin_contact", "")
	mustStub(t, h, token, "⛔ Link disabled")
	h.SetSetting("general", "general.admin_contact", "@example_admin")
	h.Enable(id)
	mustServe(t, h, token, "🇳🇱 Netherlands 1", "🇩🇪 Germany 1")
	outcomes, _ := db.Select[string](bg, h.App.DB.R, `SELECT outcome FROM subs_fetches ORDER BY id DESC LIMIT 3`)
	chk(t, strings.Join(outcomes, ",") == "ok,stub-disabled,stub-disabled", "outcomes")
	msk, _ := time.LoadLocation("Europe/Moscow")
	expire(t, h, id, "2026-12-01")
	h.Now = time.Date(2026, 12, 1, 23, 59, 59, 0, msk)
	ui := rawHdr(get("/s/"+token), "subscription-userinfo")
	chk(t, len(ui) == 1 && ui[0] == "upload=0; download=0; total=0; expire=1796158799", "userinfo")
	mustServe(t, h, token, "🇳🇱 Netherlands 1", "🇩🇪 Germany 1")
	h.Now = time.Date(2026, 12, 2, 0, 0, 0, 0, msk)
	mustStub(t, h, token, "⏳ Expired on 1 Dec 2026 · @example_admin")
	h.EditLink(id, func(e *links.Edit) { e.Lang = "ru" })
	mustStub(t, h, token, "⏳ Истекла 1 дек 2026 · @example_admin")
	h.Disable(id)
	mustStub(t, h, token, "⛔ Ссылка отключена · @example_admin")
	h.Enable(id)
	expire(t, h, id, "2026-12-30")
	mustServe(t, h, token, "🇳🇱 Netherlands 1", "🇩🇪 Germany 1")
	h.EditLink(id, func(e *links.Edit) { e.Lang = "en" })
	h.DeleteLink(id)
	must(t, h.Mod.Subs.Delete(bg, sub, access.All, "admin"))
	h.Advance(10 * day)
	mustStub(t, h, token, "⛔ Link removed")
	for _, format := range output.Names() {
		code(t, get("/s/"+token+"?format="+format), 200)
	}
	has(t, isPage(t, browse(h, "GET", "/s/"+token, windows, htmlAccept)), "Link removed")
	h.Login.MustGet("/links/" + itoa(id))
	h.Advance(21 * day)
	code(t, get("/s/"+token), 404)
	no(t, h.Login.MustGet("/links"), ">Mom<")
	_, emptyTok := h.Link(h.Subscription("Empty"), "EmptyLink")
	mustStub(t, h, emptyTok, "⚠️ No servers yet")
	_, _, o := lastFetch(t, h)
	chk(t, o == output.StubEmpty, "empty")

	h2 := substest.New(t)
	sub2 := h2.Subscription("Family", 1, 2)
	id2, tok2 := h2.Link(sub2, "Mom")
	h2.UpdateSub(sub2, func(s *subs.Settings) { s.HideOn, s.HideStates, s.GraceMinutes = true, []string{"blocked", "down"}, 30 })
	h2.Catalog.SetHealth(2, "blocked", h2.Now.Add(-10*time.Minute))
	mustServe(t, h2, tok2, "🇳🇱 Netherlands 1", "🇩🇪 Germany 1")
	h2.Advance(21 * time.Minute)
	mustServe(t, h2, tok2, "🇳🇱 Netherlands 1")
	mchk(t, len(h2.Events("subscription.all_unhealthy")) == 0, "all_unhealthy")
	h2.Catalog.SetHealth(1, "down", h2.Now.Add(-2*time.Hour))
	mustServe(t, h2, tok2, "🇳🇱 Netherlands 1", "🇩🇪 Germany 1")
	ev := h2.Events("subscription.all_unhealthy")
	mchk(t, len(ev) == 1 && ev[0].Payload["servers"] == "nl-1, de-1" && ev[0].Payload["count"] == float64(2) && ev[0].Actor == "system" && ev[0].Subject.String() == "subscription:1", "all_unhealthy")
	h2.Advance(30 * time.Minute)
	mustServe(t, h2, tok2, "🇳🇱 Netherlands 1", "🇩🇪 Germany 1")
	h2.Advance(31 * time.Minute)
	mchk(t, len(h2.Events("subscription.all_unhealthy")) == 1, "throttle 30m")
	mustServe(t, h2, tok2, "🇳🇱 Netherlands 1", "🇩🇪 Germany 1")
	chk(t, len(h2.Events("subscription.all_unhealthy")) == 2, "throttle 61m")
	h2.Catalog.SetHealth(1, "healthy", h2.Now)
	h2.Catalog.SetHealth(2, "healthy", h2.Now)
	must(t, h2.Mod.Subs.Move(bg, sub2, access.All, 2, false, "admin"))
	old := mustServe(t, h2, tok2, "🇩🇪 Germany 1", "🇳🇱 Netherlands 1")
	const fresh = "0b7d2e61-5f4c-4a8e-9d3b-2c1e0f9a8b7c"
	h2.Catalog.SetCredential(1, fresh)
	now := mustServe(t, h2, tok2, "🇩🇪 Germany 1", "🇳🇱 Netherlands 1")
	chk(t, strings.HasPrefix(now[1], "vless://"+fresh+"@") && !strings.Contains(now[1], substest.Credential(1)) && now[0] == old[0], "rotation")

	before = fetches(h2)
	getR, head := h2.Fetch("GET", "/s/"+tok2, "", ""), h2.Fetch("HEAD", "/s/"+tok2, "", "")
	mchk(t, head.Code == 200 && head.Body.Len() == 0 && fetches(h2) == before+1, "HEAD")
	for k, v := range getR.Header() {
		chk(t, k == "Content-Length" || k == "Date" || k == "X-Request-Id" || strings.Join(head.Header()[k], "|") == strings.Join(v, "|"), "HEAD %s", k)
	}
	for _, addr := range []string{substest.Tunnel, "198.51.100.7:6000"} {
		h2.Do(sitetest.Req{Path: "/s/" + tok2, Addr: addr, Header: http.Header{"X-Real-Ip": {"203.0.113.9"}}})
	}
	ips, _ := db.Select[struct{ IP, Network string }](bg, h2.App.DB.R, `SELECT ip, network FROM subs_fetches ORDER BY id DESC LIMIT 2`)
	longUA := "Happ/1.0 " + strings.Repeat("ж", 1020)
	code(t, h2.Fetch("GET", "/s/"+tok2, "", longUA), 200)
	row, _ := db.Get[struct{ UA, App string }](bg, h2.App.DB.R, `SELECT user_agent AS ua, app FROM subs_fetches ORDER BY id DESC LIMIT 1`)
	h2.Advance(time.Minute)
	code(t, h2.Fetch("GET", "/s/"+tok2, "[2001:db8:4f2:1::7]:5000", "v2RayTun/2.1 (iOS)"), 200)
	l2 := h2.GetLink(id2)
	chk(t, len(ips) == 2 && ips[1].IP == "203.0.113.9" && ips[1].Network == "203.0.113.0/24" && ips[0].IP == "198.51.100.7" && ips[0].Network == "198.51.100.0/24" &&
		utf8.RuneCountInString(row.UA) == 256 && strings.HasPrefix(longUA, row.UA) && row.App == "Happ" &&
		l2.LastFetchAt.Equal(h2.Now) && l2.LastFetchApp == "v2RayTun" && l2.LastFetchNetwork == "2001:db8:4f2::/48", "IP/UA/last")
	for range 60 {
		code(t, h2.Fetch("GET", "/s/"+tok2, "198.51.100.99:5000", ""), 200)
	}
	h2.Advance(20 * time.Second)
	r429 := h2.Fetch("GET", "/s/"+tok2, "198.51.100.99:5000", "")
	mchk(t, r429.Code == 429 && r429.Header().Get("Retry-After") == "40", "429")
	code(t, h2.Fetch("GET", "/s/"+tok2, "203.0.113.50:5000", ""), 200)
	h2.Advance(41 * time.Second)
	code(t, h2.Fetch("GET", "/s/"+tok2, "198.51.100.99:5000", ""), 200)
	sub3 := h2.Subscription("PageSub", 1, 2)
	id3, tok3 := h2.Link(sub3, "PageLink")
	h2.UpdateSub(sub3, func(s *subs.Settings) { s.Title = "Семья мама" })
	u, b3 := h2.Mod.Links.URL(tok3), func(m, p, ua, acc string) *httptest.ResponseRecorder { return browse(h2, m, p, ua, acc) }
	body := isPage(t, b3("GET", "/s/"+tok3, iPhone, htmlAccept))
	has(t, body, `<html lang="en">`, "<h1>Семья мама</h1>", "Recommended", "Copy link", `class="qr"`, `href="shadowrocket://add/sub://`, `href="hiddify://import/`+u+`"`, `data-lp-copy="`+u+`"`, "Questions? Write to @example_admin.", "/js/linkpage.js")
	no(t, body, "htmx.min.js", "proxier.js", "vless://")
	sitetest.AssertNoInline(t, "linkpage", body)
	f, app, o := lastFetch(t, h2)
	chk(t, f == "page" && app == "Browser" && o == output.OK, "recorded")
	for ua, want := range map[string]string{iPhone: "ios", android: "android", windows: "windows", "Mozilla/5.0": "ios"} {
		has(t, isPage(t, b3("GET", "/s/"+tok3, ua, htmlAccept)), `data-open="`+want+`"`, `class="lp-tab lp-on" data-lp-tab="`+want+`"`)
	}
	before = fetches(h2)
	chk(t, isPage(t, b3("HEAD", "/s/"+tok3, iPhone, htmlAccept)) == "" && fetches(h2) == before, "HEAD")
	h2.EditLink(id3, func(e *links.Edit) { e.Lang = "ru" })
	has(t, isPage(t, b3("GET", "/s/"+tok3, android, htmlAccept)), `<html lang="ru">`, "Добавить в Happ", "Есть вопросы? Пишите @example_admin.")
	readAloud := android + " (compatible; Google-Read-Aloud; +https://support.google.com/webmasters/answer/1061943)"
	for _, c := range [][4]string{
		{"/s/" + tok3, "Happ/1.0", htmlAccept, ""}, {"/s/" + tok3, "v2rayNG/1.8.5", htmlAccept, ""}, {"/s/" + tok3, iPhone, "*/*", ""}, {"/s/" + tok3, iPhone, "", ""},
		{"/s/" + tok3 + "?format=uri-plain", iPhone, htmlAccept, ""}, {"/s/" + tok3 + "?format=uri-plain", readAloud, "*/*", ""},
		{"/s/" + tok3, readAloud, "*/*", "Link preview"}, {"/s/" + tok3, readAloud, "", "Link preview"},
		{"/s/" + tok3, "TelegramBot (like TwitterBot)", "*/*", "Link preview"}, {"/s/" + tok3, "TelegramBot (like TwitterBot)", "", "Link preview"},
	} {
		rec := b3("GET", c[0], c[1], c[2])
		if c[3] != "" {
			no(t, isPage(t, rec), "vless://")
			f, app, _ := lastFetch(t, h2)
			chk(t, f == "page" && app == c[3], "%s", c[1])
		} else {
			chk(t, rec.Code == 200 && rec.Header().Get("Content-Type") == "text/plain; charset=utf-8" && strings.HasPrefix(rec.Body.String(), "vless://") && rawHdr(rec, "profile-title") != nil, "%s", c[1])
		}
	}
	bad := "/s/" + strings.Repeat("A", 43)
	w404, g404 := h2.Fetch("GET", bad, "", ""), b3("GET", bad, iPhone, htmlAccept)
	chk(t, g404.Code == 404 && g404.Body.String() == w404.Body.String() && g404.Header().Get("Content-Type") == w404.Header().Get("Content-Type"), "404")
	checkGone := func(want, outcome string) {
		b := isPage(t, b3("GET", "/s/"+tok3, iPhone, htmlAccept))
		has(t, b, "<h1>"+want+"</h1>", "@example_admin")
		no(t, b, tok3, "://add", "://import", "install-", "data-lp-copy", `class="qr"`, "lp-tab")
		f, _, o := lastFetch(t, h2)
		chk(t, f == "page" && o == outcome, "%s", outcome)
	}
	expire(t, h2, id3, "2026-12-01")
	h2.Now = time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC)
	checkGone("⏳ Истекла 1 дек 2026", output.StubExpired)
	h2.EditLink(id3, func(e *links.Edit) { e.Lang = "en" })
	h2.Disable(id3)
	checkGone("⛔ Link disabled", output.StubDisabled)
	h2.DeleteLink(id3)
	checkGone("⛔ Link removed", output.StubDeleted)
	_, emptyTok = h2.Link(h2.Subscription("Empty"), "EmptyPage")
	has(t, isPage(t, b3("GET", "/s/"+emptyTok, iPhone, htmlAccept)), "No servers here yet", `href="shadowrocket://add/sub://`, `data-lp-copy="`)
	f, _, o = lastFetch(t, h2)
	chk(t, f == "page" && o == output.StubEmpty, "empty page")
}

func TestMihomoServingAndFormatOverride(t *testing.T) {
	h := substest.New(t)
	sub := h.Subscription("Family", 1, 2)
	id, token := h.Link(sub, "Router")
	parseProxies := func(t *testing.T, body []byte) []endpoint.MihomoProxy {
		t.Helper()
		var doc struct {
			Proxies []endpoint.MihomoProxy `yaml:"proxies"`
		}
		must(t, yaml.Unmarshal(body, &doc))
		return doc.Proxies
	}
	checkYAMLHeaders := func(t *testing.T, rec *httptest.ResponseRecorder, title string) {
		t.Helper()
		hd := rec.Header()
		for k, w := range map[string]string{
			"Content-Type":            "text/yaml; charset=utf-8",
			"Cache-Control":           "no-store",
			"X-Robots-Tag":            "noindex, nofollow",
			"profile-title":           "base64:" + base64.StdEncoding.EncodeToString([]byte(title)),
			"profile-update-interval": "12",
			"content-disposition":     "inline; filename*=UTF-8''" + output.Escape(title) + ".yaml",
		} {
			chk(t, (k[0] < 'a' && hd.Get(k) == w) || (k[0] >= 'a' && len(hd[k]) == 1 && hd[k][0] == w), "%s: got %v want %q", k, hd[k], w)
		}
	}

	// GET /s/{token}?format=mihomo serves valid YAML with headers and records fetch.
	rec := h.Fetch("GET", "/s/"+token+"?format=mihomo", "", "mihomo/1.18.5")
	code(t, rec, 200)
	checkYAMLHeaders(t, rec, "Family")
	px := parseProxies(t, rec.Body.Bytes())
	mchk(t, len(px) == 2, "proxies=%d", len(px))
	chk(t, px[0].Name == "🇳🇱 Netherlands 1" && px[0].Type == "vless" && px[0].Server == "nl-1.hosts.proxier.test" && px[0].Port == 443 &&
		px[0].UUID == substest.Credential(1) && px[0].TLS && px[0].UDP && px[0].Network == "xhttp" &&
		px[0].XHTTPOpts != nil && px[0].XHTTPOpts.Path == substest.Path(1) && px[0].XHTTPOpts.Host == "nl-1.hosts.proxier.test" && px[0].XHTTPOpts.Mode == "stream-up" &&
		px[1].Name == "🇩🇪 Germany 1" && px[1].UUID == substest.Credential(2), "proxies: %+v", px)
	f, app, o := lastFetch(t, h)
	chk(t, f == "mihomo" && app == "Clash / mihomo" && o == output.OK, "fetch %s %s %s", f, app, o)

	// Explicit ?format=mihomo serves YAML even for browser Accept: text/html.
	browserRec := browse(h, "GET", "/s/"+token+"?format=mihomo", windows, htmlAccept)
	code(t, browserRec, 200)
	checkYAMLHeaders(t, browserRec, "Family")
	chk(t, len(parseProxies(t, browserRec.Body.Bytes())) == 2, "browser explicit mihomo")

	// HEAD /s/{token}?format=mihomo returns 200, YAML headers, empty body, no fetch recorded.
	before := fetches(h)
	head := h.Fetch("HEAD", "/s/"+token+"?format=mihomo", "", "mihomo/1.18.5")
	mchk(t, head.Code == 200 && head.Body.Len() == 0 && fetches(h) == before, "HEAD mihomo")
	checkYAMLHeaders(t, head, "Family")

	// Unknown format ?format=sing-box returns 400 and does not record a fetch.
	code(t, h.Fetch("GET", "/s/"+token+"?format=sing-box", "", "mihomo/1.18.5"), 400)
	chk(t, fetches(h) == before, "400 recorded")

	// Link with format override set to "mihomo" serves YAML at /s/{token} without query param.
	h.EditLink(id, func(e *links.Edit) { e.Format = "mihomo" })
	overRec := h.Fetch("GET", "/s/"+token, "", "mihomo/1.18.5")
	code(t, overRec, 200)
	checkYAMLHeaders(t, overRec, "Family")
	chk(t, overRec.Header().Get("Vary") == "Accept, User-Agent" && len(parseProxies(t, overRec.Body.Bytes())) == 2, "override GET")
	f, _, o = lastFetch(t, h)
	chk(t, f == "mihomo" && o == output.OK, "override fetch")

	before = fetches(h)
	overHead := h.Fetch("HEAD", "/s/"+token, "", "mihomo/1.18.5")
	mchk(t, overHead.Code == 200 && overHead.Body.Len() == 0 && fetches(h) == before, "override HEAD")
	checkYAMLHeaders(t, overHead, "Family")

	// Query parameter still overrides link's default format; browser Accept: text/html still gets HTML setup page.
	plainRec := h.Fetch("GET", "/s/"+token+"?format=uri-plain", "", "curl/8.4.0")
	chk(t, plainRec.Code == 200 && plainRec.Header().Get("Content-Type") == "text/plain; charset=utf-8" && strings.HasPrefix(plainRec.Body.String(), "vless://"), "query override plain")
	no(t, isPage(t, browse(h, "GET", "/s/"+token, windows, htmlAccept)), "proxies:")

	// Stub YAML across disabled, expired, deleted, and empty states (both via override and ?format=mihomo).
	rawHeader := func(hd http.Header, key string) string {
		if v := hd[key]; len(v) > 0 {
			return v[0]
		}
		return ""
	}
	checkStubYAML := func(t *testing.T, path, wantName, wantOutcome string) {
		t.Helper()
		r := h.Fetch("GET", path, "", "mihomo/1.18.5")
		code(t, r, 200)
		chk(t, r.Header().Get("Content-Type") == "text/yaml; charset=utf-8" &&
			strings.HasSuffix(rawHeader(r.Header(), "content-disposition"), ".yaml"), "stub headers %s", wantOutcome)
		sp := parseProxies(t, r.Body.Bytes())
		mchk(t, len(sp) == 1, "stub proxies=%d", len(sp))
		chk(t, sp[0].Name == wantName && sp[0].Type == "vless" && sp[0].Server == "127.0.0.1" && sp[0].Port == 1 &&
			sp[0].UUID == "00000000-0000-0000-0000-000000000000" && sp[0].Network == "tcp" &&
			!strings.Contains(r.Body.String(), substest.Credential(1)) && !strings.Contains(r.Body.String(), "nl-1.hosts.proxier.test"), "stub %s: %+v", wantOutcome, sp[0])
		fm, _, out := lastFetch(t, h)
		chk(t, fm == "mihomo" && out == wantOutcome, "stub fetch %s %s", fm, out)
	}

	h.Disable(id)
	checkStubYAML(t, "/s/"+token, "⛔ Link disabled · @example_admin", output.StubDisabled)
	checkStubYAML(t, "/s/"+token+"?format=mihomo", "⛔ Link disabled · @example_admin", output.StubDisabled)
	h.Enable(id)

	expire(t, h, id, "2026-12-01")
	msk, _ := time.LoadLocation("Europe/Moscow")
	h.Now = time.Date(2026, 12, 2, 0, 0, 0, 0, msk)
	checkStubYAML(t, "/s/"+token+"?format=mihomo", "⏳ Expired on 1 Dec 2026 · @example_admin", output.StubExpired)

	h.DeleteLink(id)
	must(t, h.Mod.Subs.Delete(bg, sub, access.All, "admin"))
	checkStubYAML(t, "/s/"+token, "⛔ Link removed", output.StubDeleted)
	checkStubYAML(t, "/s/"+token+"?format=mihomo", "⛔ Link removed", output.StubDeleted)

	_, emptyTok := h.Link(h.Subscription("Empty"), "EmptyMihomo")
	checkStubYAML(t, "/s/"+emptyTok+"?format=mihomo", "⚠️ No servers yet", output.StubEmpty)
}
