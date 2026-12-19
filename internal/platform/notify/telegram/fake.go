package telegram

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

type Sent struct {
	ChatID, Text, ParseMode string
	PreviewsOff             bool
	ButtonText, ButtonURL   string
	Keyboard                [][]Button
	MessageID               int64
	Edit                    bool
	At                      time.Time
}
type Failure struct {
	Code, RetryAfter int
	Description      string
}
type rawUpdate struct {
	id  int64
	raw string
}

type Fake struct {
	Now              func() time.Time
	Bot              User
	token            string
	srv              *httptest.Server
	mu               sync.Mutex
	updates          []rawUpdate
	lastID, messages int64
	sent             []Sent
	answers, calls   []string
	commands         map[string][]BotCommand
	failures         []Failure
	blocked          map[string]bool
	down             bool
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

func (f *Fake) URL() string       { return f.srv.URL }
func (f *Fake) lock(fn func())    { f.mu.Lock(); defer f.mu.Unlock(); fn() }
func (f *Fake) Pending() int      { f.mu.Lock(); defer f.mu.Unlock(); return len(f.updates) }
func (f *Fake) Answers() []string { f.mu.Lock(); defer f.mu.Unlock(); return slices.Clone(f.answers) }
func (f *Fake) Commands(l string) []BotCommand {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.commands[l]
}
func (f *Fake) Sent() []Sent           { f.mu.Lock(); defer f.mu.Unlock(); return slices.Clone(f.sent) }
func (f *Fake) Calls() []string        { f.mu.Lock(); defer f.mu.Unlock(); return slices.Clone(f.calls) }
func (f *Fake) FailNext(fs ...Failure) { f.lock(func() { f.failures = append(f.failures, fs...) }) }
func (f *Fake) Block(chatID string)    { f.lock(func() { f.blocked[chatID] = true }) }
func (f *Fake) Unblock(chatID string)  { f.lock(func() { delete(f.blocked, chatID) }) }
func (f *Fake) SetDown(down bool)      { f.lock(func() { f.down = down }) }

func (f *Fake) AddUpdate(raw string) {
	var u struct {
		ID int64 `json:"update_id"`
	}
	if err := json.Unmarshal([]byte(raw), &u); err != nil {
		panic(err)
	}
	f.lock(func() { f.updates, f.lastID = append(f.updates, rawUpdate{u.ID, raw}), max(f.lastID, u.ID) })
}

func (f *Fake) nextUpdate(body map[string]any) {
	f.lock(func() {
		f.lastID++
		body["update_id"] = f.lastID
		raw, _ := json.Marshal(body)
		f.updates = append(f.updates, rawUpdate{f.lastID, string(raw)})
	})
}
func fakeFrom(id int64, lang string) map[string]any {
	m := map[string]any{"id": id, "is_bot": false, "first_name": "User"}
	if lang != "" {
		m["language_code"] = lang
	}
	return m
}
func (f *Fake) Message(chatID int64, lang, text string) {
	f.nextUpdate(map[string]any{"message": map[string]any{"message_id": 1, "text": text, "chat": map[string]any{"id": chatID, "type": "private", "first_name": "User"}, "from": fakeFrom(chatID, lang)}})
}
func (f *Fake) GroupMessage(chatID, from int64, text string) {
	f.nextUpdate(map[string]any{"message": map[string]any{"message_id": 1, "text": text, "chat": map[string]any{"id": chatID, "type": "group", "title": "Group"}, "from": fakeFrom(from, "")}})
}
func (f *Fake) Tap(chatID, messageID int64, data string) {
	f.nextUpdate(map[string]any{"callback_query": map[string]any{
		"id": fmt.Sprintf("cb-%d-%s", messageID, data), "data": data, "from": fakeFrom(chatID, ""),
		"message": map[string]any{"message_id": messageID, "chat": map[string]any{"id": chatID, "type": "private"}},
	}})
}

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
	var p struct {
		Offset      int64        `json:"offset"`
		ChatID      string       `json:"chat_id"`
		MessageID   int64        `json:"message_id"`
		Text        string       `json:"text"`
		ParseMode   string       `json:"parse_mode"`
		Commands    []BotCommand `json:"commands"`
		Lang        string       `json:"language_code"`
		LinkPreview struct {
			Off bool `json:"is_disabled"`
		} `json:"link_preview_options"`
		Markup struct {
			Keyboard [][]Button `json:"inline_keyboard"`
		} `json:"reply_markup"`
	}
	if err := json.NewDecoder(r.Body).Decode(&p); err != nil && (method == "sendMessage" || method == "editMessageText") {
		refuse(w, http.StatusBadRequest, "Bad Request: can't parse JSON", 0)
		return
	}
	okRes := func(res any) { answer(w, 200, map[string]any{"ok": true, "result": res}) }
	switch method {
	case "getMe":
		okRes(map[string]any{"id": f.Bot.ID, "is_bot": true, "username": f.Bot.Username, "first_name": f.Bot.FirstName})
	case "getUpdates":
		var left []rawUpdate
		var raws []string
		for _, u := range f.updates {
			if u.id >= p.Offset {
				left, raws = append(left, u), append(raws, u.raw)
			}
		}
		f.updates = left
		okRes(json.RawMessage("[" + strings.Join(raws, ",") + "]"))
	case "answerCallbackQuery":
		f.answers = append(f.answers, p.Text)
		okRes(true)
	case "setMyCommands":
		f.commands[p.Lang] = p.Commands
		okRes(true)
	case "sendMessage", "editMessageText":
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
		okRes(map[string]any{"message_id": s.MessageID})
	default:
		refuse(w, http.StatusNotFound, fmt.Sprintf("Not Found: method %s", method), 0)
	}
}
