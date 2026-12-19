package agent

import (
	"errors"
	"strings"
	"testing"
)

const secretScript = "# PARAMETERS\n# admin password\n# @secret\n:local pass \"hunter 2!\"\n# @secret\n:local pin 1234\n# @secret\n:local empty \"\"\n# @fill subscription-link\n:local subUrl \"https://proxier.example/s/tok123\"\n:local lanNet \"10.20.1\"\n:local derived ($pass . \"-x\")\n# END PARAMETERS\n:put $pass\n"

func TestMaskAndUnmask(t *testing.T) {
	masked := maskBody(secretScript)
	for _, leak := range []string{"hunter 2!", "1234", "tok123"} {
		if strings.Contains(masked, leak) {
			t.Errorf("masked leaked %q", leak)
		}
	}
	for _, want := range []string{`:local pass "MASKED-BY-PROXIER"`, `:local pin MASKED-BY-PROXIER`, `:local subUrl "MASKED-BY-PROXIER"`, `:local empty ""`, `:local lanNet "10.20.1"`} {
		if !strings.Contains(masked, want) {
			t.Errorf("masked lacks %q", want)
		}
	}
	if plain := "# PARAMETERS\n:local a \"b\"\n# END PARAMETERS\n"; maskBody(plain) != plain {
		t.Error("plain script changed")
	}
	if got, err := unmask(strings.Replace(masked, `:local lanNet "10.20.1"`, `:local lanNet "10.231.1"`, 1), secretScript); err != nil || got != strings.Replace(secretScript, "10.20.1", "10.231.1", 1) {
		t.Fatalf("unmask edit: %v", err)
	}
	if got, err := unmask(strings.Replace(masked, `:local pass "MASKED-BY-PROXIER"`, `:local pass "new-one"`, 1), secretScript); err != nil || !strings.Contains(got, `:local pass "new-one"`) || !strings.Contains(got, "tok123") {
		t.Fatalf("typed secret: %v", err)
	}
	if got, err := unmask(strings.Replace(masked, "# admin password\n# @secret\n", "# admin password\n", 1), secretScript); err != nil || !strings.Contains(got, `:local pass "hunter 2!"`) {
		t.Fatalf("dropped annotation: %v", err)
	}
	for name, body := range map[string]string{
		"renamed":       strings.Replace(masked, ":local pass ", ":local password ", 1),
		"not a secret":  strings.Replace(masked, `:local lanNet "10.20.1"`, `:local lanNet "MASKED-BY-PROXIER"`, 1),
		"quotes gone":   strings.Replace(masked, `:local pass "MASKED-BY-PROXIER"`, `:local pass MASKED-BY-PROXIER`, 1),
		"new parameter": strings.Replace(masked, "# END PARAMETERS", ":local extra MASKED-BY-PROXIER\n# END PARAMETERS", 1),
	} {
		if _, err := unmask(body, secretScript); !errors.Is(err, ErrMaskLeft) {
			t.Errorf("%s: %v, want ErrMaskLeft", name, err)
		}
	}
}
