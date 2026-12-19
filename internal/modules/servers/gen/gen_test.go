package gen_test

import (
	"encoding/base64"
	"regexp"
	"strings"
	"testing"

	"github.com/tikhonp/proxier/internal/modules/servers/gen"
	"github.com/tikhonp/proxier/internal/modules/servers/manifest"
)

func TestGeneratedValues(t *testing.T) {
	uuidRe := regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
	hexRe := regexp.MustCompile(`^[0-9a-f]+$`)
	for _, tc := range []struct {
		g     manifest.Generated
		check func(string) bool
	}{
		{manifest.Generated{Key: "u", Kind: "uuid"}, uuidRe.MatchString},
		{manifest.Generated{Key: "u", Kind: "uuid", Prefix: "id-"}, func(v string) bool { return strings.HasPrefix(v, "id-") && uuidRe.MatchString(v[3:]) }},
		{manifest.Generated{Key: "b", Kind: "base64", Bytes: 32}, func(v string) bool {
			raw, err := base64.StdEncoding.DecodeString(v)
			return err == nil && len(raw) == 32
		}},
		{manifest.Generated{Key: "p", Kind: "password", Length: 128}, func(v string) bool {
			return regexp.MustCompile(`^[A-Za-z0-9]{128}$`).MatchString(v) &&
				strings.ContainsAny(v, "0123456789") && strings.ContainsAny(v, "abcdefghijklmnopqrstuvwxyz") && strings.ContainsAny(v, "ABCDEFGHIJKLMNOPQRSTUVWXYZ")
		}},
	} {
		if v, err := gen.New(tc.g); err != nil || !tc.check(v) {
			t.Errorf("%+v -> %q %v", tc.g, v, err)
		}
	}
	for _, n := range []int{4, 5, 16, 128} {
		if v, err := gen.New(manifest.Generated{Key: "h", Kind: "hex", Length: n, Prefix: "/"}); err != nil || len(v) != n+1 || v[0] != '/' || !hexRe.MatchString(v[1:]) {
			t.Errorf("hex %d: %q %v", n, v, err)
		}
	}
	if a, _ := gen.New(manifest.Generated{Key: "h", Kind: "hex", Length: 32}); a == func() string { b, _ := gen.New(manifest.Generated{Key: "h", Kind: "hex", Length: 32}); return b }() {
		t.Error("two random values were equal")
	}
	for _, g := range []manifest.Generated{
		{Key: "h", Kind: "hex", Length: 3}, {Key: "h", Kind: "hex", Length: 129},
		{Key: "p", Kind: "password", Length: 7}, {Key: "b", Kind: "base64", Bytes: 7},
		{Key: "b", Kind: "base64", Bytes: 97}, {Key: "x", Kind: "nope"},
	} {
		if _, err := gen.New(g); err == nil {
			t.Errorf("%+v must be refused", g)
		}
	}
	decl := []manifest.Generated{{Key: "a", Kind: "uuid"}, {Key: "b", Kind: "hex", Length: 8}}
	all, created, err := gen.Ensure(decl, map[string]string{"a": "kept", "old": "unused"})
	if err != nil || all["a"] != "kept" || all["old"] != "unused" || len(all["b"]) != 8 || len(created) != 1 || created[0] != "b" {
		t.Errorf("ensure: %v %v %v", all, created, err)
	}
	if again, c2, _ := gen.Ensure(decl, all); len(c2) != 0 || again["b"] != all["b"] {
		t.Errorf("second ensure changed state: %v %v", again, c2)
	}
	if _, _, err := gen.Ensure([]manifest.Generated{{Key: "x", Kind: "nope"}}, nil); err == nil {
		t.Error("invalid declaration must fail")
	}
}
