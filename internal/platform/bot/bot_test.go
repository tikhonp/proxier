package bot_test

import (
	"context"
	"errors"
	"html"
	"io/fs"
	"strings"
	"testing"
	"time"

	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/bot"
	"github.com/tikhonp/proxier/internal/platform/i18n"
	"github.com/tikhonp/proxier/internal/platform/module"
	"github.com/tikhonp/proxier/internal/platform/notify/telegram"
	"github.com/tikhonp/proxier/internal/platform/sitetest"
)

const token = "123456:BOT-token"

type testModule struct{}

func (testModule) Name() string      { return "bottest" }
func (testModule) Migrations() fs.FS { return nil }
func (testModule) Messages() i18n.Messages {
	return i18n.Messages{"bottest.echo": {EN: "Echo something", RU: "Повторить"}, "bottest.boom": {EN: "Fail", RU: "Сломаться"}, "bottest.servers": {EN: "Servers", RU: "Серверы"}}
}
func (testModule) BotCommands() []bot.Command {
	pick := func(said string) bot.Handler {
		return func(_ context.Context, r bot.Request) (bot.Reply, error) {
			var choices []bot.Choice
			for _, c := range []string{"A", "B"} {
				choices = append(choices, bot.Choice{Label: c, Then: func(_ context.Context, r bot.Request) (bot.Reply, error) {
					return bot.Reply{Text: "member " + r.Actor + " said " + said + " and picked " + c, Code: "<secret>", Link: &bot.Link{Text: "Open", URL: "https://proxier.test/x"}}, nil
				}})
			}
			return bot.Reply{Text: "pick one", Choices: choices}, nil
		}
	}
	return []bot.Command{
		{Name: "echo", Area: access.Subscriptions, Level: access.LevelOwn, Help: "bottest.echo", Run: func(ctx context.Context, r bot.Request) (bot.Reply, error) {
			if r.Text != "" {
				return pick(r.Text)(ctx, r)
			}
			return bot.Reply{Text: "say something", Ask: func(ctx context.Context, r bot.Request) (bot.Reply, error) { return pick(r.Text)(ctx, r) }}, nil
		}},
		{Name: "boom", Area: access.Subscriptions, Level: access.LevelOwn, Help: "bottest.boom", Run: func(context.Context, bot.Request) (bot.Reply, error) { return bot.Reply{}, errors.New("boom") }},
		{Name: "servers", Area: access.Servers, Level: access.LevelManage, Help: "bottest.servers", Run: func(context.Context, bot.Request) (bot.Reply, error) { return bot.Reply{Text: "servers"}, nil }},
	}
}

