package i18n

import (
	"testing"
	"time"
)

func TestCatalogPluralsDatesAndMatch(t *testing.T) {
	check := func(ok bool, msg string, args ...any) {
		t.Helper()
		if !ok {
			t.Fatalf(msg, args...)
		}
	}
	for name, m := range map[string]Messages{"missing RU": {"a": {EN: "x"}}, "placeholder differs": {"a": {EN: "Hi {name}", RU: "Привет"}}} {
		check(NewCatalog().Add("m", m) != nil, "%s accepted", name)
	}
	c := NewCatalog()
	check(c.Add("m", Messages{
		"a": {EN: "Hi {name}, {{literal}}", RU: "Привет {name}, {{literal}}"},
		"s": {EN: "{n} session|{n} sessions", RU: "{n} сессия|{n} сессии|{n} сессий"},
	}) == nil, "add")
	check(c.Add("other", Messages{"a": {EN: "x", RU: "y"}}) != nil && c.Has("a") && !c.Has("b"), "dup/Has")

	en, ru := c.Localizer(EN, time.UTC), c.Localizer(RU, nil)
	check(en.T("a", Args{"name": "Ann"}) == "Hi Ann, {literal}" && en.T("nope") == "nope" && From(t.Context()).T("x") == "x" &&
		en.N("s", 1) == "1 session" && en.N("s", 2) == "2 sessions" &&
		en.Number(1284) == "1,284" && ru.Number(1284) == "1\u00a0284" && en.Number(-1234567) == "-1,234,567", "T/N/Number")
	for n, want := range map[int64]string{1: "1 сессия", 2: "2 сессии", 5: "5 сессий", 11: "11 сессий", 21: "21 сессия", 22: "22 сессии", 25: "25 сессий"} {
		check(ru.N("s", n) == want, "N(%d)=%q", n, ru.N("s", n))
	}
	for _, tc := range []struct {
		in   string
		want Lang
		ok   bool
	}{{"ru-RU,ru;q=0.9", RU, true}, {"en-US,en;q=0.8", EN, true}, {"de", "", false}, {"", "", false}, {"de,ru;q=0.5", RU, true}} {
		got, ok := Match(tc.in)
		check(got == tc.want && ok == tc.ok, "Match(%q)", tc.in)
	}

	tz, _ := time.LoadLocation("Europe/Moscow")
	enM, ruM := NewCatalog().Localizer(EN, tz), NewCatalog().Localizer(RU, tz)
	at, last := time.Date(2026, 10, 7, 12, 14, 40, 0, time.UTC), time.Date(2026, 12, 1, 20, 59, 59, 0, time.UTC)
	for _, tc := range []struct{ got, want string }{
		{enM.Clock(at), "15:14:40"}, {enM.Day(at), "2026-10-07"}, {enM.Date(last), "1 Dec 2026"}, {ruM.Date(last), "1 дек 2026"},
		{enM.ShortDate(last), "1 Dec"}, {ruM.ShortDate(last), "1 дек"}, {enM.Date(last.Add(time.Second)), "2 Dec 2026"},
		{NewCatalog().Localizer(EN, nil).Date(last), "1 Dec 2026"}, {ruM.Date(time.Date(2026, 5, 9, 12, 0, 0, 0, time.UTC)), "9 мая 2026"},
	} {
		check(tc.got == tc.want, "%q != %q", tc.got, tc.want)
	}
	for _, tc := range []struct {
		d      time.Duration
		en, ru string
	}{
		{300 * time.Millisecond, "< 1 s", "< 1 с"}, {21 * time.Second, "21 s", "21 с"},
		{112 * time.Second, "1 min 52 s", "1 мин 52 с"}, {4 * time.Minute, "4 min", "4 мин"}, {125 * time.Minute, "2 h 5 min", "2 ч 5 мин"},
	} {
		check(enM.Duration(tc.d) == tc.en && ruM.Duration(tc.d) == tc.ru, "Duration(%v)", tc.d)
	}
	now := time.Date(2026, 10, 12, 12, 0, 0, 0, time.UTC)
	clk := func() time.Time { return now }
	enNow, ruNow := NewCatalog().Localizer(EN, nil).WithNow(clk), NewCatalog().Localizer(RU, nil).WithNow(clk)
	for _, tc := range []struct {
		at     time.Time
		en, ru string
	}{
		{now.Add(-4 * time.Minute), "4 min ago", "4 мин назад"}, {now.Add(-3 * time.Hour), "3 h ago", "3 ч назад"},
		{now.Add(-5 * 24 * time.Hour), "5 d ago", "5 дн назад"}, {now.Add(20 * time.Second), "just now", "только что"},
		{now.Add(30*time.Minute - time.Second), "in 30 min", "через 30 мин"}, {now.Add(2*time.Hour - time.Second), "in 2 h", "через 2 ч"},
		{now.Add(3 * 24 * time.Hour), "in 3 d", "через 3 дн"}, {now.Add(90 * 24 * time.Hour), "2027-01-10", "2027-01-10"},
	} {
		check(enNow.Ago(tc.at) == tc.en && ruNow.Ago(tc.at) == tc.ru, "Ago(%s)", tc.at)
	}
	check(Truncate("привет", 6, "…") == "привет" && Truncate("привет", 3, "…") == "при…" &&
		Truncate("abc", 0, "…") == "" && Truncate("abc", -1, "…") == "", "Truncate")
}
