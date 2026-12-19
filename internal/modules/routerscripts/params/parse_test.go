package params_test

import (
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/tikhonp/proxier/internal/modules/routerscripts/params"
	"github.com/tikhonp/proxier/internal/modules/routerscripts/params/paramstest"
	"github.com/tikhonp/proxier/internal/platform/i18n"
)

var todaysNames = []string{
	"lanNet", "wanIface", "subUrl", "image", "timeZone", "lanIface", "containerIface", "vethName",
	"lanList", "wanList", "vpnList", "vpnTable", "vpnMark", "containerDisk", "containerNet", "dohHost", "dohIP", "dohForwarder",
}

func names(s params.Script) []string {
	out := make([]string, len(s.Params))
	for i, p := range s.Params {
		out[i] = p.Name
	}
	return out
}

func keys(fs []params.Finding) string {
	out := make([]string, len(fs))
	for i, f := range fs {
		out[i] = strconv.Itoa(f.Line) + ":" + f.Severity + ":" + f.Key
	}
	return strings.Join(out, " ")
}

func block(lines ...string) []byte {
	return []byte("# PARAMETERS\n" + strings.Join(lines, "\n") + "\n# END PARAMETERS\n:put done\n")
}

func mustParam(t *testing.T, s params.Script, name string) params.Param {
	t.Helper()
	p, ok := s.Param(name)
	if !ok {
		t.Fatalf("no parameter %s in %v", name, names(s))
	}
	return p
}

func text(t *testing.T, f params.Finding) string {
	t.Helper()
	c := i18n.NewCatalog()
	if err := c.Add("routerscripts", params.Messages()); err != nil {
		t.Fatal(err)
	}
	return c.Localizer(i18n.EN, nil).T(f.Key, i18n.Args(f.Args))
}

func TestParseTodaysScript(t *testing.T) {
	s := params.Parse(paramstest.Today())
	if !s.Block || s.Start != 22 || s.Ended || s.End != 66 || len(s.Errors()) != 0 || len(s.Warnings()) != 1 ||
		text(t, s.Findings[0]) != "The PARAMETERS block has no # END PARAMETERS line, so it ends at line 66; the last values read are minVer, ver, v." {
		t.Fatalf("without end: block=%v %d..%d ended=%v findings=%s", s.Block, s.Start, s.End, s.Ended, keys(s.Findings))
	}
	if got := names(s); len(got) != 19 || !slices.Equal(got[:18], todaysNames) || got[18] != "minVer" {
		t.Errorf("parameters: %v", got)
	}
	if mv := mustParam(t, s, "minVer"); !mv.Bare || mv.Default != "7024005" || mv.Literal != "7024005" || mv.Line != 64 {
		t.Errorf("minVer: %+v", mv)
	}
	var computed []string
	for _, c := range s.Computed {
		computed = append(computed, c.Name+" = "+c.Expr)
	}
	if strings.Join(computed, "; ") != `vpnGateway = ($containerNet . ".2"); ver = [/system resource get version]; v = $ver` {
		t.Errorf("computed: %v", computed)
	}

	withEnd := paramstest.WithEnd(paramstest.Today())
	for _, body := range [][]byte{withEnd, []byte(strings.ReplaceAll(string(withEnd), "\n", "\r\n"))} {
		if s = params.Parse(body); len(s.Findings) != 0 || !s.Ended || s.End != 58 || !slices.Equal(names(s), todaysNames) {
			t.Fatalf("with end: ended=%v end=%d findings=%s", s.Ended, s.End, keys(s.Findings))
		}
	}
	if len(s.Computed) != 1 || s.Computed[0].Name != "vpnGateway" || s.Computed[0].Expr != `($containerNet . ".2")` || s.Computed[0].Line != 51 {
		t.Errorf("computed: %+v", s.Computed)
	}
	for name, want := range map[string]string{
		"lanNet":   "LAN /24 prefix (no trailing dot). Router gets .1, DHCP hands out .20-.254",
		"wanIface": "WAN port (gets its address, and the LAN's DNS servers, via DHCP client)",
		"subUrl":   "mihomo subscription URL (SUB1 env of the container)",
		"lanIface": "interface names",
		"dohHost":  "DoH resolver for tunneled services only. $dohForwarder must match DOH_FORWARDER in mtvpn.py.",
		"image":    "", "timeZone": "", "containerIface": "", "vethName": "",
	} {
		if got := mustParam(t, s, name).Description; got != want {
			t.Errorf("%s desc = %q, want %q", name, got, want)
		}
	}
	if lan := mustParam(t, s, "lanNet"); lan.Default != "10.20.1" || lan.Literal != `"10.20.1"` || lan.Bare || lan.Line != 24 || len(s.Values()) != 18 || s.Values()["subUrl"] != "https://files.example.com/subscription" {
		t.Errorf("lanNet/values: %+v", lan)
	}
	wantGroups := []string{
		": lanNet,wanIface,subUrl,image,timeZone",
		"interface names: lanIface,containerIface,vethName",
		"interface *lists* names: lanList,wanList",
		"selective-VPN routing names. $vpnList must match LIST in mtvpn.py.: vpnList,vpnTable,vpnMark",
		"disk holding the container's layers and root-dir (a /disk slot name): containerDisk",
		"container internal /24: router side = .1, mihomo veth = .2 = the VPN gateway: containerNet,vpnGateway",
		"DoH resolver for tunneled services only. $dohForwarder must match DOH_FORWARDER in mtvpn.py.: dohHost,dohIP,dohForwarder",
	}
	if len(s.Groups) != len(wantGroups) {
		t.Fatalf("%d groups", len(s.Groups))
	}
	for i, g := range s.Groups {
		var items []string
		for _, it := range g.Items {
			items = append(items, it.Name())
		}
		if got := g.Heading + ": " + strings.Join(items, ","); got != wantGroups[i] {
			t.Errorf("group %d: %q, want %q", i+1, got, wantGroups[i])
		}
	}
	if s.Groups[0].Items[0].Param.Description == "" || s.Groups[1].Items[0].Param.Description != "interface names" || s.Groups[5].Items[1].Computed == nil {
		t.Error("group item metadata")
	}
}