func TestBotConversationsMenuAccessAndChats(t *testing.T) {
	s, f := sitetest.New(t, sitetest.Options{Modules: []module.Module{testModule{}}}), telegram.NewFake(t, token)
	s.App.Telegram.BaseURL = f.URL()
	now := time.Date(2026, 10, 7, 12, 0, 0, 0, time.UTC)
	s.App.Bot.Now = func() time.Time { return now }
	check := func(ok bool, msg string, args ...any) {
		t.Helper()
		if !ok {
			t.Fatalf(msg, args...)
		}
	}
	chat := func(member int64, id string) {
		check(s.App.Auth.SetTelegramChat(t.Context(), member, id, "Chat") == nil, "chat")
	}
	poll := func() { check(s.App.Bot.Poll(t.Context()) == nil, "poll") }
	in := func(id int64, lang, text string) telegram.Sent {
		before := len(f.Sent())
		f.Message(id, lang, text)
		poll()
		got := f.Sent()[before:]
		check(len(got) == 1, "%d messages: %+v", len(got), got)
		return got[0]
	}
	say := func(text string) telegram.Sent { return in(5, "en", text) }
	tap := func(msgID int64, data string) []telegram.Sent {
		before := len(f.Sent())
		f.Tap(5, msgID, data)
		poll()
		return f.Sent()[before:]
	}
	check(s.App.Settings.Set(t.Context(), "admin", "telegram", map[string]string{"telegram.bot_token": token}) == nil, "token")
	chat(1, "5")

	poll()
	poll()
	en, ru, menuCalls := f.Commands(""), f.Commands("ru"), 0
	for _, c := range f.Calls() {
		if c == "setMyCommands" {
			menuCalls++
		}
	}
	check(len(en) == 4 && en[0] == (telegram.BotCommand{Command: "echo", Description: "Echo something"}) && en[3].Command == "cancel" &&
		len(ru) == 4 && ru[3].Description == "Прервать начатое" && menuCalls == 2, "menu")

	got := say("/echo")
	ask := say("  hello  ")
	done := tap(ask.MessageID, ask.Keyboard[1][0].Data)
	check(got.Text == "say something" && got.ChatID == "5" && len(got.Keyboard) == 0 &&
		ask.Text == "pick one" && len(ask.Keyboard) == 2 && ask.Keyboard[1][0].Text == "B" &&
		len(done) == 1 && done[0].Edit && done[0].MessageID == ask.MessageID && done[0].ParseMode == "HTML" &&
		done[0].Text == "member member:1 said hello and picked B\n\n<code>&lt;secret&gt;</code>" && done[0].ButtonURL == "https://proxier.test/x" &&
		len(tap(ask.MessageID, ask.Keyboard[0][0].Data)) == 0 && f.Answers()[1] == "This has expired. Start again.", "conv flow")

	check(say("/echo@proxier_test_bot hi there").Text == "pick one", "args")
	ask = say("/echo hi")
	say("/cancel")
	check(len(tap(ask.MessageID, ask.Keyboard[0][0].Data)) == 0, "cancelled button ran")
	ask = say("/echo hi")
	say("/echo again")
	check(len(tap(ask.MessageID, ask.Keyboard[0][0].Data)) == 0, "superseded button ran")
	say("/echo")
	now = now.Add(bot.Expiry)
	check(strings.HasPrefix(say("hello").Text, "What I can do:") &&
		say("/boom").Text == "Something went wrong. Try again, or do it in Proxier." &&
		strings.HasPrefix(say("/nope").Text, "What I can do:"), "expiry/boom/unknown")
	poll()
	before := len(f.Sent())
	poll()
	check(f.Pending() == 0 && len(f.Sent()) == before, "offset confirm")

	check(strings.Contains(in(77, "ru", "/start").Text, "Этот чат не принадлежит участнику Proxier") &&
		strings.Contains(html.UnescapeString(in(78, "de", "/echo hi").Text), "This chat isn't a Proxier member's."), "unknown")
	chat(1, "-100")
	before = len(f.Sent())
	f.GroupMessage(-100, 5, "/echo hi")
	poll()
	chats, err := s.App.Bot.Chats(t.Context())
	check(len(f.Sent()) == before && err == nil && len(chats) == 4 && chats[0].ID == -100 && chats[0].Type == "group", "group/chats")

	chat(1, "5")
	check(s.App.Auth.SetLanguage(t.Context(), 1, "ru") == nil && in(5, "en", "/cancel").Text == "Прервано.", "member lang")
	anna := s.Join("anna", access.PresetViewer.Grant().With(access.Subscriptions, access.LevelOwn), "198.51.100.2:1")
	chat(anna.Member, "6")
	help := in(6, "en", "/help").Text
	check(strings.Contains(help, "/echo — Echo something") && !strings.Contains(help, "/servers") &&
		html.UnescapeString(in(6, "en", "/servers").Text) == "Your access in Proxier doesn't allow this.", "anna access")
	vera := s.Join("vera", access.PresetViewer.Grant().With(access.Subscriptions, access.LevelNone), "198.51.100.3:1")
	chat(vera.Member, "7")
	check(in(7, "en", "hello").Text == "Your notifications come to this chat. There are no commands for you here.", "no commands")
	_, err = s.App.Auth.RemoveMember(t.Context(), 1, anna.Member)
	check(err == nil && strings.Contains(html.UnescapeString(in(6, "en", "/echo hi").Text), "isn't a Proxier member's"), "removed member")

	for i := int64(1); i <= 101; i++ {
		now = now.Add(time.Second)
		in(1000+i, "en", "hi")
	}
	chats, err = s.App.Bot.Chats(t.Context())
	check(err == nil && len(chats) == 100 && chats[0].ID == 1101 && chats[99].ID == 1002, "chat cap")
	check(s.App.Settings.Set(t.Context(), "admin", "telegram", map[string]string{"telegram.bot_token": ""}) == nil, "clear token")
	calls := len(f.Calls())
	check(s.App.Bot.Poll(t.Context()) != nil && len(f.Calls()) == calls, "polled without token")
}
