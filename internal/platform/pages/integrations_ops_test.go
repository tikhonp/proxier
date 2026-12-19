package pages_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/notify/telegram"
	"github.com/tikhonp/proxier/internal/platform/sitetest"
	"github.com/tikhonp/proxier/internal/platform/sshx"
	"github.com/tikhonp/proxier/internal/platform/sshx/sshxtest"
	"golang.org/x/crypto/ssh"
)

const tgToken = "123456:PAGE-token"

func telegramSite(t *testing.T) (*sitetest.Site, *sitetest.Login, *telegram.Fake) {
	t.Helper()
	s := sitetest.New(t, sitetest.Options{})
	f := telegram.NewFake(t, tgToken)
	s.App.Telegram.BaseURL = f.URL()
	return s, s.SignIn(""), f
}
func saveToken(t *testing.T, l *sitetest.Login) {
	t.Helper()
	l.MustRedirect("/settings/integrations/telegram/token", vals("token", tgToken), "")
}
func setChat(t *testing.T, l *sitetest.Login, id, title string) {
	t.Helper()
	v := vals("chat_id", id)
	if title != "" {
		v.Set("chat_title", title)
	}
	l.MustRedirect("/settings/notifications/telegram/chat", v, "")
}
func chatOf(t *testing.T, s *sitetest.Site, id int64) string {
	t.Helper()
	m, err := s.App.Auth.Member(t.Context(), id)
	must(t, err)
	return m.TelegramChatID
}

