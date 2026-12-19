// Package telegram implements Proxier's Telegram Bot API client and notification channel.
package telegram

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/tikhonp/proxier/internal/platform/auth"
	"github.com/tikhonp/proxier/internal/platform/notify"
	"github.com/tikhonp/proxier/internal/platform/settings"
)

const (
	DefaultBaseURL = "https://api.telegram.org"
	requestTimeout = 10 * time.Second
	minGap         = time.Second
)

var Section = settings.Section{
	Name: "telegram", Module: "platform",
	Fields: []settings.Field{
		{Key: "telegram.bot_token", Kind: settings.Secret, MaxLen: 200},
		{Key: "telegram.bot_username", Kind: settings.String, MaxLen: 64},
	},
}

func ValidChatID(s string) error {
	if len(s) > 64 {
		return errors.New("at most 64 characters")
	}
	if s == "" || (strings.HasPrefix(s, "@") && len(s) > 1 && !strings.ContainsAny(s, " \t")) {
		return nil
	}
	if _, err := strconv.ParseInt(s, 10, 64); err != nil {
		return errors.New("a number, or @channel")
	}
	return nil
}

type Client struct {
	BaseURL, Token string
	HTTP           *http.Client
}
type User struct {
	ID        int64  `json:"id"`
	Username  string `json:"username"`
	FirstName string `json:"first_name"`
}
type Chat struct {
	ID                    int64
	Type, Title, Username string
}
type APIError struct {
	Code        int
	Description string
	RetryAfter  time.Duration
}
type Button struct {
	Text string `json:"text"`
	URL  string `json:"url,omitempty"`
	Data string `json:"callback_data,omitempty"`
}
type Incoming struct {
	ID, From, MessageID int64
	Chat                Chat
	Lang, Text          string
	Callback, Data      string
}
type BotCommand struct {
	Command     string `json:"command"`
	Description string `json:"description"`
}

func (e *APIError) Error() string {
	if e.RetryAfter > 0 {
		return fmt.Sprintf("telegram: %d %s (retry after %s)", e.Code, e.Description, e.RetryAfter)
	}
	return fmt.Sprintf("telegram: %d %s", e.Code, e.Description)
}

func (c *Client) scrubText(s string) string {
	if c.Token != "" {
		return strings.ReplaceAll(s, c.Token, "•••")
	}
	return s
}
func (c *Client) scrub(err error) error {
	if c.Token == "" || !strings.Contains(err.Error(), c.Token) {
		return err
	}
	return errors.New(c.scrubText(err.Error()))
}

func (c *Client) call(ctx context.Context, timeout time.Duration, method string, params, result any) error {
	ctx, cancel := context.WithTimeout(ctx, cmp.Or(timeout, requestTimeout))
	defer cancel()
	body, err := json.Marshal(params)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(cmp.Or(c.BaseURL, DefaultBaseURL), "/")+"/bot"+c.Token+"/"+method, bytes.NewReader(body))
	if err != nil {
		return c.scrub(errors.New("telegram: bad request"))
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := cmp.Or(c.HTTP, http.DefaultClient).Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return c.scrub(fmt.Errorf("telegram: %s: %w", method, err))
	}
	defer func() { _ = res.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if err != nil {
		return c.scrub(fmt.Errorf("telegram: %s: %w", method, err))
	}
	var r struct {
		OK          bool            `json:"ok"`
		Result      json.RawMessage `json:"result"`
		ErrorCode   int             `json:"error_code"`
		Description string          `json:"description"`
		Parameters  struct {
			RetryAfter int `json:"retry_after"`
		} `json:"parameters"`
	}
	if json.Unmarshal(raw, &r) != nil {
		return &APIError{Code: res.StatusCode, Description: http.StatusText(res.StatusCode)}
	}
	if !r.OK {
		return &APIError{Code: cmp.Or(r.ErrorCode, res.StatusCode), Description: c.scrubText(r.Description), RetryAfter: time.Duration(r.Parameters.RetryAfter) * time.Second}
	}
	if result != nil {
		if err := json.Unmarshal(r.Result, result); err != nil {
			return fmt.Errorf("telegram: %s: bad answer: %w", method, err)
		}
	}
	return nil
}

func (c *Client) GetMe(ctx context.Context) (User, error) {
	var u User
	err := c.call(ctx, 0, "getMe", struct{}{}, &u)
	return u, err
}

type rawChat struct {
	ID        int64  `json:"id"`
	Type      string `json:"type"`
	Title     string `json:"title"`
	Username  string `json:"username"`
	FirstName string `json:"first_name"`
	LastName  string `json:"last_name"`
}

func (r rawChat) chat() Chat {
	title := cmp.Or(r.Title, strings.TrimSpace(r.FirstName+" "+r.LastName))
	if title == "" && r.Username != "" {
		title = "@" + r.Username
	}
	return Chat{ID: r.ID, Type: r.Type, Title: title, Username: r.Username}
}

