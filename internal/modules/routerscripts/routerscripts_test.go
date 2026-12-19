package routerscripts_test

import (
	"context"
	"encoding/json"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/jmoiron/sqlx"
	"github.com/tikhonp/proxier/internal/modules/routerscripts"
	"github.com/tikhonp/proxier/internal/modules/routerscripts/generations"
	"github.com/tikhonp/proxier/internal/modules/routerscripts/params/paramstest"
	"github.com/tikhonp/proxier/internal/modules/routerscripts/rscriptstest"
	"github.com/tikhonp/proxier/internal/platform/auth"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/i18n"
	"github.com/tikhonp/proxier/internal/platform/notify"
	"github.com/tikhonp/proxier/internal/platform/sitetest"
)

func TestModuleIsWired(t *testing.T) {
	h := rscriptstest.New(t)
	app := h.App
	if _, ok := app.Module("routerscripts"); !ok {
		t.Fatal("module not registered")
	}
	n := 0
	for _, e := range app.Events.Types() {
		if e.Module != "routerscripts" {
			continue
		}
		n++
		if !app.I18n.Has("event." + e.Name) {
			t.Errorf("%s has no event.%s", e.Name, e.Name)
		}
		if e.Notify || e.NotifyIf != nil {
			emoji, documented := map[string]string{"routerscript.fetched": "📥", "routerscript.agent_session_opened": "🤖"}[e.Name]
			if !documented || !app.I18n.Has("notify."+e.Name) || !app.I18n.Has("notify."+e.Name+".body") || e.Emoji != emoji {
				t.Errorf("%s notifies without documented texts/emoji: %+v", e.Name, e)
			}
		}
	}
	if n != len(routerscripts.Events) || n != 15 {
		t.Errorf("%d events declared, module has %d", n, len(routerscripts.Events))
	}
	sitetest.AssertJobStepTitles(t, app.I18n, h.Mod.JobTypes())

	if nav := h.Mod.Nav(); len(nav) != 1 || nav[0].Group != "routerscripts" || nav[0].Href != "/router-scripts" || nav[0].Order != 10 || nav[0].GoKey != "p" {
		t.Errorf("nav: %+v", nav)
	}
	sitetest.MustContain(t, h.Login.MustGet("/"), `href="/router-scripts"`, "Router scripts")

	ctx := i18n.WithLocalizer(context.Background(), app.I18n.Localizer(i18n.EN, nil))
	id := h.Script("fresh-router", paramstest.WithEnd(paramstest.Today()))
	h.Exec(`UPDATE rscripts_scripts SET slug = 'fr-boot' WHERE id = ?`, id)
	if got, err := h.Mod.NameSubjects(ctx, "router_script", []string{strconv.FormatInt(id, 10), "99", "x"}); err != nil || len(got) != 1 || got["1"].Label != "fresh-router" || got["1"].Href != "/router-scripts/1" {
		t.Errorf("subjects: %+v %v", got, err)
	}
	for _, q := range []string{"FRESH", "fr-boot", ""} {
		if hits, err := h.Mod.Search(ctx, sitetest.Owner, q, 10); err != nil || len(hits) != 2 || hits[0].Label != "fresh-router" || hits[0].Meta != "router script · v1 · 0 generations" ||
			hits[1].Label != "Generate for a new router · fresh-router" || hits[1].Href != "/router-scripts/1/generate" {
			t.Errorf("search %q: %+v %v", q, hits, err)
		}
	}
	if hits, _ := h.Mod.Search(ctx, sitetest.Owner, "zzz", 10); len(hits) != 0 {
		t.Errorf("unexpected search hits: %+v", hits)
	}
	sitetest.Must(t, h.Mod.Scripts.Archive(ctx, id, true, "admin"))
	if hits, _ := h.Mod.Search(ctx, sitetest.Owner, "fresh", 10); len(hits) != 0 {
		t.Errorf("archived script in search: %+v", hits)
	}
	sitetest.MustContain(t, h.Login.MustGet("/activity?subject=router_script:1"), `href="/router-scripts/1"`)
}

type stubChannel struct{}

func (stubChannel) Name() string                                       { return "stub" }
func (stubChannel) Configured(context.Context) (bool, error)           { return true, nil }
func (stubChannel) Address(auth.Member) string                         { return "addr" }
func (stubChannel) Send(context.Context, string, notify.Message) error { return nil }

func TestFetchedNotificationText(t *testing.T) {
	h := rscriptstest.New(t)
	h.App.Notify.AddChannel(stubChannel{})
	ctx := context.Background()
	gid := h.Generate(h.Script("fresh-router", paramstest.Annotated()), "Dacha", func(f *generations.Form) { f.Router.Mode, f.Link.Mode = generations.RouterNone, generations.LinkType })

	for _, c := range []struct {
		lang            i18n.Lang
		ua, title, body string
	}{
		{i18n.EN, "Mikrotik/7.24.5 Fetch", "Dacha · fresh-router v1 was fetched from 198.51.100.4", "Mikrotik/7.24.5 Fetch. Its fetch URL is used up."},
		{i18n.EN, "", "Dacha · fresh-router v1 was fetched from 198.51.100.4", "Its fetch URL is used up."},
		{i18n.RU, "Mikrotik/7.24.5 Fetch", "Dacha · fresh-router v1: файл скачан с 198.51.100.4", "Mikrotik/7.24.5 Fetch. Ссылка для скачивания больше не работает."},
		{i18n.RU, "", "Dacha · fresh-router v1: файл скачан с 198.51.100.4", "Ссылка для скачивания больше не работает."},
	} {
		sitetest.Must(t, h.App.Auth.SetLanguage(ctx, 1, c.lang))
		ev := events.Event{Module: "routerscripts", Type: "routerscript.fetched", Subject: generations.Subject(gid), Actor: "system", Payload: map[string]any{"ip": "198.51.100.4", "user_agent": c.ua}}
		sitetest.Must(t, h.App.DB.Write(ctx, func(tx *sqlx.Tx) error {
			var err error
			if ev.ID, err = h.App.Events.Record(ctx, tx, ev); err != nil {
				return err
			}
			return h.App.Notify.Subscriber().Handle(ctx, tx, ev)
		}))
		var raw string
		sitetest.Must(t, h.App.DB.R.Get(&raw, `SELECT message FROM notifications WHERE event_id = ?`, ev.ID))
		var msg notify.Message
		sitetest.Must(t, json.Unmarshal([]byte(raw), &msg))
		if msg.Title != c.title || msg.Body != c.body || msg.Emoji != "📥" {
			t.Errorf("%s %q: %+v", c.lang, c.ua, msg)
		}
	}
}

func TestEveryUsedMessageKeyExistsAndImportsOnlyPorts(t *testing.T) {
	h := rscriptstest.New(t)
	re := regexp.MustCompile(`"((?:rscripts|scripts|params|generations)\.[a-z0-9_.]*[a-z0-9_])"`)
	sitetest.AssertUsedMessageKeys(t, h.App.I18n, ".", re, func(k string) bool { return strings.HasSuffix(k, "_") })
	const mods = "github.com/tikhonp/proxier/internal/modules/"
	sitetest.AssertImportsOnly(t, ".", mods, []string{
		mods + "routerscripts", mods + "routerscripts/agent", mods + "routerscripts/generations",
		mods + "routerscripts/migrations", mods + "routerscripts/pages", mods + "routerscripts/params",
		mods + "routerscripts/scripts", mods + "routerscripts/store", mods + "subscriptions", mods + "routing",
	}, []string{"rscriptstest"}, 12)
}
