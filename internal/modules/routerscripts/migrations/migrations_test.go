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

func TestRouterScriptsMigrationsRoundTrip(t *testing.T) {
	dbtest.RoundTrip(t, src, "rscripts_", 6)
}

func TestScriptDraftAndGenerationConstraints(t *testing.T) {
	d := open(t)
	dbtest.MustExec(t, d, `INSERT INTO rscripts_scripts (id, name, slug, created_at) VALUES (2, 'other', 'other', ?)`, now)
	for _, c := range []struct {
		what, q string
		args    []any
	}{
		{"nonexistent current_version", `UPDATE rscripts_scripts SET current_version = 3 WHERE id = 1`, nil},
		{"another script's version", `UPDATE rscripts_scripts SET current_version = 1 WHERE id = 2`, nil},
		{"version 0", insertVersion, []any{2, 0}},
		{"revision 0", `INSERT INTO rscripts_drafts (script_id, body, revision, updated_at, updated_by) VALUES (2, 'y', 0, ?, 'admin')`, []any{now}},
		{"nonexistent version gen", insertGeneration, []any{1, 1, 3}},
	} {
		dbtest.MustFail(t, d, c.what, c.q, c.args...)
	}
	dbtest.MustExec(t, d, `UPDATE rscripts_scripts SET current_version = 2 WHERE id = 1`)
	dbtest.MustExec(t, d, `UPDATE rscripts_scripts SET current_version = NULL WHERE id = 1`)

	// deferred FK allows setting current_version before inserting the version in one tx
	tx := d.W.MustBegin()
	tx.MustExec(`UPDATE rscripts_scripts SET current_version = 1 WHERE id = 2`)
	tx.MustExec(insertVersion, 2, 1)
	if err := tx.Commit(); err != nil {
		t.Fatalf("deferred reference: %v", err)
	}

	dbtest.MustExec(t, d, `INSERT INTO rscripts_drafts (script_id, body, based_on, updated_at, updated_by) VALUES (1, 'x', 2, ?, 'admin')`, now)
	dbtest.MustFail(t, d, "second draft", `INSERT INTO rscripts_drafts (script_id, body, updated_at, updated_by) VALUES (1, 'y', ?, 'admin')`, now)

	dbtest.MustExec(t, d, insertGeneration, 1, 1, 1)
	dbtest.MustFail(t, d, "link_created without link", `UPDATE rscripts_generations SET link_created = 1 WHERE id = 1`)
	dbtest.MustExec(t, d, `UPDATE rscripts_generations SET link_created = 1, link_id = 7 WHERE id = 1`)
	dbtest.MustFail(t, d, "router_registered without router", `UPDATE rscripts_generations SET router_registered = 1 WHERE id = 1`)
	dbtest.MustExec(t, d, `UPDATE rscripts_generations SET router_registered = 1, router_id = 3 WHERE id = 1`)
	dbtest.MustFail(t, d, "delete script with generation", `DELETE FROM rscripts_scripts WHERE id = 1`)
	if dbtest.Count(t, d, `SELECT count(*) FROM rscripts_versions WHERE script_id = 1`) != 2 {
		t.Error("versions lost on refused delete")
	}
	dbtest.MustExec(t, d, `DELETE FROM rscripts_generations WHERE id = 1`)
	dbtest.MustExec(t, d, `DELETE FROM rscripts_scripts WHERE id = 1`)
	if dbtest.Count(t, d, `SELECT count(*) FROM rscripts_versions WHERE script_id = 1`)+dbtest.Count(t, d, `SELECT count(*) FROM rscripts_drafts WHERE script_id = 1`) != 0 {
		t.Error("cascaded rows left")
	}
}

