// Package bot answers members' commands in their private Telegram chats.
package bot

import (
	"context"
	"errors"
	"fmt"
	"html"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jmoiron/sqlx"
	"github.com/tikhonp/proxier/internal/platform/access"
	"github.com/tikhonp/proxier/internal/platform/auth"
	"github.com/tikhonp/proxier/internal/platform/db"
	"github.com/tikhonp/proxier/internal/platform/events"
	"github.com/tikhonp/proxier/internal/platform/i18n"
	"github.com/tikhonp/proxier/internal/platform/notify/telegram"
	"github.com/tikhonp/proxier/internal/platform/settings"
)

type Handler func(ctx context.Context, r Request) (Reply, error)

type Command struct {
	Name  string
	Area  access.Area
	Level access.Level
	Help  string
	Run   Handler
}

type Request struct {
	Who   access.Who
	Actor string
	Loc   *i18n.Localizer
	Text  string
}

type Reply struct {
	Text    string
	Code    string
	Link    *Link
	Choices []Choice
	Ask     Handler
}

type Link struct{ Text, URL string }

type Choice struct {
	Label string
	Then  Handler
}

const (
	Expiry    = 15 * time.Minute
	pollWait  = 25 * time.Second
	idleWait  = 30 * time.Second
	errorWait = 10 * time.Second
	keepChats = 100
)

type Service struct {
	Now  func() time.Time
	Log  *slog.Logger
	Wait time.Duration

	d        *db.DB
	st       *settings.Store
	a        *auth.Service
	cat      *i18n.Catalog
	tg       *telegram.Channel
	commands []Command

	mu     sync.Mutex
	token  string
	offset int64
	menu   bool
	convs  map[int64]*conversation
	seq    int64
}

type conversation struct {
	id      int64
	ask     Handler
	choices []Handler
	expires time.Time
}

func New(d *db.DB, st *settings.Store, a *auth.Service, cat *i18n.Catalog, tg *telegram.Channel, log *slog.Logger) *Service {
	return &Service{Now: time.Now, Log: log, Wait: pollWait, d: d, st: st, a: a, cat: cat, tg: tg, convs: map[int64]*conversation{}}
}

func (s *Service) Add(cmds ...Command) error {
	for _, c := range cmds {
		if c.Name == "" || c.Name == "start" || c.Name == "help" || c.Name == "cancel" || c.Run == nil || !c.Area.Valid() {
			return fmt.Errorf("bot: bad command %q", c.Name)
		}
		for _, o := range s.commands {
			if o.Name == c.Name {
				return fmt.Errorf("bot: command %q registered twice", c.Name)
			}
		}
		s.commands = append(s.commands, c)
	}
	return nil
}

var errNoToken = errors.New("bot: no token")

func (s *Service) Run(ctx context.Context) {
	for ctx.Err() == nil {
		wait := time.Duration(0)
		switch err := s.Poll(ctx); {
		case errors.Is(err, errNoToken):
			wait = idleWait
		case err != nil && ctx.Err() == nil:
			s.Log.Warn("bot: telegram", "error", err)
			wait = errorWait
		}
		if wait > 0 {
			t := time.NewTimer(wait)
			select {
			case <-ctx.Done():
			case <-t.C:
			}
			t.Stop()
		}
	}
}

func (s *Service) Poll(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	token, err := s.st.Get(ctx, "telegram.bot_token")
	if err != nil {
		return err
	}
	if token == "" {
		return errNoToken
	}
	if token != s.token {
		s.token, s.offset, s.menu, s.convs = token, 0, false, map[int64]*conversation{}
	}
	c := s.tg.Client(token)
	if !s.menu {
		if err := s.setMenu(ctx, c); err != nil {
			s.Log.Warn("bot: setting the command menu", "error", err)
		} else {
			s.menu = true
		}
	}
	updates, err := c.Poll(ctx, s.offset, s.Wait)
	if err != nil {
		return err
	}
	for _, u := range updates {
		s.offset = u.ID + 1
		if u.Chat.ID == 0 {
			continue
		}
		if err := s.heard(ctx, u.Chat); err != nil {
			return err
		}
		if err := s.handle(ctx, c, u); err != nil {
			s.Log.Warn("bot: answering", "error", err)
		}
	}
	return nil
}

