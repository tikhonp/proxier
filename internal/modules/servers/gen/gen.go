// Package gen creates generated values declared by a template manifest.
package gen

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"maps"
	"math/big"

	"github.com/google/uuid"
	"github.com/tikhonp/proxier/internal/modules/servers/manifest"
)

const alnum = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789"

func New(g manifest.Generated) (string, error) {
	fail := func(f string, a ...any) (string, error) {
		return "", fmt.Errorf("generated %q: "+f, append([]any{g.Key}, a...)...)
	}
	switch g.Kind {
	case "uuid":
		return g.Prefix + uuid.NewString(), nil
	case "hex":
		if g.Length < 4 || g.Length > 128 {
			return fail("length must be 4–128")
		}
		b := make([]byte, (g.Length+1)/2)
		_, err := rand.Read(b)
		return g.Prefix + hex.EncodeToString(b)[:g.Length], err
	case "base64":
		if g.Bytes < 8 || g.Bytes > 96 {
			return fail("bytes must be 8–96")
		}
		b := make([]byte, g.Bytes)
		_, err := rand.Read(b)
		return g.Prefix + base64.StdEncoding.EncodeToString(b), err
	case "password":
		if g.Length < 8 || g.Length > 128 {
			return fail("length must be 8–128")
		}
		out, limit := make([]byte, g.Length), big.NewInt(int64(len(alnum)))
		for i := range out {
			n, err := rand.Int(rand.Reader, limit)
			if err != nil {
				return fail("%w", err)
			}
			out[i] = alnum[n.Int64()]
		}
		return g.Prefix + string(out), nil
	}
	return fail("unknown kind %q", g.Kind)
}

func Ensure(decl []manifest.Generated, have map[string]string) (all map[string]string, created []string, err error) {
	all = make(map[string]string, len(have)+len(decl))
	maps.Copy(all, have)
	for _, g := range decl {
		if _, ok := all[g.Key]; !ok {
			v, err := New(g)
			if err != nil {
				return nil, nil, err
			}
			all[g.Key], created = v, append(created, g.Key)
		}
	}
	return all, created, nil
}
