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

func up(t *testing.T, d *db.DB) {
	t.Helper()
	if err := db.MigrateUp(context.Background(), d, dbtest.Discard, dbtest.Platform); err != nil {
		t.Fatalf("up: %v", err)
	}
}

func checkCounts(t *testing.T, d *db.DB, checks map[string]int) {
	t.Helper()
	for q, want := range checks {
		if got := dbtest.Count(t, d, q); got != want {
			t.Errorf("%s = %d, want %d", q, got, want)
		}
	}
}

func TestPlatformMigrationsRoundTrip(t *testing.T) {
	dbtest.RoundTrip(t, dbtest.Platform, "", 19)
}

func TestSchemaConstraintsAndCascades(t *testing.T) {
	t.Run("auth, sessions, second factor, and non-reused member IDs", func(t *testing.T) {
		d := dbtest.Open(t)
		dbtest.MustExec(t, d, member, "alex", "en", now, now)
		dbtest.MustExec(t, d, member, "anna", "ru", now, now)
		dbtest.MustFail(t, d, "case-insensitive dup", member, "Alex", "en", now, now)
		dbtest.MustFail(t, d, "unknown language", `UPDATE members SET language = 'de'`)
		dbtest.MustFail(t, d, "empty username", member, "", "en", now, now)

		ins := `INSERT INTO sessions (token_hash, member_id, created_at, last_seen_at, expires_at, created_ip, last_ip, ended_at, end_reason) VALUES (?, ?, ?, ?, ?, 'ip', 'ip', ?, ?)`
		dbtest.MustExec(t, d, ins, []byte("t1"), 1, now, now, now, nil, nil)
		dbtest.MustExec(t, d, ins, []byte("t5"), 2, now, now, now, now, "second_factor_reset")
		for what, args := range map[string][]any{
			"dup token":        {[]byte("t1"), 1, now, now, now, nil, nil},
			"no member":        {[]byte("t0"), 9, now, now, now, nil, nil},
			"ended no reason":  {[]byte("t2"), 1, now, now, now, now, nil},
			"reason not ended": {[]byte("t3"), 1, now, now, now, nil, "signed_out"},
			"unknown reason":   {[]byte("t4"), 1, now, now, now, now, "expired"},
		} {
			dbtest.MustFail(t, d, what, ins, args...)
		}
		dbtest.MustExec(t, d, `INSERT INTO totp (member_id, secret, created_at) VALUES (1, x'01', ?), (2, x'02', ?)`, now, now)
		dbtest.MustFail(t, d, "second totp", `INSERT INTO totp (member_id, secret, created_at) VALUES (1, x'03', ?)`, now)
		dbtest.MustFail(t, d, "orphan totp", `INSERT INTO totp (member_id, secret, created_at) VALUES (9, x'03', ?)`, now)
		pk := `INSERT INTO passkeys (member_id, credential_id, name, credential, created_at) VALUES (?, ?, ?, '{}', ?)`
		dbtest.MustExec(t, d, pk, 1, []byte("c1"), "MacBook", now)
		dbtest.MustFail(t, d, "dup cred", pk, 2, []byte("c1"), "Phone", now)
		dbtest.MustFail(t, d, "empty name", pk, 1, []byte("c2"), "", now)
		dbtest.MustFail(t, d, "orphan passkey", pk, 9, []byte("c3"), "Key", now)

		dbtest.MustExec(t, d, `DELETE FROM members WHERE id = 2`)
		dbtest.MustExec(t, d, member, "c", "en", now, now)
		if dbtest.Count(t, d, `SELECT id FROM members WHERE username = 'c'`) != 3 || dbtest.Count(t, d, `SELECT count(*) FROM sessions`) != 1 {
			t.Fatal("member ID reuse or session cascade failed")
		}
		dbtest.MustFail(t, d, "bad success", `INSERT INTO sign_in_attempts (ip, time, success) VALUES ('ip', ?, 2)`, now)
		dbtest.MustExec(t, d, `INSERT INTO sign_in_attempts (ip, time, success, member_id) VALUES ('ip', ?, 0, NULL)`, now)
	})

	t.Run("jobs, notifications, ssh, access, setup links, telegram chats", func(t *testing.T) {
		d := dbtest.Open(t)
		job := `INSERT INTO jobs (queue, type, coalescing_key, state, attempt, max_attempts, run_after, created_by, created_at) VALUES ('checks', ?, ?, ?, ?, 1, ?, 'system', ?)`
		dbtest.MustExec(t, d, job, "servers.check", "12", "queued", 0, now, now)
		dbtest.MustFail(t, d, "dup coalescing", job, "servers.check", "12", "queued", 0, now, now)
		dbtest.MustExec(t, d, job, "servers.redeploy", "12", "queued", 0, now, now)
		dbtest.MustExec(t, d, job, "servers.check", "12", "running", 1, now, now)
		dbtest.MustExec(t, d, job, "servers.check", "", "queued", 0, now, now)
		dbtest.MustExec(t, d, job, "servers.check", "", "queued", 0, now, now)
		dbtest.MustFail(t, d, "huge payload", `INSERT INTO jobs (queue, type, state, max_attempts, run_after, created_by, created_at, payload) VALUES ('checks', 'x', 'queued', 1, ?, 's', ?, ?)`, now, now, strings.Repeat("a", 65537))
		dbtest.MustFail(t, d, "bad state", job, "x", "", "paused", 0, now, now)
		dbtest.MustFail(t, d, "bad quiet", `UPDATE jobs SET quiet = 2`)
		dbtest.MustExec(t, d, `INSERT INTO job_steps (job_id, idx, name, state) VALUES (1, 0, 'a', 'pending')`)
		dbtest.MustFail(t, d, "dup step", `INSERT INTO job_steps (job_id, idx, name, state) VALUES (1, 1, 'a', 'pending')`)
		line := `INSERT INTO job_log_lines (job_id, seq, time, level, attempt, text) VALUES (1, ?, ?, 'info', 1, ?)`
		dbtest.MustExec(t, d, line, 1, now, "hello")
		dbtest.MustFail(t, d, "dup seq", line, 1, now, "again")
		dbtest.MustFail(t, d, "long line", line, 2, now, strings.Repeat("a", 4101))
		dbtest.MustExec(t, d, `INSERT INTO jobs (queue, type, state, max_attempts, run_after, created_by, created_at, retry_of) VALUES ('checks', 'x', 'queued', 1, ?, 's', ?, 1)`, now, now)
		dbtest.MustExec(t, d, `DELETE FROM jobs WHERE id = 1`)
		dbtest.MustExec(t, d, `INSERT INTO schedules (name, next_run_at) VALUES ('platform.backup', ?)`, now)
		checkCounts(t, d, map[string]int{
			`SELECT count(*) FROM job_steps`: 0, `SELECT count(*) FROM job_log_lines`: 0,
			`SELECT count(*) FROM jobs WHERE type = 'x' AND retry_of IS NULL`: 1,
			`SELECT enabled FROM schedules`:                                   1,
		})

		// Notifications & rules.
		dbtest.MustExec(t, d, member, "alex", "en", now, now)
		insN := `INSERT INTO notifications (event_id, channel, member_id, lang, message, state, created_at) VALUES (7, 'telegram', ?, 'en', '{}', 'queued', ?) ON CONFLICT DO NOTHING`
		dbtest.MustExec(t, d, insN, 1, now)
		dbtest.MustExec(t, d, insN, 1, now)
		dbtest.MustExec(t, d, insN, 2, now)
		dbtest.MustFail(t, d, "bad lang", `INSERT INTO notifications (event_id, channel, member_id, lang, message, state, created_at) VALUES (8, 'telegram', 1, 'de', '{}', 'queued', ?)`, now)
		dbtest.MustFail(t, d, "no member", `INSERT INTO notifications (event_id, channel, lang, message, state, created_at) VALUES (8, 'telegram', 'en', '{}', 'queued', ?)`, now)
		dbtest.MustFail(t, d, "bad state", `UPDATE notifications SET state = 'lost'`)
		rule := `INSERT INTO notification_rules (member_id, event_type, enabled, updated_at) VALUES (?, 'auth.signed_in', 0, ?)`
		dbtest.MustExec(t, d, rule, 1, now)
		dbtest.MustFail(t, d, "dup rule", rule, 1, now)
		dbtest.MustFail(t, d, "orphan rule", rule, 9, now)
		dbtest.MustFail(t, d, "bad enabled", `UPDATE notification_rules SET enabled = 2`)
		dbtest.MustFail(t, d, "long chat ID", `UPDATE members SET telegram_chat_id = ? WHERE id = 1`, strings.Repeat("1", 65))

		// SSH tables.
		idQ := `INSERT INTO ssh_identity (id, private_key, public_key, fingerprint, created_at) VALUES (?, x'00', 'pk', 'SHA256:x', ?)`
		dbtest.MustExec(t, d, idQ, 1, now)
		dbtest.MustFail(t, d, "second identity", idQ, 2, now)
		host := `INSERT INTO known_hosts (address, key_type, public_key, fingerprint, first_seen_at, accepted_at, pending_public_key, pending_fingerprint) VALUES (?, 'ssh-ed25519', x'01', 'SHA256:a', ?, ?, ?, ?)`
		dbtest.MustExec(t, d, host, "1.2.3.4:22", now, now, nil, nil)
		dbtest.MustFail(t, d, "dup address", host, "1.2.3.4:22", now, now, nil, nil)
		dbtest.MustFail(t, d, "pending no fp", host, "5.6.7.8:22", now, now, []byte{2}, nil)
		dbtest.MustExec(t, d, host, "5.6.7.8:22", now, now, []byte{2}, "SHA256:b")

		// Access & setup links & telegram_chats.
		acc := `INSERT INTO member_access (member_id, area, level) VALUES (?, ?, ?)`
		dbtest.MustExec(t, d, acc, 1, "servers", "view")
		dbtest.MustExec(t, d, acc, 1, "activity", "all")
		dbtest.MustExec(t, d, acc, 1, "routerscripts", "own")
		for what, args := range map[string][]any{
			"dup area": {1, "servers", "manage"}, "view subs": {1, "subscriptions", "view"},
			"view settings": {1, "settings", "view"}, "none": {1, "routing", "none"},
			"unknown area": {1, "members", "manage"}, "orphan": {9, "settings", "manage"},
		} {
			dbtest.MustFail(t, d, what, acc, args...)
		}
		dbtest.MustExec(t, d, `UPDATE members SET removed_at = ?, removed_by = 'member:2' WHERE id = 1`, now)
		dbtest.MustExec(t, d, member, "Alex", "en", now, now)
		dbtest.MustFail(t, d, "removed no by", `UPDATE members SET removed_by = NULL WHERE id = 1`)
		dbtest.MustExec(t, d, `INSERT INTO members (username, language, webauthn_user_id, created_at, created_by) VALUES ('boris', 'en', randomblob(32), ?, 'member:2')`, now)
		dbtest.MustFail(t, d, "pw no time", `UPDATE members SET password_hash = 'h' WHERE username = 'boris'`)
		link := `INSERT INTO member_setup_links (member_id, token_lookup, token, created_at, created_by, expires_at, ended_at, end_reason) VALUES (?, ?, ?, ?, 'member:2', ?, ?, ?)`
		dbtest.MustExec(t, d, link, 3, []byte("l1"), []byte("sealed"), now, now, nil, nil)
		for what, args := range map[string][]any{
			"second open": {3, []byte("l2"), []byte("sealed"), now, now, nil, nil},
			"dup lookup":  {2, []byte("l1"), nil, now, now, now, "used"},
			"ended token": {3, []byte("l3"), []byte("sealed"), now, now, now, "used"},
			"no reason":   {3, []byte("l4"), nil, now, now, now, nil},
			"bad reason":  {3, []byte("l5"), nil, now, now, now, "expired"},
		} {
			dbtest.MustFail(t, d, what, link, args...)
		}
		dbtest.MustExec(t, d, link, 3, []byte("l6"), nil, now, now, now, "replaced")
		dbtest.MustExec(t, d, `INSERT INTO telegram_chats (chat_id, type, title, heard_at) VALUES (5, 'private', 'Alex', ?)`, now)
		dbtest.MustFail(t, d, "dup chat", `INSERT INTO telegram_chats (chat_id, type, title, heard_at) VALUES (5, 'group', 'Family', ?)`, now)
		dbtest.MustFail(t, d, "bad chat type", `INSERT INTO telegram_chats (chat_id, type, title, heard_at) VALUES (6, 'bot', 'x', ?)`, now)
		dbtest.MustFail(t, d, "long title", `INSERT INTO telegram_chats (chat_id, type, title, heard_at) VALUES (7, 'group', ?, ?)`, strings.Repeat("x", 257), now)
		dbtest.MustExec(t, d, `DELETE FROM members WHERE id = 1`)
		checkCounts(t, d, map[string]int{`SELECT count(*) FROM notifications`: 2, `SELECT count(*) FROM notification_rules`: 0})
	})
}

