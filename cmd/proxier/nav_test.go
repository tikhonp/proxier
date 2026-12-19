package main

import (
	"regexp"
	"testing"

	"github.com/tikhonp/proxier/internal/platform/sitetest"
)

var sidebarLink = regexp.MustCompile(`<a href="([^"]+)" data-goto="([^"]*)"`)

func TestEverySidebarPageHasItsOwnGoKey(t *testing.T) {
	s := sitetest.New(t, sitetest.Options{Modules: modules()})
	side := sitetest.Between(s.SignIn("").MustGet("/"), `<nav class="side pc-side"`, "</nav>")
	if side == "" {
		t.Fatal("no sidebar on the dashboard")
	}
	links := sidebarLink.FindAllStringSubmatch(side, -1)
	if len(links) < 15 {
		t.Fatalf("the sidebar has %d pages, want >= 15", len(links))
	}
	taken := map[string]string{}
	for _, l := range links {
		href, key := l[1], l[2]
		switch {
		case key == "":
			t.Errorf("%s has no g letter", href)
		case key == "g":
			t.Errorf("%s takes g, which is top of the list", href)
		case taken[key] != "":
			t.Errorf("%s and %s both take g %s", taken[key], href, key)
		default:
			taken[key] = href
		}
	}
}
