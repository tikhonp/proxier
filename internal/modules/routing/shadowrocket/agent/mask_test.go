package agent

import (
	"strings"
	"testing"
)

const secretBase = "[General]\nbypass-system = true\n\n[Proxy]\n# my home box\nHome = vless, 203.0.113.9, 443, password=pw-home-1\nWork = trojan,198.51.100.2,443,password=pw-work-2\n\n" +
	"[Proxy Group]\nPROXY = select,Home,Work\n\n[Rule]\nDOMAIN-SUFFIX,example.com,PROXY\nFINAL,DIRECT\n\n" +
	"[MITM]\nhostname = *.example.com\nca-passphrase = pass-3\nca-p12 = MIIKpkey4\n"

func TestMaskAndUnmask(t *testing.T) {
	got := maskBody(secretBase)
	for _, leak := range []string{"pw-home-1", "pw-work-2", "203.0.113.9", "pass-3", "MIIKpkey4"} {
		if strings.Contains(got, leak) {
			t.Errorf("masked holds %q", leak)
		}
	}
	for _, want := range []string{"Home = " + Masked + "\n", "Work = " + Masked + "\n", "ca-passphrase = " + Masked + "\n", "ca-p12 = " + Masked + "\n", "PROXY = select,Home,Work\n", "hostname = *.example.com\n"} {
		if !strings.Contains(got, want) {
			t.Errorf("masked missing %q", want)
		}
	}
	if spots := Spots(secretBase); strings.Count(got, "\n") != strings.Count(secretBase, "\n") || len(spots) != 4 || spots[0] != (Spot{Section: "Proxy", Key: "Home", Line: 6}) || spots[3] != (Spot{Section: "MITM", Key: "ca-p12", Line: 19}) {
		t.Errorf("spots/lines: %+v", spots)
	}
	if b := "[General]\n[Rule]\nFINAL,DIRECT\n"; maskBody(b) != b || len(Spots(b)) != 0 {
		t.Error("plain base changed")
	}

	edited := strings.Replace(got, "DOMAIN-SUFFIX,example.com,PROXY\n", "DOMAIN-SUFFIX,example.com,PROXY\nDOMAIN-SUFFIX,example.org,PROXY\n", 1)
	if u, err := unmask(edited, secretBase); err != nil || u != strings.Replace(secretBase, "DOMAIN-SUFFIX,example.com,PROXY\n", "DOMAIN-SUFFIX,example.com,PROXY\nDOMAIN-SUFFIX,example.org,PROXY\n", 1) {
		t.Fatalf("unmask: %v", err)
	}
	crlf := strings.ReplaceAll(secretBase, "\n", "\r\n")
	moved := strings.ReplaceAll(strings.Replace(maskBody(crlf), "Work = "+Masked, "Work   =   "+Masked, 1), "[MITM]\r\nhostname", "[mitm]\r\nhostname")
	if u, err := unmask(moved, crlf); err != nil || !strings.Contains(u, "Work   = trojan,198.51.100.2,443,password=pw-work-2\r\n") || !strings.Contains(u, "ca-p12 = MIIKpkey4\r\n") {
		t.Errorf("moved/crlf: %v %q", err, u)
	}
	if u, _ := unmask(strings.Replace(got, "Home = "+Masked, "Home = vless, 192.0.2.1, 443, password=new", 1), secretBase); !strings.Contains(u, "password=new") || strings.Contains(u, "pw-home-1") {
		t.Errorf("replaced: %s", u)
	}
	if u, err := unmask("[Rule]\nFINAL,DIRECT\n", secretBase); err != nil || u != "[Rule]\nFINAL,DIRECT\n" {
		t.Errorf("no mask: %q %v", u, err)
	}
	for name, body := range map[string]string{
		"renamed proxy":     strings.Replace(got, "Home = ", "House = ", 1),
		"twice":             strings.Replace(got, "Work = "+Masked, "Home = "+Masked, 1),
		"another section":   strings.Replace(got, "bypass-system = true", "bypass-system = "+Masked, 1),
		"a rule":            strings.Replace(got, "FINAL,DIRECT", "FINAL,"+Masked, 1),
		"inside a value":    strings.Replace(got, "hostname = *.example.com", "hostname = *."+Masked, 1),
		"mitm key renamed":  strings.Replace(got, "ca-passphrase", "passphrase", 1),
		"proxy into a list": strings.Replace(got, "[Proxy Group]\nPROXY = select,Home,Work", "[Proxy Group]\nPROXY = "+Masked, 1),
	} {
		if _, err := unmask(body, secretBase); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
