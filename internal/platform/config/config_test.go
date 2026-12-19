package config

import (
	"encoding/base64"
	"log/slog"
	"strings"
	"testing"
)

var validKey = base64.StdEncoding.EncodeToString([]byte(strings.Repeat("k", MasterKeySize)))

func env(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

func minimal() map[string]string {
	return map[string]string{"PROXIER_MASTER_KEY": validKey, "PROXIER_BASE_URL": "https://proxier.example.com"}
}

func TestConfigLoadAndValidation(t *testing.T) {
	c, err := Load(env(minimal()))
	if err != nil || c.DataDir != "/data" || c.Listen != ":8080" || c.TSHostname != "proxier" ||
		c.TSControlURL != "https://controlplane.tailscale.com" || c.TelegramAPIURL != "https://api.telegram.org" ||
		c.TZ.String() != "Europe/Moscow" || c.LogLevel != slog.LevelInfo || len(c.MasterKey) != MasterKeySize ||
		c.DatabasePath() != "/data/proxier.db" || c.TailnetEnabled() || c.BaseURL.String() != "https://proxier.example.com" {
		t.Fatalf("defaults: %+v %v", c, err)
	}

	// All errors reported at once.
	_, err = Load(env(map[string]string{"PROXIER_TZ": "Mars/Olympus", "PROXIER_LOG_LEVEL": "loud", "PROXIER_TRUSTED_PROXIES": "10.0.0.1, not-an-ip"}))
	if err == nil {
		t.Fatal("expected error")
	}
	for _, want := range []string{"PROXIER_MASTER_KEY", "PROXIER_BASE_URL", "PROXIER_TZ", "PROXIER_LOG_LEVEL", "not-an-ip"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("missing %s in %v", want, err)
		}
	}

	// MasterKey never echoed.
	for _, key := range []string{"%%%", base64.StdEncoding.EncodeToString(make([]byte, 16)), base64.StdEncoding.EncodeToString(make([]byte, 33))} {
		m := minimal()
		m["PROXIER_MASTER_KEY"] = key
		_, err := Load(env(m))
		if err == nil || !strings.Contains(err.Error(), "PROXIER_MASTER_KEY") || (len(key) > 3 && strings.Contains(err.Error(), key)) {
			t.Errorf("key %q: %v", key, err)
		}
	}

	// BaseURL & TelegramAPIURL tables.
	for raw, ok := range map[string]bool{
		"https://proxier.example.com": true, "https://proxier.example.com/": true, "http://localhost:8080": true,
		"proxier.example.com": false, "ftp://proxier.example.com": false, "https://proxier.example.com/admin": false,
		"https://u:p@proxier.example.com": false, "https://proxier.example.com/?a=b": false,
	} {
		m := minimal()
		m["PROXIER_BASE_URL"] = raw
		c, err := Load(env(m))
		if ok != (err == nil) || (ok && strings.HasSuffix(c.BaseURL.String(), "/")) {
			t.Errorf("BaseURL %s: %v", raw, err)
		}
	}
	for raw, ok := range map[string]bool{
		"https://tg.example.com": true, "http://telegram-bot-api:8081": true, "https://relay.example.com/tg/": true,
		"tg.example.com": false, "ftp://tg.example.com": false, "https://u:secret@tg.example.com": false,
		"https://tg.example.com/?key=secret": false, "https://tg.example.com/#x": false,
	} {
		m := minimal()
		m["PROXIER_TELEGRAM_API_URL"] = raw
		c, err := Load(env(m))
		if ok != (err == nil) || (err != nil && strings.Contains(err.Error(), "secret")) || (ok && c.TelegramAPIURL != raw) {
			t.Errorf("TelegramAPIURL %s: %v", raw, err)
		}
	}

	// TrustedProxies and Warnings.
	m := minimal()
	m["PROXIER_BASE_URL"] = "http://localhost:8080"
	m["PROXIER_TRUSTED_PROXIES"] = "172.18.0.5, 10.0.0.0/8 ,::1,"
	c, err = Load(env(m))
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, p := range c.TrustedProxies {
		got = append(got, p.String())
	}
	if strings.Join(got, " ") != "172.18.0.5/32 10.0.0.0/8 ::1/128" {
		t.Errorf("proxies = %v", got)
	}
	m["PROXIER_TRUSTED_PROXIES"] = ""
	c, _ = Load(env(m))
	w := strings.Join(c.Warnings(), "\n")
	for _, want := range []string{"not https", "PROXIER_TRUSTED_PROXIES", "PROXIER_TS_AUTHKEY", "PROXIER_CHROMIUM_URL"} {
		if !strings.Contains(w, want) {
			t.Errorf("warnings miss %s", want)
		}
	}
}
