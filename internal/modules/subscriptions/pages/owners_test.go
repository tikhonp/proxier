package pages_test

import (
	"net/http"
	"net/url"
	"strconv"
	"testing"

	"github.com/jmoiron/sqlx"
	"github.com/tikhonp/proxier/internal/modules/subscriptions/substest"
	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/sitetest"
)

var ownSubs = access.Grant{}.With(access.Subscriptions, access.LevelOwn)

func TestOwnershipScopesPermissionsAndHandover(t *testing.T) {
	t.Run("own sees only own", func(t *testing.T) {
		h := substest.New(t)
		anna, bob := h.Site.Join("anna", ownSubs, ""), h.Site.Join("bob", ownSubs, "")
		annaW, bobW := access.Who{Member: anna.Member, Grant: ownSubs}, access.Who{Member: bob.Member, Grant: ownSubs}
		annaSub, bobSub := h.SubscriptionOf(annaW, "Anna home", 1), h.SubscriptionOf(bobW, "Bob home", 2)
		annaLink, _ := h.LinkOf(annaW, annaSub, "Anna phone")
		bobLink, _ := h.LinkOf(bobW, bobSub, "Bob phone")

		sitetest.MustContain(t, anna.MustGet("/subscriptions"), ">Anna home<")
		sitetest.MustNotContain(t, anna.MustGet("/subscriptions"), "Bob home")
		sitetest.MustContain(t, anna.MustGet("/links"), ">Anna phone<")
		sitetest.MustNotContain(t, anna.MustGet("/links"), "Bob phone")
		for _, p := range []string{linkPath(bobLink), linkPath(bobLink) + "/edit", linkPath(bobLink) + "/url", subPath(bobSub), subPath(bobSub) + "/delete"} {
			sitetest.ExpectCode(t, anna.Get(p), http.StatusNotFound)
		}
		anna.MustPost(linkPath(bobLink)+"/disable", nil, http.StatusNotFound)
		sitetest.ExpectCode(t, bob.Get(linkPath(annaLink)), http.StatusNotFound)
		bl, _ := h.Mod.Links.Get(t.Context(), bobLink, access.All)
		substest.MustCheck(t, bl.State == "active", "bob link mutated")
		hits, err := h.Mod.Search(t.Context(), annaW, "home", 10)
		substest.Check(t, err == nil && len(hits) == 1 && hits[0].Label == "Anna home", "search: %+v %v", hits, err)
		sitetest.MustContain(t, anna.MustGet("/links/new"), ">Anna home ·")
		sitetest.MustNotContain(t, anna.MustGet("/links/new"), "Bob home")
		anna.Post("/links", url.Values{"name": {"Sneaky"}, "subscription": {strconv.FormatInt(bobSub, 10)}, "expiry_mode": {"never"}, "language": {"en"}})
		substest.Check(t, len(h.Events("link.created")) == 2, "created link in other member's sub")
	})

	t.Run("view_all and cutoff servers:manage", func(t *testing.T) {
		h := substest.New(t)
		viewer := h.Site.Join("vera", access.PresetViewer.Grant(), "")
		sub := h.Subscription("Family", 1)
		link, _ := h.Link(sub, "Mom")
		controls := []string{`data-action="links.disable"`, `data-action="links.delete"`, `data-action="links.edit"`, `data-action="links.change"`, `data-action="links.expiry"`, `href="` + linkPath(link) + `/alerts"`}
		sitetest.MustContain(t, viewer.MustGet(linkPath(link)), "owner "+sitetest.Username)
		sitetest.MustNotContain(t, viewer.MustGet(linkPath(link)), controls...)
		sitetest.MustContain(t, h.Login.MustGet(linkPath(link)), controls...)
		sitetest.MustNotContain(t, viewer.MustGet(subPath(sub)), `action="`+subPath(sub)+`"`)
		for _, p := range []string{linkPath(link) + "/disable", linkPath(link) + "/delete", subPath(sub) + "/delete"} {
			viewer.MustPost(p, nil, http.StatusForbidden)
		}
		for _, p := range []string{linkPath(link) + "/edit", linkPath(link) + "/alerts", subPath(sub) + "/delete"} {
			sitetest.ExpectCode(t, viewer.Get(p), http.StatusForbidden)
		}
		substest.Check(t, len(h.Events("link.disabled"))+len(h.Events("link.deleted"))+len(h.Events("subscription.deleted")) == 0, "forbidden action mutated")
		w := access.Who{Member: viewer.Member, Grant: access.PresetViewer.Grant()}
		own, _ := h.LinkOf(w, h.SubscriptionOf(w, "Vera", 1), "Vera phone")
		viewer.MustRedirect(linkPath(own)+"/disable", nil, linkPath(own))

		g := access.Grant{}.With(access.Subscriptions, access.LevelManageAll).With(access.Servers, access.LevelView)
		m := h.Site.Join("max", g, "")
		mw := access.Who{Member: m.Member, Grant: g}
		ml, _ := h.LinkOf(mw, h.SubscriptionOf(mw, "Max", 1), "Max phone")
		sitetest.MustNotContain(t, m.MustGet(linkPath(ml)), `data-action="cutoff.action"`)
		sitetest.MustContain(t, h.Login.MustGet(linkPath(ml)), `data-action="cutoff.action"`)
		sitetest.ExpectCode(t, m.Get(linkPath(ml)+"/cutoff"), http.StatusForbidden)
		m.MustPost(linkPath(ml)+"/cutoff", nil, http.StatusForbidden)
		substest.Check(t, len(h.Events("link.cut_off")) == 0, "cutoff ran without servers:manage")
		m.MustRedirect(linkPath(ml)+"/disable", nil, linkPath(ml))
	})

	t.Run("removed member handover", func(t *testing.T) {
		h := substest.New(t)
		h.Site.Join("anna", ownSubs, "")
		annaW := access.Who{Member: 2, Grant: ownSubs}
		sub := h.SubscriptionOf(annaW, "Anna home", 1)
		link, token := h.LinkOf(annaW, sub, "Anna phone")
		owner := func(s events.Subject) int64 {
			id, ok, err := h.Mod.Owner(t.Context(), s)
			substest.MustCheck(t, err == nil && ok, "owner(%s): %v %v", s, ok, err)
			return id
		}
		ls, ss := events.IntSubject("link", link), events.IntSubject("subscription", sub)
		substest.MustCheck(t, owner(ls) == 2 && owner(ss) == 2, "initial owner")
		_, hasSrv, _ := h.Mod.Owner(t.Context(), events.IntSubject("server", 1))
		substest.Check(t, !hasSrv, "server had owner")
		_, err := h.App.Auth.RemoveMember(t.Context(), 1, 2)
		sitetest.Must(t, err)
		removed := h.Events("member.removed")
		var handover events.Subscriber
		for _, s := range h.Mod.Subscribers() {
			if s.Name == "subscriptions.handover" {
				handover = s
			}
		}
		for range 2 {
			sitetest.Must(t, h.App.DB.Write(t.Context(), func(tx *sqlx.Tx) error { return handover.Handle(t.Context(), tx, removed[0]) }))
		}
		ev := h.Events("subscription.handed_over")
		substest.MustCheck(t, len(ev) == 1 && ev[0].Payload["from"] == "anna" && ev[0].Payload["to"] == sitetest.Username &&
			events.Int(ev[0].Payload, "subscriptions") == 1 && events.Int(ev[0].Payload, "links") == 1 && ev[0].Subject.String() == "member:2", "handed_over: %+v", ev)
		s, _ := h.Mod.Subs.Get(t.Context(), sub, access.Owner(1))
		l, err := h.Mod.Links.Get(t.Context(), link, access.Owner(1))
		substest.Check(t, s.OwnerID == 1 && err == nil && l.OwnerID == 1 && owner(ss) == 1 && owner(ls) == 1, "not handed over")
		rec := h.Fetch("GET", "/s/"+token, "", "Happ/1.0")
		sitetest.ExpectCode(t, rec, http.StatusOK)
		sitetest.MustContain(t, rec.Body.String(), "vless://")
		sitetest.MustContain(t, h.Login.MustGet("/activity"), `class="text">anna</a>  to `+sitetest.Username)
	})
}
