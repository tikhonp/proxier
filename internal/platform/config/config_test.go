package config

import (
	"encoding/base64"
	"log/slog"
	"strings"
	"testing"
)

func TestConfigLoadAndValidation(t *testing.T) {
	validKey := base64.StdEncoding.EncodeToString([]byte(strings.Repeat("k", MasterKeySize)))
	load := func(m map[string]string) (*Config, error) { return Load(func(k string) string { return m[k] }) }
	with := func(k, v string) (*Config, error) {
		m := map[string]string{"PROXIER_MASTER_KEY": validKey, "PROXIER_BASE_URL": "https://proxier.example.com"}
		if k != "" {
			m[k] = v
		}
		return load(m)
	}
	check := func(ok bool, msg string, args ...any) {
		t.Helper()
		if !ok {
			t.Fatalf(msg, args...)
		}
	}

	c, err := with("", "")
	check(err == nil && c.DataDir == "/data" && c.Listen == ":8080" && c.TSHostname == "proxier" &&
		c.TSControlURL == "https://controlplane.tailscale.com" && c.TelegramAPIURL == "https://api.telegram.org" &&
		c.TZ.String() == "Europe/Moscow" && c.LogLevel == slog.LevelInfo && len(c.MasterKey) == MasterKeySize &&
		c.DatabasePath() == "/data/proxier.db" && !c.TailnetEnabled() && c.BaseURL.String() == "https://proxier.example.com", "defaults: %+v %v", c, err)

	_, err = load(map[string]string{"PROXIER_TZ": "Mars/Olympus", "PROXIER_LOG_LEVEL": "loud", "PROXIER_TRUSTED_PROXIES": "10.0.0.1, not-an-ip"})
	check(err != nil, "expected error")
	for _, want := range []string{"PROXIER_MASTER_KEY", "PROXIER_BASE_URL", "PROXIER_TZ", "PROXIER_LOG_LEVEL", "not-an-ip"} {
		check(strings.Contains(err.Error(), want), "missing %s in %v", want, err)
	}

	for _, key := range []string{"%%%", base64.StdEncoding.EncodeToString(make([]byte, 16)), base64.StdEncoding.EncodeToString(make([]byte, 33))} {
		_, err := with("PROXIER_MASTER_KEY", key)
		check(err != nil && strings.Contains(err.Error(), "PROXIER_MASTER_KEY") && (len(key) <= 3 || !strings.Contains(err.Error(), key)), "key %q: %v", key, err)
	}
	for raw, ok := range map[string]bool{
		"https://proxier.example.com": true, "https://proxier.example.com/": true, "http://localhost:8080": true,
		"proxier.example.com": false, "ftp://proxier.example.com": false, "https://proxier.example.com/admin": false,
		"https://u:p@proxier.example.com": false, "https://proxier.example.com/?a=b": false,
	} {
		c, err := with("PROXIER_BASE_URL", raw)
		check(ok == (err == nil) && (!ok || !strings.HasSuffix(c.BaseURL.String(), "/")), "BaseURL %s: %v", raw, err)
	}
	for raw, ok := range map[string]bool{
		"https://tg.example.com": true, "http://telegram-bot-api:8081": true, "https://relay.example.com/tg/": true,
		"tg.example.com": false, "ftp://tg.example.com": false, "https://u:secret@tg.example.com": false,
		"https://tg.example.com/?key=secret": false, "https://tg.example.com/#x": false,
	} {
		c, err := with("PROXIER_TELEGRAM_API_URL", raw)
		check(ok == (err == nil) && (err == nil || !strings.Contains(err.Error(), "secret")) && (!ok || c.TelegramAPIURL == raw), "TelegramAPIURL %s: %v", raw, err)
	}

	c, err = load(map[string]string{"PROXIER_MASTER_KEY": validKey, "PROXIER_BASE_URL": "http://localhost:8080", "PROXIER_TRUSTED_PROXIES": "172.18.0.5, 10.0.0.0/8 ,::1,"})
	check(err == nil, "%v", err)
	var got []string
	for _, p := range c.TrustedProxies {
		got = append(got, p.String())
	}
	check(strings.Join(got, " ") == "172.18.0.5/32 10.0.0.0/8 ::1/128", "proxies=%v", got)
	c, _ = with("PROXIER_BASE_URL", "http://localhost:8080")
	w := strings.Join(c.Warnings(), "\n")
	for _, want := range []string{"not https", "PROXIER_TRUSTED_PROXIES", "PROXIER_TS_AUTHKEY", "PROXIER_CHROMIUM_URL"} {
		check(strings.Contains(w, want), "warnings miss %s", want)
	}
}