func TestBlockEdgeCasesGoneAndAnnotations(t *testing.T) {
	s := params.Parse(block("# far away", "", "# near", "# @secret", `:local pass "x"`, ":local retries 3", ":local on true", ":local port ether1"))
	if p := mustParam(t, s, "pass"); p.Description != "near" || !p.Annotations.Secret || len(s.Findings) != 0 ||
		!mustParam(t, s, "retries").Bare || mustParam(t, s, "retries").Default != "3" || mustParam(t, s, "on").Default != "true" || mustParam(t, s, "port").Default != "ether1" {
		t.Errorf("desc/bare: %+v %s", p, keys(s.Findings))
	}
	dup := params.Parse(paramstest.Replace(paramstest.WithEnd(paramstest.Today()), ":local wanIface \"ether1\"\n", ":local wanIface \"ether1\"\n:local lanNet \"10.1.1\"\n"))
	if errs := dup.Errors(); len(errs) != 1 || errs[0].Line != 27 || text(t, errs[0]) != "Duplicate parameter lanNet." || mustParam(t, dup, "lanNet").Default != "10.20.1" {
		t.Errorf("duplicate: %s", keys(errs))
	}
	for _, m := range []string{"#PARAMETERS", "#   PARAMETERS  ", "# PARAMETERS\t"} {
		if s := params.Parse([]byte("# header\n" + m + "\n:local a \"1\"\n# END PARAMETERS\n")); !s.Block || s.Start != 2 || len(s.Params) != 1 || len(s.Findings) != 0 {
			t.Errorf("marker %q: %s", m, keys(s.Findings))
		}
	}
	for _, bad := range []string{" # PARAMETERS", "# parameters", "# PARAMETERS section"} {
		if params.Parse([]byte(bad + "\n:local a \"1\"\n")).Block {
			t.Errorf("%q started a block", bad)
		}
	}
	for _, c := range []struct{ name, body, want string }{
		{"no block", "# just a script\n:local x \"1\"\n", "0:warning:params.warn.no_block"},
		{"end without block", ":put a\n# END PARAMETERS\n", "0:warning:params.warn.no_block 2:warning:params.warn.end_without_block"},
		{"end before block", "# END PARAMETERS\n# PARAMETERS\n:local a \"1\"\n# END PARAMETERS\n", "1:warning:params.warn.end_without_block"},
		{"no end to EOF", "# PARAMETERS\n:local a \"1\"\n\n# b\n:local b 2", "5:warning:params.warn.no_end"},
		{"empty no end", "# PARAMETERS\n# a comment\n", "2:warning:params.warn.no_end_empty"},
		{"errors in block", string(block(`:local a "1"`, "# PARAMETERS", "/ip address print", `:local 9x "1"`, `:local b="2"`, `:local c "bad\q"`, `:local d "open`)),
			"3:error:params.err.second_block 4:warning:params.warn.code_in_block 5:error:params.err.unreadable 6:error:params.err.unreadable 7:error:params.err.unreadable 8:error:params.err.unreadable"},
	} {
		if got := keys(params.Parse([]byte(c.body)).Findings); got != c.want {
			t.Errorf("%s: %q, want %q", c.name, got, c.want)
		}
	}
	v3 := params.Parse(paramstest.WithEnd(paramstest.Today()))
	draft := params.Parse(paramstest.Replace(paramstest.WithEnd(paramstest.Today()), ":local vethName \"vless\"\n", ""))
	if gone := params.Gone(v3, 3, draft); len(gone) != 1 || text(t, gone[0]) != "vethName was in v3 and is gone here." || len(params.Gone(v3, 3, v3)) != 0 {
		t.Errorf("gone: %+v", gone)
	}

	if s := params.Parse(paramstest.Annotate(paramstest.WithEnd(paramstest.Today()), "subUrl", "@fil subscription-link")); len(s.Errors()) != 1 || text(t, s.Errors()[0]) != "Unknown annotation @fil." || mustParam(t, s, "subUrl").Description == "" {
		t.Errorf("unknown annotation: %s", keys(s.Findings))
	}
	for _, c := range []struct {
		lines []string
		want  string
	}{
		{[]string{"# @secret", `:local a "x"`}, ""},
		{[]string{"# @required", `:local a ""`}, ""},
		{[]string{"# @choices US | RU|DE", `:local a "RU"`}, ""},
		{[]string{"# @choices a|b", `:local a ""`}, ""},
		{[]string{`# @pattern [0-9]+(\.[0-9]+){2}`, `:local a "10.1.2"`}, ""},
		{[]string{"# @fill subscription-link", `:local a ""`, "# @fill routing-address-list", `:local b ""`, "# @fill routing-doh-forwarder", `:local c ""`, "# @fill proxier-ssh-key", `:local d ""`}, ""},
		{[]string{"# @fil subscription-link", `:local a "x"`}, "2:error:params.err.annotation_unknown"},
		{[]string{"# @secret yes", `:local a "x"`}, "2:error:params.err.annotation_args"},
		{[]string{"# @required always", `:local a "x"`}, "2:error:params.err.annotation_args"},
		{[]string{"# @choices", `:local a "x"`}, "2:error:params.err.choices"},
		{[]string{"# @choices a||b", `:local a "a"`}, "2:error:params.err.choices"},
		{[]string{"# @choices a|b|a", `:local a "a"`}, "2:error:params.err.choices"},
		{[]string{"# @pattern [a-", `:local a "x"`}, "2:error:params.err.pattern_bad"},
		{[]string{"# @pattern", `:local a "x"`}, "2:error:params.err.pattern_bad"},
		{[]string{"# @fill", `:local a "x"`}, "2:error:params.err.fill_kind"},
		{[]string{"# @fill wifi", `:local a "x"`}, "2:error:params.err.fill_kind"},
		{[]string{"# @secret", "# @secret", `:local a "x"`}, "3:error:params.err.annotation_twice"},
		{[]string{"# @fill subscription-link", `:local a ""`, "# @fill subscription-link", `:local b ""`}, "4:error:params.err.fill_twice"},
		{[]string{"# @fill proxier-ssh-key", ":local a 1"}, "2:error:params.err.fill_bare"},
		{[]string{"# @choices a|b", "# @fill subscription-link", `:local a "a"`}, "3:error:params.err.fill_choices"},
		{[]string{"# @choices a|b", `:local a "c"`}, "3:error:params.err.default_choice"},
		{[]string{"# @secret", `:local a ($b . "x")`}, "2:warning:params.warn.annotation_computed"},
		{[]string{"# @secret", "", `:local a "x"`}, "2:warning:params.warn.annotation_orphan"},
		{[]string{`:local a "x"`, "# @required"}, "3:warning:params.warn.annotation_orphan"},
		{[]string{"# @pattern [0-9]+", `:local a "x1"`}, "3:warning:params.warn.default_pattern"},
	} {
		if got := keys(params.Parse(block(c.lines...)).Findings); got != c.want {
			t.Errorf("%v: %q, want %q", c.lines, got, c.want)
		}
	}
	s = params.Parse(block("# Wi-Fi password", "# @secret", "# @required", `:local pass "x"`, "# @choices US|RU", `:local cc "RU"`, "# @pattern [0-9]+", `:local n "8"`, "# @fill proxier-ssh-key", `:local key ""`))
	if pass := mustParam(t, s, "pass"); pass.Description != "Wi-Fi password" || !pass.Annotations.Secret || !pass.Annotations.Required ||
		!slices.Equal(mustParam(t, s, "cc").Annotations.Choices, []string{"US", "RU"}) || mustParam(t, s, "n").Annotations.Pattern != "[0-9]+" || mustParam(t, s, "key").Annotations.Fill != params.FillKey {
		t.Error("parsed annotation values")
	}
	if s := params.Parse([]byte("# @fil x\n# PARAMETERS\n:local a \"1\"\n# END PARAMETERS\n# @secret\n:local b \"2\"\n")); len(s.Findings) != 0 || len(s.Params) != 1 {
		t.Errorf("outside block: %s", keys(s.Findings))
	}
}
