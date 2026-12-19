package pages_test

import (
	"net/url"
	"regexp"
	"strings"
	"testing"

	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/notify/telegram"
	"github.com/tikhonp/proxier/internal/platform/sitetest"
)

const tgToken = "123456:PAGE-token"

func telegramSite(t *testing.T) (*sitetest.Site, *sitetest.Login, *telegram.Fake) {
	t.Helper()
	s := sitetest.New(t, sitetest.Options{})
	f := telegram.NewFake(t, tgToken)
	s.App.Telegram.BaseURL = f.URL()
	return s, s.SignIn(""), f
}

func poll(t *testing.T, s *sitetest.Site) {
	t.Helper()
	sitetest.Must(t, s.App.Bot.Poll(t.Context()))
}

func saveToken(t *testing.T, l *sitetest.Login) {
	t.Helper()
	l.MustRedirect("/settings/integrations/telegram/token", url.Values{"token": {tgToken}}, "")
}

func setChat(t *testing.T, l *sitetest.Login, id, title string) {
	t.Helper()
	v := url.Values{"chat_id": {id}}
	if title != "" {
		v.Set("chat_title", title)
	}
	l.MustRedirect("/settings/notifications/telegram/chat", v, "")
}

func chatOf(t *testing.T, s *sitetest.Site, id int64) string {
	t.Helper()
	m, err := s.App.Auth.Member(t.Context(), id)
	sitetest.Must(t, err)
	return m.TelegramChatID
}

func TestInvalidBotTokenSavesNothing(t *testing.T) {
	s, l, f := telegramSite(t)
	body := l.MustPost("/settings/integrations/telegram/token", url.Values{"token": {"654321:WRONG-token"}}, 422)
	sitetest.MustContain(t, body, "Telegram refused this token.")
	sitetest.MustNotContain(t, body, "WRONG-token")
	for _, key := range []string{"telegram.bot_token", "telegram.bot_username"} {
		if got, _ := s.App.Settings.Get(t.Context(), key); got != "" {
			t.Errorf("%s saved as %q", key, got)
		}
	}
	if len(f.Calls()) != 1 {
		t.Errorf("%d calls, want only getMe", len(f.Calls()))
	}
	saveToken(t, l)
	if got, _ := s.App.Settings.Get(t.Context(), "telegram.bot_username"); got != "proxier_test_bot" {
		t.Errorf("username %q", got)
	}
	page := l.MustGet("/settings/integrations/telegram")
	sitetest.MustContain(t, page, "@proxier_test_bot")
	sitetest.MustNotContain(t, page, "PAGE-token")
}

func TestDetectChatWithoutUpdates(t *testing.T) {
	s, l, f := telegramSite(t)
	sitetest.MustContain(t, l.MustPost("/settings/notifications/telegram/detect", nil, 200), "Save a bot token first.")
	saveToken(t, l)
	sitetest.MustContain(t, l.MustPost("/settings/notifications/telegram/detect", nil, 200), "No chats yet. Send /start to @proxier_test_bot and try again.")

	f.AddUpdate(`{"update_id":1,"message":{"chat":{"id":5,"type":"private","first_name":"Alex"}}}`)
	poll(t, s)
	sitetest.MustContain(t, l.MustPost("/settings/notifications/telegram/detect", nil, 200),
		"Alex", `name="chat_id" value="5"`, `action="/settings/notifications/telegram/chat"`)
	setChat(t, l, "5", "Alex")
	if got := chatOf(t, s, 1); got != "5" {
		t.Fatalf("member 1's chat %q", got)
	}
	sitetest.MustContain(t, l.MustGet("/settings/notifications?saved=chat"), "Chat saved.", `>Alex <span class="muted">· 5</span>`)
}

