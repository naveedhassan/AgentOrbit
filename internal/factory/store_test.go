package factory

import (
	"database/sql"
	"errors"
	"testing"

	_ "modernc.org/sqlite"
)

func newTestStore(t *testing.T) *Store {
	t.Helper()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { db.Close() })
	s, err := NewStore(db)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := NewStore(db); err != nil { // idempotent
		t.Fatal(err)
	}
	return s
}

func TestStoreDraftPublishOnlyWhenValid(t *testing.T) {
	s := newTestStore(t)
	r, err := s.Create("mine", "u1", false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Create("mine", "u1", false); !errors.Is(err, ErrNameTaken) {
		t.Errorf("duplicate name: %v", err)
	}
	if _, err := s.Create("bad name", "u1", false); !errors.Is(err, ErrInvalidName) {
		t.Errorf("bad name: %v", err)
	}

	// An incomplete draft has problems and cannot be published.
	d, err := s.SaveFile(r.ID, "factory.yaml", []byte("schemaVersion: \"0.2.0\"\nname: mine\nrepositories: []\nworkerDefaults: {model: m}\n"))
	if err != nil {
		t.Fatal(err)
	}
	if d.N != 1 || d.Status != StatusDraft || len(d.Problems) == 0 {
		t.Fatalf("draft = %+v", d)
	}
	if _, err := s.Publish(r.ID); !errors.Is(err, ErrInvalid) {
		t.Fatalf("publish invalid = %v", err)
	}

	// Completing it in the same draft (still v1) makes it publishable.
	d, err = s.SaveFile(r.ID, "workers/lead/worker.md", []byte("---\nworkerRole: foreman\n---\nLead.\n"))
	if err != nil {
		t.Fatal(err)
	}
	if d.N != 1 || len(d.Problems) != 0 {
		t.Fatalf("draft = %+v", d)
	}
	p, err := s.Publish(r.ID)
	if err != nil {
		t.Fatal(err)
	}
	if p.Status != StatusPublished {
		t.Fatalf("published = %+v", p)
	}
	rec, v, err := s.Published("mine")
	if err != nil || rec.PublishedVersionID != p.ID || v.N != 1 || string(v.Files["workers/lead/worker.md"]) == "" {
		t.Fatalf("published lookup = %+v %+v %v", rec, v, err)
	}

	// The next edit starts a v2 draft from the published files; v1 is untouched.
	d, err = s.SaveFile(r.ID, "workers/helper/worker.md", []byte("---\n---\nHelp.\n"))
	if err != nil {
		t.Fatal(err)
	}
	if d.N != 2 || len(d.Files) != 3 {
		t.Fatalf("v2 draft = n%d files %d", d.N, len(d.Files))
	}
	if v1, _ := s.GetVersion(p.ID); len(v1.Files) != 2 || v1.Status != StatusPublished {
		t.Errorf("v1 changed: %+v", v1)
	}
	if d, err = s.DeleteFile(r.ID, "workers/helper/worker.md"); err != nil || len(d.Files) != 2 {
		t.Errorf("delete = %v %v", d, err)
	}
}

func TestStoreDuplicateAndBuiltInReadOnly(t *testing.T) {
	s := newTestStore(t)
	files := mustRead(t, "testdata/valid/minimal")
	v, changed, err := s.SeedBuiltIn("base", files)
	if err != nil || !changed || v.N != 1 {
		t.Fatalf("seed = %+v %v %v", v, changed, err)
	}
	// Reseeding the same files is a no-op; changed files publish v2.
	if v2, changed, err := s.SeedBuiltIn("base", files); err != nil || changed || v2.ID != v.ID {
		t.Errorf("reseed = %+v %v %v", v2, changed, err)
	}
	files2 := map[string][]byte{}
	for k, b := range files {
		files2[k] = b
	}
	files2["workers/lead/worker.md"] = []byte("---\nworkerRole: foreman\n---\nNew prompt.\n")
	if v2, changed, err := s.SeedBuiltIn("base", files2); err != nil || !changed || v2.N != 2 {
		t.Errorf("seed change = %+v %v %v", v2, changed, err)
	}
	if v1, err := s.VersionN(v.FactoryID, 1); err != nil || v1.Status != StatusPublished {
		t.Errorf("v1 must stay published for pinned workstreams: %+v %v", v1, err)
	}

	if _, err := s.SaveFile("base", "x.md", []byte("x")); !errors.Is(err, ErrBuiltIn) {
		t.Errorf("edit built-in = %v", err)
	}
	if _, err := s.Publish("base"); !errors.Is(err, ErrBuiltIn) {
		t.Errorf("publish built-in = %v", err)
	}

	r, d, err := s.Duplicate("base", "copy", "u1")
	if err != nil {
		t.Fatal(err)
	}
	if r.BuiltIn || d.Status != StatusDraft || string(d.Files["workers/lead/worker.md"]) != "---\nworkerRole: foreman\n---\nNew prompt.\n" {
		t.Errorf("duplicate = %+v %+v", r, d)
	}
	if _, err := s.Publish(r.ID); err != nil {
		t.Errorf("publish copy = %v", err)
	}

	if _, _, err := s.SeedBuiltIn("broken", map[string][]byte{"factory.yaml": []byte("name: x\n")}); !errors.Is(err, ErrInvalid) {
		t.Errorf("seed invalid = %v", err)
	}
}
