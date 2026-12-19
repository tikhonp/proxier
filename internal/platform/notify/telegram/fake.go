package telegram

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// Sent is a sendMessage or editMessageText call accepted by Fake.
type Sent struct {
	ChatID, Text, ParseMode string
	PreviewsOff             bool
	ButtonText, ButtonURL   string
	Keyboard                [][]Button
	MessageID               int64
	Edit                    bool
	At                      time.Time
}

// Failure scripts an API error response.
type Failure struct {
	Code        int
	Description string
	RetryAfter  int
}

// Fake is an in-process Telegram Bot API for tests.
type Fake struct {
	Now func() time.Time
	Bot User

	token string
	srv   *httptest.Server

	mu      sync.Mutex
	updates []struct {
		id  int64
		raw string
	}
	lastID   int64
	messages int64
	sent     []Sent
	answers  []string
	commands map[string][]BotCommand
	failures []Failure
	blocked  map[string]bool
	down     bool
	calls    []string
}

func NewFake(t testing.TB, token string) *Fake {
	t.Helper()
	f := &Fake{
		Now: time.Now, Bot: User{ID: 4242, Username: "proxier_test_bot", FirstName: "Proxier"}, token: token,
		blocked: map[string]bool{}, commands: map[string][]BotCommand{},
	}
	f.srv = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *Fake) URL() string    { return f.srv.URL }
func (f *Fake) lock(fn func()) { f.mu.Lock(); defer f.mu.Unlock(); fn() }

func (f *Fake) AddUpdate(raw string) {
	var u struct {
		ID int64 `json:"update_id"`
	}
	if err := json.Unmarshal([]byte(raw), &u); err != nil {
		panic(err)
	}
	f.lock(func() {
		f.updates = append(f.updates, struct {
			id  int64
			raw string
		}{u.ID, raw})
		f.lastID = max(f.lastID, u.ID)
	})
}

func (f *Fake) nextUpdate(body map[string]any) {
	f.lock(func() {
		f.lastID++
		body["update_id"] = f.lastID
		raw, _ := json.Marshal(body)
		f.updates = append(f.updates, struct {
			id  int64
			raw string
		}{f.lastID, string(raw)})
	})
}

func (f *Fake) Message(chatID int64, lang, text string) {
	f.nextUpdate(map[string]any{"message": map[string]any{
		"message_id": 1, "text": text,
		"chat": map[string]any{"id": chatID, "type": "private", "first_name": "User"},
		"from": map[string]any{"id": chatID, "is_bot": false, "first_name": "User", "language_code": lang},
	}})
}

func (f *Fake) GroupMessage(chatID, from int64, text string) {
	f.nextUpdate(map[string]any{"message": map[string]any{
		"message_id": 1, "text": text,
		"chat": map[string]any{"id": chatID, "type": "group", "title": "Group"},
		"from": map[string]any{"id": from, "is_bot": false, "first_name": "User"},
	}})
}

func (f *Fake) Tap(chatID, messageID int64, data string) {
	f.nextUpdate(map[string]any{"callback_query": map[string]any{
		"id": fmt.Sprintf("cb-%d-%s", messageID, data), "data": data,
		"from":    map[string]any{"id": chatID, "is_bot": false, "first_name": "User"},
		"message": map[string]any{"message_id": messageID, "chat": map[string]any{"id": chatID, "type": "private"}},
	}})
}

func (f *Fake) Pending() int { f.mu.Lock(); defer f.mu.Unlock(); return len(f.updates) }
func (f *Fake) Answers() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.answers...)
}
func (f *Fake) Commands(lang string) []BotCommand {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.commands[lang]
}
func (f *Fake) Sent() []Sent { f.mu.Lock(); defer f.mu.Unlock(); return append([]Sent(nil), f.sent...) }
func (f *Fake) Calls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.calls...)
}
func (f *Fake) FailNext(fs ...Failure) { f.lock(func() { f.failures = append(f.failures, fs...) }) }
func (f *Fake) Block(chatID string)    { f.lock(func() { f.blocked[chatID] = true }) }
func (f *Fake) Unblock(chatID string)  { f.lock(func() { delete(f.blocked, chatID) }) }
func (f *Fake) SetDown(down bool)      { f.lock(func() { f.down = down }) }

