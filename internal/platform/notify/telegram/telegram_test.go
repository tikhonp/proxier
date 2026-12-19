package telegram_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/tikhonp/proxier/internal/platform/notify"
	"github.com/tikhonp/proxier/internal/platform/notify/telegram"
)

var bg = context.Background()

const token = "123456:SECRET-token_value"

func TestFormatAndValidation(t *testing.T) {
	got := telegram.Format(notify.Message{Emoji: "🔴", Title: `<script>alert("x")</script> & co`, Body: `<b>bold</b> it's`})
	want := "🔴 <b>&lt;script&gt;alert(&#34;x&#34;)&lt;/script&gt; &amp; co</b>\n&lt;b&gt;bold&lt;/b&gt; it&#39;s"
	if got != want || telegram.Format(notify.Message{Title: "t"}) != "<b>t</b>" {
		t.Fatalf("got %q", got)
	}
	for _, bad := range []string{"abc", "12 3", "@", "1.5", "@" + strings.Repeat("a", 64)} {
		if telegram.ValidChatID(bad) == nil {
			t.Errorf("%q accepted", bad)
		}
	}
	for _, ok := range []string{"", "5", "-1001234", "@alerts"} {
		if err := telegram.ValidChatID(ok); err != nil {
			t.Errorf("%q refused: %v", ok, err)
		}
	}
}

func TestClientPollSendRateLimitAndPathRelay(t *testing.T) {
	f := telegram.NewFake(t, token)
	for _, raw := range []string{
		`{"update_id":1,"message":{"message_id":3,"text":"/link","chat":{"id":5,"type":"private","first_name":"Alex","last_name":"P"},"from":{"id":5,"language_code":"ru"}}}`,
		`{"update_id":2,"channel_post":{"chat":{"id":-1007,"type":"channel","title":"Alerts","username":"alerts"}}}`,
		`{"update_id":3,"my_chat_member":{"chat":{"id":-200,"type":"supergroup","title":"Ops"},"from":{"id":5}}}`,
		`{"update_id":4,"callback_query":{"id":"q1","data":"c1.0","from":{"id":5},"message":{"message_id":9,"chat":{"id":5,"type":"private"}}}}`,
		`{"update_id":5,"edited_message":{"chat":{"id":9,"type":"private"}}}`,
	} {
		f.AddUpdate(raw)
	}
	c := &telegram.Client{BaseURL: f.URL(), Token: token}
	got, err := c.Poll(bg, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	want := []telegram.Incoming{
		{ID: 1, Chat: telegram.Chat{ID: 5, Type: "private", Title: "Alex P"}, From: 5, Lang: "ru", Text: "/link"},
		{ID: 2, Chat: telegram.Chat{ID: -1007, Type: "channel", Title: "Alerts", Username: "alerts"}},
		{ID: 3, Chat: telegram.Chat{ID: -200, Type: "supergroup", Title: "Ops"}, From: 5},
		{ID: 4, Chat: telegram.Chat{ID: 5, Type: "private"}, From: 5, Callback: "q1", Data: "c1.0", MessageID: 9},
		{ID: 5},
	}
	if len(got) != len(want) {
		t.Fatalf("%+v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("update %d: %+v, want %+v", i, got[i], want[i])
		}
	}
	if rest, err := c.Poll(bg, 6, 0); err != nil || len(rest) != 0 || f.Pending() != 0 {
		t.Fatalf("confirm: %+v %v pending=%d", rest, err, f.Pending())
	}

	if me, err := c.GetMe(bg); err != nil || me.Username != "proxier_test_bot" {
		t.Fatalf("GetMe: %+v %v", me, err)
	}
	if err := c.SendMessage(bg, "5", "<b>hi</b>", [][]telegram.Button{{{Text: "Open", URL: "https://x.test/a"}}}); err != nil {
		t.Fatal(err)
	}
	if s := f.Sent(); len(s) != 1 || s[0].Text != "<b>hi</b>" || s[0].ButtonURL != "https://x.test/a" {
		t.Fatalf("sent: %+v", s)
	}

	f.FailNext(telegram.Failure{Code: 429, Description: "Too Many Requests: retry after 20", RetryAfter: 20})
	var api *telegram.APIError
	if err := c.SendMessage(bg, "5", "x", nil); !errors.As(err, &api) || api.Code != 429 || api.RetryAfter != 20*time.Second {
		t.Fatalf("429: %v", err)
	}

	// Custom API root under a path works with or without trailing slash.
	up, _ := url.Parse(f.URL())
	relay := httptest.NewServer(http.StripPrefix("/tg", httputil.NewSingleHostReverseProxy(up)))
	t.Cleanup(relay.Close)
	for _, base := range []string{relay.URL + "/tg", relay.URL + "/tg/"} {
		if me, err := telegram.NewChannel(nil, nil, base).Client(token).GetMe(bg); err != nil || me.Username != "proxier_test_bot" {
			t.Errorf("%s: %+v %v", base, me, err)
		}
	}
}

func TestErrorsNeverContainToken(t *testing.T) {
	wrongTok := telegram.NewFake(t, "999:other")
	down := telegram.NewFake(t, token)
	down.SetDown(true)
	closed := httptest.NewServer(http.NotFoundHandler())
	closedURL := closed.URL
	closed.Close()
	echo := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"ok":false,"error_code":500,"description":"failed at `+r.URL.Path+`"}`, 500)
	}))
	t.Cleanup(echo.Close)

	for name, base := range map[string]string{
		"bad DNS": "http://no-such-host.invalid", "refused": closedURL,
		"401": wrongTok.URL(), "500 page": down.URL(), "500 echo": echo.URL,
	} {
		t.Run(name, func(t *testing.T) {
			c := &telegram.Client{BaseURL: base, Token: token, HTTP: &http.Client{Timeout: 3 * time.Second}}
			_, e1 := c.GetMe(bg)
			_, e2 := c.Poll(bg, 0, 0)
			for _, err := range []error{e1, e2, c.SendMessage(bg, "5", "x", nil)} {
				if err == nil || strings.Contains(err.Error(), token) || strings.Contains(err.Error(), "SECRET") {
					t.Fatalf("bad err: %v", err)
				}
				var api *telegram.APIError
				if errors.As(err, &api) && strings.Contains(api.Description, token) {
					t.Fatalf("token in description: %q", api.Description)
				}
			}
		})
	}
}
