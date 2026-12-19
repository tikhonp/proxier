package templates

import (
	"archive/zip"
	"bytes"
	"cmp"
	"context"
	"errors"
	"io"
	"io/fs"
	"maps"
	"path"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/aymanbagabas/go-udiff"
	"github.com/jmoiron/sqlx"
	"github.com/tikhonp/proxier/internal/modules/servers/manifest"
	"github.com/tikhonp/proxier/internal/modules/servers/store"
)

const (
	MaxUpload         = 12 << 20
	MaxImportFiles    = 500
	MaxImportBytes    = 10 << 20
	maxImportBytesMsg = "10 MiB"

	Added     = "added"
	Removed   = "removed"
	Changed   = "changed"
	Unchanged = "unchanged"
)

var (
	ErrNotZip           = errors.New("not a zip file")
	ErrManifestNotFound = errors.New("manifest.yaml not found at the root")
	ErrUnsafePath       = errors.New("the archive has an unsafe path or a symlink")
	ErrTooLarge         = errors.New("the files are over " + maxImportBytesMsg + " uncompressed")
	ErrTooManyFiles     = errors.New("too many files")
)

type ImportTarget struct {
	TemplateID  int64
	Name, Slug  string
	Description string
}

type FileDiff struct {
	Path             string
	Change, Unified  string
	Binary           bool
	OldSize, NewSize int
}

func ManifestName(files map[string][]byte) string {
	if m, _ := manifest.Parse(files[manifest.Name]); m != nil {
		return m.Name
	}
	return ""
}

func (s *Service) Import(ctx context.Context, into ImportTarget, files map[string][]byte, src Source, actor string) (int64, error) {
	if _, ok := files[manifest.Name]; !ok {
		return 0, ErrManifestNotFound
	}
	if err := checkImportSize(files); err != nil {
		return 0, err
	}
	if into.TemplateID == 0 {
		if fe := ValidateNew(into.Name, into.Slug); fe != nil {
			return 0, fe
		}
	}
	id := into.TemplateID
	err := s.d.Write(ctx, func(tx *sqlx.Tx) error {
		at, basedOn := s.now(), 0
		var err error
		if id == 0 {
			if id, err = s.createTemplate(ctx, tx, into.Slug, into.Name, into.Description, actor); err != nil {
				return err
			}
		} else {
			if _, err = store.GetTemplate(ctx, tx, id); err != nil {
				return err
			}
			if basedOn, err = store.LatestVersion(ctx, tx, id); err != nil {
				return err
			}
		}
		if _, err = store.ResetDraft(ctx, tx, id, basedOn, src.json(), actor, at, files); err != nil {
			return err
		}
		return s.record(ctx, tx, "template.draft_saved", id, actor, map[string]any{"by": ByMember, "files": len(files), "source": src.Kind})
	})
	if err != nil && into.TemplateID == 0 {
		return 0, err
	}
	return id, err
}

