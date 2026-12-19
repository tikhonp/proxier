// Package paramstest holds today's real fresh-router.rsc and builds its
// variants in code. Only tests import this package.
package paramstest

import (
	"bytes"
	_ "embed"
	"fmt"
	"regexp"
)

//go:embed fresh-router.rsc
var today []byte

func Today() []byte { return bytes.Clone(today) }

func insertAt(b []byte, pat, s string, after bool) []byte {
	loc := regexp.MustCompile(pat).FindIndex(b)
	if loc == nil {
		panic("paramstest: no match for " + pat)
	}
	i := loc[0]
	if after {
		i = loc[1]
	}
	return bytes.Join([][]byte{b[:i], []byte(s), b[i:]}, nil)
}

func WithEnd(b []byte) []byte {
	return insertAt(b, `(?m)^:local dohForwarder .*\n`, "# END PARAMETERS\n", true)
}

func Annotated() []byte {
	b := Annotate(Annotate(Annotate(Today(), "subUrl", "@fill subscription-link"), "vpnList", "@fill routing-address-list"), "dohForwarder", "@fill routing-doh-forwarder")
	return insertAt(b, `(?m)^:local dohForwarder .*\n`, "\n# Proxier's public key: the proxier user logs in with it\n# @fill proxier-ssh-key\n:local proxierKey \"\"\n# END PARAMETERS\n", true)
}

func Annotate(b []byte, name, comment string) []byte {
	return insertAt(b, `(?m)^:local `+regexp.QuoteMeta(name)+`[ \t]`, "# "+comment+"\n", false)
}

func Replace(b []byte, old, new string) []byte {
	if n := bytes.Count(b, []byte(old)); n != 1 {
		panic(fmt.Sprintf("paramstest: %q occurs %d times", old, n))
	}
	return bytes.Replace(b, []byte(old), []byte(new), 1)
}
