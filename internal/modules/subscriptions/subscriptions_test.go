package subscriptions_test

import (
	"context"
	"errors"
	"fmt"
	"html"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/tikhonp/proxier/internal/modules/servers/remote"
	"github.com/tikhonp/proxier/internal/modules/servers/serverstest"
	"github.com/tikhonp/proxier/internal/modules/subscriptions"
	"github.com/tikhonp/proxier/internal/modules/subscriptions/linkpage"
	"github.com/tikhonp/proxier/internal/modules/subscriptions/links"
	"github.com/tikhonp/proxier/internal/modules/subscriptions/output"
	"github.com/tikhonp/proxier/internal/modules/subscriptions/subs"
	"github.com/tikhonp/proxier/internal/modules/subscriptions/substest"
	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/i18n"
	"github.com/tikhonp/proxier/internal/platform/jobs"
	"github.com/tikhonp/proxier/internal/platform/notify/telegram"
	"github.com/tikhonp/proxier/internal/platform/settings"
	"github.com/tikhonp/proxier/internal/platform/sitetest"
)

var (
	bg                       = context.Background()
	chk, mchk, must, has, no = substest.Check, substest.MustCheck, sitetest.Must, sitetest.MustContain, sitetest.MustNotContain
	itoa                     = func(n int64) string { return strconv.FormatInt(n, 10) }
)

func joinMap[T any](xs []T, fn func(T) string) string {
	out := make([]string, len(xs))
	for i, x := range xs {
		out[i] = fn(x)
	}
	return strings.Join(out, ",")
}
func memberNames(t *testing.T, s *subs.Service, id int64) string {
	ms, err := s.Members(bg, id, access.All)
	must(t, err)
	return joinMap(ms, func(m subs.Member) string { return m.Name })
}
func cutOffStates(t *testing.T, mod *subscriptions.Module, link int64) string {
	c, ok, err := mod.Links.LatestCutOff(bg, link)
	mchk(t, err == nil && ok, "cut-off")
	return joinMap(c.Items, func(it links.CutOffItem) string { return it.State })
}
func cutOffSetup(t *testing.T) (*serverstest.Harness, *subscriptions.Module, []int64, int64, string) {
	h, mod := substest.WithServers(t)
	substest.CutOffRotates(t, h.App, true)
	ids := []int64{h.Provisioned(), h.AddServer("10.77.0.2"), h.AddServer("10.77.0.3")}
	sub, _ := mod.Subs.Create(bg, 1, "Family", "", "", "admin")
	for _, id := range ids {
		must(t, mod.Subs.AddServers(bg, sub, access.All, []int64{id}, "admin"))
	}
	alex, err := mod.Links.Create(bg, substest.Owner, links.New{Name: "Alex", SubscriptionID: sub, Lang: "en"}, "admin")
	must(t, err)
	mom, err := mod.Links.Create(bg, substest.Owner, links.New{Name: "Mom", SubscriptionID: sub, Lang: "en"}, "admin")
	must(t, err)
	momTok, _ := mod.Links.Token(bg, mom, access.All)
	return h, mod, ids, alex, momTok
}
func fetchPub(t *testing.T, h *serverstest.Harness, tok string) string {
	rec := h.Do(sitetest.Req{Path: "/s/" + tok, Addr: "198.51.100.23:5000"})
	sitetest.ExpectCode(t, rec, 200)
	return rec.Body.String()
}

