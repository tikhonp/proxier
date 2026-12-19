package output

import (
	"strings"
	"time"

	"github.com/tikhonp/proxier/internal/platform/i18n"
)

const (
	OK           = "ok"
	StubDisabled = "stub-disabled"
	StubExpired  = "stub-expired"
	StubDeleted  = "stub-deleted"
	StubEmpty    = "stub-empty"
	stubPrefix   = "vless://00000000-0000-0000-0000-000000000000@127.0.0.1:1?encryption=none&type=tcp&security=none#"
)

// Escape percent-encodes every byte but A–Z a–z 0–9 - . _ ~ (RFC 3986).
func Escape(s string) string {
	const hex = "0123456789ABCDEF"
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if 'A' <= c && c <= 'Z' || 'a' <= c && c <= 'z' || '0' <= c && c <= '9' || c == '-' || c == '.' || c == '_' || c == '~' {
			b.WriteByte(c)
			continue
		}
		b.WriteByte('%')
		b.WriteByte(hex[c>>4])
		b.WriteByte(hex[c&15])
	}
	return b.String()
}

func StubURI(text string) string { return stubPrefix + Escape(text) }

func StubText(loc *i18n.Localizer, outcome string, expires time.Time, contact string) string {
	var key string
	args := i18n.Args{"contact": contact}
	switch outcome {
	case StubDisabled:
		key = "links.stub.disabled"
	case StubExpired:
		key = "links.stub.expired"
		args["date"] = loc.Date(expires.Add(-time.Second))
	case StubDeleted:
		return loc.T("links.stub.deleted")
	default:
		return loc.T("links.stub.empty")
	}
	if contact != "" {
		key += ".contact"
	}
	return loc.T(key, args)
}

var Messages = i18n.Messages{
	"links.stub.disabled":         {EN: "⛔ Link disabled", RU: "⛔ Ссылка отключена"},
	"links.stub.disabled.contact": {EN: "⛔ Link disabled · {contact}", RU: "⛔ Ссылка отключена · {contact}"},
	"links.stub.expired":          {EN: "⏳ Expired on {date}", RU: "⏳ Истекла {date}"},
	"links.stub.expired.contact":  {EN: "⏳ Expired on {date} · {contact}", RU: "⏳ Истекла {date} · {contact}"},
	"links.stub.deleted":          {EN: "⛔ Link removed", RU: "⛔ Ссылка удалена"},
	"links.stub.empty":            {EN: "⚠️ No servers yet", RU: "⚠️ Серверов пока нет"},
}
