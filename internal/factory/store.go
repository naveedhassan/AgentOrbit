package factory

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
)

// Version statuses.
const (
	StatusDraft     = "draft"
	StatusPublished = "published"
)

var (
	ErrNotFound    = errors.New("factory not found")
	ErrNameTaken   = errors.New("a factory with this name already exists")
	ErrInvalid     = errors.New("factory has problems")
	ErrBuiltIn     = errors.New("built-in factories are read-only; duplicate to edit")
	ErrNoDraft     = errors.New("factory has no draft")
	ErrInvalidName = errors.New("factory name must be 1-64 characters: letters, digits, - or _")
	// ErrConflict: the file changed since the caller read it (etag mismatch).
	ErrConflict = errors.New("the file changed since you opened it")
)

// ETag is the content tag of one file, for If-Match on draft edits.
func ETag(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:8])
}

// Precondition is an edit's If-Match / If-None-Match check. IfMatch is the
// etag the caller last read; Create (If-None-Match: *) requires the file to
// be absent. A zero Precondition skips the check.
type Precondition struct {
	IfMatch string
	Create  bool
}

func (pc Precondition) check(files map[string][]byte, path string) error {
	b, exists := files[path]
	switch {
	case pc.Create && exists:
		return ErrConflict
	case pc.IfMatch != "" && (!exists || ETag(b) != pc.IfMatch):
		return ErrConflict
	}
	return nil
}

// Record is one row of the factories table.
type Record struct {
	ID                 string    `json:"id"`
	Name               string    `json:"name"`
	BuiltIn            bool      `json:"built_in"`
	PublishedVersionID string    `json:"published_version_id"`
	CreatedBy          string    `json:"created_by,omitempty"`
	CreatedAt          time.Time `json:"created_at"`
	UpdatedAt          time.Time `json:"updated_at"`
}

// Version is one stored file tree of a factory. Published versions are
// immutable; a factory has at most one draft.
type Version struct {
	ID        string            `json:"id"`
	FactoryID string            `json:"factory_id"`
	N         int               `json:"n"`
	Files     map[string][]byte `json:"-"`
	Hash      string            `json:"hash"`
	Status    string            `json:"status"`
	Problems  []Problem         `json:"problems"`
	CreatedAt time.Time         `json:"created_at"`
}

// Short is the first 8 hex characters of the version id, used in template ids.
func (v *Version) Short() string {
	s := strings.ReplaceAll(v.ID, "-", "")
	if len(s) > 8 {
		s = s[:8]
	}
	return s
}

// Store keeps factories and their versions in SQLite.
type Store struct {
	db     *sql.DB
	editMu sync.Mutex // serializes read-modify-write of drafts
}

const timeFormat = time.RFC3339

// NewStore creates the factory tables on db if needed.
func NewStore(db *sql.DB) (*Store, error) {
	_, err := db.Exec(`
	CREATE TABLE IF NOT EXISTS factories (
		id                   TEXT PRIMARY KEY,
		name                 TEXT UNIQUE NOT NULL,
		built_in             INTEGER NOT NULL DEFAULT 0,
		published_version_id TEXT NOT NULL DEFAULT '',
		created_by           TEXT NOT NULL DEFAULT '',
		created_at           TEXT NOT NULL,
		updated_at           TEXT NOT NULL
	);
	CREATE TABLE IF NOT EXISTS factory_versions (
		id         TEXT PRIMARY KEY,
		factory_id TEXT NOT NULL REFERENCES factories(id),
		n          INTEGER NOT NULL,
		files      TEXT NOT NULL,
		hash       TEXT NOT NULL,
		status     TEXT NOT NULL,
		problems   TEXT NOT NULL DEFAULT '[]',
		created_at TEXT NOT NULL,
		UNIQUE (factory_id, n)
	);
	CREATE INDEX IF NOT EXISTS idx_factory_versions_factory ON factory_versions(factory_id, n);
	`)
	if err != nil {
		return nil, fmt.Errorf("factory tables: %w", err)
	}
	return &Store{db: db}, nil
}

// HashFiles is a stable digest of a file tree.
func HashFiles(files map[string][]byte) string {
	names := make([]string, 0, len(files))
	for n := range files {
		names = append(names, n)
	}
	sort.Strings(names)
	h := sha256.New()
	for _, n := range names {
		fmt.Fprintf(h, "%d:%s\x00%d:", len(n), n, len(files[n]))
		h.Write(files[n])
	}
	return hex.EncodeToString(h.Sum(nil))
}

