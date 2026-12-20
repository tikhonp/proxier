package seed_test

import (
	"context"
	"testing"

	"github.com/tikhonp/proxier/internal/modules/servers"
	"github.com/tikhonp/proxier/internal/modules/servers/seed"
	"github.com/tikhonp/proxier/internal/platform/db/dbtest"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/module"
	"github.com/tikhonp/proxier/internal/platform/sitetest"
)

func TestSeedBehavior(t *testing.T) {
	ctx, mod := context.Background(), servers.New()
	s := sitetest.New(t, sitetest.Options{Modules: []module.Module{mod}})
	list, err := mod.Templates.List(ctx, true)
	if err != nil || len(list) != 1 || list[0].Slug != "vless-xhttp" || list[0].Name != "VLESS XHTTP behind nginx" || list[0].DefaultVersion != 1 {
		t.Fatalf("first start: %+v %v", list, err)
	}
	v, err := mod.Templates.Version(ctx, list[0].ID, 1)
	if err != nil || v.Notes != "Built-in VLESS XHTTP template" || v.PublishedBy != "system" || len(v.Warnings) == 0 ||
		len(v.Files) != len(seed.Files()) || string(v.Files[".env"]) != string(seed.Files()[".env"]) {
		t.Fatalf("version 1: %+v %v", v, err)
	}
	for _, typ := range []string{"template.created", "template.version_published", "template.default_version_changed"} {
		if l, _ := events.List(ctx, s.App.DB.R, events.Filter{Type: typ}); len(l) != 1 || l[0].Actor != "system" {
			t.Errorf("%s: %+v", typ, l)
		}
	}
	sitetest.Must(t, s.App.Migrate(ctx))
	if list, _ = mod.Templates.List(ctx, true); len(list) != 1 {
		t.Fatalf("after restart: %d", len(list))
	}
	dbtest.MustExec(t, s.App.DB, `DELETE FROM servers_templates`)
	sitetest.Must(t, s.App.Migrate(ctx))
	if list, _ = mod.Templates.List(ctx, true); len(list) != 0 {
		t.Fatalf("after delete+restart: %d", len(list))
	}
	dbtest.MustExec(t, s.App.DB, `DELETE FROM servers_meta; INSERT INTO servers_templates (slug, name, created_at) VALUES ('mine', 'Mine', '2026-10-07T00:00:00.000Z')`)
	sitetest.Must(t, s.App.Migrate(ctx))
	if list, _ = mod.Templates.List(ctx, true); len(list) != 1 || list[0].Slug != "mine" {
		t.Errorf("over existing: %+v", list)
	}
}
