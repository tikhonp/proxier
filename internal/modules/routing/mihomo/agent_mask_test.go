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