func TestFetchURLAgentAndMemberMigration(t *testing.T) {
	d := open(t)
	dbtest.MustExec(t, d, insertGeneration, 1, 1, 1)
	insURL := `INSERT INTO rscripts_fetch_urls (id, generation_id, token, token_lookup, state, created_at, created_by, expires_at, ended_at) VALUES (?, 1, ?, ?, ?, '` + now + `', 'admin', '` + now + `', ?)`
	for _, c := range []struct {
		what      string
		tok, look any
		state     string
		ended     any
	}{
		{"token without lookup", []byte("t"), nil, "waiting", nil},
		{"lookup without token", nil, []byte("l"), "waiting", nil},
		{"waiting without token", nil, nil, "waiting", nil},
		{"used with token", []byte("t"), []byte("l"), "used", now},
		{"waiting with ended_at", []byte("t"), []byte("l"), "waiting", now},
		{"used without ended_at", nil, nil, "used", nil},
		{"unknown state", nil, nil, "gone", now},
	} {
		dbtest.MustFail(t, d, c.what, insURL, 1, c.tok, c.look, c.state, c.ended)
	}
	dbtest.MustExec(t, d, insURL, 1, []byte(""), []byte("l1"), "waiting", nil)
	dbtest.MustFail(t, d, "second waiting URL", insURL, 2, []byte("t"), []byte("l2"), "waiting", nil)
	dbtest.MustExec(t, d, `UPDATE rscripts_fetch_urls SET state = 'replaced', token = NULL, token_lookup = NULL, ended_at = ? WHERE id = 1`, now)
	dbtest.MustExec(t, d, insURL, 2, []byte("t"), []byte("l2"), "waiting", nil)
	dbtest.MustExec(t, d, insertGeneration, 2, 1, 2)
	insGen2 := `INSERT INTO rscripts_fetch_urls (id, generation_id, token, token_lookup, state, created_at, created_by, expires_at) VALUES (3, 2, ?, ?, 'waiting', '` + now + `', 'admin', '` + now + `')`
	dbtest.MustFail(t, d, "duplicate lookup", insGen2, []byte("t"), []byte("l2"))
	dbtest.MustExec(t, d, `UPDATE rscripts_fetch_urls SET state = 'used', token = NULL, token_lookup = NULL, ended_at = ? WHERE id = 2`, now)
	dbtest.MustExec(t, d, insGen2, []byte("t"), []byte("l2"))
	dbtest.MustFail(t, d, "missing generation", `INSERT INTO rscripts_fetch_urls (generation_id, state, created_at, created_by, expires_at, ended_at) VALUES (9, 'expired', ?, 'admin', ?, ?)`, now, now, now)

	insAg := `INSERT INTO rscripts_agent_sessions (id, script_id, token_lookup, problem, agent, opened_at, expires_at) VALUES (?, 1, ?, 'fix it', ?, '` + now + `', '` + now + `')`
	dbtest.MustFail(t, d, "unknown agent", insAg, 1, []byte("l1"), "gpt")
	dbtest.MustExec(t, d, insAg, 1, []byte("l1"), "claude-code")
	dbtest.MustFail(t, d, "second open session", insAg, 2, []byte("l2"), "codex")
	dbtest.MustFail(t, d, "closed without reason", `UPDATE rscripts_agent_sessions SET closed_at = ? WHERE id = 1`, now)
	dbtest.MustFail(t, d, "unknown reason", `UPDATE rscripts_agent_sessions SET closed_at = ?, close_reason = 'deleted' WHERE id = 1`, now)
	dbtest.MustExec(t, d, `UPDATE rscripts_agent_sessions SET closed_at = ?, close_reason = 'replaced' WHERE id = 1`, now)
	dbtest.MustFail(t, d, "reused token", insAg, 2, []byte("l1"), "codex")
	dbtest.MustExec(t, d, insAg, 2, []byte("l2"), "codex")
	dbtest.MustFail(t, d, "missing script", `INSERT INTO rscripts_agent_sessions (script_id, token_lookup, problem, agent, opened_at, expires_at) VALUES (9, 'l3', 'x', 'other', ?, ?)`, now, now)
	dbtest.MustExec(t, d, `DELETE FROM rscripts_fetch_urls`)
	dbtest.MustExec(t, d, `DELETE FROM rscripts_generations`)
	dbtest.MustExec(t, d, `DELETE FROM rscripts_scripts WHERE id = 1`)
	if dbtest.Count(t, d, `SELECT count(*) FROM rscripts_agent_sessions`) != 0 {
		t.Error("sessions left after script delete")
	}

	// pre-members generations belong to member 1 after upgrading
	d2 := open(t)
	dbtest.DownTo(t, d2, src, 2)
	dbtest.MustExec(t, d2, insertGeneration, 1, 1, 1)
	if err := db.MigrateUp(context.Background(), d2, dbtest.Discard, src); err != nil {
		t.Fatal(err)
	}
	if dbtest.Count(t, d2, `SELECT owner_id FROM rscripts_generations WHERE id = 1`) != 1 {
		t.Fatal("owner after upgrade != 1")
	}
	dbtest.MustFail(t, d2, "owner_id 0", `UPDATE rscripts_generations SET owner_id = 0`)
}