func TestTelegramAndNotificationRules(t *testing.T) {
	s, l, f := telegramSite(t)
	setUpRe := regexp.MustCompile(`(?s)<a class="row int" href="([^"]+)".*?</a>`)
	intRows := func() map[string]bool {
		out := map[string]bool{}
		for _, m := range setUpRe.FindAllStringSubmatch(l.MustGet("/settings/integrations"), -1) {
			out[m[1]] = strings.Contains(m[0], `<span class="pc-btn pc-sm">Set up</span>`)
		}
		return out
	}
	rows := intRows()
	wantTrue(t, rows["/settings/integrations/telegram"] && !rows["/settings/integrations/tailnet"], "unconfigured rows")

	hl(t, l.MustGet("/settings/notifications"),
		ss{"job.failed", "backup.failed", `aria-checked="true"`, "default: on", "There is no Telegram bot yet", "/settings/integrations/telegram", `<details class="rules" open`, `<summary class="pc-title"><h2>`, ` events`},
		ss{"notification.failed"})
	l.MustRedirect("/settings/notifications/job.failed", vals("enabled", "0"), "/settings/notifications#rule-job.failed")
	has(t, l.MustGet("/settings/notifications"), `id="rule-job.failed"`, "1 changed")
	rules, err := s.App.Notify.Rules(t.Context(), 1, access.PresetOwner.Grant())
	must(t, err)
	for _, r := range rules {
		wantTrue(t, r.Type.Name != "job.failed" || (!r.Enabled && r.Default), "job.failed rule")
	}
	hl(t, l.MustGet("/settings/notifications?show=changed"), ss{"job.failed", "changed"}, ss{"backup.failed"})
	l.MustPost("/settings/notifications/no.such_type", vals("enabled", "1"), 404)
	l.MustPost("/settings/notifications/job.failed", vals("enabled", "maybe"), 400)

	hl(t, l.MustPost("/settings/integrations/telegram/token", vals("token", "654321:WRONG-token"), 422), ss{"Telegram refused this token."}, ss{"WRONG-token"})
	eq(t, setting(t, s, "telegram.bot_token"), "", "bad token saved")
	eq(t, setting(t, s, "telegram.bot_username"), "", "bad username saved")
	eq(t, len(f.Calls()), 1, "getMe calls")
	has(t, l.MustPost("/settings/notifications/telegram/detect", nil, 200), "Save a bot token first.")

	saveToken(t, l)
	wantTrue(t, !intRows()["/settings/integrations/telegram"], "configured Telegram still says Set up")
	eq(t, setting(t, s, "telegram.bot_username"), "proxier_test_bot", "bot username")
	hl(t, l.MustGet("/settings/integrations/telegram"), ss{"@proxier_test_bot"}, ss{"PAGE-token"})

	has(t, l.MustPost("/settings/notifications/telegram/detect", nil, 200), "No chats yet. Send /start to @proxier_test_bot and try again.")
	f.AddUpdate(`{"update_id":1,"message":{"chat":{"id":5,"type":"private","first_name":"Alex"}}}`)
	f.AddUpdate(`{"update_id":2,"message":{"chat":{"id":6,"type":"private","first_name":"Anna"}}}`)
	must(t, s.App.Bot.Poll(t.Context()))
	has(t, l.MustPost("/settings/notifications/telegram/detect", nil, 200), "Alex", `name="chat_id" value="5"`, `action="/settings/notifications/telegram/chat"`)
	has(t, l.MustPost("/settings/notifications/telegram/chat", vals("chat_id", "not a chat"), 422), "Must be a number, or @channel.")
	eq(t, chatOf(t, s, 1), "", "invalid chat saved")
	setChat(t, l, "5", "Alex")
	has(t, l.MustGet("/settings/notifications?saved=chat"), "Chat saved.", `>Alex <span class="muted">· 5</span>`)

	anna := s.Join("anna", access.Grant{}.With(access.Subscriptions, access.LevelOwn), "198.51.100.2:1")
	hl(t, anna.MustGet("/settings/notifications"),
		ss{"No chat yet.", `id="rule-auth.signed_in"`, `id="rule-auth.password_changed"`},
		ss{`value="5"`, "/settings/integrations/telegram", `id="rule-job.failed"`, `id="rule-member.added"`, `id="rule-backup.failed"`})
	has(t, anna.MustGet("/"), "Your notifications have nowhere to go")
	anna.MustPost("/settings/notifications/job.failed", vals("enabled", "0"), 404)
	anna.MustRedirect("/settings/notifications/auth.password_changed", vals("enabled", "0"), "")
	has(t, anna.MustGet("/settings/notifications"), "1 changed")
	lacks(t, l.MustGet("/settings/notifications"), "2 changed")

	hl(t, anna.MustPost("/settings/notifications/telegram/detect", nil, 200), ss{"Anna"}, ss{"Alex", `value="5"`})
	has(t, l.MustPost("/settings/notifications/telegram/detect", nil, 200), "Alex")

	f.Block("5")
	hl(t, l.MustPost("/settings/notifications/telegram/test", nil, 200), ss{"bot was blocked by the user"}, ss{"Sent.", tgToken})
	eq(t, chatOf(t, s, 1), "5", "chat lost")
	setChat(t, anna, "7", "Anna")
	lacks(t, anna.MustGet("/"), "nowhere to go")
	has(t, anna.MustPost("/settings/notifications/telegram/test", nil, 200), "Sent. Check the chat.")
	got := f.Sent()
	wantTrue(t, len(got) == 1 && got[0].ChatID == "7" && got[0].ButtonURL == "http://proxier.test/settings/notifications", "test send payload")
	setChat(t, anna, "", "")
	eq(t, chatOf(t, s, anna.Member), "", "chat not cleared")
}

