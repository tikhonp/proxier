package mihomo

import (
	"errors"
	"strings"
	"testing"
)

func TestAgentURLLocations(t *testing.T) {
	a, err := maskTemplate(StarterTemplate)
	if err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{
		"extra: \"https://example.invalid/?url={{proxy_url}}\"",
		"proxy-providers: {a: {url: '{{rules_url}}'}}",
		"rules: ['{{rules_yaml_url}}']",
		"proxy-providers: {a: {url: &u '{{proxy_url}}'}}\nother: *u",
		"proxy-providers: {a: {url: \"\\x7b{proxy_url}}\"}}\nother: '{{proxy_url}}'",
	} {
		if _, err := a.restore(bad); err == nil {
			t.Errorf("accepted out-of-place URL with input %q", bad)
		}
	}
	if _, err := a.restore(strings.Replace(StarterTemplate, "7890", "7899", 1)); err != nil {
		t.Error(err)
	}
}

func TestAgentRestoredSize(t *testing.T) {
	a, err := maskTemplate("secret: " + strings.Repeat("x", MaxTemplate-64) + "\n")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = a.restore(a.visible + "note: " + strings.Repeat("x", 100)); !errors.Is(err, ErrTooBig) {
		t.Errorf("restored size error = %v", err)
	}
}

func TestAgentProviderCredentials(t *testing.T) {
	const src = `proxy-providers:
  shared:
    url: "{{proxy_url}}"
    age-secret-key: private-value
    header: {Authorization: ["Bearer hidden-value"]}
    interval: 3600
rule-providers:
  domains:
    url: "{{rules_url}}"
    header: {Authorization: ["Bearer hidden-value"]}
`
	a, err := maskTemplate(src)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(a.visible, "-value") {
		t.Error("exposed provider credentials")
	}
	for _, edit := range []string{
		strings.Replace(a.visible, PlaceholderProxyURL, "https://example.invalid/", 1),
		strings.Replace(a.visible, PlaceholderRulesURL, PlaceholderRulesYAMLURL, 1),
		strings.Replace(a.visible, "url: \"{{proxy_url}}\"", "type: inline", 1),
	} {
		if _, err := a.restore(edit); err == nil {
			t.Error("accepted destination change for existing credentials")
		}
	}
	edited, err := a.restore(strings.Replace(a.visible, "3600", "1800", 1))
	if err != nil || !strings.Contains(edited, "private-value") || !strings.Contains(edited, "hidden-value") || !strings.Contains(edited, "1800") {
		t.Errorf("unrelated field edit failed: %v", err)
	}
}
