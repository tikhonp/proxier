// Package i18n is Proxier's compiled EN/RU message catalog and localizer.
package i18n

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/text/language"
)

type (
	Lang     string
	Message  struct{ EN, RU string }
	Messages map[string]Message
	Args     map[string]any
	ctxKey   struct{}
)

const (
	EN Lang = "en"
	RU Lang = "ru"
)

var (
	Langs       = []Lang{EN, RU}
	placeholder = regexp.MustCompile(`\{([a-z_][a-z0-9_]*)\}`)
	matcher     = language.NewMatcher([]language.Tag{language.English, language.Russian})
	fallback    = &Localizer{Lang: EN, TZ: time.UTC, now: time.Now}
	monthsEN    = [12]string{"Jan", "Feb", "Mar", "Apr", "May", "Jun", "Jul", "Aug", "Sep", "Oct", "Nov", "Dec"}
	monthsRU    = [12]string{"янв", "фев", "мар", "апр", "мая", "июн", "июл", "авг", "сен", "окт", "ноя", "дек"}
	agoUnits    = []struct {
		limit, unit time.Duration
		en, ru      string
	}{{time.Hour, time.Minute, "min", "мин"}, {48 * time.Hour, time.Hour, "h", "ч"}, {60 * 24 * time.Hour, 24 * time.Hour, "d", "дн"}}
)

func (l Lang) Valid() bool { return slices.Contains(Langs, l) }
func Merge(sets ...Messages) Messages {
	out := Messages{}
	for _, s := range sets {
		maps.Copy(out, s)
	}
	return out
}
func PlainArgs(m map[string]any) Args {
	out := make(Args, len(m))
	for k, v := range m {
		switch x := v.(type) {
		case float64:
			if x == float64(int64(x)) {
				v = strconv.FormatInt(int64(x), 10)
			}
		case int:
			v = strconv.Itoa(x)
		case int64:
			v = strconv.FormatInt(x, 10)
		}
		out[k] = v
	}
	return out
}
func Truncate(s string, maxRunes int, suffix string) string {
	if maxRunes <= 0 {
		return ""
	}
	if len(s) <= maxRunes {
		return s
	}
	n := 0
	for i := range s {
		if n == maxRunes {
			return s[:i] + suffix
		}
		n++
	}
	return s
}
func Match(acceptLanguage string) (Lang, bool) {
	tags, _, err := language.ParseAcceptLanguage(acceptLanguage)
	if acceptLanguage == "" || err != nil || len(tags) == 0 {
		return "", false
	}
	if _, i, conf := matcher.Match(tags...); conf != language.No {
		return Langs[i], true
	}
	return "", false
}

type Catalog struct {
	mu    sync.RWMutex
	msgs  map[string]Message
	owner map[string]string
}

func NewCatalog() *Catalog { return &Catalog{msgs: map[string]Message{}, owner: map[string]string{}} }
func placeholders(s string) []string {
	var out []string
	for _, m := range placeholder.FindAllStringSubmatch(strings.ReplaceAll(s, "{{", ""), -1) {
		out = append(out, m[1])
	}
	slices.Sort(out)
	return slices.Compact(out)
}
func (c *Catalog) Add(module string, m Messages) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	var errs []error
	for k, msg := range m {
		if msg.EN == "" || msg.RU == "" {
			errs = append(errs, fmt.Errorf("i18n: %s: %q is missing a language", module, k))
		} else if !slices.Equal(placeholders(msg.EN), placeholders(msg.RU)) {
			errs = append(errs, fmt.Errorf("i18n: %s: %q has different placeholders in EN and RU", module, k))
		}
		if o, dup := c.owner[k]; dup {
			errs = append(errs, fmt.Errorf("i18n: %s: %q is already defined by %s", module, k, o))
		}
	}
	if err := errors.Join(errs...); err != nil {
		return err
	}
	for k, msg := range m {
		c.msgs[k], c.owner[k] = msg, module
	}
	return nil
}
func (c *Catalog) Has(key string) bool { _, ok := c.get(key); return ok }
func (c *Catalog) Keys() []string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return slices.Sorted(maps.Keys(c.msgs))
}
func (c *Catalog) get(key string) (Message, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	m, ok := c.msgs[key]
	return m, ok
}

type Localizer struct {
	Lang Lang
	TZ   *time.Location
	cat  *Catalog
	now  func() time.Time
}

