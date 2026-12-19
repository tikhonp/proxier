// Package linkpage renders the browser setup page for a subscription link.
package linkpage

import (
	"bytes"
	_ "embed"
	"encoding/base64"
	"errors"
	"fmt"
	"slices"
	"strings"
	"text/template"

	"github.com/tikhonp/proxier/internal/modules/subscriptions/output"
	"github.com/tikhonp/proxier/internal/platform/i18n"
	"go.yaml.in/yaml/v3"
)

type (
	Platform string
	App      struct {
		Name string
		imp  *template.Template
	}
	importData struct{ URL, Title string }
	Download   struct {
		Label i18n.Message
		URL   string
	}
	Offer struct {
		App          *App
		Note, Manual i18n.Message
		Downloads    []Download
	}
	Shelf struct {
		Platform  Platform
		DeepLinks bool
		Offers    []Offer
	}
)

const IOS, Android, MacOS, Windows, Linux, TV Platform = "ios", "android", "macos", "windows", "linux", "tv"

var (
	platformList = []Platform{IOS, Android, MacOS, Windows, Linux, TV}
	platforms    = [][]string{
		{string(TV), "smart-tv", "smarttv", "tizen", "web0s", "webos", "googletv", "android tv", "bravia", "appletv", "; aft"},
		{string(IOS), "iphone", "ipad", "ipod"}, {string(Android), "android", "cros"},
		{string(Windows), "windows"}, {string(MacOS), "macintosh", "mac os x"}, {string(Linux), "linux", "x11"},
	}
	importFuncs = template.FuncMap{"esc": output.Escape, "b64": func(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }}
	//go:embed apps.yaml
	appsYAML []byte
	Shelves  = func() []Shelf {
		s, err := load(appsYAML)
		if err != nil {
			panic("linkpage: apps.yaml: " + err.Error())
		}
		return s
	}()
)

func PlatformOf(userAgent string) Platform {
	ua := strings.ToLower(userAgent)
	for _, p := range platforms {
		for _, pat := range p[1:] {
			if strings.Contains(ua, pat) {
				return Platform(p[0])
			}
		}
	}
	return Shelves[0].Platform
}
func (a *App) HasImport() bool { return a.imp != nil }
func (a *App) Import(url, title string) string {
	if a.imp == nil {
		return ""
	}
	var b strings.Builder
	if err := a.imp.Execute(&b, importData{url, title}); err != nil {
		panic(err)
	}
	return b.String()
}

func load(data []byte) ([]Shelf, error) {
	var f struct {
		Apps            map[string]struct{ Name, Import string }
		Labels, Manuals map[string]i18n.Message
		Platforms       []struct {
			Platform Platform
			Apps     []struct {
				App, Manual string
				Note        i18n.Message
				Downloads   []struct{ Label, URL string }
			}
		}
	}
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&f); err != nil {
		return nil, err
	}
	var errs []error
	check := func(bad bool, format string, a ...any) {
		if bad {
			errs = append(errs, fmt.Errorf(format, a...))
		}
	}
	whole := func(m i18n.Message) bool { return m.EN != "" && m.RU != "" }
	apps := make(map[string]*App, len(f.Apps))
	for id, a := range f.Apps {
		check(a.Name == "", "app %s: no name", id)
		app := &App{Name: a.Name}
		if a.Import != "" {
			t, err := template.New(id).Funcs(importFuncs).Option("missingkey=error").Parse(a.Import)
			if err == nil {
				err = t.Execute(new(strings.Builder), importData{"https://example.com/s/x", "x"})
			}
			check(err != nil, "app %s: import: %v", id, err)
			app.imp = t
		}
		apps[id] = app
	}
	for _, texts := range []map[string]i18n.Message{f.Labels, f.Manuals} {
		for k, m := range texts {
			check(!whole(m), "%s: needs both en and ru", k)
		}
	}
	seen, shelves := map[Platform]bool{}, make([]Shelf, 0, len(f.Platforms))
	for _, p := range f.Platforms {
		check(!slices.Contains(platformList, p.Platform), "platform %q: not one of %v", p.Platform, platformList)
		check(seen[p.Platform], "platform %s: twice", p.Platform)
		check(len(p.Apps) == 0, "platform %s: no apps", p.Platform)
		seen[p.Platform] = true
		sh := Shelf{Platform: p.Platform, DeepLinks: p.Platform != TV}
		for _, o := range p.Apps {
			where := string(p.Platform) + ", " + o.App
			app, ok := apps[o.App]
			check(!ok, "%s: no such app", where)
			check(o.Note != (i18n.Message{}) && !whole(o.Note), "%s: the note needs both en and ru", where)
			manual, ok := f.Manuals[o.Manual]
			check(!ok, "%s: manual %q: no such manual", where, o.Manual)
			check(len(o.Downloads) == 0, "%s: no downloads", where)
			offer := Offer{App: app, Note: o.Note, Manual: manual}
			for _, d := range o.Downloads {
				label, ok := f.Labels[d.Label]
				check(!ok, "%s: label %q: no such label", where, d.Label)
				check(!strings.HasPrefix(d.URL, "https://"), "%s: %q is not an https URL", where, d.URL)
				offer.Downloads = append(offer.Downloads, Download{label, d.URL})
			}
			sh.Offers = append(sh.Offers, offer)
		}
		shelves = append(shelves, sh)
	}
	for _, p := range platformList {
		check(!seen[p], "platform %s: missing", p)
	}
	return shelves, errors.Join(errs...)
}
