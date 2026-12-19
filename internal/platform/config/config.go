// Package config parses Proxier's environment variables.
package config

import (
	"cmp"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const MasterKeySize = 32

type Config struct {
	DataDir, Listen, TSControlURL, TSAuthKey, TSHostname, ChromiumURL, TelegramAPIURL string
	MasterKey                                                                         []byte
	BaseURL                                                                           *url.URL
	TrustedProxies                                                                    []netip.Prefix
	TZ                                                                                *time.Location
	LogLevel                                                                          slog.Level
}

func (c *Config) DatabasePath() string { return filepath.Join(c.DataDir, "proxier.db") }
func (c *Config) TailnetEnabled() bool { return c.TSAuthKey != "" }
func LoadFromEnv() (*Config, error)    { return Load(os.Getenv) }

var logLevels = map[string]slog.Level{
	"debug": slog.LevelDebug, "info": slog.LevelInfo, "warn": slog.LevelWarn, "warning": slog.LevelWarn, "error": slog.LevelError,
}

func Load(getenv func(string) string) (*Config, error) {
	var errs []error
	add := func(err error) { errs = append(errs, err) }
	get := func(name, def string) string { return cmp.Or(strings.TrimSpace(getenv(name)), def) }
	c := &Config{
		DataDir: get("PROXIER_DATA_DIR", "/data"), Listen: get("PROXIER_LISTEN", ":8080"),
		TSControlURL: get("PROXIER_TS_CONTROL_URL", "https://controlplane.tailscale.com"), TSAuthKey: get("PROXIER_TS_AUTHKEY", ""),
		TSHostname: get("PROXIER_TS_HOSTNAME", "proxier"), ChromiumURL: get("PROXIER_CHROMIUM_URL", ""),
		TelegramAPIURL: get("PROXIER_TELEGRAM_API_URL", "https://api.telegram.org"),
	}
	if key := get("PROXIER_MASTER_KEY", ""); key == "" {
		add(errors.New("PROXIER_MASTER_KEY is required (openssl rand -base64 32)"))
	} else if b, err := base64.StdEncoding.DecodeString(key); err != nil {
		add(errors.New("PROXIER_MASTER_KEY is not valid base64"))
	} else if len(b) != MasterKeySize {
		add(fmt.Errorf("PROXIER_MASTER_KEY must decode to %d bytes, got %d", MasterKeySize, len(b)))
	} else {
		c.MasterKey = b
	}
	if raw := get("PROXIER_BASE_URL", ""); raw == "" {
		add(errors.New("PROXIER_BASE_URL is required, e.g. https://proxier.example.com"))
	} else if u, err := parseBaseURL(raw); err != nil {
		add(fmt.Errorf("PROXIER_BASE_URL: %w", err))
	} else {
		c.BaseURL = u
	}
	for item := range strings.SplitSeq(get("PROXIER_TRUSTED_PROXIES", ""), ",") {
		if item = strings.TrimSpace(item); item == "" {
			continue
		}
		if p, err := parsePrefix(item); err != nil {
			add(fmt.Errorf("PROXIER_TRUSTED_PROXIES: %q is not an IP address or CIDR", item))
		} else {
			c.TrustedProxies = append(c.TrustedProxies, p)
		}
	}
	if u, err := url.Parse(c.TSControlURL); err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		add(fmt.Errorf("PROXIER_TS_CONTROL_URL: %q is not an http(s) URL", c.TSControlURL))
	}
	if c.ChromiumURL != "" {
		if u, err := url.Parse(c.ChromiumURL); err != nil || u.Host == "" {
			add(fmt.Errorf("PROXIER_CHROMIUM_URL: %q is not a URL", c.ChromiumURL))
		}
	}
	if u, err := url.Parse(c.TelegramAPIURL); err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.RawQuery != "" || u.Fragment != "" || u.User != nil {
		add(errors.New("PROXIER_TELEGRAM_API_URL is not an http(s) URL without credentials, a query or a fragment"))
	}
	if loc, err := time.LoadLocation(get("PROXIER_TZ", "Europe/Moscow")); err != nil {
		add(fmt.Errorf("PROXIER_TZ: unknown time zone %q", get("PROXIER_TZ", "Europe/Moscow")))
	} else {
		c.TZ = loc
	}
	if l, ok := logLevels[strings.ToLower(get("PROXIER_LOG_LEVEL", "info"))]; !ok {
		add(fmt.Errorf("PROXIER_LOG_LEVEL: %q is not one of debug, info, warn, error", get("PROXIER_LOG_LEVEL", "info")))
	} else {
		c.LogLevel = l
	}
	if len(errs) > 0 {
		return nil, errors.Join(errs...)
	}
	return c, nil
}

func (c *Config) Warnings() (w []string) {
	for _, check := range []struct {
		on  bool
		msg string
	}{
		{c.BaseURL != nil && c.BaseURL.Scheme != "https", "PROXIER_BASE_URL is not https: session cookies will not be Secure"},
		{len(c.TrustedProxies) == 0, "PROXIER_TRUSTED_PROXIES is empty: X-Real-IP is ignored and the socket address is the client IP"},
		{!c.TailnetEnabled(), "PROXIER_TS_AUTHKEY is empty: the tailnet is off, routers must be reachable directly"},
		{c.ChromiumURL == "", "PROXIER_CHROMIUM_URL is empty: discovery runs catalog lookup only"},
	} {
		if check.on {
			w = append(w, check.msg)
		}
	}
	return w
}
func parseBaseURL(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	switch {
	case err != nil:
		return nil, fmt.Errorf("%q is not a URL", raw)
	case u.Scheme != "https" && u.Scheme != "http":
		return nil, fmt.Errorf("%q must start with https:// or http://", raw)
	case u.Host == "":
		return nil, fmt.Errorf("%q has no host", raw)
	case (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" || u.User != nil:
		return nil, fmt.Errorf("%q must be a bare origin without path, query or credentials", raw)
	}
	u.Path = ""
	return u, nil
}
func parsePrefix(s string) (netip.Prefix, error) {
	if strings.Contains(s, "/") {
		p, err := netip.ParsePrefix(s)
		return p.Masked(), err
	}
	a, err := netip.ParseAddr(s)
	if err != nil {
		return netip.Prefix{}, err
	}
	a = a.Unmap()
	return netip.PrefixFrom(a, a.BitLen()), nil
}
