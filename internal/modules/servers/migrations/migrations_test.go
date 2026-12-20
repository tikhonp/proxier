package migrations_test

import (
	"context"
	"encoding/json"
	"io/fs"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/tikhonp/proxier/internal/modules/servers/migrations"
	"github.com/tikhonp/proxier/internal/modules/servers/store"
	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/db/dbtest"
)

const (
	now    = "2026-10-07T00:00:00.000Z"
	insSrv = `INSERT INTO servers_servers (country, number, name, ip, management_hostname, proxy_hostname, state, template_id, template_version, health, health_since, created_at) VALUES ('NL', ?, ?, ?, 'h', 'h', ?, 1, 1, ?, ?, ?)`
)

var src = dbtest.Source("servers", migrations.FS)

func up(t *testing.T, d *db.DB, s ...db.MigrationSource) {
	t.Helper()
	if err := db.MigrateUp(context.Background(), d, dbtest.Discard, s...); err != nil {
		t.Fatal(err)
	}
}
func down(t *testing.T, d *db.DB, s db.MigrationSource) {
	t.Helper()
	if err := db.MigrateDown(context.Background(), d, dbtest.Discard, s); err != nil {
		t.Fatal(err)
	}
}
func migrateTo(t *testing.T, n int) *db.DB {
	t.Helper()
	d := dbtest.OpenEmpty(t)
	up(t, d, dbtest.Platform, dbtest.UpTo(t, src, n))
	return d
}
func addTpl(t *testing.T, d *db.DB) {
	t.Helper()
	dbtest.MustExec(t, d, `INSERT INTO servers_templates (id, slug, name, created_at) VALUES (1, 't', 'T', ?)`, now)
}
func fkOn(t *testing.T, d *db.DB) {
	t.Helper()
	if on, err := db.Get[int](context.Background(), d.W, `PRAGMA foreign_keys`); err != nil || on != 1 {
		t.Fatalf("foreign_keys on W: %d %v", on, err)
	}
}

