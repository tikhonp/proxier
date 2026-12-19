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
					return bot.Reply{Text: "member " + r.Actor + " said " + said + " and picked " + c, Code: "<secret>",
						Link: &bot.Link{Text: "Open", URL: "https://proxier.test/x"}}, nil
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

type botSite struct {
	*testing.T
	S   *sitetest.Site
	F   *telegram.Fake
	Now time.Time
}

func newBot(t *testing.T) *botSite {
	t.Helper()
	s := sitetest.New(t, sitetest.Options{Modules: []module.Module{testModule{}}})
	f := telegram.NewFake(t, token)
	s.App.Telegram.BaseURL = f.URL()
	b := &botSite{T: t, S: s, F: f, Now: time.Date(2026, 10, 7, 12, 0, 0, 0, time.UTC)}
	s.App.Bot.Now = func() time.Time { return b.Now }
	b.must(s.App.Settings.Set(t.Context(), "admin", "telegram", map[string]string{"telegram.bot_token": token}))
	b.chat(1, "5")
	return b
}

func (b *botSite) must(err error) {
	b.Helper()
	if err != nil {
		b.Fatal(err)
	}
}
func (b *botSite) chat(member int64, chat string) {
	b.Helper()
	b.must(b.S.App.Auth.SetTelegramChat(b.Context(), member, chat, "Chat"))
}
func (b *botSite) poll() { b.Helper(); b.must(b.S.App.Bot.Poll(b.Context())) }
func (b *botSite) in(chat int64, lang, text string) telegram.Sent {
	b.Helper()
	before := len(b.F.Sent())
	b.F.Message(chat, lang, text)
	b.poll()
	got := b.F.Sent()[before:]
	if len(got) != 1 {
		b.Fatalf("%d messages, want 1: %+v", len(got), got)
	}
	return got[0]
}
func (b *botSite) say(text string) telegram.Sent { b.Helper(); return b.in(5, "en", text) }
func (b *botSite) tap(msgID int64, data string) []telegram.Sent {
	b.Helper()
	before := len(b.F.Sent())
	b.F.Tap(5, msgID, data)
	b.poll()
	return b.F.Sent()[before:]
}

