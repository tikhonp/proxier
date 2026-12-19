// Package seed holds the built-in "VLESS XHTTP behind nginx" template.
package seed

import (
	"embed"
	"io/fs"
)

//go:embed all:files
var embedded embed.FS

const (
	Slug        = "vless-xhttp"
	Name        = "VLESS XHTTP behind nginx"
	Description = "VLESS over XHTTP, hidden behind nginx with a Let's Encrypt certificate and a decoy site."
	Notes       = "Built-in VLESS XHTTP template"
)

func Files() map[string][]byte {
	out := map[string][]byte{}
	if err := fs.WalkDir(embedded, "files", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := embedded.ReadFile(p)
		if err == nil {
			out[p[len("files/"):]] = b
		}
		return err
	}); err != nil {
		panic("seed: " + err.Error())
	}
	return out
}
