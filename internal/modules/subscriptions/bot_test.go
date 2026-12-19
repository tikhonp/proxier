package subscriptions_test

import (
	"html"
	"strconv"
	"strings"
	"testing"

	"github.com/tikhonp/proxier/internal/modules/subscriptions/links"
	"github.com/tikhonp/proxier/internal/modules/subscriptions/substest"
	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/notify/telegram"
	"github.com/tikhonp/proxier/internal/platform/sitetest"
)

type tgChat struct {
	h *substest.Harness
	f *telegram.Fake
}

func newChat(t *testing.T, h *substest.Harness) *tgChat {
	t.Helper()
	const tok = "123456:LINK-token"
	f := telegram.NewFake(t, tok)
	h.App.Telegram.BaseURL = f.URL()
	h.SetSetting("telegram", "telegram.bot_token", tok)
	c := &tgChat{h: h, f: f}
	c.link(1, "5")
	return c
}
func (c *tgChat) link(member int64, chat string) {
	sitetest.Must(c.h.T, c.h.App.Auth.SetTelegramChat(c.h.T.Context(), member, chat, "Chat"))
}
func (c *tgChat) answer() telegram.Sent {
	c.h.T.Helper()
	before := len(c.f.Sent())
	sitetest.Must(c.h.T, c.h.App.Bot.Poll(c.h.T.Context()))
	sent := c.f.Sent()[before:]
	substest.MustCheck(c.h.T, len(sent) == 1, "%d answers: %+v", len(sent), sent)
	sent[0].Text = html.UnescapeString(sent[0].Text)
	return sent[0]
}
func (c *tgChat) say(chat int64, text string) telegram.Sent {
	c.f.Message(chat, "en", text)
	return c.answer()
}
func (c *tgChat) tap(chat int64, m telegram.Sent, label string) telegram.Sent {
	for _, row := range m.Keyboard {
		if strings.HasPrefix(row[0].Text, label+" ·") {
			c.f.Tap(chat, m.MessageID, row[0].Data)
			return c.answer()
		}
	}
	c.h.T.Fatalf("no button %q", label)
	return telegram.Sent{}
}
func labels(m telegram.Sent) string {
	var out []string
	for _, row := range m.Keyboard {
		if row[0].Data != "" {
			out = append(out, row[0].Text)
		}
	}
	return strings.Join(out, ", ")
}
func liveLinks(t *testing.T, h *substest.Harness) []links.Row {
	ls, err := h.Mod.Links.List(t.Context(), access.All, links.Filter{})
	sitetest.Must(t, err)
	return ls
}

func TestBotLinkCommand(t *testing.T) {
	t.Run("create, inline name, errors, and deleted sub", func(t *testing.T) {
		h := substest.New(t)
		work, fam := h.Subscription("Work", 1), h.Subscription("Family", 1, 2)
		c := newChat(t, h)

		got := c.say(5, "/link")
		substest.MustCheck(t, got.Text == "What should the new link be called? For example: Mom — iPhone." && len(got.Keyboard) == 0, "%+v", got)
		pick := c.say(5, "Mom — iPhone")
		substest.MustCheck(t, pick.Text == "Which subscription should “Mom — iPhone” serve?" && labels(pick) == "Family · 2 servers, Work · 1 server", "%+v", pick)
		done := c.tap(5, pick, "Family")
		ls := liveLinks(t, h)
		substest.MustCheck(t, len(ls) == 1 && ls[0].Name == "Mom — iPhone" && ls[0].SubscriptionID == fam && ls[0].OwnerID == 1, "%+v", ls)
		tok, _ := h.Mod.Links.Token(t.Context(), ls[0].ID, access.All)
		want := "Link “Mom — iPhone” for Family is ready. Send this URL to the person, or open the link page for its QR code:\n\n<code>http://proxier.test/s/" + tok + "</code>"
		substest.MustCheck(t, done.Edit && done.MessageID == pick.MessageID && done.Text == want && done.ButtonText == "Open in Proxier" && done.ButtonURL == "http://proxier.test/links/"+strconv.FormatInt(ls[0].ID, 10), "%+v", done)
		ev := h.Events("link.created")
		substest.MustCheck(t, len(ev) == 1 && ev[0].Actor == "member:1" && ev[0].Payload["subscription"] == "Family", "%+v", ev)
		sitetest.MustContain(t, h.Fetch("GET", "/s/"+tok, "", "").Body.String(), "vless://")

		got = c.tap(5, c.say(5, "/link Mom — iPhone"), "Work")
		substest.MustCheck(t, got.Text == "Another link has this name. Send another name." && len(got.Keyboard) == 0, "%+v", got)
		got = c.say(5, strings.Repeat("x", 81))
		substest.MustCheck(t, got.Text == "At most 80 characters. Send another name.", "%+v", got)
		got = c.say(5, "Mom — iPad")
		substest.MustCheck(t, strings.HasPrefix(got.Text, "Link “Mom — iPad” for Work is ready.") && !got.Edit, "%+v", got)

		p2 := c.say(5, "/link Phone")
		sitetest.Must(t, h.Mod.Links.Delete(t.Context(), liveLinks(t, h)[1].ID, access.All, "admin"))
		sitetest.Must(t, h.Mod.Subs.Delete(t.Context(), work, access.All, "member:1"))
		got = c.tap(5, p2, "Work")
		substest.MustCheck(t, got.Text == "That subscription is no longer yours to use. Which subscription should “Phone” serve?" && labels(got) == "Family · 2 servers", "%+v", got)
		c.tap(5, got, "Family")
		substest.MustCheck(t, len(liveLinks(t, h)) == 2, "Phone not created")
	})

	t.Run("scopes and permissions", func(t *testing.T) {
		h := substest.New(t)
		h.Subscription("Family", 1)
		c := newChat(t, h)
		gView := access.PresetViewer.Grant().With(access.Subscriptions, access.LevelViewAll)
		anna := h.Site.Join("anna", gView, "198.51.100.2:1")
		c.link(anna.Member, "6")
		substest.MustCheck(t, c.say(6, "/link").Text == "There is no subscription you can add a link to.", "anna no sub")
		h.SubscriptionOf(access.Who{Member: anna.Member, Grant: gView}, "Anna's")
		pick := c.say(6, "/link Phone")
		substest.MustCheck(t, labels(pick) == "Anna's · 0 servers", "%+v", pick)
		c.tap(6, pick, "Anna's")
		ls := liveLinks(t, h)
		substest.MustCheck(t, len(ls) == 1 && ls[0].OwnerID == anna.Member, "%+v", ls)
		vera := h.Site.Join("vera", access.PresetViewer.Grant().With(access.Subscriptions, access.LevelNone), "198.51.100.3:1")
		c.link(vera.Member, "7")
		substest.MustCheck(t, c.say(7, "/link Phone").Text == "Your access in Proxier doesn't allow this." && len(liveLinks(t, h)) == 1, "vera denied")
	})
}
