package internal

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path"
	"sort"
	"strings"
)

// Limits keep one request cheap however much the agents wrote.
const (
	maxFileView    = 256 << 10 // bytes of a file returned to the browser
	maxFileEntries = 2000      // entries in one listing
)

var ErrFileNotFound = errors.New("file not found")

// FileEntry is one file or folder in a workstream's shared folder. Path is
// slash-separated and relative to the folder.
type FileEntry struct {
	Path string `json:"path"`
	Dir  bool   `json:"dir"`
	Size int64  `json:"size"`
}

// FileContent is a file as shown in the UI: text up to maxFileView bytes, or
// just its size when it looks binary.
type FileContent struct {
	Path      string `json:"path"`
	Size      int64  `json:"size"`
	Content   string `json:"content"`
	Truncated bool   `json:"truncated"`
	Binary    bool   `json:"binary"`
	ETag      string `json:"etag"` // hash of the whole file, for If-Match
}

// openSharedRoot opens the workstream's folder as an os.Root. Agents write
// there, so a path or symlink they create must never lead outside it: every
// access goes through the root, which refuses ".." and escaping symlinks.
func (w *WorkstreamManager) openSharedRoot(wsID string) (*os.Root, error) {
	root, err := os.OpenRoot(w.SharedDir(wsID))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, ErrFileNotFound
	}
	return root, err
}

// ListFiles lists the regular files and folders under the shared folder,
// folders first within each parent. Symlinks and other special files are left
// out. It stops at maxFileEntries.
func (w *WorkstreamManager) ListFiles(wsID string) ([]FileEntry, error) {
	root, err := w.openSharedRoot(wsID)
	if errors.Is(err, ErrFileNotFound) {
		return []FileEntry{}, nil
	}
	if err != nil {
		return nil, err
	}
	defer root.Close()

	out := []FileEntry{}
	errFull := errors.New("listing full")
	err = fs.WalkDir(root.FS(), ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil // unreadable entry: skip it
		}
		if p == "." {
			return nil
		}
		switch {
		case !d.IsDir() && strings.HasPrefix(path.Base(p), tmpFilePrefix):
			return nil // an in-flight atomic write
		case d.IsDir():
			out = append(out, FileEntry{Path: p, Dir: true})
		case d.Type().IsRegular():
			var size int64
			if info, err := d.Info(); err == nil {
				size = info.Size()
			}
			out = append(out, FileEntry{Path: p, Size: size})
		default:
			return nil // symlink or special file
		}
		if len(out) >= maxFileEntries {
			return errFull
		}
		return nil
	})
	if err != nil && !errors.Is(err, errFull) {
		return nil, err
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out, nil
}

// ReadFile returns a regular file under the shared folder. Anything else
// (a folder, a symlink, a path that leaves the folder) is ErrFileNotFound.
func (w *WorkstreamManager) ReadFile(wsID, rel string) (*FileContent, error) {
	rel = strings.Trim(rel, "/")
	if rel == "" || !fs.ValidPath(rel) {
		return nil, ErrFileNotFound
	}
	root, err := w.openSharedRoot(wsID)
	if err != nil {
		return nil, err
	}
	defer root.Close()

	// Lstat first so a symlink is refused outright, even one that points
	// inside the folder.
	info, err := root.Lstat(rel)
	if err != nil || !info.Mode().IsRegular() {
		return nil, ErrFileNotFound
	}
	f, err := root.Open(rel)
	if err != nil {
		return nil, ErrFileNotFound
	}
	defer f.Close()

	// A file past the view cap is shown truncated and is not editable, so its
	// etag comes from size and mtime instead of hashing all of it.
	var tag string
	var tagErr error
	if info.Size() > maxFileView {
		tag = bigFileETag(info)
	} else {
		tag, tagErr = etagOf(f)
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			return nil, err
		}
	}
	buf, err := io.ReadAll(io.LimitReader(f, maxFileView))
	if err != nil {
		return nil, err
	}
	fc := &FileContent{Path: rel, Size: info.Size(), Truncated: info.Size() > int64(len(buf))}
	if tagErr == nil {
		fc.ETag = tag
	}
	for _, b := range buf {
		if b == 0 {
			fc.Binary, fc.Truncated = true, false
			return fc, nil
		}
	}
	fc.Content = string(buf)
	return fc, nil
}