func TestServersMigrationsRoundTripAndConstraints(t *testing.T) {
	d := dbtest.OpenEmpty(t)
	up(t, d, dbtest.Platform, src)
	files, _ := fs.Glob(migrations.FS, "*.sql")
	for i := range files {
		down(t, d, src)
		if i == len(files)-2 && dbtest.Count(t, d, `SELECT count(*) FROM servers_locations`) != 0 {
			t.Fatal("00002 down created locations on empty db")
		}
	}
	if n := dbtest.Count(t, d, `SELECT count(*) FROM sqlite_master WHERE name LIKE 'servers\_%' ESCAPE '\' AND name NOT LIKE '%goose%'`); n != 0 {
		t.Fatalf("%d tables left after down", n)
	}
	up(t, d, src)
	fkOn(t, d)
	addTpl(t, d)

	exec := func(q string, a ...any) { t.Helper(); dbtest.MustExec(t, d, q, a...) }
	fail := func(what, q string, a ...any) { t.Helper(); dbtest.MustFail(t, d, what, q, a...) }

	exec(insSrv, 1, "nl-1", "203.0.113.1", "provisioning", nil, nil, now)
	fail("dup live IP", insSrv, 2, "nl-2", "203.0.113.1", "provisioning", nil, nil, now)
	fail("dup failed IP", insSrv, 2, "nl-2", "203.0.113.1", "failed", nil, nil, now)
	exec(`UPDATE servers_servers SET state = 'retired', retired_at = ? WHERE name = 'nl-1'`, now)
	exec(insSrv, 2, "nl-2", "203.0.113.1", "provisioning", nil, nil, now)
	exec(insSrv, 3, "nl-3", "203.0.113.1", "retired", nil, nil, now)
	exec(insSrv, 2, "ams-2", "203.0.113.9", "provisioning", nil, nil, now)
	fail("dup name", insSrv, 9, "nl-2", "203.0.113.8", "provisioning", nil, nil, now)
	for _, tc := range []struct {
		what, state string
		health, ts  any
	}{
		{"active no health", "active", nil, nil}, {"provisioning health", "provisioning", "healthy", now},
		{"failed health", "failed", "down", now}, {"unknown health", "active", "great", now}, {"unknown state", "sleeping", nil, nil},
	} {
		fail(tc.what, insSrv, 10, "nl-10", "203.0.113.10", tc.state, tc.health, tc.ts, now)
	}
	exec(insSrv, 10, "nl-10", "203.0.113.10", "active", "healthy", now, now)
	fail("retire keeping health", `UPDATE servers_servers SET state = 'retired' WHERE name = 'nl-10'`)
	exec(`UPDATE servers_servers SET state = 'retired', health = NULL WHERE name = 'nl-10'`)

	const insSess = `INSERT INTO servers_agent_sessions (template_id, token_lookup, problem, agent, opened_at, expires_at, closed_at, close_reason) VALUES (1, ?, 'p', 'claude-code', ?, ?, ?, ?)`
	exec(insSess, []byte("a"), now, now, nil, nil)
	fail("second open", insSess, []byte("b"), now, now, nil, nil)
	fail("dup token", insSess, []byte("a"), now, now, now, "expired")
	exec(insSess, []byte("c"), now, now, now, "revoked")
	exec(insSess, []byte("d"), now, now, now, "expired")
	fail("bad reason", insSess, []byte("e"), now, now, now, "vanished")
	exec(`UPDATE servers_agent_sessions SET closed_at = ?, close_reason = 'published' WHERE token_lookup = ?`, now, []byte("a"))
	exec(insSess, []byte("f"), now, now, nil, nil)

	for _, bad := range []string{"nl", "NLD", ""} {
		fail("country "+bad, `INSERT INTO servers_servers (country, number, name, ip, management_hostname, proxy_hostname, state, template_id, template_version, created_at) VALUES (?, 99, 'c-99', '203.0.113.99', 'h', 'h', 'retired', 1, 1, ?)`, bad, now)
	}
	fail("dup slug", `INSERT INTO servers_templates (slug, name, created_at) VALUES ('t', 'x', ?)`, now)
	exec(`INSERT INTO servers_templates (id, slug, name, created_at) VALUES (2, 't2', 'T', ?1);
		INSERT INTO servers_template_versions (id, template_id, number, published_at, published_by) VALUES (1, 2, 1, ?1, 'system');
		INSERT INTO servers_template_files (version_id, path, content) VALUES (1, 'a', x'00');
		INSERT INTO servers_template_drafts (template_id, updated_at, updated_by) VALUES (2, ?1, 'admin');
		INSERT INTO servers_draft_files (template_id, path, content) VALUES (2, 'a', x'00')`, now)
	fail("dup version", `INSERT INTO servers_template_versions (template_id, number, published_at, published_by) VALUES (2, 1, ?, 'system')`, now)
	fail("version 0", `INSERT INTO servers_template_versions (template_id, number, published_at, published_by) VALUES (2, 0, ?, 'system')`, now)
	exec(`DELETE FROM servers_templates WHERE id = 2`)
	if dbtest.Count(t, d, `SELECT (SELECT count(*) FROM servers_template_versions)+(SELECT count(*) FROM servers_template_files)+(SELECT count(*) FROM servers_template_drafts)+(SELECT count(*) FROM servers_draft_files)`) != 0 {
		t.Error("template cascade left orphan rows")
	}
	fail("delete template in use", `DELETE FROM servers_templates WHERE id = 1`)

	const insPrev = `INSERT INTO servers_previous_ips (server_id, ip, since, state, state_since) VALUES (?, ?, ?, ?, ?)`
	exec(insPrev, 1, "198.51.100.1", now, "unknown", now)
	fail("dup prev IP", insPrev, 2, "198.51.100.1", now, "unknown", now)
	fail("bad prev state", insPrev, 2, "198.51.100.2", now, "blocked", now)
	fail("missing server", insPrev, 99, "198.51.100.3", now, "unknown", now)
	exec(`INSERT INTO servers_previous_ip_results (previous_ip_id, at, ok, class) VALUES (1, ?, 0, 'stalled')`, now)
	fail("orphan prev result", `INSERT INTO servers_previous_ip_results (previous_ip_id, at, ok) VALUES (99, ?, 1)`, now)
	exec(`DELETE FROM servers_previous_ips WHERE id = 1`)
	if dbtest.Count(t, d, `SELECT count(*) FROM servers_previous_ip_results`) != 0 {
		t.Fatal("prev results not cascaded")
	}
}

