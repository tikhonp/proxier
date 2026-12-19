package links_test

import (
	"context"
	"errors"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/tikhonp/proxier/internal/modules/subscriptions/links"
	"github.com/tikhonp/proxier/internal/modules/subscriptions/output"
	"github.com/tikhonp/proxier/internal/modules/subscriptions/substest"
	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/i18n"
	"github.com/tikhonp/proxier/internal/platform/jobs"
	"github.com/tikhonp/proxier/internal/platform/sitetest"
)

const day = 24 * time.Hour

var bg = context.Background()

func expiring(t *testing.T, h *substest.Harness, d time.Duration) (int64, string) {
	t.Helper()
	id, err := h.Mod.Links.Create(bg, substest.Owner, links.New{Name: "Mom", SubscriptionID: h.Subscription("Family", 1), Expires: h.Now.Add(d), Lang: i18n.EN}, "admin")
	sitetest.Must(t, err)
	tok, err := h.Mod.Links.Token(bg, id, access.All)
	sitetest.Must(t, err)
	return id, tok
}

func TestLinkLifecycleExpiryEditAndMove(t *testing.T) {
	t.Run("create, seal, unique names, regenerate, no leak", func(t *testing.T) {
		h := substest.New(t)
		sub := h.Subscription("Family", 1, 2)
		exp := time.Date(2026, 12, 1, 21, 0, 0, 0, time.UTC)
		id, err := h.Mod.Links.Create(bg, substest.Owner, links.New{Name: "  Mom — iPhone ", SubscriptionID: sub, Expires: exp, Lang: "ru", Note: "her phone"}, "admin")
		sitetest.Must(t, err)
		l, _ := h.Mod.Links.Get(bg, id, access.All)
		token, err := h.Mod.Links.Token(bg, id, access.All)
		sitetest.Must(t, err)
		substest.MustCheck(t, l.State == "active" && l.Name == "Mom — iPhone" && l.Lang == "ru" && l.Expires.Equal(exp) && len(token) == 43 && h.Mod.Links.URL(token) == "http://proxier.test/s/"+token, "link=%+v", l)
		rec := h.Fetch("GET", "/s/"+token, "", "")
		substest.Check(t, rec.Code == 200 && len(strings.Split(strings.TrimSpace(rec.Body.String()), "\n")) == 2, "fetch %d", rec.Code)
		ev := h.Events("link.created")
		substest.Check(t, len(ev) == 1 && ev[0].Payload["subscription"] == "Family" && ev[0].Payload["expiry"] == "2026-12-01T21:00:00.000Z", "created: %+v", ev)
		var blob []byte
		sitetest.Must(t, h.App.DB.R.GetContext(bg, &blob, `SELECT token FROM subs_links WHERE id = ?`, id))
		substest.Check(t, len(blob) > 0 && !strings.Contains(string(blob), token), "token not sealed")
		_, err = h.Mod.Links.Create(bg, substest.Owner, links.New{Name: "", SubscriptionID: 99, Lang: "de", Expires: h.Now.Add(-time.Hour)}, "admin")
		for _, f := range []string{"name", "subscription", "language", "expiry"} {
			substest.WantFieldErr(t, err, f, "")
		}
		_, err = h.Mod.Links.Create(bg, substest.Owner, links.New{Name: "Mom — iPhone", SubscriptionID: sub, Lang: "en"}, "admin")
		substest.WantFieldErr(t, err, "name", "links.err.name_taken")
		id2, tok2 := h.Link(sub, "mom — iphone")
		sitetest.Must(t, h.Mod.Links.RegenerateToken(bg, id2, access.All, "admin"))
		fresh, _ := h.Mod.Links.Token(bg, id2, access.All)
		substest.MustCheck(t, fresh != tok2 && tok2 != token, "token unchanged")
		sitetest.ExpectCode(t, h.Fetch("GET", "/s/"+tok2, "", ""), 404)
		sitetest.ExpectCode(t, h.Fetch("GET", "/s/"+fresh, "", ""), 200)
		reg := h.Events("link.token_regenerated")
		substest.Check(t, len(reg) == 1 && len(reg[0].Payload) == 0, "regen: %+v", reg)
		for _, tk := range []string{token, tok2, fresh} {
			for _, q := range []string{`SELECT count(*) FROM events WHERE instr(payload, ?) > 0`, `SELECT count(*) FROM jobs WHERE instr(payload, ?) > 0`, `SELECT count(*) FROM notifications WHERE instr(message, ?) > 0`} {
				substest.Check(t, h.Count(q, tk) == 0, "token leaked in %s", q)
			}
		}
		sitetest.Must(t, h.Mod.Links.Delete(bg, id, access.All, "admin"))
		_, err = h.Mod.Links.Create(bg, substest.Owner, links.New{Name: "Mom — iPhone", SubscriptionID: sub, Lang: "en"}, "admin")
		sitetest.Must(t, err)
	})

	t.Run("change sub, expiry, edit, deleted read-only", func(t *testing.T) {
		h := substest.New(t)
		family, friends := h.Subscription("Family", 1), h.Subscription("Friends", 2)
		id, token := h.Link(family, "Mom")
		h.Link(family, "Dad")
		sitetest.Must(t, h.Mod.Links.ChangeSubscription(bg, id, access.All, friends, "admin"))
		sitetest.Must(t, h.Mod.Links.ChangeSubscription(bg, id, access.All, friends, "admin"))
		body := h.Fetch("GET", "/s/"+token, "", "").Body.String()
		sitetest.MustContain(t, body, "de-1.hosts")
		sitetest.MustNotContain(t, body, "nl-1.hosts")
		sc := h.Events("link.subscription_changed")
		substest.Check(t, len(sc) == 1 && sc[0].Payload["from"] == "Family" && sc[0].Payload["to"] == "Friends", "sub change: %+v", sc)
		zone := h.Mod.Links.Zone(bg)
		for _, c := range []struct{ date, clock, key string }{{"2026-10-01", "", "links.err.expiry_past"}, {"1 Dec", "", "links.err.expiry_date"}, {"2026-12-01", "25:00", "links.err.expiry_time"}} {
			_, err := links.ParseExpiry("on", c.date, c.clock, zone, h.Now)
			substest.WantFieldErr(t, err, "expiry", c.key)
		}
		substest.WantFieldErr(t, h.Mod.Links.SetExpiry(bg, id, access.All, h.Now.Add(-time.Minute), "admin"), "expiry", "links.err.expiry_past")
		at0, err0 := links.ParseExpiry("never", "2026-12-01", "", zone, h.Now)
		substest.Check(t, err0 == nil && at0.IsZero(), "never: %v %v", at0, err0)
		at, err := links.ParseExpiry("on", "2026-12-01", "18:00", zone, h.Now)
		d, _ := links.ParseExpiry("on", "2026-12-01", "", zone, h.Now)
		substest.MustCheck(t, err == nil && at.Equal(time.Date(2026, 12, 1, 15, 0, 0, 0, time.UTC)) && d.Equal(time.Date(2026, 12, 1, 21, 0, 0, 0, time.UTC)) && links.DateOnly(d, zone) && !links.DateOnly(at, zone), "parsed: %v %v %v", at, d, err)
		sitetest.Must(t, h.Mod.Links.SetExpiry(bg, id, access.All, at, "admin"))
		h.Exec(`UPDATE subs_links SET expiry_warned_at = '2026-11-28T15:00:00.000Z', expired_at = '2026-12-01T15:00:00.000Z' WHERE id = ?`, id)
		sitetest.Must(t, h.Mod.Links.SetExpiry(bg, id, access.All, d, "admin"))
		substest.Check(t, h.Count(`SELECT count(*) FROM subs_links WHERE expiry_warned_at IS NULL AND expired_at IS NULL AND id = ?`, id) == 1, "marks not cleared")
		sitetest.Must(t, h.Mod.Links.SetExpiry(bg, id, access.All, time.Time{}, "admin"))
		sitetest.Must(t, h.Mod.Links.SetExpiry(bg, id, access.All, time.Time{}, "admin"))
		ee := h.Events("link.expiry_changed")
		substest.Check(t, len(ee) == 3 && ee[0].Payload["from"] == "" && ee[2].Payload["to"] == "", "expiry events: %+v", ee)
		sitetest.Must(t, h.Mod.Links.Edit(bg, id, access.All, links.Edit{Name: "Mom — iPhone", Lang: "en", Format: "uri-base64"}, "admin"))
		sitetest.Must(t, h.Mod.Links.Edit(bg, id, access.All, links.Edit{Name: "Mom — iPhone", Lang: "en", Format: "uri-base64"}, "admin"))
		sitetest.Must(t, h.Mod.Links.Edit(bg, id, access.All, links.Edit{Name: "Mom — iPhone", Lang: "ru", Note: "new phone", Format: "uri-base64"}, "admin"))
		ce := h.Events("link.changed")
		substest.Check(t, len(ce) == 2 && ce[0].Payload["fields"] == "name, format" && ce[1].Payload["fields"] == "note, language", "edit events: %+v", ce)
		substest.WantFieldErr(t, h.Mod.Links.Edit(bg, id, access.All, links.Edit{Name: "Dad", Lang: "en"}, "admin"), "name", "links.err.name_taken")
		substest.WantFieldErr(t, h.Mod.Links.Edit(bg, id, access.All, links.Edit{Name: "Mom", Lang: "en", Format: "mihomo"}, "admin"), "format", "links.err.format")
		substest.WantFieldErr(t, h.Mod.Links.Edit(bg, id, access.All, links.Edit{Name: strings.Repeat("x", 81), Lang: "en"}, "admin"), "name", "links.err.name_long")

		sitetest.Must(t, h.Mod.Links.Disable(bg, id, access.All, "admin"))
		sitetest.Must(t, h.Mod.Links.Disable(bg, id, access.All, "admin"))
		substest.Check(t, len(h.Events("link.disabled")) == 1, "double disable")
		sitetest.Must(t, h.Mod.Links.Delete(bg, id, access.All, "admin"))
		for name, err := range map[string]error{
			"disable": h.Mod.Links.Disable(bg, id, access.All, "admin"), "enable": h.Mod.Links.Enable(bg, id, access.All, "admin"),
			"regen": h.Mod.Links.RegenerateToken(bg, id, access.All, "admin"), "sub": h.Mod.Links.ChangeSubscription(bg, id, access.All, family, "admin"),
			"expiry": h.Mod.Links.SetExpiry(bg, id, access.All, h.Now.Add(time.Hour), "admin"), "edit": h.Mod.Links.Edit(bg, id, access.All, links.Edit{Name: "X", Lang: "en"}, "admin"),
			"delete": h.Mod.Links.Delete(bg, id, access.All, "admin"),
		} {
			substest.Check(t, errors.Is(err, links.ErrDeleted), "%s: %v", name, err)
		}
		_, err = h.Mod.Links.Token(bg, id, access.All)
		substest.Check(t, errors.Is(err, links.ErrDeleted), "token: %v", err)
	})

	t.Run("move links and dynamic tombstone", func(t *testing.T) {
		h := substest.New(t)
		friends, family := h.Subscription("Friends", 1), h.Subscription("Family", 2)
		for _, n := range []string{"Alex", "Sam", "Kim"} {
			h.Link(friends, n)
		}
		sitetest.MustContain(t, h.Login.MustGet("/subscriptions/1/delete"), "Move links to…", `action="/subscriptions/1/move-links"`, ">Family</option>")
		h.Login.MustPost("/subscriptions/1/delete", nil, 409)
		h.Login.MustRedirect("/subscriptions/1/move-links", url.Values{"to": {"2"}}, "/subscriptions/1/delete")
		ev := h.Events("link.subscription_changed")
		substest.Check(t, len(ev) == 3 && ev[0].Payload["to"] == "Family", "moved: %+v", ev)
		list, _ := h.Mod.Links.OfSubscription(bg, family, access.All)
		substest.Check(t, len(list) == 3, "Family links: %d", len(list))
		h.Login.MustRedirect("/subscriptions/1/delete", nil, "/subscriptions")
		_, err := h.Mod.Subs.Get(bg, friends, access.All)
		substest.Check(t, err != nil, "Friends survived")

		id, tok := h.Link(family, "Tomb")
		for _, r := range []int64{id, 1, 2, 3} {
			sitetest.Must(t, h.Mod.Links.Delete(bg, r, access.All, "admin"))
		}
		h.Advance(8 * day)
		h.SetSetting("subscriptions", "subscriptions.tombstone", "168h0m0s")
		sitetest.ExpectCode(t, h.Fetch("GET", "/s/"+tok, "", ""), 404)
		sitetest.MustContain(t, h.Login.MustGet("/links/"+strconv.FormatInt(id, 10)), "Its tombstone ended on 14 Oct 2026")
		h.SetSetting("subscriptions", "subscriptions.tombstone", "720h0m0s")
		rec := h.Fetch("GET", "/s/"+tok, "", "")
		substest.Check(t, rec.Code == 200 && strings.TrimSpace(rec.Body.String()) == output.StubURI("⛔ Link removed"), "30d: %d", rec.Code)
		h.Advance(23 * day)
		sitetest.Must(t, h.Mod.Subs.Delete(bg, family, access.All, "admin"))
		h.SetSetting("subscriptions", "subscriptions.tombstone", "8760h0m0s")
		l, _ := h.Mod.Links.Get(bg, id, access.All)
		substest.MustCheck(t, l.SubscriptionID == 0, "sub id=%d", l.SubscriptionID)
		sitetest.ExpectCode(t, h.Fetch("GET", "/s/"+tok, "", ""), 200)
		h.Login.MustGet("/links/" + strconv.FormatInt(id, 10))
	})
}

