package migrations_test

import (
	"context"
	"testing"

	"github.com/tikhonp/proxier/internal/modules/routing/migrations"
	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/db/dbtest"
)

const (
	now            = "2026-10-08T00:00:00.000Z"
	insertService  = `INSERT INTO routing_services (id, tag, source, selector, created_at, owner_id) VALUES (?1, ?2, ?3, ?4, '` + now + `', CASE ?3 WHEN 'custom' THEN 1 ELSE 0 END)`
	insertSnapshot = `INSERT INTO routing_snapshots (service_id, status, suffix_count, exact_count, hash, reason, fetched_at, accepted_at) VALUES (?, ?, 0, 0, 'h', ?, '` + now + `', ?)`
)

var src = dbtest.Source("routing", migrations.FS)

func open(t *testing.T) *db.DB {
	t.Helper()
	d := dbtest.Open(t, src)
	dbtest.MustExec(t, d, insertService, 1, "anthropic", "v2fly", "v2fly:anthropic")
	return d
}

func TestRoutingMigrationsRoundTripAndBackfill(t *testing.T) {
	ctx, d := context.Background(), dbtest.OpenEmpty(t)
	if err := db.MigrateUp(ctx, d, dbtest.Discard, dbtest.Platform, src); err != nil {
		t.Fatal(err)
	}
	check := func(want int, q string, args ...any) {
		t.Helper()
		if got := dbtest.Count(t, d, q, args...); got != want {
			t.Fatalf("%s = %d, want %d", q, got, want)
		}
	}
	const routingTables = `SELECT count(*) FROM sqlite_master WHERE type = 'table' AND name LIKE 'routing\_%' ESCAPE '\' AND name <> 'routing_goose_db_version'`
	check(21, routingTables)
	check(1, `SELECT count(*) FROM routing_lists WHERE name = 'Main' AND is_default = 1`)
	check(4, `SELECT count(*) FROM routing_catalog_sources`)
	check(7, `SELECT count(*) FROM sqlite_master m, pragma_table_info(m.name) p WHERE m.type = 'table' AND p.name = 'owner_id'`)
	for _, q := range []string{
		`SELECT count(*) FROM sqlite_master WHERE name = 'routing_shadowrocket_agent_sessions'`,
		`SELECT count(*) FROM sqlite_master m, pragma_table_info(m.name) p WHERE m.type = 'table' AND p.name = 'owner_id'`,
		`SELECT count(*) FROM pragma_table_info('routing_imports') WHERE name = 'list_failures'`,
		routingTables,
	} {
		if err := db.MigrateDown(ctx, d, dbtest.Discard, src); err != nil {
			t.Fatal(err)
		}
		check(0, q)
	}
	if err := db.MigrateUp(ctx, d, dbtest.Discard, dbtest.Platform, src); err != nil {
		t.Fatal(err)
	}
	check(21, routingTables)

	// Pre-member rows backfill to member 1 (custom/lists/configs) and 0 (upstream).
	dbtest.MustExec(t, d, insertService, 1, "anthropic", "v2fly", "v2fly:anthropic")
	dbtest.DownTo(t, d, src, 2)
	dbtest.MustExec(t, d, `INSERT INTO routing_services (id, tag, source, selector, created_at) VALUES (2, 'mine', 'custom', '', ?)`, now)
	dbtest.MustExec(t, d, `INSERT INTO routing_shadowrocket (name, list_id, token, token_lookup, created_at) VALUES ('phone', 1, X'00', X'01', ?)`, now)
	if err := db.MigrateUp(ctx, d, dbtest.Discard, src); err != nil {
		t.Fatal(err)
	}
	check(0, `SELECT owner_id FROM routing_services WHERE tag = 'anthropic'`)
	check(1, `SELECT owner_id FROM routing_services WHERE tag = 'mine'`)
	check(2, `SELECT (SELECT count(*) FROM routing_lists WHERE owner_id = 1) + (SELECT count(*) FROM routing_shadowrocket WHERE owner_id = 1)`)
}