func beforeCountries(t *testing.T) *db.DB {
	t.Helper()
	d := migrateTo(t, 1)
	addTpl(t, d)
	for _, l := range [][]any{{1, "nl", "Netherlands", "NL", 3}, {2, "ams", "Амстердам", "NL", 1}, {3, "de", "Germany", "DE", 0}, {4, "uk", "Britain", "UK", 2}, {5, "su", "Old", "SU", 1}} {
		dbtest.MustExec(t, d, `INSERT INTO servers_locations (id, code, name, country, last_number, created_at) VALUES (?, ?, ?, ?, ?, ?)`, append(l, now)...)
	}
	for _, s := range [][]any{
		{1, 1, 1, "nl-1", "203.0.113.1", "retired", nil, nil, "old"}, {2, 1, 2, "nl-2", "203.0.113.2", "failed", nil, nil, ""},
		{3, 1, 3, "nl-3", "203.0.113.3", "active", "healthy", now, ""}, {4, 2, 1, "ams-1", "203.0.113.4", "active", "blocked", now, ""},
		{5, 4, 1, "uk-1", "203.0.113.5", "retired", nil, nil, ""}, {6, 4, 2, "uk-2", "203.0.113.6", "provisioning", nil, nil, ""},
		{7, 5, 1, "su-1", "203.0.113.10", "retired", nil, nil, ""}, {9, 4, 3, "uk-3", "203.0.113.9", "provisioning", nil, nil, ""},
	} {
		h := s[3].(string) + ".h.example"
		dbtest.MustExec(t, d, `INSERT INTO servers_servers (id, location_id, number, name, ip, management_hostname, proxy_hostname, state, template_id, template_version, health, health_since, notes, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, 1, 1, ?, ?, ?, ?)`,
			s[0], s[1], s[2], s[3], s[4], h, h, s[5], s[6], s[7], s[8], now)
	}
	dbtest.MustExec(t, d, `DELETE FROM servers_servers WHERE id = 9; UPDATE servers_locations SET last_number = 3 WHERE id = 4`)
	for _, id := range []int{1, 3, 4} {
		dbtest.MustExec(t, d, `INSERT INTO servers_generated_values (server_id, key, value, created_at) VALUES (?1, 'uuid', x'01', ?2);
			INSERT INTO servers_endpoints (server_id, key, type, host, port, secret, display_name, position, updated_at) VALUES (?1, 'main', 'vless-xhttp-tls', 'h', 443, x'01', 'shown', 0, ?2);
			INSERT INTO servers_deployments (server_id, kind, template_version, state, started_at) VALUES (?1, 'provision', 1, 'succeeded', ?2)`, id, now)
	}
	return d
}

