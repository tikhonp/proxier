package subscriptions_test

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/tikhonp/proxier/internal/modules/subscriptions"
	"github.com/tikhonp/proxier/internal/modules/subscriptions/linkpage"
	"github.com/tikhonp/proxier/internal/modules/subscriptions/links"
	"github.com/tikhonp/proxier/internal/modules/subscriptions/substest"
	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/i18n"
	"github.com/tikhonp/proxier/internal/platform/settings"
	"github.com/tikhonp/proxier/internal/platform/sitetest"
)

func TestModuleWiringSearchUsageAndPorts(t *testing.T) {
	t.Run("events, settings, nav, jobs, messages, ADR 0002", func(t *testing.T) {
		h := substest.New(t)
		app, ctx := h.App, context.Background()
		_, reg := app.Module("subscriptions")
		substest.MustCheck(t, reg, "module not registered")
		n, notifying := 0, map[string]bool{}
		for _, e := range app.Events.Types() {
			if e.Module != "subscriptions" {
				continue
			}
			n++
			substest.Check(t, app.I18n.Has("event."+e.Name), "missing event.%s", e.Name)
			if e.Notify || e.NotifyIf != nil {
				notifying[e.Name] = true
				substest.Check(t, app.I18n.Has("notify."+e.Name) && app.I18n.Has("notify."+e.Name+".body") && e.Emoji != "", "%s missing notify", e.Name)
			}
		}
		substest.Check(t, n == len(subscriptions.Events) && n == 18, "%d events, want 18", n)
		for _, name := range []string{"subscription.all_unhealthy", "link.expiring_soon", "link.expired", "link.shared_suspected"} {
			substest.Check(t, notifying[name], "%s must notify", name)
			delete(notifying, name)
		}
		substest.Check(t, len(notifying) == 0, "unexpected notifying: %v", notifying)
		for k, want := range map[string]string{
			"subscriptions.link_language": "ru", "subscriptions.expiry_warning": "72h0m0s", "subscriptions.alert_networks": "10",
			"subscriptions.alert_apps": "5", "subscriptions.network_country_url": "https://ipinfo.io/{ip}/country",
			"subscriptions.tombstone": "720h0m0s", "subscriptions.fetch_retention": "2160h0m0s",
		} {
			v, err := app.Settings.Lookup(ctx, k)
			substest.Check(t, err == nil && v.Value == want && v.IsDefault && app.I18n.Has("settings.field."+k) && app.I18n.Has("settings.field."+k+".help"), "%s: %+v %v", k, v, err)
		}
		substest.Check(t, app.I18n.Has("settings.subscriptions"), "missing settings.subscriptions")
		for k, bad := range map[string]string{"subscriptions.fetch_retention": "24h0m0s", "subscriptions.tombstone": "1h0m0s", "subscriptions.alert_apps": "0", "subscriptions.network_country_url": "https://ipinfo.io/country", "subscriptions.link_language": "de"} {
			_, ok := app.Settings.Set(ctx, "admin", "subscriptions", map[string]string{k: bad}).(settings.FieldErrors)
			substest.Check(t, ok, "%s=%s must be refused", k, bad)
		}
		h.SetSetting("subscriptions", "subscriptions.network_country_url", "")
		sitetest.MustContain(t, h.Login.MustGet("/"), `href="/subscriptions"`, "Subscriptions", `href="/links"`)
		h.Login.MustGet("/subscriptions")
		nav := h.Mod.Nav()
		substest.Check(t, len(nav) == 2 && nav[0].GoKey == "u" && nav[1].GoKey == "l", "nav: %+v", nav)

		sitetest.AssertUsedMessageKeys(t, app.I18n, ".", regexp.MustCompile(`"((?:subs|links|alerts|cutoff)\.[a-z0-9_.]*[a-z0-9_])"`), func(k string) bool { return strings.HasPrefix(k, "subscriptions.") })
		for _, k := range []string{"subs.health.healthy", "subs.health.degraded", "subs.health.blocked", "subs.health.down", "subs.health.unknown", "subs.health.paused",
			"subs.state.healthy", "subs.state.degraded", "subs.state.blocked", "subs.state.down", "subs.state.unknown", "subs.state.paused",
			"links.status.active", "links.status.disabled", "links.status.expired", "links.status.deleted",
			"links.filter.state.live", "links.filter.state.active", "links.filter.state.disabled", "links.filter.state.expired", "links.filter.state.deleted", "links.filter.state.all",
			"links.outcome.ok", "links.outcome.stub-disabled", "links.outcome.stub-expired", "links.outcome.stub-deleted", "links.outcome.stub-empty",
			"links.lang.en", "links.lang.ru"} {
			substest.Check(t, app.I18n.Has(k), "missing %q", k)
		}
		for _, kind := range []string{"subscription", "expiry", "edit"} {
			for _, sfx := range []string{"", ".title", ".note", ".submit"} {
				substest.Check(t, app.I18n.Has("links.form."+kind+sfx), "missing links.form.%s%s", kind, sfx)
			}
		}
		for _, sh := range linkpage.Shelves {
			substest.Check(t, app.I18n.Has("links.page.platform."+string(sh.Platform)), "missing platform %s", sh.Platform)
		}
		const srv = "github.com/tikhonp/proxier/internal/modules/servers"
		sitetest.AssertImportsOnly(t, ".", srv, []string{srv, srv + "/endpoint"}, []string{"substest"}, 10)
		types := h.Mod.JobTypes()
		sitetest.AssertJobStepTitles(t, app.I18n, types)
		steps := 0
		for _, jt := range types {
			steps += len(jt.Steps)
		}
		substest.Check(t, len(types) == 3 && steps == 5, "types=%d steps=%d", len(types), steps)
	})

	t.Run("subjects, search, usage, notifications", func(t *testing.T) {
		h := substest.New(t)
		ctx := i18n.WithLocalizer(context.Background(), h.App.I18n.Localizer(i18n.EN, nil))
		h.Catalog.Put(substest.Server(3, "fi-1", "🇫🇮", "Finland", 1))
		fam := h.Subscription("Family", 1, 2)
		friends, err := h.Mod.Subs.Create(ctx, 1, "Friends", "Друзья", "", "admin")
		sitetest.Must(t, err)
		sitetest.Must(t, h.Mod.Subs.AddServers(ctx, friends, access.All, []int64{1}, "admin"))
		mom, momTok := h.Link(fam, "Mom — iPhone")
		gone, _ := h.Link(fam, "Mom — old phone")
		sitetest.Must(t, h.Mod.Links.Disable(ctx, mom, access.All, "admin"))
		sitetest.Must(t, h.Mod.Links.Delete(ctx, gone, access.All, "admin"))
		sid, mid, gid := strconv.FormatInt(fam, 10), strconv.FormatInt(mom, 10), strconv.FormatInt(gone, 10)
		subN, err := h.Mod.NameSubjects(ctx, "subscription", []string{sid, "999", "x"})
		substest.MustCheck(t, err == nil && len(subN) == 1 && subN[sid].Label == "Family" && subN[sid].Href == "/subscriptions/"+sid, "sub names: %+v %v", subN, err)
		otherN, _ := h.Mod.NameSubjects(ctx, "server", []string{sid})
		substest.Check(t, len(otherN) == 0, "other type: %+v", otherN)
		linkN, err := h.Mod.NameSubjects(ctx, "link", []string{mid, gid, "999"})
		substest.MustCheck(t, err == nil && len(linkN) == 2 && linkN[mid].Label == "Mom — iPhone" && linkN[gid].Label == "Mom — old phone", "link names: %+v %v", linkN, err)
		for _, c := range []struct {
			q, label, meta, href string
			n                    int
		}{
			{"fam", "Family", "subscription · 2 servers", "/subscriptions/1", 1}, {"друз", "Friends", "subscription · 1 server", "/subscriptions/2", 1},
			{"mom", "Mom — iPhone", "link · Family · disabled", "/links/" + mid, 1}, {"old phone", "", "", "", 0}, {"zzz", "", "", "", 0},
		} {
			hits, err := h.Mod.Search(ctx, substest.Owner, c.q, 10)
			substest.Check(t, err == nil && len(hits) == c.n && (c.n == 0 || hits[0].Label == c.label && hits[0].Meta == c.meta && hits[0].Href == c.href), "search %q: %+v %v", c.q, hits, err)
		}
		sitetest.MustContain(t, h.Login.MustGet("/activity?subject=subscription:"+sid), `href="/subscriptions/1"`)
		act := h.Login.MustGet("/activity?subject=link:" + mid)
		sitetest.MustContain(t, act, `href="/links/`+mid+`"`)
		sitetest.MustNotContain(t, act, momTok)

		ts := func(d time.Duration) string { return h.Now.Add(d).UTC().Format("2006-01-02T15:04:05.000Z") }
		ins := `INSERT INTO subs_links (subscription_id, name, state, language, created_at, expires_at) VALUES (?, ?, 'active', 'ru', ?, ?)`
		h.Exec(ins, fam, "Dad", ts(0), ts(time.Hour))
		h.Exec(ins, fam, "Old", ts(0), ts(-time.Hour))
		h.Exec(ins, friends, "Ann", ts(0), nil)
		uNames, uN, err := h.Mod.Usage().Usage(ctx, 1)
		substest.MustCheck(t, err == nil && strings.Join(uNames, ",") == "Family,Friends" && uN == 2, "usage nl-1: %v %d %v", uNames, uN, err)
		uNames, uN, err = h.Mod.Usage().Usage(ctx, 3)
		substest.MustCheck(t, err == nil && len(uNames) == 0 && uN == 0, "usage fi-1: %v %d %v", uNames, uN, err)
		h.Advance(time.Hour)
		_, uN, _ = h.Mod.Usage().Usage(ctx, 1)
		substest.Check(t, uN == 1, "at Dad's expiry: %d", uN)

		moscow, _ := time.LoadLocation("Europe/Moscow")
		en, ru, utc := h.App.I18n.Localizer(i18n.EN, moscow), h.App.I18n.Localizer(i18n.RU, moscow), h.App.I18n.Localizer(i18n.EN, time.UTC)
		checkNotif := func(e events.Event, loc *i18n.Localizer, title, body string) {
			t.Helper()
			msg, ok, err := h.Mod.RenderNotification(ctx, e, loc)
			substest.Check(t, err == nil && ok && msg.Title == title && msg.Body == body, "%s (%s): %+v %v %v", e.Type, loc.Lang, msg, ok, err)
		}
		expLink, err := h.Mod.Links.Create(ctx, substest.Owner, links.New{Name: "N", SubscriptionID: fam, Expires: time.Date(2026, 10, 10, 1, 30, 0, 0, moscow), Lang: i18n.EN}, "admin")
		sitetest.Must(t, err)
		sitetest.Must(t, h.Mod.Links.ExpiryStep(ctx, h.Now, "job:1"))
		soon := h.Events("link.expiring_soon")[0]
		checkNotif(soon, en, "N expires on 10 Oct", "Extend it on its page if it should keep working.")
		checkNotif(soon, ru, "Срок ссылки N истекает 10 окт", "Продлите его на странице ссылки, если она должна работать дальше.")
		checkNotif(soon, utc, "N expires on 9 Oct", "Extend it on its page if it should keep working.")
		h.Advance(3 * 24 * time.Hour)
		sitetest.Must(t, h.Mod.Links.ExpiryStep(ctx, h.Now, "job:1"))
		expEvs := h.Events("link.expired")
		expired := expEvs[len(expEvs)-1]
		checkNotif(expired, en, "N expired on 10 Oct", "Its app gets the “expired” entry on its next refresh.")
		checkNotif(expired, ru, "Срок ссылки N истёк 10 окт", "Приложение получит заглушку «Истекла» при следующем обновлении.")
		dateOnly, _ := links.ParseExpiry("on", "2026-12-01", "", moscow, h.Now)
		sitetest.Must(t, h.Mod.Links.SetExpiry(ctx, expLink, access.All, dateOnly, "admin"))
		h.Now = dateOnly.Add(-24 * time.Hour)
		sitetest.Must(t, h.Mod.Links.ExpiryStep(ctx, h.Now, "job:1"))
		evs := h.Events("link.expiring_soon")
		msg, _, _ := h.Mod.RenderNotification(ctx, evs[len(evs)-1], en)
		substest.Check(t, msg.Title == "N expires on 1 Dec", "date-only: %q", msg.Title)
		alex, _ := h.Link(fam, "Alex")
		for i := range 11 {
			h.FetchAt(alex, h.Now, fmt.Sprintf("198.51.%d.7", i), "Happ/1.6")
		}
		sitetest.Must(t, h.Mod.Alerts.Scan(ctx, h.Now, "job:2"))
		se := h.Events("link.shared_suspected")[0]
		checkNotif(se, en, "Alex looks shared", "Fetched from 11 networks and 1 app in 24 h.")
		checkNotif(se, ru, "Ссылкой Alex, похоже, поделились", "За сутки её запросили из 11 сетей и 1 приложения.")
		substest.Check(t, !strings.Contains(fmt.Sprint(se.Payload), "198.51.") && en.T("notify.subscription.all_unhealthy.body", i18n.Args{"count": 2}) == "Hiding them would leave nothing, so all 2 are served.", "payload/all_unhealthy")
	})

	t.Run("LinkIssuer tx, rollback, validation, and reads", func(t *testing.T) {
		h, ctx := substest.New(t), context.Background()
		me, fam, port := h.Subscription("Me", 1, 2), h.Subscription("Family", 1), h.Mod.LinkIssuer()
		subs, err := port.Subscriptions(ctx, access.All)
		substest.MustCheck(t, err == nil && slices.Equal(subs, []subscriptions.IssuerSubscription{{ID: fam, Name: "Family", Servers: 1}, {ID: me, Name: "Me", Servers: 2}}), "subs: %+v %v", subs, err)
		errRB := errors.New("rollback")
		err = h.App.DB.Write(ctx, func(tx *sqlx.Tx) error {
			l, err := port.Issue(ctx, tx, substest.Owner, "Router — Dacha", fam, "admin")
			substest.MustCheck(t, err == nil && l.ID != 0 && strings.HasPrefix(l.URL, "http"), "issue: %+v %v", l, err)
			return errRB
		})
		substest.MustCheck(t, errors.Is(err, errRB), "rollback err: %v", err)
		rows, _ := port.Links(ctx, access.All)
		substest.MustCheck(t, len(rows) == 0 && len(h.Events("link.created")) == 0, "rollback leaked")
		var got subscriptions.IssuedLink
		sitetest.Must(t, h.App.DB.Write(ctx, func(tx *sqlx.Tx) (err error) {
			got, err = port.Issue(ctx, tx, substest.Owner, " Router — Dacha ", fam, "admin")
			return
		}))
		tok, _ := h.Mod.Links.Token(ctx, got.ID, access.All)
		l, _ := h.Mod.Links.Get(ctx, got.ID, access.All)
		substest.MustCheck(t, got.Name == "Router — Dacha" && got.Subscription == "Family" && got.State == "active" && got.URL == h.Mod.Links.URL(tok) && l.Lang == "ru", "issued: %+v %+v", got, l)
		err = h.App.DB.Write(ctx, func(tx *sqlx.Tx) error {
			_, err := port.Issue(ctx, tx, substest.Owner, "Router — Dacha", 999, "admin")
			return err
		})
		substest.WantFieldErr(t, err, "name", "links.err.name_taken")
		substest.WantFieldErr(t, err, "subscription", "links.err.subscription")

		sitetest.Must(t, h.Mod.Links.Disable(ctx, got.ID, access.All, "admin"))
		parents, pTok := h.Link(fam, "Router — Parents")
		gone, _ := h.Link(me, "Old")
		soon, _ := h.Link(me, "Soon")
		sitetest.Must(t, h.Mod.Links.Delete(ctx, gone, access.All, "admin"))
		sitetest.Must(t, h.Mod.Links.SetExpiry(ctx, soon, access.All, h.Now.Add(time.Hour), "admin"))
		h.Advance(2 * time.Hour)
		list, err := port.Links(ctx, access.All)
		substest.MustCheck(t, err == nil && slices.Equal(list, []subscriptions.IssuedLink{
			{ID: got.ID, Name: "Router — Dacha", Subscription: "Family", State: "disabled"},
			{ID: parents, Name: "Router — Parents", Subscription: "Family", State: "active"},
			{ID: soon, Name: "Soon", Subscription: "Me", State: "expired"},
		}), "links: %+v %v", list, err)
		pl, err := port.Link(ctx, parents, access.All)
		substest.MustCheck(t, err == nil && pl.URL == h.Mod.Links.URL(pTok) && pl.State == "active", "link: %+v %v", pl, err)
		gl, err := port.Link(ctx, gone, access.All)
		substest.MustCheck(t, err == nil && gl.URL == "" && gl.State == "deleted", "deleted: %+v %v", gl, err)
		_, err = port.Link(ctx, 999, access.All)
		substest.Check(t, errors.Is(err, subscriptions.ErrLinkNotFound), "unknown: %v", err)
	})
}