func (c *Client) Poll(ctx context.Context, offset int64, wait time.Duration) ([]Incoming, error) {
	type from struct {
		ID   int64  `json:"id"`
		Lang string `json:"language_code"`
	}
	type msg struct {
		ID   int64   `json:"message_id"`
		Chat rawChat `json:"chat"`
		From *from   `json:"from"`
		Text string  `json:"text"`
	}
	var raw []struct {
		ID          int64 `json:"update_id"`
		Message     *msg  `json:"message"`
		ChannelPost *msg  `json:"channel_post"`
		MyChat      *struct {
			Chat rawChat `json:"chat"`
			From from    `json:"from"`
		} `json:"my_chat_member"`
		Callback *struct {
			ID      string `json:"id"`
			From    from   `json:"from"`
			Data    string `json:"data"`
			Message *msg   `json:"message"`
		} `json:"callback_query"`
	}
	if err := c.call(ctx, wait+requestTimeout, "getUpdates", map[string]any{
		"offset": offset, "timeout": int(wait / time.Second),
		"allowed_updates": []string{"message", "channel_post", "my_chat_member", "callback_query"},
	}, &raw); err != nil {
		return nil, err
	}
	out := make([]Incoming, len(raw))
	for i, u := range raw {
		in := Incoming{ID: u.ID}
		switch {
		case u.Message != nil, u.ChannelPost != nil:
			m := cmp.Or(u.Message, u.ChannelPost)
			in.Chat, in.Text = m.Chat.chat(), m.Text
			if m.From != nil {
				in.From, in.Lang = m.From.ID, m.From.Lang
			}
		case u.MyChat != nil:
			in.Chat, in.From, in.Lang = u.MyChat.Chat.chat(), u.MyChat.From.ID, u.MyChat.From.Lang
		case u.Callback != nil && u.Callback.Message != nil:
			in.Chat, in.From, in.Lang = u.Callback.Message.Chat.chat(), u.Callback.From.ID, u.Callback.From.Lang
			in.Callback, in.Data, in.MessageID = u.Callback.ID, u.Callback.Data, u.Callback.Message.ID
		}
		out[i] = in
	}
	return out, nil
}

func (c *Client) sendMsg(ctx context.Context, method, chatID string, msgID int64, htmlText string, buttons [][]Button) error {
	p := map[string]any{"chat_id": chatID, "text": htmlText, "parse_mode": "HTML", "link_preview_options": map[string]any{"is_disabled": true}}
	if msgID != 0 {
		p["message_id"] = msgID
	}
	if msgID != 0 || len(buttons) > 0 {
		if buttons == nil {
			buttons = [][]Button{}
		}
		p["reply_markup"] = map[string]any{"inline_keyboard": buttons}
	}
	return c.call(ctx, 0, method, p, nil)
}
func (c *Client) SendMessage(ctx context.Context, chatID, htmlText string, buttons [][]Button) error {
	return c.sendMsg(ctx, "sendMessage", chatID, 0, htmlText, buttons)
}
func (c *Client) EditMessage(ctx context.Context, chatID string, messageID int64, htmlText string, buttons [][]Button) error {
	return c.sendMsg(ctx, "editMessageText", chatID, messageID, htmlText, buttons)
}
func (c *Client) AnswerCallback(ctx context.Context, id, text string) error {
	return c.call(ctx, 0, "answerCallbackQuery", map[string]any{"callback_query_id": id, "text": text}, nil)
}
func (c *Client) SetCommands(ctx context.Context, lang string, cmds []BotCommand) error {
	p := map[string]any{"commands": cmds}
	if lang != "" {
		p["language_code"] = lang
	}
	return c.call(ctx, 0, "setMyCommands", p, nil)
}

type Channel struct {
	Now     func() time.Time
	Sleep   func(ctx context.Context, d time.Duration) error
	BaseURL string
	HTTP    *http.Client
	st      *settings.Store
	mu      sync.Mutex
	last    time.Time
}

func NewChannel(st *settings.Store, httpc *http.Client, baseURL string) *Channel {
	return &Channel{Now: time.Now, Sleep: sleep, BaseURL: cmp.Or(baseURL, DefaultBaseURL), HTTP: httpc, st: st}
}
func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
func (c *Channel) Name() string                 { return "telegram" }
func (c *Channel) Address(m auth.Member) string { return m.TelegramChatID }
func (c *Channel) Client(token string) *Client {
	return &Client{BaseURL: c.BaseURL, Token: token, HTTP: c.HTTP}
}
func (c *Channel) Configured(ctx context.Context) (bool, error) {
	token, err := c.st.Get(ctx, "telegram.bot_token")
	return token != "", err
}

func (c *Channel) Send(ctx context.Context, chat string, m notify.Message) error {
	token, err := c.st.Get(ctx, "telegram.bot_token")
	if err != nil || token == "" || chat == "" {
		if err == nil && token == "" {
			return errors.New("telegram is not configured")
		}
		return cmp.Or(err, errors.New("no chat"))
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if wait := c.last.Add(minGap).Sub(c.Now()); wait > 0 {
		if err := c.Sleep(ctx, wait); err != nil {
			return err
		}
	}
	var buttons [][]Button
	if m.URL != "" {
		buttons = [][]Button{{{Text: m.Button, URL: m.URL}}}
	}
	err = c.Client(token).SendMessage(ctx, chat, Format(m), buttons)
	c.last = c.Now()
	var api *APIError
	if errors.As(err, &api) && api.Code == http.StatusTooManyRequests {
		return &notify.RateLimitedError{RetryAfter: max(api.RetryAfter, time.Second)}
	}
	return err
}

func Format(m notify.Message) string {
	var b strings.Builder
	if m.Emoji != "" {
		b.WriteString(html.EscapeString(m.Emoji) + " ")
	}
	b.WriteString("<b>" + html.EscapeString(m.Title) + "</b>")
	if m.Body != "" {
		b.WriteString("\n" + html.EscapeString(m.Body))
	}
	return b.String()
}
