package migrations_test

import (
	"context"
	"strings"
	"testing"

	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/db/dbtest"
)

const (
	now    = "2026-10-07T00:00:00.000Z"
	member = `INSERT INTO members (username, password_hash, language, webauthn_user_id, created_at, created_by, password_changed_at) VALUES (?, 'h', ?, randomblob(32), ?, 'cli', ?)`
)

type mig struct {
	t *testing.T
	d *db.DB
}

func openMig(t *testing.T) mig           { t.Helper(); return mig{t, dbtest.Open(t)} }
func (m mig) ok(q string, a ...any)      { m.t.Helper(); dbtest.MustExec(m.t, m.d, q, a...) }
func (m mig) fail(w, q string, a ...any) { m.t.Helper(); dbtest.MustFail(m.t, m.d, w, q, a...) }
func (m mig) down(v int)                 { m.t.Helper(); dbtest.DownTo(m.t, m.d, dbtest.Platform, v) }
func (m mig) stepDown() {
	m.t.Helper()
	if err := db.MigrateDown(context.Background(), m.d, dbtest.Discard, dbtest.Platform); err != nil {
		m.t.Fatalf("down: %v", err)
	}
}
func (m mig) fails(q string, cs map[string][]any) {
	m.t.Helper()
	for what, a := range cs {
		dbtest.MustFail(m.t, m.d, what, q, a...)
	}
}
func (m mig) up() {
	m.t.Helper()
	if err := db.MigrateUp(context.Background(), m.d, dbtest.Discard, dbtest.Platform); err != nil {
		m.t.Fatalf("up: %v", err)
	}
}
func (m mig) counts(checks map[string]int) {
	m.t.Helper()
	for q, want := range checks {
		if got := dbtest.Count(m.t, m.d, q); got != want {
			m.t.Errorf("%s = %d, want %d", q, got, want)
		}
	}
}

func TestPlatformMigrationsRoundTrip(t *testing.T) { dbtest.RoundTrip(t, dbtest.Platform, "", 19) }

func TestJobDeletionUsesRetryIndex(t *testing.T) {
	m := openMig(t)
	var plan []struct {
		ID, Parent, NotUsed int
		Detail              string
	}
	if err := m.d.W.Select(&plan, `EXPLAIN QUERY PLAN DELETE FROM jobs WHERE id = 1`); err != nil {
		t.Fatal(err)
	}
	for _, row := range plan {
		if strings.HasPrefix(row.Detail, "SEARCH ") && strings.Contains(row.Detail, "jobs_retry_of") {
			return
		}
	}
	t.Fatalf("DELETE did not use the index for ON DELETE SET NULL: %+v", plan)
}