// Export writes a deterministic zip of a published version.
func Export(v Version) ([]byte, error) {
	modes := map[string]fs.FileMode{}
	if m, _ := manifest.Parse(v.Files[manifest.Name]); m != nil {
		for _, f := range m.Files {
			if f.Mode != 0 {
				modes[f.Path] = f.Mode
			}
		}
	}
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, p := range slices.Sorted(maps.Keys(v.Files)) {
		h := &zip.FileHeader{Name: p, Method: zip.Deflate, Modified: v.PublishedAt.Time}
		h.SetMode(cmp.Or(modes[p], fs.FileMode(0o644)))
		w, err := zw.CreateHeader(h)
		if err != nil {
			return nil, err
		}
		if _, err := w.Write(v.Files[p]); err != nil {
			return nil, err
		}
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func skipped(name string) bool {
	return slices.ContainsFunc(strings.Split(name, "/"), func(s string) bool {
		return s == "__MACOSX" || s == ".DS_Store" || s == ".git"
	})
}

func cleanName(name string) (string, error) {
	if name == "" || strings.ContainsAny(name, "\\\x00") || strings.HasPrefix(name, "/") || (len(name) > 1 && name[1] == ':') {
		return "", ErrUnsafePath
	}
	name = strings.TrimSuffix(strings.TrimPrefix(name, "./"), "/")
	if slices.ContainsFunc(strings.Split(name, "/"), func(s string) bool { return s == ".." || s == "" || s == "." }) {
		return "", ErrUnsafePath
	}
	return name, nil
}

// ReadZip unpacks a template archive with path, symlink, entry-count, and size bounds.
func ReadZip(r io.ReaderAt, size int64) (map[string][]byte, error) {
	zr, err := zip.NewReader(r, size)
	if err != nil {
		return nil, ErrNotZip
	}
	if len(zr.File) > MaxImportFiles {
		return nil, ErrTooManyFiles
	}
	var declared uint64
	for _, f := range zr.File {
		if declared += f.UncompressedSize64; declared > MaxImportBytes {
			return nil, ErrTooLarge
		}
	}
	files, left := map[string][]byte{}, int64(MaxImportBytes)
	for _, f := range zr.File {
		if f.Mode()&fs.ModeSymlink != 0 {
			return nil, ErrUnsafePath
		}
		name, err := cleanName(f.Name)
		if err != nil {
			return nil, err
		}
		if skipped(name) || f.FileInfo().IsDir() {
			continue
		}
		rc, err := f.Open()
		if err != nil {
			return nil, ErrNotZip
		}
		b, err := io.ReadAll(io.LimitReader(rc, left+1))
		_ = rc.Close()
		if err != nil {
			return nil, ErrNotZip
		}
		if left -= int64(len(b)); left < 0 {
			return nil, ErrTooLarge
		}
		files[name] = b
	}
	return StripRoot(files)
}

// StripRoot requires manifest.yaml at the root or inside a single top-level folder.
func StripRoot(files map[string][]byte) (map[string][]byte, error) {
	if _, ok := files[manifest.Name]; ok {
		return files, nil
	}
	top := ""
	for p := range files {
		first, rest, found := strings.Cut(p, "/")
		if !found || rest == "" || (top != "" && first != top) {
			return nil, ErrManifestNotFound
		}
		top = first
	}
	if _, ok := files[path.Join(top, manifest.Name)]; top == "" || !ok {
		return nil, ErrManifestNotFound
	}
	out := make(map[string][]byte, len(files))
	for p, c := range files {
		out[strings.TrimPrefix(p, top+"/")] = c
	}
	return out, nil
}

func checkImportSize(files map[string][]byte) error {
	if len(files) > MaxImportFiles {
		return ErrTooManyFiles
	}
	total := 0
	for _, c := range files {
		if total += len(c); total > MaxImportBytes {
			return ErrTooLarge
		}
	}
	return nil
}

// Diff compares two file sets sorted by path; non-UTF-8 or NUL-containing files are marked Binary.
func Diff(a, b map[string][]byte) []FileDiff {
	keys := slices.Concat(slices.Collect(maps.Keys(a)), slices.Collect(maps.Keys(b)))
	slices.Sort(keys)
	keys = slices.Compact(keys)
	out := make([]FileDiff, 0, len(keys))
	for _, p := range keys {
		old, inA := a[p]
		cur, inB := b[p]
		d := FileDiff{Path: p, OldSize: len(old), NewSize: len(cur)}
		switch {
		case inA && !inB:
			d.Change = Removed
		case !inA && inB:
			d.Change = Added
		case bytes.Equal(old, cur):
			d.Change = Unchanged
		default:
			d.Change = Changed
		}
		if d.Change != Unchanged {
			if !utf8.Valid(old) || bytes.IndexByte(old, 0) >= 0 || !utf8.Valid(cur) || bytes.IndexByte(cur, 0) >= 0 {
				d.Binary = true
			} else {
				d.Unified = udiff.Unified("a/"+p, "b/"+p, string(old), string(cur))
			}
		}
		out = append(out, d)
	}
	return out
}
