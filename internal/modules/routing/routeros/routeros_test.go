package routeros

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

func testEntries(prefix string, n int) []Entry {
	out := make([]Entry, n)
	for i := range out {
		out[i] = Entry{Name: fmt.Sprintf("%s%05d.com", prefix, i)}
	}
	return out
}

func TestBlocksFilesAndTimeouts(t *testing.T) {
	if got := KeyCommands("proxier", "ssh-ed25519 AAAA proxier@home\n"); !strings.Contains(got, "policy=read,write,ftp,ssh") || !strings.Contains(got, `key="ssh-ed25519 AAAA proxier@home"`) {
		t.Fatalf("KeyCommands:\n%s", got)
	}
	if UploadTimeout(26) != time.Minute || UploadTimeout(530<<10) != time.Minute+530*time.Second || ImportTimeout(MaxDomains) != 6*time.Minute {
		t.Error("timeouts wrong")
	}
	got := ServiceBlock(Defaults, "openai", []Entry{{Name: "api.openai.com", Exact: true}, {Name: "openai.com"}}, false)
	want := []string{
		`{`,
		`/ip dns static remove [find comment="openai" address-list="to_vpn_list"]`,
		`/ip firewall address-list remove [find list="to_vpn_list" comment="openai" dynamic=no]`,
		`:local ours [:toarray ""]`,
		`:set ($ours->"openai.com") 1`, `:set ($ours->"api.openai.com") 1`,
		`:foreach e in=[/ip dns static print as-value proplist=name where address-list="to_vpn_list" type=FWD] do={:if ([:typeof ($ours->($e->"name"))]!="nothing") do={/ip dns static remove ($e->".id")}}`,
		`:foreach e in=[/ip firewall address-list print as-value proplist=address,comment where list="to_vpn_list" dynamic=no] do={:if ([:typeof ($ours->($e->"address"))]!="nothing" && [:pick [:tostr ($e->"comment")] 0 6]!="mtvpn:") do={/ip firewall address-list remove ($e->".id")}}`,
		`/ip dns static add name=openai.com type=FWD match-subdomain=yes forward-to=vpn-doh address-list=to_vpn_list comment="openai"`,
		`/ip dns static add name=api.openai.com type=FWD match-subdomain=no forward-to=vpn-doh address-list=to_vpn_list comment="openai"`,
		`:do {/ip firewall address-list add list=to_vpn_list address=openai.com comment="openai"} on-error={}`,
		`:do {/ip firewall address-list add list=to_vpn_list address=api.openai.com comment="openai"} on-error={}`,
		`}`,
	}
	if !slices.Equal(got, want) {
		t.Fatalf("service block:\n%s", strings.Join(got, "\n"))
	}
	if cont := ServiceBlock(Defaults, "openai", []Entry{{Name: "openai.com"}}, true); slices.Contains(cont, want[1]) || cont[1] != `:local ours [:toarray ""]` {
		t.Fatalf("continued:\n%s", strings.Join(cont, "\n"))
	}

	fs := Files(Defaults, "2207", "proxier sync · router Home · job #2207", []Block{
		{Tag: "a", Entries: testEntries("a", 1500)}, {Tag: "b", Entries: testEntries("b", 400)},
		{Tag: "c", Entries: testEntries("c", 300)}, {Tag: "big", Entries: testEntries("g", 5995)},
		{Tag: "small", Entries: testEntries("s", 5)}, {Tag: "old", Remove: true},
	})
	wants := []struct {
		parts   string
		domains int
	}{{"a b", 1900}, {"c", 300}, {"big", 2000}, {"big", 2000}, {"big small old", 2000}}
	if len(fs) != len(wants) {
		t.Fatalf("files: %d", len(fs))
	}
	for i, f := range fs {
		var tags []string
		for _, p := range f.Parts {
			tags = append(tags, p.Tag)
		}
		if strings.Join(tags, " ") != wants[i].parts || f.Domains != wants[i].domains || f.Name != fmt.Sprintf("proxier-sync-2207-%d.rsc", i+1) {
			t.Fatalf("file %d: %s %v %d", i+1, f.Name, tags, f.Domains)
		}
		if _, err := ParseScript(f.Body); err != nil {
			t.Fatalf("%s: %v", f.Name, err)
		}
	}
	if fs[2].Parts[0].Continued || !fs[3].Parts[0].Continued || !fs[4].Parts[0].Continued || strings.Contains(string(fs[3].Body), `remove [find comment="big"`) {
		t.Fatal("split continuation wrong")
	}
	if fs := Files(Defaults, "1", "h", []Block{{Tag: "big", Entries: testEntries("g", 6000)}}); len(fs) != 3 || fs[2].Domains != 2000 {
		t.Fatalf("6000: %d files", len(fs))
	}
	if fs := Files(Defaults, "1", "h", []Block{{Tag: "x", Remove: true}, {Tag: "y", Remove: true}}); len(fs) != 1 || len(fs[0].Parts) != 2 {
		t.Fatalf("removals: %+v", fs)
	}
}

