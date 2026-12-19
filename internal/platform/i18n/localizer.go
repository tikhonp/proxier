package i18n

import (
	"context"
	"fmt"
	"maps"
	"strconv"
	"strings"
	"time"
)

// Localizer renders for one language and display time zone.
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
	if tz == nil {
		tz = time.UTC
	}
	return &Localizer{Lang: l, TZ: tz, cat: c, now: time.Now}
}

func (l *Localizer) WithNow(now func() time.Time) *Localizer {
	c := *l
	c.now = now
	return &c
}

func (l *Localizer) pick(en, ru string) string {
	if l.Lang == RU {
		return ru
	}
	return en
}

func (l *Localizer) Text(m Message) string { return l.pick(m.EN, m.RU) }

func (l *Localizer) lookup(key string) (string, bool) {
	if l.cat == nil {
		return "", false
	}
	m, ok := l.cat.get(key)
	if !ok {
		return "", false
	}
	return l.Text(m), true
}

func (l *Localizer) Has(key string) bool { _, ok := l.lookup(key); return ok }

func (l *Localizer) T(key string, args ...Args) string {
	s, ok := l.lookup(key)
	if !ok {
		return key
	}
	return l.fill(s, mergeArgs(args))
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
	switch {
	case m10 == 1 && m100 != 11:
		return 0
	case m10 >= 2 && m10 <= 4 && (m100 < 12 || m100 > 14):
		return 1
	}
	return 2
}

func mergeArgs(args []Args) Args {
	out := Args{}
	for _, a := range args {
		maps.Copy(out, a)
	}
	return out
}

func (l *Localizer) fill(s string, a Args) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c == '{' {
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
		if c == '}' && i+1 < len(s) && s[i+1] == '}' {
			i++
		}
		b.WriteByte(c)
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

// Number groups thousands: EN "1,284", RU "1 284" (no-break space).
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

func (l *Localizer) Time(t time.Time) string  { return t.In(l.TZ).Format("2006-01-02 15:04") }
func (l *Localizer) Clock(t time.Time) string { return t.In(l.TZ).Format("15:04:05") }
func (l *Localizer) Day(t time.Time) string   { return t.In(l.TZ).Format("2006-01-02") }

var agoUnits = []struct {
	limit, unit time.Duration
	en, ru      string
}{
	{time.Hour, time.Minute, "min", "мин"},
	{48 * time.Hour, time.Hour, "h", "ч"},
	{60 * 24 * time.Hour, 24 * time.Hour, "d", "дн"},
}

// Ago renders "4 min ago" / "4 мин назад", and a time to come "in 4 min" /
// "через 4 мин" (an expiry); more than two months away it is a date.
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

type ctxKey struct{}

func WithLocalizer(ctx context.Context, l *Localizer) context.Context {
	return context.WithValue(ctx, ctxKey{}, l)
}

var fallback = &Localizer{Lang: EN, TZ: time.UTC, now: time.Now}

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

var (
	monthsEN = [12]string{"Jan", "Feb", "Mar", "Apr", "May", "Jun", "Jul", "Aug", "Sep", "Oct", "Nov", "Dec"}
	monthsRU = [12]string{"янв", "фев", "мар", "апр", "мая", "июн", "июл", "авг", "сен", "окт", "ноя", "дек"}
)

func (l *Localizer) Date(t time.Time) string {
	t = t.In(l.TZ)
	return fmt.Sprintf("%d %s %d", t.Day(), l.pick(monthsEN[t.Month()-1], monthsRU[t.Month()-1]), t.Year())
}

func (l *Localizer) ShortDate(t time.Time) string {
	t = t.In(l.TZ)
	return fmt.Sprintf("%d %s", t.Day(), l.pick(monthsEN[t.Month()-1], monthsRU[t.Month()-1]))
}

// Duration renders a short span: "21 s", "1 min 52 s", "2 h 5 min" (RU: с, мин, ч).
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
