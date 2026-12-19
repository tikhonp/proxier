package seed_test

import (
	"context"
	"testing"

	"github.com/tikhonp/proxier/internal/modules/servers"
	"github.com/tikhonp/proxier/internal/modules/servers/seed"
	"github.com/tikhonp/proxier/internal/modules/servers/store"
	"github.com/tikhonp/proxier/internal/platform/db/dbtest"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/module"
	"github.com/tikhonp/proxier/internal/platform/sitetest"
)

func TestSeedBehavior(t *testing.T) {
	ctx := context.Background()
	s := sitetest.New(t, sitetest.Options{Modules: []module.Module{servers.New()}})
	q := s.App.DB.R

	list, err := store.ListTemplates(ctx, q)
	if err != nil || len(list) != 1 || list[0].Slug != "vless-xhttp" || list[0].Name != "VLESS XHTTP behind nginx" || list[0].DefaultVersion != 1 {
		t.Fatalf("first start: %+v %v", list, err)
	}
	vs, _ := store.ListVersions(ctx, q, list[0].ID)
	if len(vs) != 1 || vs[0].Number != 1 || vs[0].Notes != "Built-in VLESS XHTTP template" || vs[0].PublishedBy != "system" || vs[0].Warnings == "[]" {
		t.Fatalf("versions: %+v", vs)
	}
	if files, _ := store.VersionFiles(ctx, q, vs[0].ID); len(files) != len(seed.Files()) || string(files[".env"]) != string(seed.Files()[".env"]) {
		t.Errorf("stored %d of %d seed files", len(files), len(seed.Files()))
	}
	for _, typ := range []string{"template.created", "template.version_published", "template.default_version_changed"} {
		if l, _ := events.List(ctx, q, events.Filter{Type: typ}); len(l) != 1 || l[0].Actor != "system" {
			t.Errorf("%s: %+v", typ, l)
		}
	}

	sitetest.Must(t, s.App.Migrate(ctx))
	if list, _ = store.ListTemplates(ctx, q); len(list) != 1 {
		t.Fatalf("after restart: %d templates", len(list))
	}
	dbtest.MustExec(t, s.App.DB, `DELETE FROM servers_templates`)
	sitetest.Must(t, s.App.Migrate(ctx))
	if list, _ = store.ListTemplates(ctx, q); len(list) != 0 {
		t.Fatalf("after delete+restart: %d templates", len(list))
	}
	dbtest.MustExec(t, s.App.DB, `DELETE FROM servers_meta; INSERT INTO servers_templates (slug, name, created_at) VALUES ('mine', 'Mine', '2026-10-07T00:00:00.000Z')`)
	sitetest.Must(t, s.App.Migrate(ctx))
	if list, _ = store.ListTemplates(ctx, q); len(list) != 1 || list[0].Slug != "mine" {
		t.Errorf("over existing template: %+v", list)
	}
}