func TestParseScriptCommandsQuotingAndRead(t *testing.T) {
	n, o := Names{List: "vpn_list", Forwarder: "doh"}, Names{List: "other.list", Forwarder: "doh2"}
	es := []Entry{{Name: "a.com"}, {Name: "b.a.com", Exact: true}, {Name: "xn--e1afmkfd.xn--p1ai"}}
	body := append(append(append([]string{"# header", ""}, ServiceBlock(n, "mine", es, false)...), ServiceBlock(n, "big", es[:1], true)...), RemovalBlock(n, "old")...)
	ops, err := ParseScript([]byte(strings.Join(body, "\r\n")))
	sorted := slices.Clone(es)
	Sort(sorted)
	if err != nil || len(ops) != 3 || ops[0].Kind != "update" || !slices.Equal(ops[0].Entries, sorted) || ops[1].Kind != "continue" || ops[2].Kind != "remove" {
		t.Fatalf("ParseScript: %+v %v", ops, err)
	}
	block := ServiceBlock(n, "mine", es, false)
	for _, bad := range []string{
		"/system reboot", "{\n}", strings.Join(block[:len(block)-1], "\n"), strings.Join(RemovalBlock(n, "old")[:1], "\n"),
		strings.Replace(strings.Join(block, "\n"), `:set ($ours->"a.com") 1`, "", 1),
		strings.Replace(strings.Join(block, "\n"), "match-subdomain=yes", "match-subdomain=no", 1),
		strings.Replace(strings.Join(block, "\n"), `/ip firewall address-list remove ($e->".id")`, "/ip firewall address-list remove", 1),
	} {
		if _, err := ParseScript([]byte(bad)); err == nil {
			t.Fatalf("accepted bad script:\n%s", bad)
		}
	}
	for _, c := range []struct {
		cmd  string
		want Call
	}{
		{CmdCheck(Defaults), Call{Kind: "check", Names: Defaults}}, {CmdCheck(o), Call{Kind: "check", Names: o}},
		{CmdReadDNS(o), Call{Kind: "read-dns", Names: Names{List: o.List}}}, {CmdReadList(Defaults), Call{Kind: "read-list", Names: Names{List: Defaults.List}}},
		{CmdImport("proxier-sync-12-1.rsc"), Call{Kind: "import", File: "proxier-sync-12-1.rsc"}},
		{CmdRemoveFile("proxier-sync-12-1.rsc"), Call{Kind: "remove-file", File: "proxier-sync-12-1.rsc"}},
		{CmdRemoveSyncFiles(), Call{Kind: "remove-sync-files"}}, {CmdEndJobs("proxier"), Call{Kind: "end-jobs", User: "proxier"}},
	} {
		if got, ok := Parse(c.cmd); !ok || got != c.want {
			t.Fatalf("Parse(%s) = %+v %v", c.cmd, got, ok)
		}
	}
	mixed := strings.Replace(CmdCheck(Defaults), `list="to_vpn_list" dynamic=no`, `list="other" dynamic=no`, 1)
	for _, bad := range []string{"", "/system reboot", CmdImport("x.rsc") + "; /system reboot", mixed, "/import file-name=a b verbose=no", strings.ToUpper(CmdReadDNS(Defaults))} {
		if _, ok := Parse(bad); ok {
			t.Fatalf("Parse accepted %q", bad)
		}
	}
	for _, tag := range []string{`x"] ; /system reboot ; :put [find comment="`, `back\slash \41`, "$ours ? cr\rlf\nend", "мой тег"} {
		files := Files(n, "job", "header", []Block{{Tag: tag, Remove: true}})
		if strings.Contains(string(files[0].Body), "\r") || Unquote(Quote(tag)) != tag {
			t.Fatalf("quoting %q", tag)
		}
		if ops, err := ParseScript(files[0].Body); err != nil || len(ops) != 1 || ops[0].Tag != tag {
			t.Fatalf("%q: %+v %v", tag, ops, err)
		}
	}

	dns, err := ParseDNS([]byte("openai|openai.com|true|FWD|vpn-doh\r\n|chatgpt.com|false|FWD|vpn-doh\r\nset by|hand|x.org|true|FWD|8.8.8.8\r\nmine|exact.example|false|A|\r\n"))
	if err != nil || len(dns) != 4 || dns[2].Comment != "set by|hand" || !dns[0].Subdomain || dns[1].Subdomain {
		t.Fatalf("ParseDNS: %+v %v", dns, err)
	}
	if list, err := ParseList([]byte("openai|openai.com\r\n|chatgpt.com\r\nmtvpn:doh|dns.google\r\na|b|c.com\n")); err != nil || !slices.Equal(list, []ListEntry{{"openai", "openai.com"}, {"", "chatgpt.com"}, {"mtvpn:doh", "dns.google"}, {"a|b", "c.com"}}) {
		t.Fatalf("ParseList: %+v %v", list, err)
	}
	if _, err := ParseDNS([]byte("a|b.com|maybe|FWD|x\n")); err == nil {
		t.Error("ParseDNS accepted bad bool")
	}
	if _, err := ParseList([]byte("no bar\n")); err == nil {
		t.Error("ParseList accepted no bar")
	}
	if c, err := ParseCheck([]byte("** WARNING: post-quantum.\r\nversion|7.24.5\r\nboard|RB5009\r\nidentity|Home\r\nforwarder|1\r\npin|1\r\nentries|1264\r\n")); err != nil || c != (Check{Version: "7.24.5", Board: "RB5009", Identity: "Home", Forwarder: 1, Pin: 1, Entries: 1264}) {
		t.Fatalf("ParseCheck: %+v %v", c, err)
	}
	if _, err := ParseCheck([]byte("version|7\n")); err == nil {
		t.Error("ParseCheck accepted truncated")
	}
	for _, bad := range []string{"syntax error (line 3)", "failure: already have such entry", "expected end", "no such item", "does not match", "bad command", "invalid value", "not enough permissions (9)"} {
		if err := ScanImport(0, []byte("\r\n"+bad+"\r\n"+Success+"\r\n")); err == nil || !strings.Contains(err.Error(), bad) {
			t.Errorf("ScanImport(%q) = %v", bad, err)
		}
	}
	if ScanImport(0, []byte("** WARNING: post-quantum\n"+Success+"\r\n")) != nil || ScanImport(0, nil) != nil || ScanImport(1, []byte("odd\n")) == nil {
		t.Error("ScanImport clean/exit wrong")
	}
}