func TestExpiryScanTombstonesAndPrune(t *testing.T) {
	t.Run("warn once, extend re-arms, expired, disabled", func(t *testing.T) {
		h := substest.New(t)
		id, _ := expiring(t, h, 2*day)
		scan := func() { sitetest.Must(t, h.Mod.Links.ExpiryStep(bg, h.Now, "job:1")) }
		scan()
		evs := h.Events("link.expiring_soon")
		substest.MustCheck(t, len(evs) == 1 && evs[0].Subject == links.Subject(id) && evs[0].Actor == "job:1" && evs[0].Payload["expiry"] == h.Now.Add(2*day).UTC().Format("2006-01-02T15:04:05.000Z"), "expiring_soon: %+v", evs)
		for range 8 {
			h.Advance(15 * time.Minute)
			scan()
		}
		h.Advance(2*day - 3*time.Hour)
		scan()
		substest.MustCheck(t, len(h.Events("link.expiring_soon")) == 1 && len(h.Events("link.expired")) == 0, "duplicate warning or early expiry")
		sitetest.Must(t, h.Mod.Links.SetExpiry(bg, id, access.All, h.Now.Add(60*time.Hour), "admin"))
		scan()
		sitetest.Must(t, h.Mod.Links.SetExpiry(bg, id, access.All, h.Now.Add(10*day), "admin"))
		scan()
		h.Advance(7*day + time.Hour)
		scan()
		substest.Check(t, len(h.Events("link.expiring_soon")) == 3, "re-armed warnings=%d", len(h.Events("link.expiring_soon")))

		h2 := substest.New(t)
		id2, tok2 := expiring(t, h2, time.Hour)
		h2.Advance(time.Hour + time.Second)
		sitetest.MustContain(t, h2.Fetch("GET", "/s/"+tok2, "", "").Body.String(), "Expired")
		sitetest.Must(t, h2.Mod.Links.ExpiryStep(bg, h2.Now, "job:1"))
		ex := h2.Events("link.expired")
		substest.MustCheck(t, len(ex) == 1 && ex[0].Subject == links.Subject(id2) && len(h2.Events("link.expiring_soon")) == 0, "expired: %+v", ex)
		h2.Advance(10 * day)
		sitetest.Must(t, h2.Mod.Links.ExpiryStep(bg, h2.Now, "job:1"))
		substest.Check(t, len(h2.Events("link.expired")) == 1, "expired repeated")

		h3 := substest.New(t)
		id3, _ := expiring(t, h3, time.Hour)
		sitetest.Must(t, h3.Mod.Links.Disable(bg, id3, access.All, "admin"))
		sitetest.Must(t, h3.Mod.Links.ExpiryStep(bg, h3.Now, "job:1"))
		h3.Advance(2 * time.Hour)
		sitetest.Must(t, h3.Mod.Links.ExpiryStep(bg, h3.Now, "job:1"))
		substest.MustCheck(t, len(h3.Events("link.expired"))+len(h3.Events("link.expiring_soon")) == 0, "disabled notified")
		sitetest.Must(t, h3.Mod.Links.Enable(bg, id3, access.All, "admin"))
		sitetest.Must(t, h3.Mod.Links.ExpiryStep(bg, h3.Now, "job:1"))
		substest.Check(t, len(h3.Events("link.expired")) == 1, "re-enabled expired link did not notify")
	})

	t.Run("tombstone erase, fetch prune, and scan job", func(t *testing.T) {
		h := substest.New(t)
		id, tok := h.Link(h.Subscription("Family", 1), "Alex")
		for _, ago := range []time.Duration{100 * day, 60 * day, 20 * day, day} {
			h.FetchAt(id, h.Now.Add(-ago), "198.51.100.7", "Happ/1.0")
		}
		sitetest.Must(t, h.Mod.Links.PruneStep(bg, h.Now))
		substest.Check(t, h.Count(`SELECT count(*) FROM subs_fetches`) == 3, "90d prune")
		h.SetSetting("subscriptions", "subscriptions.fetch_retention", "720h")
		sitetest.Must(t, h.Mod.Links.PruneStep(bg, h.Now))
		substest.Check(t, h.Count(`SELECT count(*) FROM subs_fetches`) == 2, "30d prune")
		sitetest.Must(t, h.Mod.Links.Delete(bg, id, access.All, "admin"))
		hasTok := func() int {
			return h.Count(`SELECT count(*) FROM subs_links WHERE id = ? AND token IS NOT NULL AND token_lookup IS NOT NULL`, id)
		}
		h.Advance(29 * day)
		sitetest.Must(t, h.Mod.Links.TombstoneStep(bg, h.Now))
		substest.MustCheck(t, hasTok() == 1, "erased early")
		h.Advance(2 * day)
		before := h.Count(`SELECT count(*) FROM events`)
		sitetest.Must(t, h.Mod.Links.TombstoneStep(bg, h.Now))
		substest.MustCheck(t, hasTok() == 0 && h.Count(`SELECT count(*) FROM events`) == before, "after 31d")
		sitetest.ExpectCode(t, h.Fetch("GET", "/s/"+tok, "", ""), 404)
		sitetest.MustContain(t, h.Login.MustGet("/links/"+strconv.FormatInt(id, 10)), ">Alex<")

		h2 := substest.New(t)
		i := slices.IndexFunc(h2.Mod.Schedules(), func(s jobs.Schedule) bool { return s.Name == links.JobExpiryScan })
		substest.MustCheck(t, i >= 0 && h2.Mod.Schedules()[i].Every == 15*time.Minute, "schedule missing")
		req, err := h2.Mod.Schedules()[i].Request(bg)
		substest.MustCheck(t, err == nil && req.Type == links.JobExpiryScan, "request: %+v %v", req, err)
		expiring(t, h2, 2*day)
		h2.StartJobs()
		e, err := h2.App.Jobs.EnqueueNow(bg, jobs.Request{Type: links.JobExpiryScan, CreatedBy: "schedule:" + links.JobExpiryScan})
		sitetest.Must(t, err)
		h2.Drain()
		j, err := h2.App.Jobs.Job(bg, e.ID)
		steps, _ := h2.App.Jobs.Steps(bg, e.ID)
		substest.MustCheck(t, err == nil && j.State == jobs.Succeeded && len(steps) == 3 && steps[0].Name+","+steps[1].Name+","+steps[2].Name == "expiry,tombstones,prune", "job=%+v steps=%+v %v", j, steps, err)
		evs := h2.Events("link.expiring_soon")
		substest.Check(t, len(evs) == 1 && evs[0].Actor == events.JobActor(e.ID), "warning: %+v", evs)
	})
}