func TestTableChecksAndCascades(t *testing.T) {
	d := open(t)
	dbtest.MustFail(t, d, "second default list", `INSERT INTO routing_lists (name, is_default, created_at) VALUES ('Parents', 1, ?)`, now)
	dbtest.MustExec(t, d, `INSERT INTO routing_lists (id, name, is_default, created_at) VALUES (2, 'Parents', 0, ?)`, now)
	dbtest.MustExec(t, d, insertSnapshot, 1, "accepted", "", now)
	dbtest.MustExec(t, d, insertSnapshot, 1, "superseded", "", now)
	dbtest.MustExec(t, d, insertSnapshot, 1, "rejected", "shrink", nil)
	for _, tc := range []struct {
		what, q string
		args    []any
	}{
		{"second accepted", insertSnapshot, []any{1, "accepted", "", now}},
		{"rejected no reason", insertSnapshot, []any{1, "rejected", "", nil}},
		{"rejected accepted_at", insertSnapshot, []any{1, "rejected", "shrink", now}},
		{"superseded no accepted_at", insertSnapshot, []any{1, "superseded", "", nil}},
		{"dismiss accepted", `UPDATE routing_snapshots SET dismissed_at = ? WHERE status = 'accepted'`, []any{now}},
		{"duplicate tag", insertService, []any{2, "anthropic", "iplist", "iplist:anthropic"}},
		{"custom with selector", insertService, []any{2, "mine", "custom", "v2fly:mine"}},
		{"upstream no selector", insertService, []any{2, "mine", "v2fly", ""}},
		{"unknown source", insertService, []any{2, "mine", "git", "git:mine"}},
		{"custom no owner", `INSERT INTO routing_services (id, tag, source, selector, created_at, owner_id) VALUES (2, 'mine', 'custom', '', ?, 0)`, []any{now}},
		{"upstream with owner", `INSERT INTO routing_services (id, tag, source, selector, created_at, owner_id) VALUES (2, 'yt', 'v2fly', 'v2fly:yt', ?, 3)`, []any{now}},
		{"shared given owner", `UPDATE routing_services SET owner_id = 2 WHERE id = 1`, nil},
		{"list owner 0", `INSERT INTO routing_lists (name, created_at, owner_id) VALUES ('X', ?, 0)`, []any{now}},
	} {
		dbtest.MustFail(t, d, tc.what, tc.q, tc.args...)
	}
	dbtest.MustExec(t, d, `UPDATE routing_snapshots SET dismissed_at = ? WHERE status = 'rejected'`, now)
	dbtest.MustExec(t, d, `INSERT INTO routing_services (id, tag, source, selector, created_at, owner_id) VALUES (2, 'mine', 'custom', '', ?, 2)`, now)
	dbtest.MustExec(t, d, `UPDATE routing_services SET owner_id = 3 WHERE id = 2`)
	dbtest.MustFail(t, d, "custom losing owner", `UPDATE routing_services SET owner_id = 0 WHERE id = 2`)
	for _, tbl := range []string{"routing_lists", "routing_routers", "routing_shadowrocket", "routing_imports", "routing_discovery_runs"} {
		if dbtest.Count(t, d, `SELECT count(*) FROM sqlite_master WHERE name = ? AND sql LIKE '%owner_id INTEGER NOT NULL DEFAULT 1 CHECK (owner_id > 0)%'`, tbl) != 1 {
			t.Errorf("%s missing owner check", tbl)
		}
	}

	// Agent sessions + foreign keys/cascades.
	dbtest.MustExec(t, d, `INSERT INTO routing_shadowrocket (id, name, list_id, token, token_lookup, created_at) VALUES (1, 'phone', 1, X'00', X'01', ?)`, now)
	const ins = `INSERT INTO routing_shadowrocket_agent_sessions (config_id, token_lookup, problem, agent, opened_at, expires_at) VALUES (1, ?, 'fix', ?, ?, ?)`
	dbtest.MustExec(t, d, ins, []byte{1}, "claude-code", now, now)
	dbtest.MustFail(t, d, "second open session", ins, []byte{2}, "codex", now, now)
	dbtest.MustFail(t, d, "closed without reason", `UPDATE routing_shadowrocket_agent_sessions SET closed_at = ?`, now)
	dbtest.MustFail(t, d, "unknown reason", `UPDATE routing_shadowrocket_agent_sessions SET closed_at = ?, close_reason = 'published'`, now)
	dbtest.MustExec(t, d, `UPDATE routing_shadowrocket_agent_sessions SET closed_at = ?, close_reason = 'replaced'`, now)
	dbtest.MustFail(t, d, "unknown agent", ins, []byte{2}, "copilot", now, now)
	dbtest.MustExec(t, d, ins, []byte{2}, "codex", now, now)
	dbtest.MustExec(t, d, `DELETE FROM routing_shadowrocket WHERE id = 1`)
	dbtest.MustExec(t, d, `INSERT INTO routing_custom_domains (service_id, domain, exact) VALUES (2, 'example.com', 0)`)
	dbtest.MustExec(t, d, insertSnapshot, 2, "accepted", "", now)
	dbtest.MustExec(t, d, `INSERT INTO routing_list_services (list_id, service_id, position, added_at) VALUES (1, 1, 1, ?), (1, 2, 2, ?), (2, 1, 1, ?)`, now, now, now)
	dbtest.MustFail(t, d, "delete listed service", `DELETE FROM routing_services WHERE id = 1`)
	dbtest.MustExec(t, d, `DELETE FROM routing_lists WHERE id = 2`)
	dbtest.MustExec(t, d, `DELETE FROM routing_list_services WHERE service_id = 2`)
	dbtest.MustExec(t, d, `DELETE FROM routing_services WHERE id = 2`)
	if n := dbtest.Count(t, d, `SELECT (SELECT count(*) FROM routing_shadowrocket_agent_sessions)+(SELECT count(*) FROM routing_list_services WHERE list_id=2)+(SELECT count(*) FROM routing_snapshots WHERE service_id=2)+(SELECT count(*) FROM routing_custom_domains WHERE service_id=2)`); n != 0 {
		t.Fatalf("orphaned rows: %d", n)
	}
}
