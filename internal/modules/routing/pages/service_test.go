package pages_test

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/tikhonp/proxier/internal/modules/routing/routingtest"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/sitetest"
)

func bg() context.Context { return context.Background() }

func nfNames(from, to int) string {
	var b strings.Builder
	for i := from; i < to; i++ {
		fmt.Fprintf(&b, "nf-%d.com\n", i)
	}
	return b.String()
}

func TestRefreshAndRejectionOnServicePage(t *testing.T) {
	h := routingtest.New(t)
	h.Up.V2fly("netflix", nfNames(0, 212))
	id := h.Upstream("v2fly:netflix")
	h.List("Main", id)
	h.List("Parents", id)
	href := path("/routing/services", id)

	body := h.Login.MustGet(href)
	sitetest.MustContain(t, body, ">Refresh now<", `action="`+href+`/refresh"`, `data-key="r"`, `id="source-area"`, "Not refreshed yet", ">ok<")
	sitetest.MustNotContain(t, body, `hx-trigger="every 2s"`)

	loc := h.Login.MustRedirect(href+"/refresh", url.Values{}, href+"?refresh=*")
	sitetest.MustContain(t, h.Login.MustGet(loc), "Refresh queued · job #", `hx-get="`+href+`/source?polling=1"`, `hx-trigger="every 2s"`)
	src := h.Login.Get(href+"/source?polling=1", sitetest.HX)
	sitetest.MustContain(t, src.Body.String(), `hx-trigger="every 2s"`)
	if src.Header().Get("HX-Refresh") != "" {
		t.Error("the Source area stopped polling while queued")
	}

	h.Up.V2fly("netflix", nfNames(131, 214))
	h.StartJobs()
	h.Drain()
	src = h.Login.Get(href+"/source?polling=1", sitetest.HX)
	sitetest.MustNotContain(t, src.Body.String(), "hx-trigger")
	sitetest.MustContain(t, src.Body.String(), "Last check 2026-10-08 15:00 · fetched ok")
	if src.Header().Get("HX-Refresh") != "true" {
		t.Errorf("HX-Refresh = %q", src.Header().Get("HX-Refresh"))
	}

	body = h.Login.MustGet(href)
	sitetest.MustContain(t, body, "Today’s snapshot was held back", "It has 83 domains instead of 212: a 61 % drop, above the 50 % safety limit.",
		"Removed · 131", "Added · 2", "nf-0.com", "nf-212.com", "… 111 more", "Keep 212, dismiss this one", ">Accept anyway…<",
		"Accept 83 names for netflix?", "Targets of Main and Parents lose 131 names on their next sync.",
		"Routers keep the 212 domains until you decide.", ">waiting<", "/snapshots/")
	sitetest.MustNotContain(t, body, "Refresh queued")

	w, _, _ := h.Mod.Refresh.Waiting(bg(), id)
	snap := fmt.Sprintf("%s/snapshots/%d", href, w.ID)
	h.Login.MustRedirect(snap+"/dismiss", url.Values{}, href+"?dismissed=1")
	body = h.Login.MustGet(href + "?dismissed=1")
	sitetest.MustContain(t, body, "Dismissed. The next refresh checks again", ">ok<")
	sitetest.MustNotContain(t, body, "was held back")
	h.Login.MustRedirect(snap+"/accept", url.Values{}, href+"?gone=1")

	h.Up.V2fly("netflix", nfNames(131, 215))
	_, err := h.Mod.Refresh.Refresh(bg(), id, false, "admin")
	sitetest.Must(t, err)
	w, _, _ = h.Mod.Refresh.Waiting(bg(), id)
	h.Login.MustRedirect(fmt.Sprintf("%s/snapshots/%d/accept", href, w.ID), url.Values{}, href+"?accepted=1")
	sitetest.MustContain(t, h.Login.MustGet(href+"?accepted=1"), "netflix now has 84 domains: accepted anyway.")
	if acc, _ := h.Mod.Services.Accepted(bg(), id); acc.Count() != 84 || acc.ForcedBy != events.MemberActor(1) {
		t.Errorf("accepted: %d %q", acc.Count(), acc.ForcedBy)
	}

	h.Up.Fail("/v2fly/data/netflix", http.StatusNotFound)
	_, _ = h.Mod.Refresh.Refresh(bg(), id, false, "admin")
	sitetest.MustContain(t, h.Login.MustGet(href), "Failing · 1 failure in a row · v2fly has no list", ">failing<")
	c := path("/routing/services", h.Custom("mine", "example.com"))
	sitetest.MustNotContain(t, h.Login.MustGet(c), ">Refresh now<")
	sitetest.ExpectCode(t, h.Login.Post(c+"/refresh", url.Values{}), 404)
}
