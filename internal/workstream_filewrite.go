package internal

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"mime"
	"os"
	"path"
	"strings"
	"syscall"
	"unicode/utf8"
)

// maxFileWrite is the largest body a PUT accepts.
const maxFileWrite = 256 << 10

// tmpFilePrefix names the temp files of an atomic write; listings hide them.
const tmpFilePrefix = ".orbit-tmp-"

// EventFileComment is the inbox kind for a user comment on a shared file.
const EventFileComment = "file_comment"

var (
	// ErrFileConflict means the file's etag is not the one the caller saw.
	ErrFileConflict = errors.New("file changed since it was read")
	// ErrFileForbidden means the path is not writable (orchestrator-owned or not a regular file).
	ErrFileForbidden = errors.New("path is not writable")
	// ErrFileTooLarge means the body exceeds maxFileWrite.
	ErrFileTooLarge = errors.New("file too large")
	// ErrFilePrecondition means neither If-Match nor If-None-Match was given.
	ErrFilePrecondition = errors.New("If-Match or If-None-Match: * is required")
)

// etagOf returns a strong etag: the quoted sha256 of the content.
func etagOf(r io.Reader) (string, error) {
	h := sha256.New()
	if _, err := io.Copy(h, r); err != nil {
		return "", err
	}
	return `"` + hex.EncodeToString(h.Sum(nil)) + `"`, nil
}

// validWritePath checks a relative path for writing: clean, slash-separated,
// no dot segments, no temp-file names, and outside tasks/ (orchestrator-only).
func validWritePath(rel string) error {
	rel = strings.Trim(rel, "/")
	if rel == "" || !fs.ValidPath(rel) || strings.ContainsAny(rel, "\\\x00") || !utf8.ValidString(rel) {
		return ErrFileNotFound
	}
	segs := strings.Split(rel, "/")
	for _, s := range segs {
		if strings.HasPrefix(s, tmpFilePrefix) {
			return ErrFileForbidden
		}
	}
	if segs[0] == "tasks" {
		return ErrFileForbidden
	}
	return nil
}

// WriteFile atomically writes data to a file in the shared folder. Exactly
// one precondition applies: ifNoneMatch creates only a missing file; otherwise
// ifMatch must equal the current etag. Every access goes through os.Root, and
// each existing parent must be a real directory and the target a regular
// file (never a symlink), so nothing outside the folder can be touched.
// It returns the new etag.
func (w *WorkstreamManager) WriteFile(wsID, rel, ifMatch string, ifNoneMatch bool, data []byte) (string, error) {
	rel = strings.Trim(rel, "/")
	if err := validWritePath(rel); err != nil {
		return "", err
	}
	if len(data) > maxFileWrite {
		return "", ErrFileTooLarge
	}
	if !ifNoneMatch && ifMatch == "" {
		return "", ErrFilePrecondition
	}
	root, err := w.openSharedRoot(wsID)
	if err != nil {
		return "", err
	}
	defer root.Close()

	w.fileMu.Lock()
	defer w.fileMu.Unlock()

	dir := path.Dir(rel)
	if dir != "." {
		// Walk the parents: each must be a real directory, created if missing.
		cur := ""
		for _, seg := range strings.Split(dir, "/") {
			cur = path.Join(cur, seg)
			info, err := root.Lstat(cur)
			if errors.Is(err, fs.ErrNotExist) {
				if ifMatch != "" && !ifNoneMatch {
					return "", ErrFileConflict
				}
				// A new directory gets its parent's mode and owner, so an agent
				// running as another user can still use it.
				perm := os.FileMode(0o755)
				pinfo, perr := root.Lstat(path.Dir(cur))
				if perr == nil {
					perm = pinfo.Mode().Perm()
				}
				if err := root.Mkdir(cur, perm); err != nil {
					return "", ErrFileForbidden
				}
				root.Chmod(cur, perm) // Mkdir applies the umask
				if perr == nil {
					chownLike(root, cur, pinfo)
				}
				continue
			}
			if err != nil || !info.IsDir() {
				return "", ErrFileForbidden
			}
		}
	}

	info, err := root.Lstat(rel)
	exists := err == nil
	switch {
	case err != nil && !errors.Is(err, fs.ErrNotExist):
		return "", ErrFileForbidden
	case exists && !info.Mode().IsRegular():
		return "", ErrFileForbidden
	case ifNoneMatch && exists:
		return "", ErrFileConflict
	case !ifNoneMatch && !exists:
		return "", ErrFileConflict
	case exists && !ifNoneMatch && (info.Size() > maxFileView || strings.HasPrefix(strings.TrimPrefix(strings.TrimSpace(ifMatch), "W/"), bigETagPrefix)):
		return "", ErrFileTooLarge // too big to show in full, so not editable
	case exists && !ifNoneMatch:
		f, err := root.Open(rel)
		if err != nil {
			return "", ErrFileForbidden
		}
		cur, err := etagOf(f)
		f.Close()
		if err != nil {
			return "", err
		}
		if !etagMatches(ifMatch, cur) {
			return "", ErrFileConflict
		}
	}

	tmp := path.Join(dir, fmt.Sprintf("%s%d-%s", tmpFilePrefix, os.Getpid(), randSuffix()))
	f, err := root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return "", err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		root.Remove(tmp)
		return "", err
	}
	if err := f.Close(); err != nil {
		root.Remove(tmp)
		return "", err
	}
	if exists {
		// The temp file is ours (0o644); keep the original's mode and owner.
		if err := root.Chmod(tmp, info.Mode().Perm()); err != nil {
			root.Remove(tmp)
			return "", err
		}
		chownLike(root, tmp, info)
	}
	if err := root.Rename(tmp, rel); err != nil {
		root.Remove(tmp)
		return "", err
	}
	w.publish(wsID, WorkstreamChange{Kind: "files", ID: rel})
	sum := sha256.Sum256(data)
	return `"` + hex.EncodeToString(sum[:]) + `"`, nil
}

