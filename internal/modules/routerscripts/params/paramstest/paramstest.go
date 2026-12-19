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

func afterLine(b []byte, pat string) int {
	loc := regexp.MustCompile(pat).FindIndex(b)
	if loc == nil {
		panic("paramstest: no match for " + pat)
	}
	return loc[1]
}

func WithEnd(b []byte) []byte {
	i := afterLine(b, `(?m)^:local dohForwarder .*\n`)
	return bytes.Join([][]byte{b[:i], []byte("# END PARAMETERS\n"), b[i:]}, nil)
}

func Annotated() []byte {
	b := Annotate(Annotate(Annotate(Today(), "subUrl", "@fill subscription-link"), "vpnList", "@fill routing-address-list"), "dohForwarder", "@fill routing-doh-forwarder")
	i := afterLine(b, `(?m)^:local dohForwarder .*\n`)
	key := "\n# Proxier's public key: the proxier user logs in with it\n# @fill proxier-ssh-key\n:local proxierKey \"\"\n# END PARAMETERS\n"
	return bytes.Join([][]byte{b[:i], []byte(key), b[i:]}, nil)
}

func Annotate(b []byte, name, comment string) []byte {
	loc := regexp.MustCompile(`(?m)^:local ` + regexp.QuoteMeta(name) + `[ \t]`).FindIndex(b)
	if loc == nil {
		panic("paramstest: no :local " + name + " line")
	}
	return bytes.Join([][]byte{b[:loc[0]], []byte("# " + comment + "\n"), b[loc[0]:]}, nil)
}

func Replace(b []byte, old, new string) []byte {
	if n := bytes.Count(b, []byte(old)); n != 1 {
		panic(fmt.Sprintf("paramstest: %q occurs %d times", old, n))
	}
	return bytes.Replace(b, []byte(old), []byte(new), 1)
}