func TestHistoricalUpgrades(t *testing.T) {
	ctx := context.Background()

	// 00002 countries upgrade & rollback.
	d := beforeCountries(t)
	up(t, d, src)
	fkOn(t, d)
	got, _ := db.SelectMap[string, string](ctx, d.R, `SELECT name AS k, country AS v FROM servers_servers`)
	if !maps.Equal(got, map[string]string{"nl-1": "NL", "nl-2": "NL", "nl-3": "NL", "ams-1": "NL", "uk-1": "GB", "uk-2": "GB", "su-1": "SU"}) ||
		dbtest.Count(t, d, `SELECT count(*) FROM servers_servers WHERE (name='nl-1' AND notes='old') OR (name='nl-3' AND health='healthy') OR (name='ams-1' AND number=1)`) != 3 {
		t.Fatalf("00002 servers: %v", got)
	}
	raw, _ := db.Get[string](ctx, d.R, `SELECT value FROM servers_meta WHERE key = 'locations.archive'`)
	var archive []struct{ Code, Name string }
	if err := json.Unmarshal([]byte(raw), &archive); err != nil || len(archive) != 5 || archive[1].Name != "Амстердам" ||
		dbtest.Count(t, d, `SELECT count(*) FROM sqlite_master WHERE name = 'servers_locations'`) != 0 ||
		dbtest.Count(t, d, `SELECT count(*) FROM pragma_foreign_key_check`) != 0 ||
		dbtest.Count(t, d, `SELECT count(*) FROM sqlite_master WHERE name = 'servers_servers_live_ip'`) != 1 ||
		dbtest.Count(t, d, `SELECT (SELECT count(*) FROM servers_generated_values)+(SELECT count(*) FROM servers_endpoints)+(SELECT count(*) FROM servers_deployments)`) != 9 {
		t.Fatalf("00002 post-check: %s %v", raw, err)
	}
	if id, err := db.Insert(ctx, d.W, `INSERT INTO servers_servers (country, number, name, ip, management_hostname, proxy_hostname, state, template_id, template_version, created_at) VALUES ('SE', 1, 'se-1', '203.0.113.7', 'h', 'h', 'provisioning', 1, 1, ?)`, now); err != nil || id != 10 {
		t.Errorf("new id = %d (%v), want 10", id, err)
	}
	dbtest.MustFail(t, d, "orphan endpoint", `INSERT INTO servers_endpoints (server_id, key, type, host, port, secret, display_name, position, updated_at) VALUES (99, 'main', 't', 'h', 443, x'01', 'x', 0, ?)`, now)

	d2, up2 := beforeCountries(t), dbtest.UpTo(t, src, 2)
	up(t, d2, up2)
	dbtest.MustExec(t, d2, `INSERT INTO servers_servers (country, number, name, ip, management_hostname, proxy_hostname, state, template_id, template_version, created_at) VALUES ('SE', 1, 'se-1', '203.0.113.7', 'h', 'h', 'provisioning', 1, 1, ?), ('NL', 4, 'nl-4', '203.0.113.8', 'h', 'h', 'provisioning', 1, 1, ?)`, now, now)
	down(t, d2, up2)
	fkOn(t, d2)
	locs, _ := db.Select[string](ctx, d2.R, `SELECT code || '/' || name || '/' || country || ' ' || last_number FROM servers_locations ORDER BY id`)
	if strings.Join(locs, "; ") != "nl/Netherlands/NL 4; ams/Амстердам/NL 1; de/Germany/DE 0; uk/Britain/UK 3; su/Old/SU 1; se/SE/SE 1" ||
		dbtest.Count(t, d2, `SELECT count(*) FROM servers_servers s JOIN servers_locations l ON l.id = s.location_id WHERE s.name = l.code || '-' || s.number`) != 9 ||
		dbtest.Count(t, d2, `SELECT count(*) FROM servers_meta WHERE key = 'locations.archive'`) != 0 ||
		dbtest.Count(t, d2, `SELECT count(*) FROM servers_endpoints`) != 3 {
		t.Fatalf("00002 rollback: %v", locs)
	}
	up(t, d2, src)
	if dbtest.Count(t, d2, `SELECT count(*) FROM servers_servers WHERE country = 'SE' AND name = 'se-1'`) != 1 {
		t.Error("se-1 lost country on re-upgrade")
	}

	// 00004 drop setup_ssh_port.
	d4, up4 := migrateTo(t, 3), dbtest.UpTo(t, src, 4)
	addTpl(t, d4)
	for _, s := range []struct {
		name, state, step, health string
		port, setup               int
	}{{"nl-1", "failed", "install-access", "", 23817, 22}, {"nl-2", "failed", "preflight", "", 23818, 2222}, {"nl-3", "active", "", "healthy", 23819, 22}, {"nl-4", "failed", "dns", "", 23820, 22}} {
		dbtest.MustExec(t, d4, `INSERT INTO servers_servers (country, number, name, ip, ssh_port, setup_ssh_port, management_hostname, proxy_hostname, state, failed_step, health, health_since, template_id, template_version, created_at)
			VALUES ('NL', ?, ?, ?, ?, ?, 'h', 'h', ?, NULLIF(?, ''), NULLIF(?, ''), ?, 1, 1, ?)`, s.name[3:], s.name, "203.0.113."+s.name[3:], s.port, s.setup, s.state, s.step, s.health, now, now)
	}
	up(t, d4, up4)
	if m, _ := db.SelectMap[string, int](ctx, d4.R, `SELECT name AS k, ssh_port AS v FROM servers_servers`); !maps.Equal(m, map[string]int{"nl-1": 22, "nl-2": 2222, "nl-3": 23819, "nl-4": 23820}) {
		t.Fatalf("00004 ports: %v", m)
	}
	down(t, d4, up4)
	if dbtest.Count(t, d4, `SELECT count(*) FROM servers_servers WHERE setup_ssh_port != ssh_port`) != 0 {
		t.Fatal("00004 down mismatched ports")
	}

	// 00006 keep hostname pattern.
	for _, c := range []struct {
		saved, want string
		hosts       [][3]string
	}{
		{"", "", nil},
		{"", "{country}-{number}.hosts.example.com", [][3]string{{"NL", "ams-1", "ams-1.hosts.example.com"}, {"NL", "nl-2", "nl-2.hosts.example.com"}}},
		{"", "{country}-{number}.px.example.net", [][3]string{{"NL", "nl-1", "nl-1.old.example.org"}, {"DE", "de-2", "de-2.px.example.net"}}},
		{"", "", [][3]string{{"NL", "nl-1", "proxy1.example.com"}}},
		{"{country}{number}.px.example.org", "{country}{number}.px.example.org", [][3]string{{"NL", "nl-1", "nl1.px.example.org"}}},
	} {
		d6, up6 := migrateTo(t, 5), dbtest.UpTo(t, src, 6)
		addTpl(t, d6)
		for i, h := range c.hosts {
			dbtest.MustExec(t, d6, `INSERT INTO servers_servers (id, country, number, name, ip, management_hostname, proxy_hostname, state, template_id, template_version, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, 'retired', 1, 1, ?)`,
				i+1, h[0], i+1, h[1], "203.0.113."+h[1][len(h[1])-1:], h[2], h[2], now)
		}
		if c.saved != "" {
			dbtest.MustExec(t, d6, `INSERT INTO settings (key, value, updated_at) VALUES ('servers.hostname_pattern', ?, ?)`, c.saved, now)
		}
		pat := func() string {
			v, _, _ := db.GetOpt[string](ctx, d6.R, `SELECT value FROM settings WHERE key = 'servers.hostname_pattern'`)
			return v
		}
		up(t, d6, up6)
		if pat() != c.want {
			t.Fatalf("00006 up: %q, want %q", pat(), c.want)
		}
		down(t, d6, up6)
		if pat() != c.want {
			t.Fatalf("00006 down: %q, want %q", pat(), c.want)
		}
	}

	// 00009 seed ubuntu 26 and rollback.
	d9 := migrateTo(t, 8)
	const oldManifest = "name: Seed\nrequires:\n  os: [debian-12, debian-13, ubuntu-22.04, ubuntu-24.04]\n  arch: [amd64]\n"
	for _, tpl := range []struct {
		id         int64
		slug, name string
	}{{1, "vless-xhttp", "Seed"}, {2, "mine", "Mine"}} {
		dbtest.MustExec(t, d9, `INSERT INTO servers_templates (id, slug, name, default_version, created_at) VALUES (?1, ?2, ?3, 1, ?4);
			INSERT INTO servers_template_versions (id, template_id, number, notes, warnings, source, published_at, published_by) VALUES (?1, ?1, 1, '', '[]', '{}', ?4, 'system');
			INSERT INTO servers_template_files (version_id, path, content) VALUES (?1, 'manifest.yaml', ?5), (?1, 'compose.yaml', ?6)`,
			tpl.id, tpl.slug, tpl.name, now, []byte(oldManifest), []byte("services: {}\n"))
	}
	up(t, d9, src)
	files, _ := db.SelectMap[string, string](ctx, d9.R, `SELECT f.path AS k, CAST(f.content AS TEXT) AS v FROM servers_template_files f JOIN servers_template_versions v ON v.id = f.version_id WHERE v.template_id = 1 AND v.number = 2`)
	if dbtest.Count(t, d9, `SELECT default_version FROM servers_templates WHERE slug = 'vless-xhttp'`) != 2 ||
		!strings.Contains(files["manifest.yaml"], "os: [debian-12+, ubuntu-22.04+]") || strings.Contains(files["manifest.yaml"], "ubuntu-24.04") || files["compose.yaml"] != "services: {}\n" ||
		dbtest.Count(t, d9, `SELECT count(*) FROM servers_template_versions WHERE template_id = 2`) != 1 ||
		dbtest.Count(t, d9, `SELECT default_version FROM servers_templates WHERE id = 2`) != 1 {
		t.Fatalf("00009 up: %+v", files)
	}
	const q = `SELECT f.version_id || ':' || f.path || '=' || CAST(f.content AS TEXT) FROM servers_template_files f JOIN servers_template_versions v ON v.id = f.version_id WHERE v.template_id = 1 AND v.number = 2 ORDER BY f.path`
	before, _ := db.Select[string](ctx, d9.R, q)
	down(t, d9, src)
	if after, _ := db.Select[string](ctx, d9.R, q); !slices.Equal(before, after) {
		t.Fatalf("00009 down altered v2: %v", after)
	}
	up(t, d9, src)
	if after, _ := db.Select[string](ctx, d9.R, q); !slices.Equal(before, after) || dbtest.Count(t, d9, `SELECT default_version FROM servers_templates WHERE id = 1`) != 2 {
		t.Fatalf("00009 reapply altered v2: %v", after)
	}

	// 00011 separate ssh_ip.
	d11 := migrateTo(t, 10)
	addTpl(t, d11)
	dbtest.MustExec(t, d11, insSrv, 1, "nl-1", "203.0.113.10", "provisioning", nil, nil, now)
	up(t, d11, src)
	if srv, err := store.GetServer(ctx, d11.R, 1); err != nil || srv.SSHIP != "" || srv.ConnectIP() != "203.0.113.10" {
		t.Fatalf("00011: %+v %v", srv, err)
	}
}
