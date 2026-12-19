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

const (
	alnum                    = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789"
	MinHex, MaxHex           = 4, 128
	MinPassword, MaxPassword = 8, 128
	MinBytes, MaxBytes       = 8, 96
)

func New(g manifest.Generated) (string, error) {
	v, err := value(g)
	if err != nil {
		return "", fmt.Errorf("generated %q: %w", g.Key, err)
	}
	return g.Prefix + v, nil
}

func value(g manifest.Generated) (string, error) {
	switch g.Kind {
	case "uuid":
		return uuid.NewString(), nil
	case "hex":
		if g.Length < MinHex || g.Length > MaxHex {
			return "", fmt.Errorf("length must be %d–%d", MinHex, MaxHex)
		}
		b := make([]byte, (g.Length+1)/2)
		_, err := rand.Read(b)
		return hex.EncodeToString(b)[:g.Length], err
	case "base64":
		if g.Bytes < MinBytes || g.Bytes > MaxBytes {
			return "", fmt.Errorf("bytes must be %d–%d", MinBytes, MaxBytes)
		}
		b := make([]byte, g.Bytes)
		_, err := rand.Read(b)
		return base64.StdEncoding.EncodeToString(b), err
	case "password":
		if g.Length < MinPassword || g.Length > MaxPassword {
			return "", fmt.Errorf("length must be %d–%d", MinPassword, MaxPassword)
		}
		out, max := make([]byte, g.Length), big.NewInt(int64(len(alnum)))
		for i := range out {
			n, err := rand.Int(rand.Reader, max)
			if err != nil {
				return "", err
			}
			out[i] = alnum[n.Int64()]
		}
		return string(out), nil
	}
	return "", fmt.Errorf("unknown kind %q", g.Kind)
}

func Ensure(decl []manifest.Generated, have map[string]string) (all map[string]string, created []string, err error) {
	all = make(map[string]string, len(have)+len(decl))
	maps.Copy(all, have)
	for _, g := range decl {
		if _, ok := all[g.Key]; ok {
			continue
		}
		v, err := New(g)
		if err != nil {
			return nil, nil, err
		}
		all[g.Key] = v
		created = append(created, g.Key)
	}
	return all, created, nil
}