func encodeFiles(files map[string][]byte) (string, error) {
	m := make(map[string]string, len(files))
	for k, v := range files {
		m[k] = string(v)
	}
	b, err := json.Marshal(m)
	return string(b), err
}

func decodeFiles(s string) (map[string][]byte, error) {
	m := map[string]string{}
	if err := json.Unmarshal([]byte(s), &m); err != nil {
		return nil, err
	}
	out := make(map[string][]byte, len(m))
	for k, v := range m {
		out[k] = []byte(v)
	}
	return out, nil
}

func validName(name string) bool {
	if len(name) == 0 || len(name) > 64 {
		return false
	}
	for _, r := range name {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_') {
			return false
		}
	}
	return true
}

const recordCols = `id, name, built_in, published_version_id, created_by, created_at, updated_at`

func scanRecord(sc interface{ Scan(...any) error }) (*Record, error) {
	r := &Record{}
	var builtIn int
	var created, updated string
	if err := sc.Scan(&r.ID, &r.Name, &builtIn, &r.PublishedVersionID, &r.CreatedBy, &created, &updated); err != nil {
		return nil, err
	}
	r.BuiltIn = builtIn != 0
	r.CreatedAt, _ = time.Parse(timeFormat, created)
	r.UpdatedAt, _ = time.Parse(timeFormat, updated)
	return r, nil
}

const versionCols = `id, factory_id, n, files, hash, status, problems, created_at`

func scanVersion(sc interface{ Scan(...any) error }) (*Version, error) {
	v := &Version{}
	var files, problems, created string
	if err := sc.Scan(&v.ID, &v.FactoryID, &v.N, &files, &v.Hash, &v.Status, &problems, &created); err != nil {
		return nil, err
	}
	var err error
	if v.Files, err = decodeFiles(files); err != nil {
		return nil, fmt.Errorf("version %s files: %w", v.ID, err)
	}
	v.Problems = []Problem{}
	_ = json.Unmarshal([]byte(problems), &v.Problems)
	v.CreatedAt, _ = time.Parse(timeFormat, created)
	return v, nil
}

// Create inserts an empty factory record.
func (s *Store) Create(name, createdBy string, builtIn bool) (*Record, error) {
	if !validName(name) {
		return nil, ErrInvalidName
	}
	t := time.Now().UTC()
	r := &Record{ID: uuid.New().String(), Name: name, BuiltIn: builtIn, CreatedBy: createdBy, CreatedAt: t, UpdatedAt: t}
	bi := 0
	if builtIn {
		bi = 1
	}
	_, err := s.db.Exec(`INSERT INTO factories (`+recordCols+`) VALUES (?, ?, ?, '', ?, ?, ?)`,
		r.ID, r.Name, bi, r.CreatedBy, t.Format(timeFormat), t.Format(timeFormat))
	if err != nil {
		if strings.Contains(err.Error(), "UNIQUE") {
			return nil, ErrNameTaken
		}
		return nil, err
	}
	return r, nil
}

// Get returns a factory by id or name.
func (s *Store) Get(idOrName string) (*Record, error) {
	r, err := scanRecord(s.db.QueryRow(`SELECT `+recordCols+` FROM factories WHERE id = ? OR name = ?`, idOrName, idOrName))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return r, err
}

