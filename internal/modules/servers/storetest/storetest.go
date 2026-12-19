// Package storetest gives the module's tests a migrated database with the
// module's event types declared. Only tests import it.
package storetest

import (
	"bytes"
	"context"
	"log/slog"
	"strconv"
	"testing"

	"github.com/tikhonp/proxier/internal/modules/servers"
	"github.com/tikhonp/proxier/internal/modules/servers/conf"
	"github.com/tikhonp/proxier/internal/modules/servers/migrations"
	"github.com/tikhonp/proxier/internal/modules/servers/store"
	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/db/dbtest"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/settings"
	"github.com/tikhonp/proxier/internal/platform/vault"
)

// Source is the module's migration source.
var Source = dbtest.Source("servers", migrations.FS)

// Env is a migrated database with the event catalog, vault and settings.
type Env struct {
	T        *testing.T
	DB       *db.DB
	Events   *events.Catalog
	Store    *store.Store
	Log      *slog.Logger
	Vault    *vault.Vault
	Settings *settings.Store
}

// New opens a database with the platform's and the module's tables.
func New(t *testing.T) *Env {
	t.Helper()
	d := dbtest.Open(t, Source)
	ev := events.NewCatalog()
	if err := ev.Declare(append(append([]events.Type(nil), servers.Events...), settings.ChangedEvent)...); err != nil {
		t.Fatal(err)
	}
	v, err := vault.New(bytes.Repeat([]byte{4}, vault.KeySize))
	if err != nil {
		t.Fatal(err)
	}
	st := settings.New(d, v, ev)
	general := settings.Section{Name: "general", Module: "platform", Fields: []settings.Field{{Key: "general.time_zone", Kind: settings.String, Default: "UTC", MaxLen: 64}}}
	if err := st.Register(general, conf.Section); err != nil {
		t.Fatal(err)
	}
	return &Env{T: t, DB: d, Events: ev, Store: store.New(d, ev), Log: dbtest.Discard, Vault: v, Settings: st}
}

// Recorded lists the events of a type, newest first.
func (e *Env) Recorded(typ string) []events.Event {
	e.T.Helper()
	l, err := events.List(context.Background(), e.DB.R, events.Filter{Type: typ, Limit: 100})
	if err != nil {
		e.T.Fatal(err)
	}
	return l
}

// AddServer inserts a server in state (active starts with health unknown) in NL.
func (e *Env) AddServer(name, state string) int64 {
	e.T.Helper()
	dbtest.MustExec(e.T, e.DB, `INSERT OR IGNORE INTO servers_templates (id, slug, name, default_version, created_at) VALUES (1, 'tpl', 'Template', 1, '2026-10-01T00:00:00.000Z')`)
	n := dbtest.Count(e.T, e.DB, `SELECT count(*) FROM servers_servers`) + 1
	var health any
	if state == "active" {
		health = "unknown"
	}
	res, err := e.DB.W.Exec(`INSERT INTO servers_servers (country, number, name, ip, management_hostname, proxy_hostname, state, health,
			health_since, template_id, template_version, created_at, activated_at)
		VALUES ('NL', ?, ?, ?, ?, ?, ?, ?, '2026-10-01T00:00:00.000Z', 1, 1, '2026-10-01T00:00:00.000Z', '2026-10-01T00:00:00.000Z')`,
		n, name, "203.0.113."+strconv.Itoa(n), name+".example.test", name+".example.test", state, health)
	if err != nil {
		e.T.Fatal(err)
	}
	id, _ := res.LastInsertId()
	return id
}