func TestModuleWiringSearchUsageAndPorts(t *testing.T) {
	h := substest.New(t)
	app := h.App
	_, reg := app.Module("subscriptions")
	mchk(t, reg, "not registered")
	n, notifying := 0, map[string]bool{}
	for _, e := range app.Events.Types() {
		if e.Module != "subscriptions" {
			continue
		}
		n++
		chk(t, app.I18n.Has("event."+e.Name), "event.%s", e.Name)
		if e.Notify || e.NotifyIf != nil {
			notifying[e.Name] = true
			chk(t, app.I18n.Has("notify."+e.Name) && app.I18n.Has("notify."+e.Name+".body") && e.Emoji != "", "notify.%s", e.Name)
		}
	}
	chk(t, n == len(subscriptions.Events) && n == 18 && len(notifying) == 4 && notifying["subscription.all_unhealthy"] && notifying["link.expiring_soon"] && notifying["link.expired"] && notifying["link.shared_suspected"], "events")
	for k, want := range map[string]string{"subscriptions.link_language": "ru", "subscriptions.expiry_warning": "72h0m0s", "subscriptions.alert_networks": "10", "subscriptions.alert_apps": "5", "subscriptions.network_country_url": "https://ipinfo.io/{ip}/country", "subscriptions.tombstone": "720h0m0s", "subscriptions.fetch_retention": "2160h0m0s"} {
		v, err := app.Settings.Lookup(bg, k)
		chk(t, err == nil && v.Value == want && v.IsDefault && app.I18n.Has("settings.field."+k) && app.I18n.Has("settings.field."+k+".help"), "%s", k)
	}
	for k, bad := range map[string]string{"subscriptions.fetch_retention": "24h0m0s", "subscriptions.tombstone": "1h0m0s", "subscriptions.alert_apps": "0", "subscriptions.network_country_url": "https://ipinfo.io/country", "subscriptions.link_language": "de"} {
		_, ok := app.Settings.Set(bg, "admin", "subscriptions", map[string]string{k: bad}).(settings.FieldErrors)
		chk(t, ok, "%s=%s", k, bad)
	}
	h.SetSetting("subscriptions", "subscriptions.network_country_url", "")
	has(t, h.Login.MustGet("/"), `href="/subscriptions"`, "Subscriptions", `href="/links"`)
	h.Login.MustGet("/subscriptions")
	nav, types, steps := h.Mod.Nav(), h.Mod.JobTypes(), 0
	sitetest.AssertJobStepTitles(t, app.I18n, types)
	for _, jt := range types {
		steps += len(jt.Steps)
	}
	chk(t, app.I18n.Has("settings.subscriptions") && len(nav) == 2 && nav[0].GoKey == "u" && nav[1].GoKey == "l" && len(types) == 3 && steps == 5, "nav/jobs")
	sitetest.AssertUsedMessageKeys(t, app.I18n, ".", regexp.MustCompile(`"((?:subs|links|alerts|cutoff)\.[a-z0-9_.]*[a-z0-9_])"`), func(k string) bool { return strings.HasPrefix(k, "subscriptions.") })
	for _, k := range strings.Fields("subs.health.healthy subs.health.degraded subs.health.blocked subs.health.down subs.health.unknown subs.health.paused subs.state.healthy subs.state.degraded subs.state.blocked subs.state.down subs.state.unknown subs.state.paused links.status.active links.status.disabled links.status.expired links.status.deleted links.filter.state.live links.filter.state.active links.filter.state.disabled links.filter.state.expired links.filter.state.deleted links.filter.state.all links.outcome.ok links.outcome.stub-disabled links.outcome.stub-expired links.outcome.stub-deleted links.outcome.stub-empty links.lang.en links.lang.ru links.form.subscription links.form.subscription.title links.form.subscription.note links.form.subscription.submit links.form.expiry links.form.expiry.title links.form.expiry.note links.form.expiry.submit links.form.edit links.form.edit.title links.form.edit.note links.form.edit.submit") {
		chk(t, app.I18n.Has(k), "%q", k)
	}
	for _, sh := range linkpage.Shelves {
		chk(t, app.I18n.Has("links.page.platform."+string(sh.Platform)), "platform %s", sh.Platform)
	}
	const srv = "github.com/tikhonp/proxier/internal/modules/servers"
	sitetest.AssertImportsOnly(t, ".", srv, []string{srv, srv + "/endpoint"}, []string{"substest"}, 10)

	ctx := i18n.WithLocalizer(bg, app.I18n.Localizer(i18n.EN, nil))
	h.Catalog.Put(substest.Server(3, "fi-1", "🇫🇮", "Finland", 1))
	fam := h.Subscription("Family", 1, 2)
	friends, err := h.Mod.Subs.Create(ctx, 1, "Friends", "Друзья", "", "admin")
	must(t, err)
	must(t, h.Mod.Subs.AddServers(ctx, friends, access.All, []int64{1}, "admin"))
	mom, momTok := h.Link(fam, "Mom — iPhone")
	gone, _ := h.Link(fam, "Mom — old phone")
	h.Disable(mom)
	h.DeleteLink(gone)
	sid, mid, gid := itoa(fam), itoa(mom), itoa(gone)
	subN, err := h.Mod.NameSubjects(ctx, "subscription", []string{sid, "0" + sid, "999", "x"})
	otherN, _ := h.Mod.NameSubjects(ctx, "server", []string{sid})
	linkN, err2 := h.Mod.NameSubjects(ctx, "link", []string{mid, gid, "999"})
	mchk(t, err == nil && len(subN) == 2 && subN[sid].Label == "Family" && subN[sid].Href == "/subscriptions/"+sid && subN["0"+sid].Label == "Family" && subN["0"+sid].Href == "/subscriptions/0"+sid && len(otherN) == 0 && err2 == nil && len(linkN) == 2 && linkN[mid].Label == "Mom — iPhone" && linkN[gid].Label == "Mom — old phone", "names")
	for _, c := range []struct {
		q, label, meta, href string
		n                    int
	}{{"fam", "Family", "subscription · 2 servers", "/subscriptions/1", 1}, {"друз", "Friends", "subscription · 1 server", "/subscriptions/2", 1}, {"mom", "Mom — iPhone", "link · Family · disabled", "/links/" + mid, 1}, {"old phone", "", "", "", 0}, {"zzz", "", "", "", 0}} {
		hits, err := h.Mod.Search(ctx, substest.Owner, c.q, 10)
		chk(t, err == nil && len(hits) == c.n && (c.n == 0 || hits[0].Label == c.label && hits[0].Meta == c.meta && hits[0].Href == c.href), "search %q", c.q)
	}
	has(t, h.Login.MustGet("/activity?subject=subscription:"+sid), `href="/subscriptions/1"`)
	act := h.Login.MustGet("/activity?subject=link:" + mid)
	has(t, act, `href="/links/`+mid+`"`)
	no(t, act, momTok)
	ts := func(d time.Duration) string { return h.Now.Add(d).UTC().Format("2006-01-02T15:04:05.000Z") }
	h.Exec(`INSERT INTO subs_links (subscription_id, name, state, language, created_at, expires_at) VALUES (?, 'Dad', 'active', 'ru', ?, ?), (?, 'Old', 'active', 'ru', ?, ?), (?, 'Ann', 'active', 'ru', ?, NULL)`, fam, ts(0), ts(time.Hour), fam, ts(0), ts(-time.Hour), friends, ts(0))
	uNames, uN, err := h.Mod.Usage().Usage(ctx, 1)
	uNames3, uN3, err3 := h.Mod.Usage().Usage(ctx, 3)
	h.Advance(time.Hour)
	_, uNAfter, _ := h.Mod.Usage().Usage(ctx, 1)
	chk(t, err == nil && strings.Join(uNames, ",") == "Family,Friends" && uN == 2 && err3 == nil && len(uNames3) == 0 && uN3 == 0 && uNAfter == 1, "usage")

	moscow, _ := time.LoadLocation("Europe/Moscow")
	en, ru, utc := app.I18n.Localizer(i18n.EN, moscow), app.I18n.Localizer(i18n.RU, moscow), app.I18n.Localizer(i18n.EN, time.UTC)
	expLink, err := h.Mod.Links.Create(ctx, substest.Owner, links.New{Name: "N", SubscriptionID: fam, Expires: time.Date(2026, 10, 10, 1, 30, 0, 0, moscow), Lang: i18n.EN}, "admin")
	must(t, err)
	must(t, h.Mod.Links.ExpiryStep(ctx, h.Now, "job:1"))
	soon := h.Events("link.expiring_soon")[0]
	h.Advance(3 * 24 * time.Hour)
	must(t, h.Mod.Links.ExpiryStep(ctx, h.Now, "job:1"))
	expEvs := h.Events("link.expired")
	dateOnly, _ := links.ParseExpiry("on", "2026-12-01", "", moscow, h.Now)
	h.SetExpiry(expLink, dateOnly)
	h.Now = dateOnly.Add(-24 * time.Hour)
	must(t, h.Mod.Links.ExpiryStep(ctx, h.Now, "job:1"))
	evs := h.Events("link.expiring_soon")
	alex, _ := h.Link(fam, "Alex")
	for i := range 11 {
		h.FetchAt(alex, h.Now, fmt.Sprintf("198.51.%d.7", i), "Happ/1.6")
	}
	must(t, h.Mod.Links.ScanAlerts(ctx, h.Now, "job:2"))
	se := h.Events("link.shared_suspected")[0]
	for _, c := range []struct {
		e           events.Event
		loc         *i18n.Localizer
		title, body string
	}{
		{soon, en, "N expires on 10 Oct", "Extend it on its page if it should keep working."},
		{soon, ru, "Срок ссылки N истекает 10 окт", "Продлите его на странице ссылки, если она должна работать дальше."},
		{soon, utc, "N expires on 9 Oct", "Extend it on its page if it should keep working."},
		{expEvs[len(expEvs)-1], en, "N expired on 10 Oct", "Its app gets the “expired” entry on its next refresh."},
		{expEvs[len(expEvs)-1], ru, "Срок ссылки N истёк 10 окт", "Приложение получит заглушку «Истекла» при следующем обновлении."},
		{se, en, "Alex looks shared", "Fetched from 11 networks and 1 app in 24 h."},
		{se, ru, "Ссылкой Alex, похоже, поделились", "За сутки её запросили из 11 сетей и 1 приложения."},
	} {
		msg, ok, err := h.Mod.RenderNotification(ctx, c.e, c.loc)
		chk(t, err == nil && ok && msg.Title == c.title && msg.Body == c.body, "%s (%s)", c.e.Type, c.loc.Lang)
	}
	msg, _, _ := h.Mod.RenderNotification(ctx, evs[len(evs)-1], en)
	chk(t, msg.Title == "N expires on 1 Dec" && !strings.Contains(fmt.Sprint(se.Payload), "198.51.") && en.T("notify.subscription.all_unhealthy.body", i18n.Args{"count": 2}) == "Hiding them would leave nothing, so all 2 are served.", "notifs")

	h2 := substest.New(t)
	me, fm2, port := h2.Subscription("Me", 1, 2), h2.Subscription("Family", 1), h2.Mod.LinkIssuer()
	subsList, err := port.Subscriptions(bg, access.All)
	const allFmts = "uri-plain,uri-base64,mihomo"
	mchk(t, err == nil && slices.Equal(subsList, []subscriptions.IssuerSubscription{{ID: fm2, Name: "Family", Servers: 1, Formats: allFmts}, {ID: me, Name: "Me", Servers: 2, Formats: allFmts}}) && subsList[0].AllowsFormat("mihomo") && !subsList[0].AllowsFormat("sing-box"), "subs: %+v", subsList)
	issue := func(name string, sub int64, rb error) (got subscriptions.IssuedLink, err error) {
		err = h2.App.DB.Write(bg, func(tx *sqlx.Tx) error {
			got, err = port.Issue(bg, tx, substest.Owner, name, sub, "admin")
			if err == nil && rb != nil {
				return rb
			}
			return err
		})
		return got, err
	}
	errRB := errors.New("rollback")
	rbL, err := issue("Router — Dacha", fm2, errRB)
	rows, _ := port.Links(bg, access.All)
	mchk(t, errors.Is(err, errRB) && rbL.ID != 0 && strings.HasPrefix(rbL.URL, "http") && len(rows) == 0 && len(h2.Events("link.created")) == 0, "rollback")
	got, err := issue(" Router — Dacha ", fm2, nil)
	must(t, err)
	mchk(t, got.Name == "Router — Dacha" && got.Subscription == "Family" && got.State == "active" && got.URL == h2.Mod.Links.URL(h2.Token(got.ID)) && h2.GetLink(got.ID).Lang == "ru", "issued")
	_, err = issue("Router — Dacha", 999, nil)
	substest.WantFieldErr(t, err, "name", "links.err.name_taken")
	substest.WantFieldErr(t, err, "subscription", "links.err.subscription")
	h2.Disable(got.ID)
	parents, pTok := h2.Link(fm2, "Router — Parents")
	gone2, _ := h2.Link(me, "Old")
	soon2, _ := h2.Link(me, "Soon")
	h2.DeleteLink(gone2)
	h2.SetExpiry(soon2, h2.Now.Add(time.Hour))
	h2.Advance(2 * time.Hour)
	list, err := port.Links(bg, access.All)
	pl, errP := port.Link(bg, parents, access.All)
	gl, errG := port.Link(bg, gone2, access.All)
	_, errU := port.Link(bg, 999, access.All)
	chk(t, err == nil && slices.Equal(list, []subscriptions.IssuedLink{
		{ID: got.ID, Name: "Router — Dacha", Subscription: "Family", State: "disabled", Formats: allFmts}, {ID: parents, Name: "Router — Parents", Subscription: "Family", State: "active", Formats: allFmts}, {ID: soon2, Name: "Soon", Subscription: "Me", State: "expired", Formats: allFmts},
	}) && errP == nil && pl.URL == h2.Mod.Links.URL(pTok) && pl.State == "active" && pl.AllowsFormat("mihomo") && errG == nil && gl.URL == "" && gl.State == "deleted" && errors.Is(errU, subscriptions.ErrLinkNotFound), "issuer")
}