func (c *Catalog) Localizer(l Lang, tz *time.Location) *Localizer {
	if !l.Valid() {
		l = EN
	}
	return &Localizer{Lang: l, TZ: cmp.Or(tz, time.UTC), cat: c, now: time.Now}
}
func (l *Localizer) WithNow(now func() time.Time) *Localizer { c := *l; c.now = now; return &c }
func (l *Localizer) Text(m Message) string                   { return l.pick(m.EN, m.RU) }
func (l *Localizer) Has(key string) bool                     { _, ok := l.lookup(key); return ok }
func (l *Localizer) Time(t time.Time) string                 { return t.In(l.TZ).Format("2006-01-02 15:04") }
func (l *Localizer) Clock(t time.Time) string                { return t.In(l.TZ).Format("15:04:05") }
func (l *Localizer) Day(t time.Time) string                  { return t.In(l.TZ).Format("2006-01-02") }
func (l *Localizer) pick(en, ru string) string {
	if l.Lang == RU {
		return ru
	}
	return en
}
func (l *Localizer) lookup(key string) (string, bool) {
	if l.cat != nil {
		if m, ok := l.cat.get(key); ok {
			return l.Text(m), true
		}
	}
	return "", false
}
func mergeArgs(args []Args) Args {
	out := Args{}
	for _, a := range args {
		maps.Copy(out, a)
	}
	return out
}
func (l *Localizer) T(key string, args ...Args) string {
	if s, ok := l.lookup(key); ok {
		return l.fill(s, mergeArgs(args))
	}
	return key
}
func (l *Localizer) N(key string, n int64, args ...Args) string {
	s, ok := l.lookup(key)
	if !ok {
		return key
	}
	a := mergeArgs(args)
	a["n"] = l.Number(n)
	forms := strings.Split(s, "|")
	return l.fill(forms[min(l.pluralIndex(n), len(forms)-1)], a)
}
func (l *Localizer) pluralIndex(n int64) int {
	if n < 0 {
		n = -n
	}
	if l.Lang != RU {
		if n == 1 {
			return 0
		}
		return 1
	}
	m10, m100 := n%10, n%100
	if m10 == 1 && m100 != 11 {
		return 0
	}
	if m10 >= 2 && m10 <= 4 && (m100 < 12 || m100 > 14) {
		return 1
	}
	return 2
}
func (l *Localizer) fill(s string, a Args) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '{' {
			if i+1 < len(s) && s[i+1] == '{' {
				b.WriteByte('{')
				i++
				continue
			}
			if j := strings.IndexByte(s[i:], '}'); j > 0 {
				if v, ok := a[s[i+1:i+j]]; ok {
					b.WriteString(l.format(v))
					i += j
					continue
				}
			}
		}
		if s[i] == '}' && i+1 < len(s) && s[i+1] == '}' {
			i++
		}
		b.WriteByte(s[i])
	}
	return b.String()
}
func (l *Localizer) format(v any) string {
	switch x := v.(type) {
	case int:
		return l.Number(int64(x))
	case int64:
		return l.Number(x)
	case string:
		return x
	case time.Time:
		return l.Time(x)
	case fmt.Stringer:
		return x.String()
	}
	return fmt.Sprint(v)
}
func (l *Localizer) Number(n int64) string {
	sep := l.pick(",", "\u00a0")
	s, neg := strings.CutPrefix(strconv.FormatInt(n, 10), "-")
	var b strings.Builder
	if neg {
		b.WriteByte('-')
	}
	for i, r := range s {
		if i > 0 && (len(s)-i)%3 == 0 {
			b.WriteString(sep)
		}
		b.WriteRune(r)
	}
	return b.String()
}
func (l *Localizer) Ago(t time.Time) string {
	d := l.now().Sub(t)
	if d > -time.Minute && d < time.Minute {
		return l.pick("just now", "только что")
	}
	future := d < 0
	if future {
		d = -d
	}
	for _, u := range agoUnits {
		if d < u.limit {
			unit := l.pick(u.en, u.ru)
			if !future {
				return fmt.Sprintf(l.pick("%d %s ago", "%d %s назад"), int64(d/u.unit), unit)
			}
			return fmt.Sprintf(l.pick("in %d %s", "через %d %s"), int64((d+u.unit/2)/u.unit), unit)
		}
	}
	return l.Day(t)
}
func WithLocalizer(ctx context.Context, l *Localizer) context.Context {
	return context.WithValue(ctx, ctxKey{}, l)
}
func From(ctx context.Context) *Localizer {
	if l, ok := ctx.Value(ctxKey{}).(*Localizer); ok && l != nil {
		return l
	}
	return fallback
}
func T(ctx context.Context, key string, args ...Args) string { return From(ctx).T(key, args...) }
func N(ctx context.Context, key string, n int64, args ...Args) string {
	return From(ctx).N(key, n, args...)
}
func (l *Localizer) ShortDate(t time.Time) string {
	t = t.In(l.TZ)
	return fmt.Sprintf("%d %s", t.Day(), l.pick(monthsEN[t.Month()-1], monthsRU[t.Month()-1]))
}
func (l *Localizer) Date(t time.Time) string {
	return fmt.Sprintf("%s %d", l.ShortDate(t), t.In(l.TZ).Year())
}
func (l *Localizer) Duration(d time.Duration) string {
	sec, minU, hour := l.pick("s", "с"), l.pick("min", "мин"), l.pick("h", "ч")
	d = d.Round(time.Second)
	pair := func(big, small int, bu, su string) string {
		if small > 0 {
			return fmt.Sprintf("%d %s %d %s", big, bu, small, su)
		}
		return fmt.Sprintf("%d %s", big, bu)
	}
	switch {
	case d < time.Second:
		return "< 1 " + sec
	case d < time.Minute:
		return fmt.Sprintf("%d %s", int(d/time.Second), sec)
	case d < time.Hour:
		return pair(int(d/time.Minute), int(d%time.Minute/time.Second), minU, sec)
	default:
		return pair(int(d/time.Hour), int(d%time.Hour/time.Minute), hour, minU)
	}
}
