package agent

import (
	"errors"
	"strings"
	"testing"
)

const secretScript = "# PARAMETERS\n# admin password\n# @secret\n:local pass \"hunter 2!\"\n# @secret\n:local pin 1234\n# @secret\n:local empty \"\"\n# @fill subscription-link\n:local subUrl \"https://proxier.example/s/tok123\"\n:local lanNet \"10.20.1\"\n:local derived ($pass . \"-x\")\n# END PARAMETERS\n:put $pass\n"

func TestMaskAndUnmask(t *testing.T) {
	check := func(ok bool, msg string) {
		t.Helper()
		if !ok {
			t.Fatalf("%s", msg)
		}
	}
	masked := maskBody(secretScript)
	for _, leak := range []string{"hunter 2!", "1234", "tok123"} {
		check(!strings.Contains(masked, leak), "leaked "+leak)
	}
	for _, want := range []string{`:local pass "MASKED-BY-PROXIER"`, `:local pin MASKED-BY-PROXIER`, `:local subUrl "MASKED-BY-PROXIER"`, `:local empty ""`, `:local lanNet "10.20.1"`} {
		check(strings.Contains(masked, want), "lacks "+want)
	}
	plain := "# PARAMETERS\n:local a \"b\"\n# END PARAMETERS\n"
	g1, e1 := unmask(strings.Replace(masked, `:local lanNet "10.20.1"`, `:local lanNet "10.231.1"`, 1), secretScript)
	g2, e2 := unmask(strings.Replace(masked, `:local pass "MASKED-BY-PROXIER"`, `:local pass "new-one"`, 1), secretScript)
	g3, e3 := unmask(strings.Replace(masked, "# admin password\n# @secret\n", "# admin password\n", 1), secretScript)
	check(maskBody(plain) == plain && e1 == nil && g1 == strings.Replace(secretScript, "10.20.1", "10.231.1", 1) &&
		e2 == nil && strings.Contains(g2, `:local pass "new-one"`) && strings.Contains(g2, "tok123") &&
		e3 == nil && strings.Contains(g3, `:local pass "hunter 2!"`), "mask/unmask")
	for name, body := range map[string]string{
		"renamed":       strings.Replace(masked, ":local pass ", ":local password ", 1),
		"not a secret":  strings.Replace(masked, `:local lanNet "10.20.1"`, `:local lanNet "MASKED-BY-PROXIER"`, 1),
		"quotes gone":   strings.Replace(masked, `:local pass "MASKED-BY-PROXIER"`, `:local pass MASKED-BY-PROXIER`, 1),
		"new parameter": strings.Replace(masked, "# END PARAMETERS", ":local extra MASKED-BY-PROXIER\n# END PARAMETERS", 1),
	} {
		_, err := unmask(body, secretScript)
		check(errors.Is(err, ErrMaskLeft), name)
	}
}
