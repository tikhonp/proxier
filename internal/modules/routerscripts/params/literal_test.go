package params_test

import (
	"bytes"
	"errors"
	"testing"

	"github.com/tikhonp/proxier/internal/modules/routerscripts/params"
	"github.com/tikhonp/proxier/internal/modules/routerscripts/params/paramstest"
)

func TestLiteralsCheckEvalAndFill(t *testing.T) {
	quoted, bare := params.Param{Name: "a", Literal: `"x"`, Default: "x"}, params.Param{Name: "n", Literal: "3", Default: "3", Bare: true}
	for in, want := range map[string]string{`a"b$c`: `"a\"b\$c"`, `C:\dir`: `"C:\\dir"`, `what?`: `"what\?"`, ``: `""`, `10.40.1`: `"10.40.1"`, `привет мир`: `"привет мир"`} {
		if got, err := params.Literal(quoted, in); err != nil || got != want {
			t.Errorf("Literal(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	for _, bad := range []string{"a\nb", "a\tb", "a\x7fb", "a\rb", string([]byte{0xff, 0xfe})} {
		if _, err := params.Literal(quoted, bad); !errors.Is(err, params.ErrControl) {
			t.Errorf("Literal(%q): %v", bad, err)
		}
	}
	if got, err := params.Literal(bare, "8"); err != nil || got != "8" {
		t.Errorf("bare 8: %q %v", got, err)
	}
	for _, bad := range []string{"two words", "", `"8"`, "$x"} {
		if _, err := params.Literal(bare, bad); !errors.Is(err, params.ErrBare) {
			t.Errorf("bare %q: %v", bad, err)
		}
	}
	s := params.Parse(block(`:local a "say \"hi\""`, `:local b "x\_y"`, `:local c "\41\42"`, `:local d "\\\$\?"`, `:local e "\a\n"`))
	if len(s.Findings) != 0 {
		t.Fatalf("escapes findings: %s", keys(s.Findings))
	}
	for name, want := range map[string]string{"a": `say "hi"`, "b": "x y", "c": "AB", "d": `\$?`, "e": "\a\n"} {
		if got := mustParam(t, s, name).Default; got != want {
			t.Errorf("%s: %q, want %q", name, got, want)
		}
	}
	for _, v := range []string{`a"b$c`, `\`, "?", "", "x y"} {
		lit, _ := params.Literal(mustParam(t, s, "a"), v)
		if got := mustParam(t, params.Parse(block(":local a "+lit)), "a").Default; got != v {
			t.Errorf("round trip %q: %q", v, got)
		}
	}
	cs := params.Parse(block("# @required", `:local req ""`, "# @choices US|RU", `:local cc "RU"`, `# @pattern [0-9]+\.[0-9]+`, `:local ver "1.2"`, `:local free "x"`, ":local n 3"))
	for _, c := range []struct{ name, value, want string }{
		{"req", "", "params.err.required"}, {"req", "  ", "params.err.required"}, {"req", "x", ""},
		{"cc", "DE", "params.err.choice"}, {"cc", " US ", ""}, {"cc", "", ""},
		{"ver", "1.2.3", "params.err.pattern"}, {"ver", "x1.2", "params.err.pattern"}, {"ver", "10.20", ""},
		{"free", "a\tb", "params.err.control"}, {"free", "", ""}, {"n", "two words", "params.err.bare"}, {"n", "8", ""},
	} {
		if got := params.Check(mustParam(t, cs, c.name), c.value); got != c.want {
			t.Errorf("Check(%s, %q) = %q, want %q", c.name, c.value, got, c.want)
		}
	}

	body := paramstest.WithEnd(paramstest.Today())
	s = params.Parse(body)
	if got := params.Eval(s, nil); got["vpnGateway"] != "192.168.89.2" || len(got) != 1 {
		t.Errorf("eval defaults: %v", got)
	}
	if params.Eval(s, map[string]string{"containerNet": "10.40.89"})["vpnGateway"] != "10.40.89.2" || params.Eval(params.Parse(paramstest.Today()), nil)["ver"] != "" {
		t.Error("eval override/command")
	}
	es := params.Parse(block(`:local lanNet "10.1.1"`, `:local same $lanNet`, `:local quoted $"lanNet"`, `:local gw ($lanNet . ".1" . "/24")`,
		`:local later ($nope . "x")`, `:local math ($n + 1)`, ":local n 3", ":local early $after", `:local after "z"`))
	got := params.Eval(es, map[string]string{"lanNet": "10.2.2"})
	for name, want := range map[string]string{"same": "10.2.2", "quoted": "10.2.2", "gw": "10.2.2.1/24", "later": "", "math": "", "early": ""} {
		if got[name] != want {
			t.Errorf("%s = %q, want %q", name, got[name], want)
		}
	}

	values := s.Values()
	values["lanNet"] = "10.40.1"
	out, err := params.Fill(body, values)
	want := bytes.Replace(body, []byte(":local lanNet \"10.20.1\"\n"), []byte(":local lanNet \"10.40.1\"\n"), 1)
	if err != nil || !bytes.Equal(out, want) || len(params.Changed(s, values)) != 1 || params.Changed(s, values)[0] != "lanNet" {
		t.Fatalf("fill single param: err=%v", err)
	}
	for _, b := range [][]byte{body, paramstest.Today()} {
		if same, err := params.Fill(b, params.Parse(b).Values()); err != nil || !bytes.Equal(same, b) {
			t.Errorf("defaults changed bytes: %v", err)
		}
		if same, _ := params.Fill(b, nil); !bytes.Equal(same, b) {
			t.Error("nil values changed bytes")
		}
	}
	crlf := []byte("# PARAMETERS\r\n:local a \"x\"  \r\n:local n 3\r\n# END PARAMETERS\r\n:put $a\r\n")
	if out, err := params.Fill(crlf, map[string]string{"a": `q"$`, "n": "8"}); err != nil || string(out) != "# PARAMETERS\r\n:local a \"q\\\"\\$\"  \r\n:local n 8\r\n# END PARAMETERS\r\n:put $a\r\n" {
		t.Errorf("CRLF fill: %q %v", out, err)
	}
	for _, vals := range []map[string]string{{"nope": "x"}, {"vpnGateway": "x"}} {
		if _, err := params.Fill(body, vals); !errors.Is(err, params.ErrUnknown) {
			t.Errorf("unknown %v: %v", vals, err)
		}
	}
	if _, err := params.Fill(crlf, map[string]string{"n": "two words"}); !errors.Is(err, params.ErrBare) {
		t.Errorf("bad bare: %v", err)
	}
}