func TestUpgradeAndDowngradeDataPreservation(t *testing.T) {
	t.Run("00006 second factor preserves sessions and user handle", func(t *testing.T) {
		d := dbtest.Open(t)
		dbtest.DownTo(t, d, dbtest.Platform, 5)
		dbtest.MustExec(t, d, `INSERT INTO admin (id, username, password_hash, language, created_at, password_changed_at) VALUES (1, 'a', 'h', 'en', ?, ?)`, now, now)
		dbtest.MustExec(t, d, `INSERT INTO sessions (token_hash, admin_id, created_at, last_seen_at, expires_at, created_ip, last_ip) VALUES (x'aa', 1, ?, ?, ?, 'ip', 'ip')`, now, now, now)
		up(t, d)
		checkCounts(t, d, map[string]int{`SELECT count(*) FROM sessions WHERE token_hash = x'aa'`: 1, `SELECT length(webauthn_user_id) FROM members`: 32})
		dbtest.MustExec(t, d, `DELETE FROM members`)
		checkCounts(t, d, map[string]int{`SELECT count(*) FROM sessions`: 0})
	})

	t.Run("00007 members up and down", func(t *testing.T) {
		d := dbtest.Open(t)
		dbtest.DownTo(t, d, dbtest.Platform, 6)
		dbtest.MustExec(t, d, `INSERT INTO admin (id, username, password_hash, language, created_at, password_changed_at, jobs_seen_at, webauthn_user_id) VALUES (1, 'Alex', 'h', 'ru', ?, ?, ?, x'0102')`, now, now, now)
		dbtest.MustExec(t, d, `INSERT INTO sessions (token_hash, admin_id, created_at, last_seen_at, expires_at, created_ip, last_ip, ended_at, end_reason) VALUES (x'aa', 1, ?, ?, ?, 'ip', 'ip', ?, 'second_factor_reset'), (x'bb', 1, ?, ?, ?, 'ip', 'ip', NULL, NULL)`, now, now, now, now, now, now, now)
		dbtest.MustExec(t, d, `INSERT INTO totp (id, secret, created_at, last_step) VALUES (1, x'5ec2e7', ?, 42)`, now)
		dbtest.MustExec(t, d, `INSERT INTO passkeys (credential_id, name, credential, created_at, last_used_at) VALUES (x'c1', 'MacBook', '{}', ?, ?)`, now, now)
		dbtest.MustExec(t, d, `INSERT INTO sign_in_attempts (ip, time, success) VALUES ('1.1.1.1', ?, 1), ('2.2.2.2', ?, 0)`, now, now)
		up(t, d)
		checkCounts(t, d, map[string]int{
			`SELECT count(*) FROM members WHERE id = 1 AND username = 'Alex' AND language = 'ru' AND webauthn_user_id = x'0102' AND created_by = 'cli'`: 1,
			`SELECT count(*) FROM sessions WHERE member_id = 1`:                                       2,
			`SELECT count(*) FROM totp WHERE member_id = 1 AND secret = x'5ec2e7' AND last_step = 42`: 1,
			`SELECT count(*) FROM passkeys WHERE member_id = 1 AND credential_id = x'c1'`:             1,
			`SELECT count(*) FROM sign_in_attempts WHERE success = 1 AND member_id = 1`:               1,
			`SELECT count(*) FROM sign_in_attempts WHERE success = 0 AND member_id IS NULL`:           1,
			`SELECT count(*) FROM sqlite_master WHERE name = 'admin'`:                                 0,
		})
		dbtest.MustExec(t, d, member, "anna", "en", now, now)
		dbtest.MustExec(t, d, `INSERT INTO sessions (token_hash, member_id, created_at, last_seen_at, expires_at, created_ip, last_ip) VALUES (x'cc', 2, ?, ?, ?, 'ip', 'ip')`, now, now, now)
		dbtest.DownTo(t, d, dbtest.Platform, 6)
		checkCounts(t, d, map[string]int{`SELECT count(*) FROM admin WHERE username = 'Alex'`: 1, `SELECT count(*) FROM sessions`: 2, `SELECT count(*) FROM pragma_table_info('sign_in_attempts') WHERE name = 'member_id'`: 0})
		dbtest.MustFail(t, d, "second admin", `INSERT INTO admin (id, username, password_hash, language, created_at, password_changed_at) VALUES (2, 'b', 'h', 'en', ?, ?)`, now, now)
		up(t, d)
	})

	t.Run("00008 access and 00009 member notifications and 00010 telegram_chats", func(t *testing.T) {
		d := dbtest.Open(t)
		dbtest.DownTo(t, d, dbtest.Platform, 7)
		dbtest.MustExec(t, d, member, "alex", "ru", now, now)
		dbtest.MustExec(t, d, `INSERT INTO sessions (token_hash, member_id, created_at, last_seen_at, expires_at, created_ip, last_ip) VALUES (x'aa', 1, ?, ?, ?, 'ip', 'ip')`, now, now, now)
		dbtest.MustExec(t, d, `INSERT INTO events (time, module, type, subject_type, subject_id, actor) VALUES (?, 'platform', 'admin.created', 'member', '1', 'cli'), (?, 'platform', 'admin.language_changed', 'member', '1', 'admin')`, now, now)
		dbtest.MustExec(t, d, `INSERT INTO settings (key, value, updated_at) VALUES ('telegram.chat_id', '-1001', ?), ('telegram.chat_title', 'Home', ?), ('telegram.bot_username', 'bot', ?)`, now, now, now)
		dbtest.MustExec(t, d, `INSERT INTO notification_rules (event_type, enabled, updated_at) VALUES ('admin.language_changed', 1, ?), ('auth.locked', 0, ?)`, now, now)
		dbtest.MustExec(t, d, `INSERT INTO notifications (id, event_id, channel, lang, message, state, created_at) VALUES (40, 7, 'telegram', 'en', '{}', 'sent', ?), (41, 8, 'telegram', 'en', '{}', 'sent', ?)`, now, now)
		dbtest.MustExec(t, d, `DELETE FROM notifications WHERE id = 41`)
		up(t, d)
		checkCounts(t, d, map[string]int{
			`SELECT count(*) FROM member_access WHERE member_id = 1`:                                                    6,
			`SELECT count(*) FROM events WHERE type IN ('member.added', 'member.language_changed')`:                     2,
			`SELECT count(*) FROM members WHERE id = 1 AND telegram_chat_id = '-1001' AND telegram_chat_title = 'Home'`: 1,
			`SELECT count(*) FROM settings WHERE key IN ('telegram.chat_id', 'telegram.chat_title')`:                    0,
			`SELECT count(*) FROM notification_rules WHERE member_id = 1 AND event_type = 'member.language_changed'`:    1,
			`SELECT count(*) FROM notifications WHERE id = 40 AND member_id = 1`:                                        1,
			`SELECT count(*) FROM sqlite_master WHERE instr(sql, '_new') > 0 OR instr(sql, '_old') > 0`:                 0,
		})
		dbtest.MustExec(t, d, `INSERT INTO notifications (event_id, channel, member_id, lang, message, state, created_at) VALUES (9, 'telegram', 1, 'en', '{}', 'queued', ?)`, now)
		if dbtest.Count(t, d, `SELECT max(id) FROM notifications`) != 42 {
			t.Fatal("notification autoincrement sequence lost")
		}

		// Step down 10 -> 9 -> 8 -> 7 and verify downgrade invariants.
		dbtest.DownTo(t, d, dbtest.Platform, 9)
		dbtest.MustFail(t, d, "telegram_chats dropped", `SELECT 1 FROM telegram_chats`)
		dbtest.DownTo(t, d, dbtest.Platform, 8)
		checkCounts(t, d, map[string]int{
			`SELECT count(*) FROM settings WHERE key = 'telegram.chat_id' AND value = '-1001'`: 1,
			`SELECT count(*) FROM pragma_table_info('members') WHERE name LIKE 'telegram_%'`:   0,
		})
		dbtest.DownTo(t, d, dbtest.Platform, 7)
		checkCounts(t, d, map[string]int{
			`SELECT count(*) FROM events WHERE type = 'admin.created'`:          1,
			`SELECT count(*) FROM events WHERE type = 'admin.language_changed'`: 1,
		})
		up(t, d)
	})
}
