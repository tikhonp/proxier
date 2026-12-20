package migrations_test

import (
	"context"
	"testing"

	"github.com/tikhonp/proxier/internal/modules/routerscripts/migrations"
	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/db/dbtest"
)

const (
	now              = "2026-10-09T00:00:00.000Z"
	insertVersion    = `INSERT INTO rscripts_versions (script_id, number, body, sha256, published_at, published_by) VALUES (?, ?, 'x', 'h', '` + now + `', 'admin')`
	insertGeneration = `INSERT INTO rscripts_generations (id, script_id, version, router_name, file_name, created_at, created_by) VALUES (?, ?, ?, 'Dacha', 'f.rsc', '` + now + `', 'admin')`
)

var src = dbtest.Source("routerscripts", migrations.FS)

func open(t *testing.T) *db.DB {
	t.Helper()
	d := dbtest.Open(t, src)
	dbtest.MustExec(t, d, `INSERT INTO rscripts_scripts (id, name, slug, created_at) VALUES (1, 'fresh-router', 'fresh-router', ?)`, now)
	dbtest.MustExec(t, d, insertVersion, 1, 1)
	dbtest.MustExec(t, d, insertVersion, 1, 2)
	return d
}

func TestRouterScriptsMigrationsRoundTripAndConstraints(t *testing.T) {
	dbtest.RoundTrip(t, src, "rscripts_", 6)
	d := open(t)
	type step struct {
		fail, q string
		args    []any
	}
	run := func(steps ...step) {
		for _, s := range steps {
			if s.fail != "" {
				dbtest.MustFail(t, d, s.fail, s.q, s.args...)
			} else {
				dbtest.MustExec(t, d, s.q, s.args...)
			}
		}
	}
	insURL := `INSERT INTO rscripts_fetch_urls (id, generation_id, token, token_lookup, state, created_at, created_by, expires_at, ended_at) VALUES (?, 1, ?, ?, ?, '` + now + `', 'admin', '` + now + `', ?)`
	insGen2 := `INSERT INTO rscripts_fetch_urls (id, generation_id, token, token_lookup, state, created_at, created_by, expires_at) VALUES (3, 2, ?, ?, 'waiting', '` + now + `', 'admin', '` + now + `')`
	insAg := `INSERT INTO rscripts_agent_sessions (id, script_id, token_lookup, problem, agent, opened_at, expires_at) VALUES (?, 1, ?, 'fix it', ?, '` + now + `', '` + now + `')`
	run(
		step{"", `INSERT INTO rscripts_scripts (id, name, slug, created_at) VALUES (2, 'other', 'other', ?)`, []any{now}},
		step{"nonexistent current_version", `UPDATE rscripts_scripts SET current_version = 3 WHERE id = 1`, nil},
		step{"another script's version", `UPDATE rscripts_scripts SET current_version = 1 WHERE id = 2`, nil},
		step{"version 0", insertVersion, []any{2, 0}},
		step{"revision 0", `INSERT INTO rscripts_drafts (script_id, body, revision, updated_at, updated_by) VALUES (2, 'y', 0, ?, 'admin')`, []any{now}},
		step{"nonexistent version gen", insertGeneration, []any{1, 1, 3}},
		step{"", `UPDATE rscripts_scripts SET current_version = 2 WHERE id = 1`, nil},
		step{"", `UPDATE rscripts_scripts SET current_version = NULL WHERE id = 1`, nil},
	)
	tx := d.W.MustBegin()
	tx.MustExec(`UPDATE rscripts_scripts SET current_version = 1 WHERE id = 2`)
	tx.MustExec(insertVersion, 2, 1)
	if err := tx.Commit(); err != nil {
		t.Fatalf("deferred reference: %v", err)
	}
	run(
		step{"", `INSERT INTO rscripts_drafts (script_id, body, based_on, updated_at, updated_by) VALUES (1, 'x', 2, ?, 'admin')`, []any{now}},
		step{"second draft", `INSERT INTO rscripts_drafts (script_id, body, updated_at, updated_by) VALUES (1, 'y', ?, 'admin')`, []any{now}},
		step{"", insertGeneration, []any{1, 1, 1}},
		step{"link_created without link", `UPDATE rscripts_generations SET link_created = 1 WHERE id = 1`, nil},
		step{"", `UPDATE rscripts_generations SET link_created = 1, link_id = 7 WHERE id = 1`, nil},
		step{"router_registered without router", `UPDATE rscripts_generations SET router_registered = 1 WHERE id = 1`, nil},
		step{"", `UPDATE rscripts_generations SET router_registered = 1, router_id = 3 WHERE id = 1`, nil},
		step{"delete script with generation", `DELETE FROM rscripts_scripts WHERE id = 1`, nil},
	)
	if dbtest.Count(t, d, `SELECT count(*) FROM rscripts_versions WHERE script_id = 1`) != 2 {
		t.Error("versions lost")
	}
	run(
		step{"token without lookup", insURL, []any{1, []byte("t"), nil, "waiting", nil}},
		step{"lookup without token", insURL, []any{1, nil, []byte("l"), "waiting", nil}},
		step{"waiting without token", insURL, []any{1, nil, nil, "waiting", nil}},
		step{"used with token", insURL, []any{1, []byte("t"), []byte("l"), "used", now}},
		step{"waiting with ended_at", insURL, []any{1, []byte("t"), []byte("l"), "waiting", now}},
		step{"used without ended_at", insURL, []any{1, nil, nil, "used", nil}},
		step{"unknown state", insURL, []any{1, nil, nil, "gone", now}},
		step{"", insURL, []any{1, []byte(""), []byte("l1"), "waiting", nil}},
		step{"second waiting URL", insURL, []any{2, []byte("t"), []byte("l2"), "waiting", nil}},
		step{"", `UPDATE rscripts_fetch_urls SET state = 'replaced', token = NULL, token_lookup = NULL, ended_at = ? WHERE id = 1`, []any{now}},
		step{"", insURL, []any{2, []byte("t"), []byte("l2"), "waiting", nil}},
		step{"", insertGeneration, []any{2, 1, 2}},
		step{"duplicate lookup", insGen2, []any{[]byte("t"), []byte("l2")}},
		step{"", `UPDATE rscripts_fetch_urls SET state = 'used', token = NULL, token_lookup = NULL, ended_at = ? WHERE id = 2`, []any{now}},
		step{"", insGen2, []any{[]byte("t"), []byte("l2")}},
		step{"missing generation", `INSERT INTO rscripts_fetch_urls (generation_id, state, created_at, created_by, expires_at, ended_at) VALUES (9, 'expired', ?, 'admin', ?, ?)`, []any{now, now, now}},
		step{"unknown agent", insAg, []any{1, []byte("l1"), "gpt"}},
		step{"", insAg, []any{1, []byte("l1"), "claude-code"}},
		step{"second open session", insAg, []any{2, []byte("l2"), "codex"}},
		step{"closed without reason", `UPDATE rscripts_agent_sessions SET closed_at = ? WHERE id = 1`, []any{now}},
		step{"unknown reason", `UPDATE rscripts_agent_sessions SET closed_at = ?, close_reason = 'deleted' WHERE id = 1`, []any{now}},
		step{"", `UPDATE rscripts_agent_sessions SET closed_at = ?, close_reason = 'replaced' WHERE id = 1`, []any{now}},
		step{"reused token", insAg, []any{2, []byte("l1"), "codex"}},
		step{"", insAg, []any{2, []byte("l2"), "codex"}},
		step{"missing script", `INSERT INTO rscripts_agent_sessions (script_id, token_lookup, problem, agent, opened_at, expires_at) VALUES (9, 'l3', 'x', 'other', ?, ?)`, []any{now, now}},
		step{"", `DELETE FROM rscripts_fetch_urls`, nil}, step{"", `DELETE FROM rscripts_generations`, nil}, step{"", `DELETE FROM rscripts_scripts WHERE id = 1`, nil},
	)
	if dbtest.Count(t, d, `SELECT count(*) FROM rscripts_versions WHERE script_id = 1`)+dbtest.Count(t, d, `SELECT count(*) FROM rscripts_drafts WHERE script_id = 1`)+dbtest.Count(t, d, `SELECT count(*) FROM rscripts_agent_sessions`) != 0 {
		t.Error("cascaded rows left")
	}
	d2 := open(t)
	dbtest.DownTo(t, d2, src, 2)
	dbtest.MustExec(t, d2, insertGeneration, 1, 1, 1)
	if err := db.MigrateUp(context.Background(), d2, dbtest.Discard, src); err != nil || dbtest.Count(t, d2, `SELECT owner_id FROM rscripts_generations WHERE id = 1`) != 1 {
		t.Fatalf("upgrade owner: %v", err)
	}
	dbtest.MustFail(t, d2, "owner_id 0", `UPDATE rscripts_generations SET owner_id = 0`)
}