func TestDetectChatLeavesOutOtherMembersChats(t *testing.T) {
	s, l, f := telegramSite(t)
	saveToken(t, l)
	setChat(t, l, "5", "Alex")
	anna := s.Join("anna", access.PresetViewer.Grant(), "198.51.100.2:1")
	f.AddUpdate(`{"update_id":1,"message":{"chat":{"id":5,"type":"private","first_name":"Alex"}}}`)
	f.AddUpdate(`{"update_id":2,"message":{"chat":{"id":6,"type":"private","first_name":"Anna"}}}`)
	poll(t, s)
	body := anna.MustPost("/settings/notifications/telegram/detect", nil, 200)
	sitetest.MustContain(t, body, "Anna")
	sitetest.MustNotContain(t, body, "Alex", `value="5"`)
	sitetest.MustContain(t, l.MustPost("/settings/notifications/telegram/detect", nil, 200), "Alex")
}

func TestSendTestErrorKeepsChat(t *testing.T) {
	s, l, f := telegramSite(t)
	saveToken(t, l)
	f.Block("5")
	setChat(t, l, "5", "Alex")
	body := l.MustPost("/settings/notifications/telegram/test", nil, 200)
	sitetest.MustContain(t, body, "bot was blocked by the user")
	sitetest.MustNotContain(t, body, "Sent.", tgToken)
	if got := chatOf(t, s, 1); got != "5" {
		t.Errorf("chat %q, want it saved anyway", got)
	}

	setChat(t, l, "6", "")
	sitetest.MustContain(t, l.MustPost("/settings/notifications/telegram/test", nil, 200), "Sent. Check the chat.")
	if got := f.Sent(); len(got) != 1 || got[0].ChatID != "6" || got[0].ButtonURL != "http://proxier.test/settings/notifications" {
		t.Fatalf("%+v", got)
	}
}

func TestEachMemberHasTheirOwnChat(t *testing.T) {
	s, l, f := telegramSite(t)
	saveToken(t, l)
	setChat(t, l, "5", "")
	anna := s.Join("anna", access.Grant{}, "198.51.100.2:1")
	page := anna.MustGet("/settings/notifications")
	sitetest.MustContain(t, page, "No chat yet.")
	sitetest.MustNotContain(t, page, `value="5"`, "/settings/integrations/telegram")
	sitetest.MustContain(t, anna.MustGet("/"), "Your notifications have nowhere to go")

	setChat(t, anna, "7", "Anna")
	if chatOf(t, s, 1) != "5" || chatOf(t, s, anna.Member) != "7" {
		t.Fatalf("chats %q and %q", chatOf(t, s, 1), chatOf(t, s, anna.Member))
	}
	sitetest.MustNotContain(t, anna.MustGet("/"), "nowhere to go")
	sitetest.MustContain(t, anna.MustPost("/settings/notifications/telegram/test", nil, 200), "Sent.")
	if got := f.Sent(); len(got) != 1 || got[0].ChatID != "7" {
		t.Fatalf("%+v", got)
	}
	setChat(t, anna, "", "")
	if got := chatOf(t, s, anna.Member); got != "" {
		t.Fatalf("chat %q", got)
	}
}

func TestInvalidChatIDIsRefused(t *testing.T) {
	s, l, _ := telegramSite(t)
	sitetest.MustContain(t, l.MustPost("/settings/notifications/telegram/chat", url.Values{"chat_id": {"not a chat"}}, 422), "Must be a number, or @channel.")
	if got := chatOf(t, s, 1); got != "" {
		t.Errorf("saved %q", got)
	}
}

func TestUnconfiguredIntegrationSaysSetUp(t *testing.T) {
	_, l, _ := telegramSite(t)
	setUp := regexp.MustCompile(`(?s)<a class="row int" href="([^"]+)".*?</a>`)
	rows := func() map[string]bool {
		out := map[string]bool{}
		for _, m := range setUp.FindAllStringSubmatch(l.MustGet("/settings/integrations"), -1) {
			out[m[1]] = strings.Contains(m[0], `<span class="pc-btn pc-sm">Set up</span>`)
		}
		return out
	}
	if got := rows(); !got["/settings/integrations/telegram"] || got["/settings/integrations/tailnet"] {
		t.Errorf("unconfigured: %v", got)
	}
	saveToken(t, l)
	if rows()["/settings/integrations/telegram"] {
		t.Error("a configured Telegram still says Set up")
	}
}
