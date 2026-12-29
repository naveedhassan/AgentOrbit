package factory

import (
	"archive/zip"
	"bytes"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
)

// Limits on factory trees read from disk or zip.
const (
	MaxFiles     = 2000
	MaxFileBytes = 1 << 20  // 1 MiB per file
	MaxTreeBytes = 16 << 20 // 16 MiB per factory
)

// ReadDir reads a factory tree rooted at dir. Symlinks are skipped (SPEC.md
// §2), as are hidden files and directories such as .git.
func ReadDir(dir string) (map[string][]byte, error) {
	return ReadFS(os.DirFS(dir))
}

// ReadFS reads a factory tree from the root of fsys.
func ReadFS(fsys fs.FS) (map[string][]byte, error) {
	files := map[string][]byte{}
	total := 0
	err := fs.WalkDir(fsys, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if p != "." && strings.HasPrefix(d.Name(), ".") {
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if d.IsDir() || d.Type()&fs.ModeSymlink != 0 || !d.Type().IsRegular() {
			return nil
		}
		b, err := fs.ReadFile(fsys, p)
		if err != nil {
			return err
		}
		if err := addFile(files, &total, p, b); err != nil {
			return err
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return files, nil
}

// ReadZip reads a factory tree from a zip archive. When every entry sits
// under one top-level directory that holds factory.yaml, that directory is
// treated as the root.
func ReadZip(data []byte) (map[string][]byte, error) {
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return nil, fmt.Errorf("read zip: %w", err)
	}
	raw := map[string][]byte{}
	total := 0
	for _, zf := range zr.File {
		if zf.FileInfo().IsDir() || zf.Mode()&fs.ModeSymlink != 0 {
			continue
		}
		name := strings.TrimPrefix(zf.Name, "./")
		if _, ok := cleanPath(name); !ok {
			return nil, fmt.Errorf("%w: zip entry %q", ErrBadPath, zf.Name)
		}
		base := path.Base(name)
		if strings.HasPrefix(base, ".") || strings.HasPrefix(name, "__MACOSX/") {
			continue
		}
		if zf.UncompressedSize64 > MaxFileBytes {
			return nil, fmt.Errorf("%s: file larger than %d bytes", name, MaxFileBytes)
		}
		rc, err := zf.Open()
		if err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		b, err := io.ReadAll(io.LimitReader(rc, MaxFileBytes+1))
		rc.Close()
		if err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		if err := addFile(raw, &total, name, b); err != nil {
			return nil, err
		}
	}
	if _, ok := raw["factory.yaml"]; ok {
		return raw, nil
	}
	// Strip a single shared top-level directory.
	prefix := ""
	for name := range raw {
		i := strings.Index(name, "/")
		if i < 0 {
			return raw, nil
		}
		if prefix == "" {
			prefix = name[:i+1]
		} else if prefix != name[:i+1] {
			return raw, nil
		}
	}
	if _, ok := raw[prefix+"factory.yaml"]; !ok {
		return raw, nil
	}
	out := make(map[string][]byte, len(raw))
	for name, b := range raw {
		out[strings.TrimPrefix(name, prefix)] = b
	}
	return out, nil
}

func addFile(files map[string][]byte, total *int, name string, b []byte) error {
	name = filepath.ToSlash(name)
	if _, ok := cleanPath(name); !ok {
		return fmt.Errorf("%w: %q", ErrBadPath, name)
	}
	if len(files) >= MaxFiles {
		return fmt.Errorf("factory has more than %d files", MaxFiles)
	}
	if len(b) > MaxFileBytes {
		return fmt.Errorf("%s: file larger than %d bytes", name, MaxFileBytes)
	}
	*total += len(b)
	if *total > MaxTreeBytes {
		return fmt.Errorf("factory larger than %d bytes", MaxTreeBytes)
	}
	files[name] = b
	return nil
}