func answer(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func refuse(w http.ResponseWriter, code int, desc string, retryAfter int) {
	b := map[string]any{"ok": false, "error_code": code, "description": desc}
	if retryAfter > 0 {
		b["parameters"] = map[string]any{"retry_after": retryAfter}
	}
	answer(w, code, b)
}

func (f *Fake) serve(w http.ResponseWriter, r *http.Request) {
	rest, ok := strings.CutPrefix(r.URL.Path, "/bot")
	token, method, _ := strings.Cut(rest, "/")
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, method)
	if !ok || token != f.token {
		refuse(w, http.StatusUnauthorized, "Unauthorized", 0)
		return
	}
	if f.down {
		http.Error(w, "<html>bad gateway</html>", http.StatusBadGateway)
		return
	}
	switch method {
	case "getMe":
		answer(w, 200, map[string]any{"ok": true, "result": map[string]any{
			"id": f.Bot.ID, "is_bot": true, "username": f.Bot.Username, "first_name": f.Bot.FirstName}})
	case "getUpdates":
		var p struct {
			Offset int64 `json:"offset"`
		}
		_ = json.NewDecoder(r.Body).Decode(&p)
		var left []struct {
			id  int64
			raw string
		}
		var raws []string
		for _, u := range f.updates {
			if u.id >= p.Offset {
				left, raws = append(left, u), append(raws, u.raw)
			}
		}
		f.updates = left
		answer(w, 200, map[string]any{"ok": true, "result": json.RawMessage("[" + strings.Join(raws, ",") + "]")})
	case "answerCallbackQuery":
		var p struct {
			Text string `json:"text"`
		}
		_ = json.NewDecoder(r.Body).Decode(&p)
		f.answers = append(f.answers, p.Text)
		answer(w, 200, map[string]any{"ok": true, "result": true})
	case "setMyCommands":
		var p struct {
			Commands []BotCommand `json:"commands"`
			Lang     string       `json:"language_code"`
		}
		_ = json.NewDecoder(r.Body).Decode(&p)
		f.commands[p.Lang] = p.Commands
		answer(w, 200, map[string]any{"ok": true, "result": true})
	case "sendMessage", "editMessageText":
		var p struct {
			ChatID      string `json:"chat_id"`
			MessageID   int64  `json:"message_id"`
			Text        string `json:"text"`
			ParseMode   string `json:"parse_mode"`
			LinkPreview struct {
				Off bool `json:"is_disabled"`
			} `json:"link_preview_options"`
			Markup struct {
				Keyboard [][]Button `json:"inline_keyboard"`
			} `json:"reply_markup"`
		}
		if err := json.NewDecoder(r.Body).Decode(&p); err != nil {
			refuse(w, http.StatusBadRequest, "Bad Request: can't parse JSON", 0)
			return
		}
		if len(f.failures) > 0 {
			fl := f.failures[0]
			f.failures = f.failures[1:]
			refuse(w, fl.Code, fl.Description, fl.RetryAfter)
			return
		}
		if f.blocked[p.ChatID] {
			refuse(w, http.StatusForbidden, "Forbidden: bot was blocked by the user", 0)
			return
		}
		s := Sent{ChatID: p.ChatID, Text: p.Text, ParseMode: p.ParseMode, PreviewsOff: p.LinkPreview.Off, Keyboard: p.Markup.Keyboard, At: f.Now()}
		if len(s.Keyboard) > 0 && len(s.Keyboard[0]) > 0 {
			s.ButtonText, s.ButtonURL = s.Keyboard[0][0].Text, s.Keyboard[0][0].URL
		}
		if method == "editMessageText" {
			s.Edit, s.MessageID = true, p.MessageID
		} else {
			f.messages++
			s.MessageID = f.messages
		}
		f.sent = append(f.sent, s)
		answer(w, 200, map[string]any{"ok": true, "result": map[string]any{"message_id": s.MessageID}})
	default:
		refuse(w, http.StatusNotFound, fmt.Sprintf("Not Found: method %s", method), 0)
	}
}
