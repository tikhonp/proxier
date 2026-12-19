package auth

import "strings"

var (
	uaBrowsers = []struct {
		name string
		any  []string
	}{
		{"Edge", []string{"Edg/", "EdgA/", "EdgiOS/"}},
		{"Opera", []string{"OPR/", "Opera"}},
		{"Firefox", []string{"Firefox/", "FxiOS/"}},
		{"Chrome", []string{"Chrome/", "CriOS/"}},
	}
	uaSystems = []struct {
		name string
		any  []string
	}{
		{"iOS", []string{"iPhone", "iPad"}},
		{"Android", []string{"Android"}},
		{"Windows", []string{"Windows"}},
		{"macOS", []string{"Mac OS X", "Macintosh"}},
		{"ChromeOS", []string{"CrOS"}},
		{"Linux", []string{"Linux", "X11"}},
	}
)

func matchUA(ua string, rules []struct {
	name string
	any  []string
}) string {
	for _, r := range rules {
		for _, tok := range r.any {
			if strings.Contains(ua, tok) {
				return r.name
			}
		}
	}
	return ""
}

// BrowserName turns a user agent into "Chrome on macOS". An unknown browser
// reads "Unknown browser"; an unknown system is left out.
func BrowserName(ua string) string {
	browser := matchUA(ua, uaBrowsers)
	switch {
	case browser != "":
	case strings.Contains(ua, "Safari/") && strings.Contains(ua, "Version/"):
		browser = "Safari"
	case strings.HasPrefix(ua, "curl/"):
		browser = "curl"
	default:
		browser = "Unknown browser"
	}
	if sys := matchUA(ua, uaSystems); sys != "" {
		return browser + " on " + sys
	}
	return browser
}
