package params_test

import (
	"bytes"
	"errors"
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

func check(t *testing.T, ok bool, msg string, a ...any) {
	t.Helper()
	if !ok {
		t.Fatalf(msg, a...)
	}
}
func names(s params.Script) (out []string) {
	for _, p := range s.Params {
		out = append(out, p.Name)
	}
	return out
}
func keys(fs []params.Finding) string {
	var out []string
	for _, f := range fs {
		out = append(out, strconv.Itoa(f.Line)+":"+f.Severity+":"+f.Key)
	}
	return strings.Join(out, " ")
}
func block(lines ...string) []byte {
	return []byte("# PARAMETERS\n" + strings.Join(lines, "\n") + "\n# END PARAMETERS\n:put done\n")
}
func mustParam(t *testing.T, s params.Script, name string) params.Param {
	t.Helper()
	p, ok := s.Param(name)
	check(t, ok, "no param %s", name)
	return p
}
func text(f params.Finding) string {
	c := i18n.NewCatalog()
	_ = c.Add("routerscripts", params.Messages())
	return c.Localizer(i18n.EN, nil).T(f.Key, i18n.Args(f.Args))
}

func TestParseAndAnnotations(t *testing.T) {
	s := params.Parse(paramstest.Today())
	got, mv := names(s), mustParam(t, s, "minVer")
	var computed []string
	for _, c := range s.Computed {
		computed = append(computed, c.Name+" = "+c.Expr)
	}
	check(t, s.Block && s.Start == 22 && !s.Ended && s.End == 66 && len(s.Errors()) == 0 && len(s.Warnings()) == 1 &&
		text(s.Findings[0]) == "The PARAMETERS block has no # END PARAMETERS line, so it ends at line 66; the last values read are minVer, ver, v." &&
		len(got) == 19 && slices.Equal(got[:18], todaysNames) && got[18] == "minVer" && mv.Bare && mv.Default == "7024005" && mv.Literal == "7024005" && mv.Line == 64 &&
		strings.Join(computed, "; ") == `vpnGateway = ($containerNet . ".2"); ver = [/system resource get version]; v = $ver`, "today parse")
	withEnd := paramstest.WithEnd(paramstest.Today())
	for _, body := range [][]byte{withEnd, []byte(strings.ReplaceAll(string(withEnd), "\n", "\r\n"))} {
		s = params.Parse(body)
		check(t, len(s.Findings) == 0 && s.Ended && s.End == 58 && slices.Equal(names(s), todaysNames), "with end")
	}
	for name, want := range map[string]string{
		"lanNet": "LAN /24 prefix (no trailing dot). Router gets .1, DHCP hands out .20-.254", "wanIface": "WAN port (gets its address, and the LAN's DNS servers, via DHCP client)",
		"subUrl": "mihomo subscription URL (SUB1 env of the container)", "lanIface": "interface names",
		"dohHost": "DoH resolver for tunneled services only. $dohForwarder must match DOH_FORWARDER in mtvpn.py.", "image": "", "timeZone": "", "containerIface": "", "vethName": "",
	} {
		check(t, mustParam(t, s, name).Description == want, "%s desc", name)
	}
	lan := mustParam(t, s, "lanNet")
	wantGroups := []string{
		": lanNet,wanIface,subUrl,image,timeZone", "interface names: lanIface,containerIface,vethName", "interface *lists* names: lanList,wanList",
		"selective-VPN routing names. $vpnList must match LIST in mtvpn.py.: vpnList,vpnTable,vpnMark",
		"disk holding the container's layers and root-dir (a /disk slot name): containerDisk",
		"container internal /24: router side = .1, mihomo veth = .2 = the VPN gateway: containerNet,vpnGateway",
		"DoH resolver for tunneled services only. $dohForwarder must match DOH_FORWARDER in mtvpn.py.: dohHost,dohIP,dohForwarder",
	}
	check(t, len(s.Computed) == 1 && s.Computed[0].Name == "vpnGateway" && s.Computed[0].Expr == `($containerNet . ".2")` && s.Computed[0].Line == 51 &&
		lan.Default == "10.20.1" && lan.Literal == `"10.20.1"` && !lan.Bare && lan.Line == 24 && len(s.Values()) == 18 && s.Values()["subUrl"] == "https://files.example.com/subscription" &&
		len(s.Groups) == len(wantGroups) && s.Groups[0].Items[0].Param.Description != "" && s.Groups[1].Items[0].Param.Description == "interface names" && s.Groups[5].Items[1].Computed != nil, "parsed meta/groups")
	for i, g := range s.Groups {
		var items []string
		for _, it := range g.Items {
			items = append(items, it.Name())
		}
		check(t, g.Heading+": "+strings.Join(items, ",") == wantGroups[i], "group %d", i+1)
	}
	s = params.Parse(block("# far away", "", "# near", "# @secret", `:local pass "x"`, ":local retries 3", ":local on true", ":local port ether1"))
	dup := params.Parse(paramstest.Replace(withEnd, ":local wanIface \"ether1\"\n", ":local wanIface \"ether1\"\n:local lanNet \"10.1.1\"\n"))
	check(t, mustParam(t, s, "pass").Description == "near" && mustParam(t, s, "pass").Annotations.Secret && len(s.Findings) == 0 &&
		mustParam(t, s, "retries").Bare && mustParam(t, s, "retries").Default == "3" && mustParam(t, s, "on").Default == "true" && mustParam(t, s, "port").Default == "ether1" &&
		len(dup.Errors()) == 1 && dup.Errors()[0].Line == 27 && text(dup.Errors()[0]) == "Duplicate parameter lanNet." && mustParam(t, dup, "lanNet").Default == "10.20.1", "desc/bare/dup")
	for _, m := range []string{"#PARAMETERS", "#   PARAMETERS  ", "# PARAMETERS\t"} {
		ms := params.Parse([]byte("# header\n" + m + "\n:local a \"1\"\n# END PARAMETERS\n"))
		check(t, ms.Block && ms.Start == 2 && len(ms.Params) == 1 && len(ms.Findings) == 0, "marker %q", m)
	}
	for _, bad := range []string{" # PARAMETERS", "# parameters", "# PARAMETERS section"} {
		check(t, !params.Parse([]byte(bad+"\n:local a \"1\"\n")).Block, "%q", bad)
	}
	for name, c := range map[string][2]string{
		"no block": {"# just a script\n:local x \"1\"\n", "0:warning:params.warn.no_block"}, "end without": {":put a\n# END PARAMETERS\n", "0:warning:params.warn.no_block 2:warning:params.warn.end_without_block"},
		"end before": {"# END PARAMETERS\n# PARAMETERS\n:local a \"1\"\n# END PARAMETERS\n", "1:warning:params.warn.end_without_block"}, "no end EOF": {"# PARAMETERS\n:local a \"1\"\n\n# b\n:local b 2", "5:warning:params.warn.no_end"},
		"empty no end": {"# PARAMETERS\n# a comment\n", "2:warning:params.warn.no_end_empty"},
		"errors":       {string(block(`:local a "1"`, "# PARAMETERS", "/ip address print", `:local 9x "1"`, `:local b="2"`, `:local c "bad\q"`, `:local d "open`)), "3:error:params.err.second_block 4:warning:params.warn.code_in_block 5:error:params.err.unreadable 6:error:params.err.unreadable 7:error:params.err.unreadable 8:error:params.err.unreadable"},
	} {
		check(t, keys(params.Parse([]byte(c[0])).Findings) == c[1], "%s", name)
	}
	v3 := params.Parse(withEnd)
	gone, ua := params.Gone(v3, 3, params.Parse(paramstest.Replace(withEnd, ":local vethName \"vless\"\n", ""))), params.Parse(paramstest.Annotate(withEnd, "subUrl", "@fil subscription-link"))
	check(t, len(gone) == 1 && text(gone[0]) == "vethName was in v3 and is gone here." && len(params.Gone(v3, 3, v3)) == 0 &&
		len(ua.Errors()) == 1 && text(ua.Errors()[0]) == "Unknown annotation @fil." && mustParam(t, ua, "subUrl").Description != "", "gone/unknown")
	for _, c := range []struct {
		lines []string
		want  string
	}{
		{[]string{"# @secret", `:local a "x"`}, ""}, {[]string{"# @required", `:local a ""`}, ""},
		{[]string{"# @choices US | RU|DE", `:local a "RU"`}, ""}, {[]string{"# @choices a|b", `:local a ""`}, ""},
		{[]string{`# @pattern [0-9]+(\.[0-9]+){2}`, `:local a "10.1.2"`}, ""},
		{[]string{"# @fill subscription-link", `:local a ""`, "# @fill routing-address-list", `:local b ""`, "# @fill routing-doh-forwarder", `:local c ""`, "# @fill proxier-ssh-key", `:local d ""`}, ""},
		{[]string{"# @fil subscription-link", `:local a "x"`}, "2:error:params.err.annotation_unknown"},
		{[]string{"# @secret yes", `:local a "x"`}, "2:error:params.err.annotation_args"}, {[]string{"# @required always", `:local a "x"`}, "2:error:params.err.annotation_args"},
		{[]string{"# @choices", `:local a "x"`}, "2:error:params.err.choices"}, {[]string{"# @choices a||b", `:local a "a"`}, "2:error:params.err.choices"}, {[]string{"# @choices a|b|a", `:local a "a"`}, "2:error:params.err.choices"},
		{[]string{"# @pattern [a-", `:local a "x"`}, "2:error:params.err.pattern_bad"}, {[]string{"# @pattern", `:local a "x"`}, "2:error:params.err.pattern_bad"},
		{[]string{"# @fill", `:local a "x"`}, "2:error:params.err.fill_kind"}, {[]string{"# @fill wifi", `:local a "x"`}, "2:error:params.err.fill_kind"},
		{[]string{"# @secret", "# @secret", `:local a "x"`}, "3:error:params.err.annotation_twice"},
		{[]string{"# @fill subscription-link", `:local a ""`, "# @fill subscription-link", `:local b ""`}, "4:error:params.err.fill_twice"},
		{[]string{"# @fill proxier-ssh-key", ":local a 1"}, "2:error:params.err.fill_bare"}, {[]string{"# @choices a|b", "# @fill subscription-link", `:local a "a"`}, "3:error:params.err.fill_choices"},
		{[]string{"# @choices a|b", `:local a "c"`}, "3:error:params.err.default_choice"}, {[]string{"# @secret", `:local a ($b . "x")`}, "2:warning:params.warn.annotation_computed"},
		{[]string{"# @secret", "", `:local a "x"`}, "2:warning:params.warn.annotation_orphan"}, {[]string{`:local a "x"`, "# @required"}, "3:warning:params.warn.annotation_orphan"},
		{[]string{"# @pattern [0-9]+", `:local a "x1"`}, "3:warning:params.warn.default_pattern"},
	} {
		check(t, keys(params.Parse(block(c.lines...)).Findings) == c.want, "%v", c.lines)
	}
	s = params.Parse(block("# Wi-Fi password", "# @secret", "# @required", `:local pass "x"`, "# @choices US|RU", `:local cc "RU"`, "# @pattern [0-9]+", `:local n "8"`, "# @fill proxier-ssh-key", `:local key ""`))
	pass, out := mustParam(t, s, "pass"), params.Parse([]byte("# @fil x\n# PARAMETERS\n:local a \"1\"\n# END PARAMETERS\n# @secret\n:local b \"2\"\n"))
	check(t, pass.Description == "Wi-Fi password" && pass.Annotations.Secret && pass.Annotations.Required && slices.Equal(mustParam(t, s, "cc").Annotations.Choices, []string{"US", "RU"}) &&
		mustParam(t, s, "n").Annotations.Pattern == "[0-9]+" && mustParam(t, s, "key").Annotations.Fill == params.FillKey && len(out.Findings) == 0 && len(out.Params) == 1 &&
		slices.Equal(params.Annotations{Secret: true, Required: true, Pattern: "x", Fill: params.FillKey}.Strings(), []string{"@secret", "@required", "@pattern x", "@fill proxier-ssh-key"}), "annotations/outside")
}

func TestLiteralsCheckEvalAndFill(t *testing.T) {
	quoted, bare := params.Param{Name: "a", Literal: `"x"`, Default: "x"}, params.Param{Name: "n", Literal: "3", Default: "3", Bare: true}
	for in, want := range map[string]string{`a"b$c`: `"a\"b\$c"`, `C:\dir`: `"C:\\dir"`, `what?`: `"what\?"`, ``: `""`, `10.40.1`: `"10.40.1"`, `привет мир`: `"привет мир"`} {
		got, err := params.Literal(quoted, in)
		check(t, err == nil && got == want, "Literal(%q)", in)
	}
	for _, bad := range []string{"a\nb", "a\tb", "a\x7fb", "a\rb", string([]byte{0xff, 0xfe})} {
		_, err := params.Literal(quoted, bad)
		check(t, errors.Is(err, params.ErrControl), "control %q", bad)
	}
	b8, err := params.Literal(bare, "8")
	check(t, err == nil && b8 == "8", "bare 8")
	for _, bad := range []string{"two words", "", `"8"`, "$x"} {
		_, err = params.Literal(bare, bad)
		check(t, errors.Is(err, params.ErrBare), "bare %q", bad)
	}
	s := params.Parse(block(`:local a "say \"hi\""`, `:local b "x\_y"`, `:local c "\41\42"`, `:local d "\\\$\?"`, `:local e "\a\n"`))
	check(t, len(s.Findings) == 0, "escapes")
	for name, want := range map[string]string{"a": `say "hi"`, "b": "x y", "c": "AB", "d": `\$?`, "e": "\a\n"} {
		check(t, mustParam(t, s, name).Default == want, "%s", name)
	}
	for _, v := range []string{`a"b$c`, `\`, "?", "", "x y"} {
		lit, _ := params.Literal(mustParam(t, s, "a"), v)
		check(t, mustParam(t, params.Parse(block(":local a "+lit)), "a").Default == v, "round trip %q", v)
	}
	cs := params.Parse(block("# @required", `:local req ""`, "# @choices US|RU", `:local cc "RU"`, `# @pattern [0-9]+\.[0-9]+`, `:local ver "1.2"`, `:local free "x"`, ":local n 3"))
	for _, c := range [][3]string{
		{"req", "", "params.err.required"}, {"req", "  ", "params.err.required"}, {"req", "x", ""}, {"cc", "DE", "params.err.choice"}, {"cc", " US ", ""}, {"cc", "", ""},
		{"ver", "1.2.3", "params.err.pattern"}, {"ver", "x1.2", "params.err.pattern"}, {"ver", "10.20", ""}, {"free", "a\tb", "params.err.control"}, {"free", "", ""}, {"n", "two words", "params.err.bare"}, {"n", "8", ""},
	} {
		check(t, params.Check(mustParam(t, cs, c[0]), c[1]) == c[2], "Check(%s)", c[0])
	}
	body := paramstest.WithEnd(paramstest.Today())
	s = params.Parse(body)
	es := params.Parse(block(`:local lanNet "10.1.1"`, `:local same $lanNet`, `:local quoted $"lanNet"`, `:local gw ($lanNet . ".1" . "/24")`, `:local later ($nope . "x")`, `:local math ($n + 1)`, ":local n 3", ":local early $after", `:local after "z"`))
	got := params.Eval(es, map[string]string{"lanNet": "10.2.2"})
	check(t, params.Eval(s, nil)["vpnGateway"] == "192.168.89.2" && len(params.Eval(s, nil)) == 1 && params.Eval(s, map[string]string{"containerNet": "10.40.89"})["vpnGateway"] == "10.40.89.2" &&
		params.Eval(params.Parse(paramstest.Today()), nil)["ver"] == "" && got["same"] == "10.2.2" && got["quoted"] == "10.2.2" && got["gw"] == "10.2.2.1/24" && got["later"] == "" && got["math"] == "" && got["early"] == "", "eval")
	values := s.Values()
	values["lanNet"] = "10.40.1"
	out, err := params.Fill(body, values)
	check(t, err == nil && bytes.Equal(out, bytes.Replace(body, []byte(":local lanNet \"10.20.1\"\n"), []byte(":local lanNet \"10.40.1\"\n"), 1)) && slices.Equal(params.Changed(s, values), []string{"lanNet"}), "fill")
	for _, b := range [][]byte{body, paramstest.Today()} {
		s1, e1 := params.Fill(b, params.Parse(b).Values())
		s2, _ := params.Fill(b, nil)
		check(t, e1 == nil && bytes.Equal(s1, b) && bytes.Equal(s2, b), "unchanged")
	}
	crlf := []byte("# PARAMETERS\r\n:local a \"x\"  \r\n:local n 3\r\n# END PARAMETERS\r\n:put $a\r\n")
	out, err = params.Fill(crlf, map[string]string{"a": `q"$`, "n": "8"})
	_, eBad := params.Fill(crlf, map[string]string{"n": "two words"})
	check(t, err == nil && string(out) == "# PARAMETERS\r\n:local a \"q\\\"\\$\"  \r\n:local n 8\r\n# END PARAMETERS\r\n:put $a\r\n" && errors.Is(eBad, params.ErrBare), "CRLF/bare")
	for _, vals := range []map[string]string{{"nope": "x"}, {"vpnGateway": "x"}} {
		_, err = params.Fill(body, vals)
		check(t, errors.Is(err, params.ErrUnknown), "unknown %v", vals)
	}
}