func TestSchemaConstraintsAndCascades(t *testing.T) {
	m := openMig(t)
	m.ok(member, "alex", "en", now, now)
	m.ok(member, "anna", "ru", now, now)
	m.fail("case-insensitive dup", member, "Alex", "en", now, now)
	m.fail("unknown language", `UPDATE members SET language = 'de'`)
	m.fail("empty username", member, "", "en", now, now)

	ins := `INSERT INTO sessions (token_hash, member_id, created_at, last_seen_at, expires_at, created_ip, last_ip, ended_at, end_reason) VALUES (?, ?, ?, ?, ?, 'ip', 'ip', ?, ?)`
	m.ok(ins, []byte("t1"), 1, now, now, now, nil, nil)
	m.ok(ins, []byte("t5"), 2, now, now, now, now, "second_factor_reset")
	m.fails(ins, map[string][]any{
		"dup token": {[]byte("t1"), 1, now, now, now, nil, nil}, "no member": {[]byte("t0"), 9, now, now, now, nil, nil},
		"ended no reason": {[]byte("t2"), 1, now, now, now, now, nil}, "reason not ended": {[]byte("t3"), 1, now, now, now, nil, "signed_out"},
		"unknown reason": {[]byte("t4"), 1, now, now, now, now, "expired"},
	})
	m.ok(`INSERT INTO totp (member_id, secret, created_at) VALUES (1, x'01', ?), (2, x'02', ?)`, now, now)
	m.fails(`INSERT INTO totp (member_id, secret, created_at) VALUES (?, x'03', ?)`, map[string][]any{"second totp": {1, now}, "orphan totp": {9, now}})
	pk := `INSERT INTO passkeys (member_id, credential_id, name, credential, created_at) VALUES (?, ?, ?, '{}', ?)`
	m.ok(pk, 1, []byte("c1"), "MacBook", now)
	m.fails(pk, map[string][]any{"dup cred": {2, []byte("c1"), "Phone", now}, "empty name": {1, []byte("c2"), "", now}, "orphan passkey": {9, []byte("c3"), "Key", now}})
	m.ok(`DELETE FROM members WHERE id = 2`)
	m.ok(member, "c", "en", now, now)
	m.counts(map[string]int{`SELECT id FROM members WHERE username = 'c'`: 3, `SELECT count(*) FROM sessions`: 1})
	m.fail("bad success", `INSERT INTO sign_in_attempts (ip, time, success) VALUES ('ip', ?, 2)`, now)
	m.ok(`INSERT INTO sign_in_attempts (ip, time, success, member_id) VALUES ('ip', ?, 0, NULL)`, now)

	job := `INSERT INTO jobs (queue, type, coalescing_key, state, attempt, max_attempts, run_after, created_by, created_at) VALUES ('checks', ?, ?, ?, ?, 1, ?, 'system', ?)`
	for _, a := range [][]any{{"servers.check", "12", "queued", 0, now, now}, {"servers.redeploy", "12", "queued", 0, now, now}, {"servers.check", "12", "running", 1, now, now}, {"servers.check", "", "queued", 0, now, now}, {"servers.check", "", "queued", 0, now, now}} {
		m.ok(job, a...)
	}
	m.fails(job, map[string][]any{"dup coalescing": {"servers.check", "12", "queued", 0, now, now}, "bad state": {"x", "", "paused", 0, now, now}})
	m.fail("huge payload", `INSERT INTO jobs (queue, type, state, max_attempts, run_after, created_by, created_at, payload) VALUES ('checks', 'x', 'queued', 1, ?, 's', ?, ?)`, now, now, strings.Repeat("a", 65537))
	m.fail("bad quiet", `UPDATE jobs SET quiet = 2`)
	m.ok(`INSERT INTO job_steps (job_id, idx, name, state) VALUES (1, 0, 'a', 'pending')`)
	m.fail("dup step", `INSERT INTO job_steps (job_id, idx, name, state) VALUES (1, 1, 'a', 'pending')`)
	line := `INSERT INTO job_log_lines (job_id, seq, time, level, attempt, text) VALUES (1, ?, ?, 'info', 1, ?)`
	m.ok(line, 1, now, "hello")
	m.fails(line, map[string][]any{"dup seq": {1, now, "again"}, "long line": {2, now, strings.Repeat("a", 4101)}})
	m.ok(`INSERT INTO jobs (queue, type, state, max_attempts, run_after, created_by, created_at, retry_of) VALUES ('checks', 'x', 'queued', 1, ?, 's', ?, 1)`, now, now)
	m.ok(`DELETE FROM jobs WHERE id = 1`)
	m.ok(`INSERT INTO schedules (name, next_run_at) VALUES ('platform.backup', ?)`, now)
	m.counts(map[string]int{`SELECT count(*) FROM job_steps`: 0, `SELECT count(*) FROM job_log_lines`: 0, `SELECT count(*) FROM jobs WHERE type = 'x' AND retry_of IS NULL`: 1, `SELECT enabled FROM schedules`: 1})

	insN := `INSERT INTO notifications (event_id, channel, member_id, lang, message, state, created_at) VALUES (7, 'telegram', ?, 'en', '{}', 'queued', ?) ON CONFLICT DO NOTHING`
	for _, id := range []int{1, 1, 3} {
		m.ok(insN, id, now)
	}
	m.fail("bad lang", `INSERT INTO notifications (event_id, channel, member_id, lang, message, state, created_at) VALUES (8, 'telegram', 1, 'de', '{}', 'queued', ?)`, now)
	m.fail("no member", `INSERT INTO notifications (event_id, channel, lang, message, state, created_at) VALUES (8, 'telegram', 'en', '{}', 'queued', ?)`, now)
	m.fail("bad state", `UPDATE notifications SET state = 'lost'`)
	rule := `INSERT INTO notification_rules (member_id, event_type, enabled, updated_at) VALUES (?, 'auth.signed_in', 0, ?)`
	m.ok(rule, 1, now)
	m.fails(rule, map[string][]any{"dup rule": {1, now}, "orphan rule": {9, now}})
	m.fail("bad enabled", `UPDATE notification_rules SET enabled = 2`)
	m.fail("long chat ID", `UPDATE members SET telegram_chat_id = ? WHERE id = 1`, strings.Repeat("1", 65))

	idQ := `INSERT INTO ssh_identity (id, private_key, public_key, fingerprint, created_at) VALUES (?, x'00', 'pk', 'SHA256:x', ?)`
	m.ok(idQ, 1, now)
	m.fail("second identity", idQ, 2, now)
	host := `INSERT INTO known_hosts (address, key_type, public_key, fingerprint, first_seen_at, accepted_at, pending_public_key, pending_fingerprint) VALUES (?, 'ssh-ed25519', x'01', 'SHA256:a', ?, ?, ?, ?)`
	m.ok(host, "1.2.3.4:22", now, now, nil, nil)
	m.fails(host, map[string][]any{"dup address": {"1.2.3.4:22", now, now, nil, nil}, "pending no fp": {"5.6.7.8:22", now, now, []byte{2}, nil}})
	m.ok(host, "5.6.7.8:22", now, now, []byte{2}, "SHA256:b")

	acc := `INSERT INTO member_access (member_id, area, level) VALUES (?, ?, ?)`
	for _, a := range [][]any{{1, "servers", "view"}, {1, "activity", "all"}, {1, "routerscripts", "own"}} {
		m.ok(acc, a...)
	}
	m.fails(acc, map[string][]any{
		"dup area": {1, "servers", "manage"}, "view subs": {1, "subscriptions", "view"}, "view settings": {1, "settings", "view"},
		"none": {1, "routing", "none"}, "unknown area": {1, "members", "manage"}, "orphan": {9, "settings", "manage"},
	})
	m.ok(`UPDATE members SET removed_at = ?, removed_by = 'member:3' WHERE id = 1`, now)
	m.ok(member, "Alex", "en", now, now)
	m.fail("removed no by", `UPDATE members SET removed_by = NULL WHERE id = 1`)
	m.ok(`INSERT INTO members (username, language, webauthn_user_id, created_at, created_by) VALUES ('boris', 'en', randomblob(32), ?, 'member:3')`, now)
	m.fail("pw no time", `UPDATE members SET password_hash = 'h' WHERE username = 'boris'`)
	link := `INSERT INTO member_setup_links (member_id, token_lookup, token, created_at, created_by, expires_at, ended_at, end_reason) VALUES (?, ?, ?, ?, 'member:3', ?, ?, ?)`
	m.ok(link, 5, []byte("l1"), []byte("sealed"), now, now, nil, nil)
	m.fails(link, map[string][]any{
		"second open": {5, []byte("l2"), []byte("sealed"), now, now, nil, nil}, "dup lookup": {3, []byte("l1"), nil, now, now, now, "used"},
		"ended token": {5, []byte("l3"), []byte("sealed"), now, now, now, "used"}, "no reason": {5, []byte("l4"), nil, now, now, now, nil},
		"bad reason": {5, []byte("l5"), nil, now, now, now, "expired"},
	})
	m.ok(link, 5, []byte("l6"), nil, now, now, now, "replaced")
	chat := `INSERT INTO telegram_chats (chat_id, type, title, heard_at) VALUES (?, ?, ?, ?)`
	m.ok(chat, 5, "private", "Alex", now)
	m.fails(chat, map[string][]any{"dup chat": {5, "group", "Family", now}, "bad chat type": {6, "bot", "x", now}, "long title": {7, "group", strings.Repeat("x", 257), now}})
	m.ok(`DELETE FROM members WHERE id = 1`)
	m.counts(map[string]int{`SELECT count(*) FROM notifications`: 2, `SELECT count(*) FROM notification_rules`: 0})
}