func TestBotConversationsMenuAccessAndChats(t *testing.T) {
	b := newBot(t)
	// Menu set once for EN+RU.
	b.poll()
	b.poll()
	en, ru, menuCalls := b.F.Commands(""), b.F.Commands("ru"), 0
	for _, c := range b.F.Calls() {
		if c == "setMyCommands" {
			menuCalls++
		}
	}
	if len(en) != 4 || en[0] != (telegram.BotCommand{Command: "echo", Description: "Echo something"}) || en[3].Command != "cancel" ||
		len(ru) != 4 || ru[3].Description != "Прервать начатое" || menuCalls != 2 {
		t.Fatalf("menu en=%+v ru=%+v calls=%d", en, ru, menuCalls)
	}

	// Conversation: ask -> choices -> edit with escaped code & link -> button expires.
	if got := b.say("/echo"); got.Text != "say something" || got.ChatID != "5" || len(got.Keyboard) != 0 {
		t.Fatalf("%+v", got)
	}
	ask := b.say("  hello  ")
	if ask.Text != "pick one" || len(ask.Keyboard) != 2 || ask.Keyboard[1][0].Text != "B" {
		t.Fatalf("%+v", ask)
	}
	done := b.tap(ask.MessageID, ask.Keyboard[1][0].Data)
	if len(done) != 1 || !done[0].Edit || done[0].MessageID != ask.MessageID || done[0].ParseMode != "HTML" ||
		done[0].Text != "member member:1 said hello and picked B\n\n<code>&lt;secret&gt;</code>" || done[0].ButtonURL != "https://proxier.test/x" {
		t.Fatalf("%+v", done)
	}
	if sent := b.tap(ask.MessageID, ask.Keyboard[0][0].Data); len(sent) != 0 || b.F.Answers()[1] != "This has expired. Start again." {
		t.Fatalf("reused: sent=%+v answers=%q", sent, b.F.Answers())
	}

	// Args, cancel, supersede, expiry, error, unknown command, and offset confirmation.
	if got := b.say("/echo@proxier_test_bot hi there"); got.Text != "pick one" {
		t.Fatalf("%+v", got)
	}
	ask = b.say("/echo hi")
	b.say("/cancel")
	if len(b.tap(ask.MessageID, ask.Keyboard[0][0].Data)) != 0 {
		t.Fatal("cancelled button ran")
	}
	ask = b.say("/echo hi")
	b.say("/echo again")
	if len(b.tap(ask.MessageID, ask.Keyboard[0][0].Data)) != 0 {
		t.Fatal("superseded button ran")
	}
	b.say("/echo")
	b.Now = b.Now.Add(bot.Expiry)
	if got := b.say("hello"); !strings.HasPrefix(got.Text, "What I can do:") {
		t.Fatalf("expired ask: %+v", got)
	}
	if got := b.say("/boom"); got.Text != "Something went wrong. Try again, or do it in Proxier." {
		t.Fatalf("boom: %+v", got)
	}
	if got := b.say("/nope"); !strings.HasPrefix(got.Text, "What I can do:") {
		t.Fatalf("unknown: %+v", got)
	}
	b.poll()
	before := len(b.F.Sent())
	b.poll()
	if b.F.Pending() != 0 || len(b.F.Sent()) != before {
		t.Fatalf("pending=%d extra=%d", b.F.Pending(), len(b.F.Sent())-before)
	}

	// Unknown private chats (RU + fallback EN) and group chat heard but unanswered.
	if got := b.in(77, "ru", "/start"); !strings.Contains(got.Text, "Этот чат не принадлежит участнику Proxier") {
		t.Fatalf("unknown ru: %+v", got)
	}
	if got := b.in(78, "de", "/echo hi"); !strings.Contains(html.UnescapeString(got.Text), "This chat isn't a Proxier member's.") {
		t.Fatalf("unknown de: %+v", got)
	}
	b.chat(1, "-100")
	before = len(b.F.Sent())
	b.F.GroupMessage(-100, 5, "/echo hi")
	b.poll()
	if len(b.F.Sent()) != before {
		t.Fatal("group chat answered")
	}
	if chats, err := b.S.App.Bot.Chats(b.Context()); err != nil || len(chats) != 4 || chats[0].ID != -100 || chats[0].Type != "group" {
		t.Fatalf("chats: %+v %v", chats, err)
	}

	// Member grants, language, and removal.
	b.chat(1, "5")
	b.must(b.S.App.Auth.SetLanguage(b.Context(), 1, "ru"))
	if got := b.in(5, "en", "/cancel"); got.Text != "Прервано." {
		t.Fatalf("member lang: %+v", got)
	}
	anna := b.S.Join("anna", access.PresetViewer.Grant().With(access.Subscriptions, access.LevelOwn), "198.51.100.2:1")
	b.chat(anna.Member, "6")
	if help := b.in(6, "en", "/help"); !strings.Contains(help.Text, "/echo — Echo something") || strings.Contains(help.Text, "/servers") {
		t.Fatalf("anna help: %s", help.Text)
	}
	if got := b.in(6, "en", "/servers"); html.UnescapeString(got.Text) != "Your access in Proxier doesn't allow this." {
		t.Fatalf("forbidden: %+v", got)
	}
	vera := b.S.Join("vera", access.PresetViewer.Grant().With(access.Subscriptions, access.LevelNone), "198.51.100.3:1")
	b.chat(vera.Member, "7")
	if got := b.in(7, "en", "hello"); got.Text != "Your notifications come to this chat. There are no commands for you here." {
		t.Fatalf("no commands: %+v", got)
	}
	_, err := b.S.App.Auth.RemoveMember(b.Context(), 1, anna.Member)
	b.must(err)
	if got := b.in(6, "en", "/echo hi"); !strings.Contains(html.UnescapeString(got.Text), "isn't a Proxier member's") {
		t.Fatalf("removed member: %+v", got)
	}

	// Chat cap at 100 and no API calls without token.
	for i := int64(1); i <= 101; i++ {
		b.Now = b.Now.Add(time.Second)
		b.in(1000+i, "en", "hi")
	}
	if chats, err := b.S.App.Bot.Chats(b.Context()); err != nil || len(chats) != 100 || chats[0].ID != 1101 || chats[99].ID != 1002 {
		t.Fatalf("chat cap: %d %v", len(chats), err)
	}
	b.must(b.S.App.Settings.Set(b.Context(), "admin", "telegram", map[string]string{"telegram.bot_token": ""}))
	calls := len(b.F.Calls())
	if err := b.S.App.Bot.Poll(b.Context()); err == nil || len(b.F.Calls()) != calls {
		t.Fatalf("polled without token: err=%v calls=%v", err, b.F.Calls()[calls:])
	}
}