func (s *Service) setMenu(ctx context.Context, c *telegram.Client) error {
	for _, lang := range []i18n.Lang{i18n.EN, i18n.RU} {
		loc := s.cat.Localizer(lang, time.UTC)
		cmds := make([]telegram.BotCommand, 0, len(s.commands)+1)
		for _, cmd := range s.commands {
			cmds = append(cmds, telegram.BotCommand{Command: cmd.Name, Description: loc.T(cmd.Help)})
		}
		cmds = append(cmds, telegram.BotCommand{Command: "cancel", Description: loc.T("telegram.bot.cancel.help")})
		code := string(lang)
		if lang == i18n.EN {
			code = ""
		}
		if err := c.SetCommands(ctx, code, cmds); err != nil {
			return err
		}
	}
	return nil
}

type Chat struct {
	ID       int64   `db:"chat_id"`
	Type     string  `db:"type"`
	Title    string  `db:"title"`
	Username string  `db:"username"`
	HeardAt  db.Time `db:"heard_at"`
}

func (s *Service) heard(ctx context.Context, c telegram.Chat) error {
	title := c.Title
	if r := []rune(title); len(r) > 256 {
		title = string(r[:256])
	}
	if len(c.Username) > 64 {
		c.Username = ""
	}
	return s.d.Write(ctx, func(tx *sqlx.Tx) error {
		if err := db.Exec(ctx, tx, `
			INSERT INTO telegram_chats (chat_id, type, title, username, heard_at) VALUES (?, ?, ?, ?, ?)
			ON CONFLICT (chat_id) DO UPDATE SET type = excluded.type, title = excluded.title, username = excluded.username, heard_at = excluded.heard_at`,
			c.ID, c.Type, title, c.Username, db.At(s.Now())); err != nil {
			return err
		}
		return db.Exec(ctx, tx, `DELETE FROM telegram_chats WHERE chat_id NOT IN (SELECT chat_id FROM telegram_chats ORDER BY heard_at DESC, chat_id LIMIT ?)`, keepChats)
	})
}

func (s *Service) Chats(ctx context.Context) ([]Chat, error) {
	out, err := db.Select[Chat](ctx, s.d.R, `SELECT chat_id, type, title, username, heard_at FROM telegram_chats ORDER BY heard_at DESC, chat_id`)
	if err != nil {
		return nil, fmt.Errorf("bot: chats: %w", err)
	}
	return out, nil
}

func (s *Service) handle(ctx context.Context, c *telegram.Client, u telegram.Incoming) error {
	if u.Chat.Type != "private" || (u.Text == "" && u.Callback == "") {
		return nil
	}
	chat := strconv.FormatInt(u.Chat.ID, 10)
	m, ok, err := s.a.MemberByTelegramChat(ctx, chat)
	if err != nil {
		return err
	}
	if !ok {
		delete(s.convs, u.Chat.ID)
		lang := i18n.EN
		if strings.HasPrefix(u.Lang, "ru") {
			lang = i18n.RU
		}
		msg := s.cat.Localizer(lang, time.UTC).T("telegram.bot.unknown_chat")
		if u.Callback != "" {
			return c.AnswerCallback(ctx, u.Callback, msg)
		}
		return s.send(ctx, c, chat, 0, Reply{Text: msg})
	}
	r := Request{Who: access.Who{Member: m.ID, Grant: m.Grant}, Actor: events.MemberActor(m.ID),
		Loc: s.cat.Localizer(m.Language, s.st.Location(ctx, time.UTC)), Text: strings.TrimSpace(u.Text)}
	if u.Callback != "" {
		next, ok := s.choice(u.Chat.ID, u.Data)
		if !ok {
			return c.AnswerCallback(ctx, u.Callback, r.Loc.T("telegram.bot.expired"))
		}
		if err := c.AnswerCallback(ctx, u.Callback, ""); err != nil {
			return err
		}
		return s.run(ctx, c, chat, u.MessageID, u.Chat.ID, r, next)
	}
	name, args, isCommand := command(r.Text)
	if !isCommand {
		if conv := s.live(u.Chat.ID); conv != nil && conv.ask != nil {
			return s.run(ctx, c, chat, 0, u.Chat.ID, r, conv.ask)
		}
		return s.send(ctx, c, chat, 0, s.help(r))
	}
	delete(s.convs, u.Chat.ID)
	switch name {
	case "start", "help":
		return s.send(ctx, c, chat, 0, s.help(r))
	case "cancel":
		return s.send(ctx, c, chat, 0, Reply{Text: r.Loc.T("telegram.bot.cancelled")})
	}
	for _, cmd := range s.commands {
		if cmd.Name != name {
			continue
		}
		if !m.Grant.Can(cmd.Area, cmd.Level) {
			return s.send(ctx, c, chat, 0, Reply{Text: r.Loc.T("telegram.bot.forbidden")})
		}
		r.Text = args
		return s.run(ctx, c, chat, 0, u.Chat.ID, r, cmd.Run)
	}
	return s.send(ctx, c, chat, 0, s.help(r))
}