func TestUpgradeAndDowngradeDataPreservation(t *testing.T) {
	t.Run("00006 second factor", func(t *testing.T) {
		m := openMig(t)
		m.down(5)
		m.ok(`INSERT INTO admin (id, username, password_hash, language, created_at, password_changed_at) VALUES (1, 'a', 'h', 'en', ?, ?)`, now, now)
		m.ok(`INSERT INTO sessions (token_hash, admin_id, created_at, last_seen_at, expires_at, created_ip, last_ip) VALUES (x'aa', 1, ?, ?, ?, 'ip', 'ip')`, now, now, now)
		m.up()
		m.counts(map[string]int{`SELECT count(*) FROM sessions WHERE token_hash = x'aa'`: 1, `SELECT length(webauthn_user_id) FROM members`: 32})
		m.ok(`DELETE FROM members`)
		m.counts(map[string]int{`SELECT count(*) FROM sessions`: 0})
	})

	t.Run("00007 members up and down", func(t *testing.T) {
		m := openMig(t)
		m.down(6)
		m.ok(`INSERT INTO admin (id, username, password_hash, language, created_at, password_changed_at, jobs_seen_at, webauthn_user_id) VALUES (1, 'Alex', 'h', 'ru', ?, ?, ?, x'0102')`, now, now, now)
		m.ok(`INSERT INTO sessions (token_hash, admin_id, created_at, last_seen_at, expires_at, created_ip, last_ip, ended_at, end_reason) VALUES (x'aa', 1, ?, ?, ?, 'ip', 'ip', ?, 'second_factor_reset'), (x'bb', 1, ?, ?, ?, 'ip', 'ip', NULL, NULL)`, now, now, now, now, now, now, now)
		m.ok(`INSERT INTO totp (id, secret, created_at, last_step) VALUES (1, x'5ec2e7', ?, 42)`, now)
		m.ok(`INSERT INTO passkeys (credential_id, name, credential, created_at, last_used_at) VALUES (x'c1', 'MacBook', '{}', ?, ?)`, now, now)
		m.ok(`INSERT INTO sign_in_attempts (ip, time, success) VALUES ('1.1.1.1', ?, 1), ('2.2.2.2', ?, 0)`, now, now)
		m.up()
		m.counts(map[string]int{
			`SELECT count(*) FROM members WHERE id = 1 AND username = 'Alex' AND language = 'ru' AND webauthn_user_id = x'0102' AND jobs_seen_at = '` + now + `' AND created_by = 'cli'`: 1,
			`SELECT count(*) FROM sessions WHERE member_id = 1`: 2, `SELECT count(*) FROM sessions WHERE end_reason = 'second_factor_reset'`: 1,
			`SELECT count(*) FROM totp WHERE member_id = 1 AND secret = x'5ec2e7' AND last_step = 42`: 1,
			`SELECT count(*) FROM passkeys WHERE member_id = 1 AND credential_id = x'c1'`:             1,
			`SELECT count(*) FROM sign_in_attempts WHERE success = 1 AND member_id = 1`:               1, `SELECT count(*) FROM sign_in_attempts WHERE success = 0 AND member_id IS NULL`: 1,
			`SELECT count(*) FROM sqlite_master WHERE name = 'admin'`: 0,
		})
		m.ok(member, "anna", "en", now, now)
		m.ok(`INSERT INTO sessions (token_hash, member_id, created_at, last_seen_at, expires_at, created_ip, last_ip) VALUES (x'cc', 2, ?, ?, ?, 'ip', 'ip')`, now, now, now)
		m.ok(`INSERT INTO totp (member_id, secret, created_at) VALUES (2, x'02', ?)`, now)
		m.ok(`INSERT INTO passkeys (member_id, credential_id, name, credential, created_at) VALUES (2, x'c2', 'Phone', '{}', ?)`, now)
		m.down(6)
		m.counts(map[string]int{
			`SELECT count(*) FROM admin WHERE id = 1 AND username = 'Alex' AND jobs_seen_at = '` + now + `'`: 1,
			`SELECT count(*) FROM admin`: 1, `SELECT count(*) FROM sessions WHERE admin_id = 1`: 2, `SELECT count(*) FROM sessions`: 2,
			`SELECT count(*) FROM totp WHERE id = 1 AND secret = x'5ec2e7'`: 1, `SELECT count(*) FROM totp`: 1,
			`SELECT count(*) FROM passkeys WHERE credential_id = x'c1'`: 1, `SELECT count(*) FROM passkeys`: 1,
			`SELECT count(*) FROM pragma_table_info('sign_in_attempts') WHERE name = 'member_id'`: 0,
		})
		m.fail("second admin", `INSERT INTO admin (id, username, password_hash, language, created_at, password_changed_at) VALUES (2, 'b', 'h', 'en', ?, ?)`, now, now)
		m.up()
	})

	t.Run("00008..00010 up and down", func(t *testing.T) {
		m := openMig(t)
		m.down(7)
		m.ok(member, "alex", "ru", now, now)
		m.ok(member, "gone", "en", now, now)
		m.ok(`DELETE FROM members WHERE username = 'gone'`)
		m.ok(`INSERT INTO sessions (token_hash, member_id, created_at, last_seen_at, expires_at, created_ip, last_ip) VALUES (x'aa', 1, ?, ?, ?, 'ip', 'ip')`, now, now, now)
		m.ok(`INSERT INTO events (time, module, type, subject_type, subject_id, actor) VALUES (?, 'platform', 'admin.created', 'member', '1', 'cli'), (?, 'platform', 'admin.language_changed', 'member', '1', 'admin')`, now, now)
		m.ok(`INSERT INTO settings (key, value, updated_at) VALUES ('telegram.chat_id', '-1001', ?), ('telegram.chat_title', 'Home', ?), ('telegram.bot_username', 'bot', ?)`, now, now, now)
		m.ok(`INSERT INTO notification_rules (event_type, enabled, updated_at) VALUES ('admin.language_changed', 1, ?), ('auth.locked', 0, ?)`, now, now)
		m.ok(`INSERT INTO notifications (id, event_id, channel, lang, message, state, created_at) VALUES (40, 7, 'telegram', 'en', '{}', 'sent', ?), (41, 8, 'telegram', 'en', '{}', 'sent', ?)`, now, now)
		m.ok(`DELETE FROM notifications WHERE id = 41`)
		m.up()
		m.counts(map[string]int{
			`SELECT count(*) FROM member_access WHERE member_id = 1`:                                                    6,
			`SELECT count(*) FROM member_access WHERE member_id = 1 AND area = 'settings' AND level = 'manage'`:         1,
			`SELECT count(*) FROM events WHERE type IN ('member.added', 'member.language_changed')`:                     2,
			`SELECT count(*) FROM members WHERE id = 1 AND telegram_chat_id = '-1001' AND telegram_chat_title = 'Home'`: 1,
			`SELECT count(*) FROM settings WHERE key IN ('telegram.chat_id', 'telegram.chat_title')`:                    0,
			`SELECT count(*) FROM settings WHERE key = 'telegram.bot_username' AND value = 'bot'`:                       1,
			`SELECT count(*) FROM notification_rules WHERE member_id = 1 AND event_type = 'member.language_changed'`:    1,
			`SELECT count(*) FROM notifications WHERE id = 40 AND member_id = 1`:                                        1,
			`SELECT count(*) FROM sqlite_master WHERE instr(sql, '_new') > 0 OR instr(sql, '_old') > 0`:                 0,
		})
		m.ok(member, "anna", "en", now, now)
		m.ok(`UPDATE members SET telegram_chat_id = '77', telegram_chat_title = 'Other' WHERE id = 3`)
		m.ok(`INSERT INTO notification_rules (member_id, event_type, enabled, updated_at) VALUES (3, 'auth.locked', 1, ?)`, now)
		m.ok(`INSERT INTO notifications (event_id, channel, member_id, lang, message, state, created_at) VALUES (9, 'telegram', 1, 'en', '{}', 'queued', ?), (9, 'telegram', 3, 'en', '{}', 'queued', ?)`, now, now)
		m.counts(map[string]int{`SELECT id FROM members WHERE username = 'anna'`: 3, `SELECT max(id) FROM notifications`: 43})
		m.down(9)
		m.fail("telegram_chats dropped", `SELECT 1 FROM telegram_chats`)
		m.stepDown()
		m.counts(map[string]int{
			`SELECT count(*) FROM settings WHERE key = 'telegram.chat_id' AND value = '-1001'`:         1,
			`SELECT count(*) FROM settings WHERE key = 'telegram.chat_title' AND value = 'Home'`:       1,
			`SELECT count(*) FROM notification_rules`:                                                  2,
			`SELECT count(*) FROM notification_rules WHERE event_type = 'auth.locked' AND enabled = 0`: 1,
			`SELECT count(*) FROM notifications`:                                                       2,
			`SELECT count(*) FROM pragma_table_info('members') WHERE name LIKE 'telegram_%'`:           0,
		})
		m.ok(`DELETE FROM members WHERE id = 1`)
		m.counts(map[string]int{`SELECT count(*) FROM sessions`: 0, `SELECT count(*) FROM member_access`: 0})
		m.ok(member, "keep", "en", now, now)
		m.ok(`UPDATE members SET removed_at = ?, removed_by = 'member:4' WHERE id = 3`, now)
		m.ok(`INSERT INTO sessions (token_hash, member_id, created_at, last_seen_at, expires_at, created_ip, last_ip, ended_at, end_reason) VALUES (x'bb', 3, ?, ?, ?, 'ip', 'ip', ?, 'member_removed')`, now, now, now, now)
		m.ok(`INSERT INTO members (username, language, webauthn_user_id, created_at, created_by) VALUES ('pending', 'en', randomblob(32), ?, 'member:4')`, now)
		m.ok(`INSERT INTO events (time, module, type, subject_type, subject_id, actor) VALUES (?, 'platform', 'member.added', 'member', '4', 'member:4')`, now)
		m.stepDown()
		m.counts(map[string]int{
			`SELECT count(*) FROM members`: 1, `SELECT count(*) FROM members WHERE username = 'keep'`: 1, `SELECT count(*) FROM sessions`: 0,
			`SELECT count(*) FROM events WHERE type = 'admin.created'`: 1, `SELECT count(*) FROM events WHERE type = 'admin.language_changed'`: 1,
		})
		m.up()
	})
}
