// Package telegram implements Proxier's Telegram Bot API client and notification channel.
package telegram

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	DefaultBaseURL = "https://api.telegram.org"
	requestTimeout = 10 * time.Second
)

// Client calls the Bot API without leaking Token into errors.
type Client struct {
	BaseURL string
	Token   string
	HTTP    *http.Client
}

type User struct {
	ID        int64  `json:"id"`
	Username  string `json:"username"`
	FirstName string `json:"first_name"`
}

type Chat struct {
	ID       int64
	Type     string
	Title    string
	Username string
}

// APIError is a Bot API refusal; Description never contains the token.
type APIError struct {
	Code        int
	Description string
	RetryAfter  time.Duration
}

func (e *APIError) Error() string {
	if e.RetryAfter > 0 {
		return fmt.Sprintf("telegram: %d %s (retry after %s)", e.Code, e.Description, e.RetryAfter)
	}
	return fmt.Sprintf("telegram: %d %s", e.Code, e.Description)
}

// Button is an inline keyboard button opening URL or sending callback Data.
type Button struct {
	Text string `json:"text"`
	URL  string `json:"url,omitempty"`
	Data string `json:"callback_data,omitempty"`
}

func (c *Client) call(ctx context.Context, method string, params, result any) error {
	return c.callWithin(ctx, requestTimeout, method, params, result)
}

func (c *Client) callWithin(ctx context.Context, timeout time.Duration, method string, params, result any) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	body, err := json.Marshal(params)
	if err != nil {
		return err
	}
	base := cmp.Or(c.BaseURL, DefaultBaseURL)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(base, "/")+"/bot"+c.Token+"/"+method, bytes.NewReader(body))
	if err != nil {
		return c.scrub(errors.New("telegram: bad request"))
	}
	req.Header.Set("Content-Type", "application/json")
	hc := cmp.Or(c.HTTP, http.DefaultClient)
	res, err := hc.Do(req)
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
	if err := json.Unmarshal(raw, &r); err != nil {
		return &APIError{Code: res.StatusCode, Description: http.StatusText(res.StatusCode)}
	}
	if !r.OK {
		return &APIError{
			Code:        cmp.Or(r.ErrorCode, res.StatusCode),
			Description: c.scrubText(r.Description),
			RetryAfter:  time.Duration(r.Parameters.RetryAfter) * time.Second,
		}
	}
	if result != nil {
		if err := json.Unmarshal(r.Result, result); err != nil {
			return fmt.Errorf("telegram: %s: bad answer: %w", method, err)
		}
	}
	return nil
}

func (c *Client) scrubText(s string) string {
	if c.Token != "" {
		s = strings.ReplaceAll(s, c.Token, "•••")
	}
	return s
}

func (c *Client) scrub(err error) error {
	if c.Token == "" || !strings.Contains(err.Error(), c.Token) {
		return err
	}
	return errors.New(c.scrubText(err.Error()))
}

func (c *Client) GetMe(ctx context.Context) (User, error) {
	var u User
	return u, c.call(ctx, "getMe", struct{}{}, &u)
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

// Incoming is one update: a message or a button callback.
type Incoming struct {
	ID, From, MessageID int64
	Chat                Chat
	Lang, Text          string
	Callback, Data      string
}

// Poll fetches updates after offset, long-polling up to wait.
func (c *Client) Poll(ctx context.Context, offset int64, wait time.Duration) ([]Incoming, error) {
	type from struct {
		ID   int64  `json:"id"`
		Lang string `json:"language_code"`
	}
	type message struct {
		ID   int64   `json:"message_id"`
		Chat rawChat `json:"chat"`
		From *from   `json:"from"`
		Text string  `json:"text"`
	}
	var raw []struct {
		ID          int64    `json:"update_id"`
		Message     *message `json:"message"`
		ChannelPost *message `json:"channel_post"`
		MyChat      *struct {
			Chat rawChat `json:"chat"`
			From from    `json:"from"`
		} `json:"my_chat_member"`
		Callback *struct {
			ID      string   `json:"id"`
			From    from     `json:"from"`
			Data    string   `json:"data"`
			Message *message `json:"message"`
		} `json:"callback_query"`
	}
	if err := c.callWithin(ctx, wait+requestTimeout, "getUpdates", map[string]any{
		"offset": offset, "timeout": int(wait / time.Second),
		"allowed_updates": []string{"message", "channel_post", "my_chat_member", "callback_query"},
	}, &raw); err != nil {
		return nil, err
	}
	out := make([]Incoming, 0, len(raw))
	for _, u := range raw {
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
		out = append(out, in)
	}
	return out, nil
}

func msgPayload(chatID, html string, buttons [][]Button, alwaysMarkup bool) map[string]any {
	p := map[string]any{
		"chat_id": chatID, "text": html, "parse_mode": "HTML",
		"link_preview_options": map[string]any{"is_disabled": true},
	}
	if alwaysMarkup || len(buttons) > 0 {
		if buttons == nil {
			buttons = [][]Button{}
		}
		p["reply_markup"] = map[string]any{"inline_keyboard": buttons}
	}
	return p
}

func (c *Client) SendMessage(ctx context.Context, chatID, html string, buttons [][]Button) error {
	return c.call(ctx, "sendMessage", msgPayload(chatID, html, buttons, false), nil)
}

func (c *Client) EditMessage(ctx context.Context, chatID string, messageID int64, html string, buttons [][]Button) error {
	p := msgPayload(chatID, html, buttons, true)
	p["message_id"] = messageID
	return c.call(ctx, "editMessageText", p, nil)
}

func (c *Client) AnswerCallback(ctx context.Context, id, text string) error {
	return c.call(ctx, "answerCallbackQuery", map[string]any{"callback_query_id": id, "text": text}, nil)
}

type BotCommand struct {
	Command     string `json:"command"`
	Description string `json:"description"`
}

func (c *Client) SetCommands(ctx context.Context, lang string, cmds []BotCommand) error {
	p := map[string]any{"commands": cmds}
	if lang != "" {
		p["language_code"] = lang
	}
	return c.call(ctx, "setMyCommands", p, nil)
}