// List returns all factories sorted by name.
func (s *Store) List() ([]*Record, error) {
	rows, err := s.db.Query(`SELECT ` + recordCols + ` FROM factories ORDER BY name`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []*Record{}
	for rows.Next() {
		r, err := scanRecord(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// GetVersion returns a version by id.
func (s *Store) GetVersion(id string) (*Version, error) {
	v, err := scanVersion(s.db.QueryRow(`SELECT `+versionCols+` FROM factory_versions WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return v, err
}

// VersionN returns version n of a factory.
func (s *Store) VersionN(factoryID string, n int) (*Version, error) {
	v, err := scanVersion(s.db.QueryRow(`SELECT `+versionCols+` FROM factory_versions WHERE factory_id = ? AND n = ?`, factoryID, n))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return v, err
}

// Draft returns the factory's draft version, or ErrNoDraft.
func (s *Store) Draft(factoryID string) (*Version, error) {
	v, err := scanVersion(s.db.QueryRow(`SELECT `+versionCols+` FROM factory_versions WHERE factory_id = ? AND status = ?`, factoryID, StatusDraft))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNoDraft
	}
	return v, err
}

// Published returns the factory's published version.
func (s *Store) Published(idOrName string) (*Record, *Version, error) {
	r, err := s.Get(idOrName)
	if err != nil {
		return nil, nil, err
	}
	if r.PublishedVersionID == "" {
		return r, nil, ErrNotFound
	}
	v, err := s.GetVersion(r.PublishedVersionID)
	return r, v, err
}

// SaveDraft validates files and stores them as the factory's draft,
// replacing an existing draft. It returns the draft (problems included).
func (s *Store) SaveDraft(factoryID string, files map[string][]byte) (*Version, error) {
	r, err := s.Get(factoryID)
	if err != nil {
		return nil, err
	}
	if r.BuiltIn {
		return nil, ErrBuiltIn
	}
	return s.saveDraft(r.ID, files)
}

func (s *Store) saveDraft(factoryID string, files map[string][]byte) (*Version, error) {
	_, problems := Parse(files)
	if problems == nil {
		problems = []Problem{}
	}
	enc, err := encodeFiles(files)
	if err != nil {
		return nil, err
	}
	pj, _ := json.Marshal(problems)
	t := time.Now().UTC()
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	v := &Version{FactoryID: factoryID, Files: files, Hash: HashFiles(files), Status: StatusDraft, Problems: problems, CreatedAt: t}
	err = tx.QueryRow(`SELECT id, n FROM factory_versions WHERE factory_id = ? AND status = ?`, factoryID, StatusDraft).Scan(&v.ID, &v.N)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		if err := tx.QueryRow(`SELECT COALESCE(MAX(n), 0) + 1 FROM factory_versions WHERE factory_id = ?`, factoryID).Scan(&v.N); err != nil {
			return nil, err
		}
		v.ID = uuid.New().String()
		if _, err := tx.Exec(`INSERT INTO factory_versions (`+versionCols+`) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
			v.ID, factoryID, v.N, enc, v.Hash, v.Status, string(pj), t.Format(timeFormat)); err != nil {
			return nil, err
		}
	case err != nil:
		return nil, err
	default:
		if _, err := tx.Exec(`UPDATE factory_versions SET files = ?, hash = ?, problems = ?, created_at = ? WHERE id = ?`,
			enc, v.Hash, string(pj), t.Format(timeFormat), v.ID); err != nil {
			return nil, err
		}
	}
	if _, err := tx.Exec(`UPDATE factories SET updated_at = ? WHERE id = ?`, t.Format(timeFormat), factoryID); err != nil {
		return nil, err
	}
	return v, tx.Commit()
}

// SaveFile writes one file into the factory's draft, starting the draft from
// the published version when there is none. An empty path is rejected.
func (s *Store) SaveFile(factoryID, path string, content []byte) (*Version, error) {
	return s.SaveFileIf(factoryID, path, content, Precondition{})
}

// SaveFileIf is SaveFile with an etag precondition (ErrConflict on mismatch).
func (s *Store) SaveFileIf(factoryID, path string, content []byte, pc Precondition) (*Version, error) {
	cp, ok := cleanPath(path)
	if !ok {
		return nil, fmt.Errorf("%w: invalid path %q", ErrBadPath, path)
	}
	if len(content) > MaxFileBytes {
		return nil, fmt.Errorf("file larger than %d bytes", MaxFileBytes)
	}
	return s.editDraft(factoryID, func(files map[string][]byte) error {
		if err := pc.check(files, cp); err != nil {
			return err
		}
		if _, exists := files[cp]; !exists && len(files) >= MaxFiles {
			return fmt.Errorf("factory has more than %d files", MaxFiles)
		}
		files[cp] = content
		return nil
	})
}

// DeleteFile removes one file from the factory's draft.
func (s *Store) DeleteFile(factoryID, path string) (*Version, error) {
	return s.DeleteFileIf(factoryID, path, Precondition{})
}

// DeleteFileIf is DeleteFile with an etag precondition.
func (s *Store) DeleteFileIf(factoryID, path string, pc Precondition) (*Version, error) {
	return s.editDraft(factoryID, func(files map[string][]byte) error {
		if _, ok := files[path]; !ok {
			return fmt.Errorf("%w: no file %q in the draft", ErrNotFound, path)
		}
		if err := pc.check(files, path); err != nil {
			return err
		}
		delete(files, path)
		return nil
	})
}

// DraftOrPublished returns the files an editor starts from: the draft when
// there is one, else the published version (nil when neither exists).
func (s *Store) DraftOrPublished(factoryID string) (*Version, error) {
	r, err := s.Get(factoryID)
	if err != nil {
		return nil, err
	}
	if d, err := s.Draft(r.ID); err == nil {
		return d, nil
	} else if !errors.Is(err, ErrNoDraft) {
		return nil, err
	}
	if r.PublishedVersionID == "" {
		return nil, ErrNoDraft
	}
	return s.GetVersion(r.PublishedVersionID)
}

// ErrBadPath is returned for a path that is absolute, uses \ or has a .. segment.
var ErrBadPath = errors.New("invalid path")

func (s *Store) editDraft(factoryID string, edit func(map[string][]byte) error) (*Version, error) {
	s.editMu.Lock()
	defer s.editMu.Unlock()
	r, err := s.Get(factoryID)
	if err != nil {
		return nil, err
	}
	if r.BuiltIn {
		return nil, ErrBuiltIn
	}
	var files map[string][]byte
	if d, err := s.Draft(r.ID); err == nil {
		files = d.Files
	} else if !errors.Is(err, ErrNoDraft) {
		return nil, err
	} else if r.PublishedVersionID != "" {
		p, err := s.GetVersion(r.PublishedVersionID)
		if err != nil {
			return nil, err
		}
		files = p.Files
	} else {
		files = map[string][]byte{}
	}
	if err := edit(files); err != nil {
		return nil, err
	}
	return s.saveDraft(r.ID, files)
}

// Publish makes the draft the published version. It fails with ErrInvalid
// when the draft has problems.
func (s *Store) Publish(factoryID string) (*Version, error) {
	r, err := s.Get(factoryID)
	if err != nil {
		return nil, err
	}
	if r.BuiltIn {
		return nil, ErrBuiltIn
	}
	d, err := s.Draft(r.ID)
	if err != nil {
		return nil, err
	}
	return s.publish(r.ID, d)
}

func (s *Store) publish(factoryID string, d *Version) (*Version, error) {
	if _, problems := Parse(d.Files); len(problems) > 0 {
		d.Problems = problems
		return d, ErrInvalid
	}
	t := time.Now().UTC()
	tx, err := s.db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`UPDATE factory_versions SET status = ?, problems = '[]' WHERE id = ?`, StatusPublished, d.ID); err != nil {
		return nil, err
	}
	if _, err := tx.Exec(`UPDATE factories SET published_version_id = ?, updated_at = ? WHERE id = ?`, d.ID, t.Format(timeFormat), factoryID); err != nil {
		return nil, err
	}
	d.Status, d.Problems = StatusPublished, []Problem{}
	return d, tx.Commit()
}

// Duplicate copies a factory's published version (or draft when it has none
// published) into a new, non-built-in factory as a draft.
func (s *Store) Duplicate(factoryID, newName, createdBy string) (*Record, *Version, error) {
	src, err := s.Get(factoryID)
	if err != nil {
		return nil, nil, err
	}
	var files map[string][]byte
	if src.PublishedVersionID != "" {
		v, err := s.GetVersion(src.PublishedVersionID)
		if err != nil {
			return nil, nil, err
		}
		files = v.Files
	} else if d, err := s.Draft(src.ID); err == nil {
		files = d.Files
	} else {
		return nil, nil, err
	}
	r, err := s.Create(newName, createdBy, false)
	if err != nil {
		return nil, nil, err
	}
	v, err := s.saveDraft(r.ID, files)
	return r, v, err
}

// SeedBuiltIn stores files as the published version of the built-in factory
// name, creating the factory on first use. It is idempotent: when the
// published version already has the same hash nothing changes; otherwise a
// new version is published (old versions stay, they may be pinned).
func (s *Store) SeedBuiltIn(name string, files map[string][]byte) (*Version, bool, error) {
	if _, problems := Parse(files); len(problems) > 0 {
		return nil, false, fmt.Errorf("built-in factory %s: %w: %v", name, ErrInvalid, problems)
	}
	r, err := s.Get(name)
	if errors.Is(err, ErrNotFound) {
		r, err = s.Create(name, "", true)
	}
	if err != nil {
		return nil, false, err
	}
	if !r.BuiltIn {
		return nil, false, fmt.Errorf("factory %s exists and is not built-in", name)
	}
	if r.PublishedVersionID != "" {
		v, err := s.GetVersion(r.PublishedVersionID)
		if err != nil {
			return nil, false, err
		}
		if v.Hash == HashFiles(files) {
			return v, false, nil
		}
	}
	d, err := s.saveDraft(r.ID, files)
	if err != nil {
		return nil, false, err
	}
	v, err := s.publish(r.ID, d)
	return v, err == nil, err
}