func TestSSHBackupsAndTailnet(t *testing.T) {
	s := sitetest.New(t, sitetest.Options{})
	l, ctx := s.SignIn(""), context.Background()
	line, fp, err := s.App.SSH.PublicKey(ctx)
	must(t, err)
	pub, _, _, _, err := ssh.ParseAuthorizedKey([]byte(line))
	must(t, err)
	srv := sshxtest.NewServer(t, pub)
	tg := sshx.Target{Hop: sshx.Hop{Address: srv.Addr, User: "root", Subject: "server:1"}}
	c, err := s.App.SSH.Connect(ctx, tg, nil)
	must(t, err)
	_ = c.Close()
	old := ssh.FingerprintSHA256(srv.HostKey())
	srv.RotateHostKey()
	now := ssh.FingerprintSHA256(srv.HostKey())
	var changed *sshx.HostKeyChangedError
	_, err = s.App.SSH.Connect(ctx, tg, nil)
	wantTrue(t, errors.As(err, &changed), "want HostKeyChangedError")
	hosts, _ := s.App.SSH.KnownHosts(ctx)
	idStr := "/settings/ssh/hosts/" + i64s(hosts[0].ID)
	has(t, l.MustGet("/settings/general"), `href="/settings/ssh"`)
	has(t, l.MustGet("/settings/ssh"), srv.Addr, old, now, "Accept new key", "server:1", line, fp, "Regenerate")

	assertNeedsCSRF(t, l, vals(), idStr+"/accept", idStr+"/forget")
	hs, _ := s.App.SSH.KnownHosts(ctx)
	wantTrue(t, len(hs) == 1 && hs[0].PendingFingerprint == now, "refused request changed host")
	l.MustRedirect(idStr+"/accept", nil, "")
	ev := s.Events("ssh.host_key_accepted")
	wantTrue(t, len(ev) == 1 && ev[0].Actor == events.MemberActor(1) && ev[0].Payload["old"] == old && ev[0].Payload["new"] == now, "accept event")
	hl(t, l.MustGet("/settings/ssh"), ss{now}, ss{"Accept new key"})
	l.MustRedirect(idStr+"/accept", nil, "")
	eq(t, len(s.Events("ssh.host_key_accepted")), 1, "second accept event")
	l.MustRedirect(idStr+"/forget", nil, "")
	hs, _ = s.App.SSH.KnownHosts(ctx)
	eq(t, len(hs), 0, "host still pinned")
	l.MustPost(idStr+"/forget", nil, 404)
	l.MustPost("/settings/ssh/hosts/nope/accept", nil, 404)

	l.MustRedirect("/settings/ssh/regenerate", nil, "/settings/ssh?saved=regenerated")
	_, after, _ := s.App.SSH.PublicKey(ctx)
	wantTrue(t, after != fp, "key not replaced")
	genEv := s.Events("ssh.key_generated")
	wantTrue(t, len(genEv) == 2 && genEv[1].Payload["regenerated"] == true, "regen event")
	has(t, l.MustPost("/settings/ssh/personal-keys", vals("keys", "# mine\nnot a key\r\n"), 422), "line 2 is not a public key", "not a key")
	good := "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOMqqnkVzrm0SdG6UOoqKLsabgH5C9okWi0dh2l9GKJl me@laptop"
	l.MustRedirect("/settings/ssh/personal-keys", vals("keys", good+"\r\n\r\n"), "")
	has(t, l.MustGet("/settings/ssh?saved=keys"), good, "Personal keys saved.")

	code(t, l.Get("/settings/backups/latest"), 404)
	so := s.Do(sitetest.Req{Path: "/settings/backups/latest"}).Code
	wantTrue(t, so == 303 || so == 401 || so == 302, "signed out backups/latest")
	hl(t, l.MustGet("/settings/backups"), ss{"No backups yet.", "Back up now"}, ss{"Download latest"})
	loc := l.MustRedirect("/settings/backups/run", nil, "/jobs/*")
	eq(t, l.MustRedirect("/settings/backups/run", nil, "/jobs/*"), loc, "idempotent backup run")
	has(t, l.MustGet(loc), "Database backup")
	l.MustPost("/settings/backups", vals("backups.time", "25:99", "backups.keep", "14"), 422)
	l.MustRedirect("/settings/backups", vals("backups.time", "02:15", "backups.keep", "7"), "/settings/backups?saved=1")
	has(t, l.MustGet("/settings/backups?saved=1"), `value="02:15"`)

	dir := s.App.Backup.Dir()
	must(t, os.MkdirAll(dir, 0o700))
	for name, content := range map[string]string{
		"proxier-2026-10-05.db": "older", "proxier-2026-10-06.db": "the newest snapshot",
		".proxier-2026-10-07.db.tmp": "half written", "proxier-2026-10-07.db.tmp": "half written too",
	} {
		must(t, os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600))
	}
	rec := l.Get("/settings/backups/latest")
	eq(t, expect(t, rec, 200), "the newest snapshot", "latest content")
	eq(t, rec.Header().Get("Content-Disposition"), `attachment; filename="proxier-2026-10-06.db"`, "disposition")
	wantTrue(t, strings.Contains(rec.Header().Get("Cache-Control"), "no-store"), "backup no-store")

	has(t, l.MustGet("/settings/integrations/tailnet"), "Tailnet", "off", "Pre-auth key", "Re-authenticate")
	has(t, l.MustGet("/settings/integrations"), "/settings/integrations/tailnet")
	has(t, l.MustPost("/settings/integrations/tailnet/reauth", vals("authkey", "  "), 422), "Paste a pre-auth key.")
}