// chownLike gives name the owner and group of ref. Best effort: it only works
// as root, and a failure never fails the write.
func chownLike(root *os.Root, name string, ref fs.FileInfo) {
	if st, ok := ref.Sys().(*syscall.Stat_t); ok {
		_ = root.Chown(name, int(st.Uid), int(st.Gid))
	}
}

// bigETagPrefix marks an etag derived from size and mtime. A content etag is
// quoted hex, so the two cannot collide.
const bigETagPrefix = `"big-`

func bigFileETag(info fs.FileInfo) string {
	return fmt.Sprintf(`%s%d-%d"`, bigETagPrefix, info.Size(), info.ModTime().UnixNano())
}

func etagMatches(header, current string) bool {
	h := strings.TrimPrefix(strings.TrimSpace(header), "W/")
	return h == current
}

// CommentOnFile sends the lead a file_comment event about an existing shared file.
func (w *WorkstreamManager) CommentOnFile(wsID, userID, rel, text string) error {
	text = strings.TrimSpace(text)
	if text == "" {
		return fmt.Errorf("%w: text is required", ErrInvalidWorkstream)
	}
	if len(text) > 4000 {
		return fmt.Errorf("%w: comment is too long", ErrInvalidWorkstream)
	}
	rel = strings.Trim(rel, "/")
	if rel == "" || !fs.ValidPath(rel) {
		return ErrFileNotFound
	}
	root, err := w.openSharedRoot(wsID)
	if err != nil {
		return err
	}
	defer root.Close()
	if info, err := root.Lstat(rel); err != nil || !info.Mode().IsRegular() {
		return ErrFileNotFound
	}
	if err := w.onEvent(wsID, EventFileComment, eventPayload{Path: rel, Text: text, UserID: userID,
		Summary: rel + ": " + text}); err != nil {
		log.Printf("workstream %s: file comment: %v", wsID, err)
		return err
	}
	return nil
}

// rawImageType returns the content type for the few image types served raw.
// SVG is excluded on purpose: it can carry script.
func rawImageType(rel string) string {
	switch strings.ToLower(path.Ext(rel)) {
	case ".png", ".jpg", ".jpeg", ".gif", ".webp":
		return mime.TypeByExtension(strings.ToLower(path.Ext(rel)))
	}
	return ""
}

// ReadRawImage returns the bytes of a small image file under the shared folder.
func (w *WorkstreamManager) ReadRawImage(wsID, rel string) ([]byte, string, error) {
	rel = strings.Trim(rel, "/")
	ct := rawImageType(rel)
	if rel == "" || !fs.ValidPath(rel) || ct == "" {
		return nil, "", ErrFileNotFound
	}
	root, err := w.openSharedRoot(wsID)
	if err != nil {
		return nil, "", err
	}
	defer root.Close()
	info, err := root.Lstat(rel)
	if err != nil || !info.Mode().IsRegular() || info.Size() > 8<<20 {
		return nil, "", ErrFileNotFound
	}
	f, err := root.Open(rel)
	if err != nil {
		return nil, "", ErrFileNotFound
	}
	defer f.Close()
	b, err := io.ReadAll(io.LimitReader(f, 8<<20))
	return b, ct, err
}

func randSuffix() string {
	b := make([]byte, 6)
	rand.Read(b)
	return hex.EncodeToString(b)
}