func command(text string) (name, args string, ok bool) {
	if !strings.HasPrefix(text, "/") {
		return "", "", false
	}
	head, args, _ := strings.Cut(text[1:], " ")
	name, _, _ = strings.Cut(head, "@")
	return strings.ToLower(name), strings.TrimSpace(args), true
}

func (s *Service) live(chat int64) *conversation {
	if conv := s.convs[chat]; conv != nil && !s.Now().Before(conv.expires) {
		delete(s.convs, chat)
		return nil
	} else {
		return conv
	}
}

func (s *Service) choice(chat int64, data string) (Handler, bool) {
	convPart, choicePart, ok := strings.Cut(strings.TrimPrefix(data, "c"), ".")
	id, err1 := strconv.ParseInt(convPart, 10, 64)
	i, err2 := strconv.Atoi(choicePart)
	conv := s.live(chat)
	if !ok || err1 != nil || err2 != nil || conv == nil || conv.id != id || i < 0 || i >= len(conv.choices) {
		return nil, false
	}
	return conv.choices[i], true
}

func (s *Service) run(ctx context.Context, c *telegram.Client, chat string, edit, chatID int64, r Request, h Handler) error {
	reply, err := h(ctx, r)
	if err != nil {
		s.Log.Error("bot: command failed", "member", r.Who.Member, "error", err)
		reply = Reply{Text: r.Loc.T("telegram.bot.failed")}
	}
	delete(s.convs, chatID)
	if reply.Ask != nil || len(reply.Choices) > 0 {
		s.seq++
		conv := &conversation{id: s.seq, ask: reply.Ask, expires: s.Now().Add(Expiry)}
		for _, ch := range reply.Choices {
			conv.choices = append(conv.choices, ch.Then)
		}
		s.convs[chatID] = conv
	}
	return s.send(ctx, c, chat, edit, reply)
}

func (s *Service) send(ctx context.Context, c *telegram.Client, chat string, edit int64, reply Reply) error {
	text := html.EscapeString(reply.Text)
	if reply.Code != "" {
		text += "\n\n<code>" + html.EscapeString(reply.Code) + "</code>"
	}
	var buttons [][]telegram.Button
	for i, ch := range reply.Choices {
		buttons = append(buttons, []telegram.Button{{Text: ch.Label, Data: fmt.Sprintf("c%d.%d", s.seq, i)}})
	}
	if reply.Link != nil {
		buttons = append(buttons, []telegram.Button{{Text: reply.Link.Text, URL: reply.Link.URL}})
	}
	if edit != 0 {
		return c.EditMessage(ctx, chat, edit, text, buttons)
	}
	return c.SendMessage(ctx, chat, text, buttons)
}

func (s *Service) help(r Request) Reply {
	var lines []string
	for _, cmd := range s.commands {
		if r.Who.Grant.Can(cmd.Area, cmd.Level) {
			lines = append(lines, "/"+cmd.Name+" — "+r.Loc.T(cmd.Help))
		}
	}
	if len(lines) == 0 {
		return Reply{Text: r.Loc.T("telegram.bot.help.none")}
	}
	lines = append(lines, "/cancel — "+r.Loc.T("telegram.bot.cancel.help"))
	return Reply{Text: r.Loc.T("telegram.bot.help") + "\n\n" + strings.Join(lines, "\n")}
}