func TestBotLinkCommand(t *testing.T) {
	h := substest.New(t)
	f := telegram.NewFake(t, "123456:LINK-token")
	h.App.Telegram.BaseURL = f.URL()
	h.SetSetting("telegram", "telegram.bot_token", "123456:LINK-token")
	must(t, h.App.Auth.SetTelegramChat(bg, 1, "5", "Chat"))
	ans := func() telegram.Sent {
		before := len(f.Sent())
		must(t, h.App.Bot.Poll(bg))
		sent := f.Sent()[before:]
		mchk(t, len(sent) == 1, "%d answers", len(sent))
		sent[0].Text = html.UnescapeString(sent[0].Text)
		return sent[0]
	}
	say := func(ch int64, text string) telegram.Sent { f.Message(ch, "en", text); return ans() }
	tap := func(ch int64, m telegram.Sent, label string) telegram.Sent {
		i := slices.IndexFunc(m.Keyboard, func(r []telegram.Button) bool { return strings.HasPrefix(r[0].Text, label+" ·") })
		mchk(t, i >= 0, "no button %q", label)
		f.Tap(ch, m.MessageID, m.Keyboard[i][0].Data)
		return ans()
	}
	labels := func(m telegram.Sent) string {
		return joinMap(slices.DeleteFunc(slices.Clone(m.Keyboard), func(r []telegram.Button) bool { return r[0].Data == "" }), func(r []telegram.Button) string { return r[0].Text })
	}
	live := func() []links.Row {
		ls, err := h.Mod.Links.List(bg, access.All, links.Filter{})
		must(t, err)
		return ls
	}

	work, fam := h.Subscription("Work", 1), h.Subscription("Family", 1, 2)
	got, pick := say(5, "/link"), say(5, "Mom — iPhone")
	mchk(t, got.Text == "What should the new link be called? For example: Mom — iPhone." && len(got.Keyboard) == 0 && pick.Text == "Which subscription should “Mom — iPhone” serve?" && labels(pick) == "Family · 2 servers,Work · 1 server", "ask/pick")
	done := tap(5, pick, "Family")
	ls := live()
	ltok, ev := h.Token(ls[0].ID), h.Events("link.created")
	mchk(t, len(ls) == 1 && ls[0].Name == "Mom — iPhone" && ls[0].SubscriptionID == fam && ls[0].OwnerID == 1 && done.Edit && done.MessageID == pick.MessageID &&
		done.Text == "Link “Mom — iPhone” for Family is ready. Send this URL to the person, or open the link page for its QR code:\n\n<code>http://proxier.test/s/"+ltok+"</code>" &&
		done.ButtonText == "Open in Proxier" && done.ButtonURL == "http://proxier.test/links/"+itoa(ls[0].ID) && len(ev) == 1 && ev[0].Actor == "member:1" && ev[0].Payload["subscription"] == "Family", "done")
	has(t, h.Fetch("GET", "/s/"+ltok, "", "").Body.String(), "vless://")
	got = tap(5, say(5, "/link Mom — iPhone"), "Work")
	mchk(t, got.Text == "Another link has this name. Send another name." && len(got.Keyboard) == 0 && say(5, strings.Repeat("x", 81)).Text == "At most 80 characters. Send another name.", "bad names")
	got = say(5, "Mom — iPad")
	mchk(t, strings.HasPrefix(got.Text, "Link “Mom — iPad” for Work is ready.") && !got.Edit, "retry")
	p2 := say(5, "/link Phone")
	h.DeleteLink(live()[1].ID)
	must(t, h.Mod.Subs.Delete(bg, work, access.All, "member:1"))
	got = tap(5, p2, "Work")
	mchk(t, got.Text == "That subscription is no longer yours to use. Which subscription should “Phone” serve?" && labels(got) == "Family · 2 servers", "sub gone")
	tap(5, got, "Family")
	gView := access.PresetViewer.Grant().With(access.Subscriptions, access.LevelViewAll)
	anna := h.Join("anna", gView, "198.51.100.2:1")
	must(t, h.App.Auth.SetTelegramChat(bg, anna.Member, "6", "Chat"))
	mchk(t, len(live()) == 2 && say(6, "/link").Text == "There is no subscription you can add a link to.", "Phone/anna")
	h.SubscriptionOf(access.Who{Member: anna.Member, Grant: gView}, "Anna's")
	pick = say(6, "/link Phone2")
	mchk(t, labels(pick) == "Anna's · 0 servers", "anna pick")
	tap(6, pick, "Anna's")
	vera := h.Join("vera", access.PresetViewer.Grant().With(access.Subscriptions, access.LevelNone), "198.51.100.3:1")
	must(t, h.App.Auth.SetTelegramChat(bg, vera.Member, "7", "Chat"))
	mchk(t, len(live()) == 3 && slices.ContainsFunc(live(), func(r links.Row) bool { return r.OwnerID == anna.Member }) && say(7, "/link Phone3").Text == "Your access in Proxier doesn't allow this." && len(live()) == 3, "anna/vera")
}
func TestRealServersIntegration(t *testing.T) {
	t.Run("activation auto-add and retirement", func(t *testing.T) {
		h, mod := substest.WithServers(t)
		me, _ := mod.Subs.Create(bg, 1, "Me", "", "", "admin")
		fam, _ := mod.Subs.Create(bg, 1, "Family", "", "", "admin")
		s, _ := mod.Subs.Get(bg, me, access.All)
		_, err := mod.Subs.Update(bg, me, access.All, subs.Settings{Name: s.Name, Title: s.Title, Formats: s.Formats, DefaultFormat: s.DefaultFormat, UpdateHours: s.UpdateHours, HideStates: s.Hide.States, GraceMinutes: 30, AutoAdd: true}, "admin")
		must(t, err)
		id := h.Provisioned()
		mchk(t, h.Server(id).State == "active", "active")
		h.WaitFor("nl-1 in Me", func() bool { return memberNames(t, mod.Subs, me) == "nl-1" })
		en := i18n.WithLocalizer(bg, h.App.I18n.Localizer(i18n.EN, nil))
		resp, _, err := mod.Subs.Preview(en, me, access.All, "", false)
		chk(t, memberNames(t, mod.Subs, fam) == "" && err == nil && resp.Outcome == output.OK && len(resp.Lines) == 1 && strings.Contains(resp.Lines[0], "@nl-1.hosts.proxier.test:443") && strings.HasSuffix(resp.Lines[0], "#%F0%9F%87%B3%F0%9F%87%B1%20Netherlands%201"), "preview")
		must(t, mod.Subs.AddServers(bg, fam, access.All, []int64{id}, "admin"))
		has(t, h.Login.MustGet("/servers/"+itoa(id)), "Family, Me · links: 0")
		_, err = h.Mod.Retire.Retire(bg, id, "nl-1", true, "admin")
		must(t, err)
		h.Drain()
		h.WaitFor("nl-1 removed", func() bool { return memberNames(t, mod.Subs, fam) == "" && memberNames(t, mod.Subs, me) == "" })
		resp, _, err = mod.Subs.Preview(en, me, access.All, "", false)
		retired := len(slices.DeleteFunc(h.Events("subscription.servers_changed"), func(e events.Event) bool { return e.Payload["reason"] != "retired" }))
		chk(t, err == nil && resp.Outcome == output.StubEmpty && resp.Lines[0] == output.StubURI("⚠️ No servers yet") && h.Server(id).State == "retired" && retired == 2, "retired")
	})
	t.Run("fetch during rotation", func(t *testing.T) {
		h, mod := substest.WithServers(t)
		id := h.Provisioned()
		sub, _ := mod.Subs.Create(bg, 1, "Family", "", "", "admin")
		must(t, mod.Subs.AddServers(bg, sub, access.All, []int64{id}, "admin"))
		link, err := mod.Links.Create(bg, substest.Owner, links.New{Name: "Mom", SubscriptionID: sub, Lang: "en"}, "admin")
		must(t, err)
		tok, _ := mod.Links.Token(bg, link, access.All)
		before := fetchPub(t, h, tok)
		reached, release := h.VPS.Hold(remote.OpComposeUp)
		job, err := h.Mod.Deploy.Rotate(bg, id, "admin")
		must(t, err)
		<-reached
		chk(t, fetchPub(t, h, tok) == before, "mid-flight")
		release()
		h.Drain()
		j, err := h.App.Jobs.Job(bg, job)
		after := fetchPub(t, h, tok)
		chk(t, err == nil && j.State == jobs.Succeeded && after != before && strings.Split(after, "@")[0] != strings.Split(before, "@")[0], "rotation")
	})
	t.Run("real cut-off chain and retry", func(t *testing.T) {
		h, mod, _, alex, mom := cutOffSetup(t)
		creds := func() []string {
			ls := strings.Split(strings.TrimSpace(fetchPub(t, h, mom)), "\n")
			for i, l := range ls {
				ls[i], _, _ = strings.Cut(l, "@")
			}
			return ls
		}
		before := creds()
		_, err := mod.Links.CutOff(bg, alex, access.All, "admin")
		must(t, err)
		l, _ := mod.Links.Get(bg, alex, access.All)
		h.WaitFor("three rotations", func() bool { return cutOffStates(t, mod, alex) == "done,done,done" })
		h.Drain()
		rows, err := db.Select[struct {
			ID        int64
			CreatedBy string
		}](bg, h.App.DB.R, `SELECT id, created_by AS createdby FROM jobs WHERE type = 'servers.rotate' ORDER BY id`)
		must(t, err)
		ended := map[string]string{}
		for _, e := range append(h.Events("server.credentials_rotated"), h.Events("server.redeploy_failed")...) {
			ended["event:"+itoa(e.ID)] = e.Actor
		}
		chk(t, l.State == "disabled" && len(h.Events("server.credentials_rotated")) == 3, "disabled/3")
		for i := 1; i < len(rows); i++ {
			chk(t, ended[rows[i].CreatedBy] == "job:"+itoa(rows[i-1].ID), "chain %d", rows[i].ID)
		}
		for i, c := range creds() {
			chk(t, c != before[i], "cred %d", i+1)
		}
		h2, mod2, ids, alex2, _ := cutOffSetup(t)
		h2.Unreachable(h2.Server(ids[1]).IP, true)
		_, err = mod2.Links.CutOff(bg, alex2, access.All, "admin")
		must(t, err)
		h2.WaitFor("chain ends", func() bool { return cutOffStates(t, mod2, alex2) == "done,failed,done" })
		h2.Drain()
		c, _, _ := mod2.Links.LatestCutOff(bg, alex2)
		rot := func(id int64) bool {
			return slices.ContainsFunc(h2.Events("server.credentials_rotated"), func(e events.Event) bool { return e.Subject.ID == itoa(id) })
		}
		chk(t, c.Items[1].ServerID == ids[1] && c.Items[1].Error != "" && rot(ids[0]) && !rot(ids[1]) && rot(ids[2]), "failed/rotated")
		has(t, h2.Login.MustGet("/links/"+itoa(alex2)), "/links/"+itoa(alex2)+"/cutoff/2/retry")
		h2.Unreachable(h2.Server(ids[1]).IP, false)
		must(t, mod2.Links.RetryCutOff(bg, alex2, access.All, 2, "admin"))
		h2.WaitFor("retry", func() bool { return cutOffStates(t, mod2, alex2) == "done,done,done" })
	})
}
