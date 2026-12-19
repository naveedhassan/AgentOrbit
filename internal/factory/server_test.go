package factory

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
)

type apiEnv struct {
	t *testing.T
	h *Handler
}

func newAPI(t *testing.T) *apiEnv {
	t.Helper()
	s := newTestStore(t)
	if _, _, err := s.SeedBuiltIn("base", mustRead(t, "testdata/valid/full")); err != nil {
		t.Fatal(err)
	}
	return &apiEnv{t: t, h: &Handler{Store: s, User: func(*http.Request) string { return "u1" }}}
}

func (a *apiEnv) do(method, path, body string, hdr map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	a.h.ServeHTTP(w, req)
	return w
}

// data decodes the {ok, data} envelope, failing unless the status matches.
func (a *apiEnv) data(w *httptest.ResponseRecorder, status int, v any) {
	a.t.Helper()
	if w.Code != status {
		a.t.Fatalf("status = %d, want %d: %s", w.Code, status, w.Body)
	}
	var env struct {
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &env); err != nil {
		a.t.Fatal(err)
	}
	if v != nil {
		if err := json.Unmarshal(env.Data, v); err != nil {
			a.t.Fatalf("decode %s: %v", env.Data, err)
		}
	}
}

func TestAPIListCreateGetAndBuiltInReadOnly(t *testing.T) {
	a := newAPI(t)
	var created struct {
		Factory Record
		Version VersionView
	}
	a.data(a.do("POST", "/api/factories", `{"name":"mine"}`, nil), http.StatusCreated, &created)
	if created.Factory.BuiltIn || created.Version.Status != StatusDraft || len(created.Version.Problems) != 0 {
		t.Fatalf("new factory = %+v", created)
	}
	var dup struct{ Version VersionView }
	a.data(a.do("POST", "/api/factories", `{"name":"copy","from":"base"}`, nil), http.StatusCreated, &dup)
	if dup.Version.Graph == nil || len(dup.Version.Files) == 0 {
		t.Fatalf("duplicate = %+v", dup)
	}
	if w := a.do("POST", "/api/factories", `{"name":"copy"}`, nil); w.Code != http.StatusConflict {
		t.Errorf("taken name = %d", w.Code)
	}
	if w := a.do("POST", "/api/factories", `{"name":"bad name"}`, nil); w.Code != http.StatusBadRequest {
		t.Errorf("bad name = %d", w.Code)
	}

	var list []ListItem
	a.data(a.do("GET", "/api/factories", "", nil), http.StatusOK, &list)
	if len(list) != 3 {
		t.Fatalf("list = %+v", list)
	}
	byName := map[string]ListItem{}
	for _, it := range list {
		byName[it.Name] = it
	}
	if b := byName["base"]; !b.BuiltIn || b.PublishedN != 1 || b.DraftN != 0 || b.Title != "full" {
		t.Errorf("base = %+v", b)
	}
	if m := byName["mine"]; m.PublishedN != 0 || m.DraftN != 1 {
		t.Errorf("mine = %+v", m)
	}

	var got map[string]any
	a.data(a.do("GET", "/api/factories/base", "", nil), http.StatusOK, &got)
	if got["published_n"].(float64) != 1 {
		t.Errorf("get = %v", got)
	}
	if w := a.do("GET", "/api/factories/nope", "", nil); w.Code != http.StatusNotFound {
		t.Errorf("unknown = %d", w.Code)
	}

	// The editor learns read-only from the version itself, not only the list.
	var bv, mv VersionView
	a.data(a.do("GET", "/api/factories/base/versions/current", "", nil), http.StatusOK, &bv)
	a.data(a.do("GET", "/api/factories/mine/versions/current", "", nil), http.StatusOK, &mv)
	if !bv.BuiltIn || mv.BuiltIn {
		t.Errorf("version built_in: base %v, mine %v", bv.BuiltIn, mv.BuiltIn)
	}

	// Every write on a built-in is refused with "duplicate to edit".
	for _, c := range []struct{ method, path string }{
		{"PUT", "/api/factories/base/draft/files/factory.yaml"},
		{"DELETE", "/api/factories/base/draft/files/factory.yaml"},
		{"POST", "/api/factories/base/draft/publish"},
	} {
		w := a.do(c.method, c.path, "x", map[string]string{"If-None-Match": "*"})
		if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "duplicate to edit") {
			t.Errorf("%s %s = %d %s", c.method, c.path, w.Code, w.Body)
		}
	}
}

func TestAPIEditWithETagsValidateAndPublish(t *testing.T) {
	a := newAPI(t)
	a.data(a.do("POST", "/api/factories", `{"name":"mine"}`, nil), http.StatusCreated, nil)
	var v VersionView
	a.data(a.do("GET", "/api/factories/mine/versions/draft", "", nil), http.StatusOK, &v)
	tag := v.ETags["workers/worker/worker.md"]
	path := "/api/factories/mine/draft/files/workers/worker/worker.md"

	if w := a.do("PUT", path, "x", nil); w.Code != http.StatusPreconditionRequired {
		t.Errorf("no precondition = %d", w.Code)
	}
	var saved struct {
		ETag    string `json:"etag"`
		Version VersionView
	}
	body := "---\ndescription: new\n---\nNew prompt.\n"
	a.data(a.do("PUT", path, body, map[string]string{"If-Match": tag}), http.StatusOK, &saved)
	if saved.ETag == tag || saved.Version.Files["workers/worker/worker.md"] != body {
		t.Fatalf("saved = %+v", saved)
	}
	// A second writer holding the old etag conflicts.
	if w := a.do("PUT", path, "other", map[string]string{"If-Match": tag}); w.Code != http.StatusConflict {
		t.Errorf("stale etag = %d %s", w.Code, w.Body)
	}
	// Creating an existing file conflicts; creating a new one works.
	if w := a.do("PUT", path, "x", map[string]string{"If-None-Match": "*"}); w.Code != http.StatusConflict {
		t.Errorf("create existing = %d", w.Code)
	}
	if w := a.do("PUT", "/api/factories/mine/draft/files/../escape.md", "x", map[string]string{"If-None-Match": "*"}); w.Code != http.StatusBadRequest {
		t.Errorf("path traversal = %d", w.Code)
	}

	// Break the YAML: validate reports the file and line; publish is 422.
	broken := "schemaVersion: \"0.2.0\"\nname: mine\nrepositories: [\nworkerDefaults: {model: m}\n"
	a.data(a.do("PUT", "/api/factories/mine/draft/files/factory.yaml", broken,
		map[string]string{"If-Match": v.ETags["factory.yaml"]}), http.StatusOK, nil)
	var val struct {
		Problems []Problem
		Graph    *Graph
	}
	a.data(a.do("POST", "/api/factories/mine/draft/validate", "", nil), http.StatusOK, &val)
	if len(val.Problems) == 0 || val.Problems[0].Path != "factory.yaml" || val.Problems[0].Line != 3 {
		t.Fatalf("problems = %+v", val.Problems)
	}
	w := a.do("POST", "/api/factories/mine/draft/publish", "", nil)
	if w.Code != http.StatusUnprocessableEntity || !strings.Contains(w.Body.String(), `"problems"`) {
		t.Fatalf("publish invalid = %d %s", w.Code, w.Body)
	}

	// Fix it and publish.
	var cur VersionView
	a.data(a.do("GET", "/api/factories/mine/versions/draft", "", nil), http.StatusOK, &cur)
	fixed := "schemaVersion: \"0.2.0\"\nname: mine\nrepositories: []\nworkerDefaults: {model: m}\n"
	a.data(a.do("PUT", "/api/factories/mine/draft/files/factory.yaml", fixed,
		map[string]string{"If-Match": cur.ETags["factory.yaml"]}), http.StatusOK, nil)
	var pub VersionView
	a.data(a.do("POST", "/api/factories/mine/draft/publish", "", nil), http.StatusOK, &pub)
	if pub.Status != StatusPublished || pub.N != 1 {
		t.Fatalf("published = %+v", pub)
	}
	// Deleting a file starts the v2 draft from the published files.
	a.data(a.do("DELETE", path, "", nil), http.StatusOK, &saved)
	if saved.Version.N != 2 {
		t.Errorf("delete made draft v%d", saved.Version.N)
	}
	if w := a.do("DELETE", path, "", nil); w.Code != http.StatusNotFound {
		t.Errorf("delete missing = %d", w.Code)
	}
}

func TestAPIValidateReturnsGraph(t *testing.T) {
	a := newAPI(t)
	a.data(a.do("POST", "/api/factories", `{"name":"copy","from":"base"}`, nil), http.StatusCreated, nil)
	var val struct {
		Problems []Problem
		Graph    *Graph
	}
	a.data(a.do("POST", "/api/factories/copy/draft/validate", "", nil), http.StatusOK, &val)
	g := val.Graph
	if g == nil || len(val.Problems) != 0 {
		t.Fatalf("validate = %+v", val)
	}
	names := []string{}
	for _, s := range g.Stages {
		names = append(names, s.Scope+"/"+s.Name)
	}
	if !reflect.DeepEqual(names, []string{"/triage", "/work", "work/implement", "work/review"}) {
		t.Errorf("stages = %v", names)
	}
	want := GraphEdge{Scope: "", From: "triage", To: "work", When: "the request is actionable"}
	found := false
	for _, e := range g.Edges {
		e.Line = 0
		if e == want {
			found = true
		}
	}
	if !found {
		t.Errorf("edges = %+v", g.Edges)
	}
	if len(g.Gates) != 1 || g.Gates[0].Stage != "review" || g.Gates[0].Name != "approve" {
		t.Errorf("gates = %+v", g.Gates)
	}
	if !g.Stages[0].Inline || g.Stages[1].Inline || !g.Stages[1].Nested {
		t.Errorf("inline/nested = %+v", g.Stages)
	}
}

func multipartZip(t *testing.T, filename string, data []byte, name string) (string, string) {
	t.Helper()
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	if name != "" {
		mw.WriteField("name", name)
	}
	fw, _ := mw.CreateFormFile("file", filename)
	fw.Write(data)
	mw.Close()
	return buf.String(), mw.FormDataContentType()
}

func TestAPIImportExportRoundTrip(t *testing.T) {
	a := newAPI(t)
	w := a.do("GET", "/api/factories/base/versions/published/export", "", nil)
	if w.Code != http.StatusOK || w.Header().Get("Content-Type") != "application/zip" ||
		!strings.Contains(w.Header().Get("Content-Disposition"), "base-v1.zip") {
		t.Fatalf("export = %d %v", w.Code, w.Header())
	}
	exported := w.Body.Bytes()
	// Exports are deterministic.
	if again := a.do("GET", "/api/factories/base/versions/1/export", "", nil).Body.Bytes(); !bytes.Equal(again, exported) {
		t.Error("exporting twice gave different bytes")
	}

	body, ct := multipartZip(t, "My Copy.zip", exported, "")
	var imp struct {
		Factory Record
		Version VersionView
	}
	a.data(a.do("POST", "/api/factories/import", body, map[string]string{"Content-Type": ct}), http.StatusCreated, &imp)
	if imp.Factory.Name != "my-copy" || len(imp.Version.Problems) != 0 {
		t.Fatalf("import = %+v", imp)
	}
	orig, _ := a.h.Store.VersionN(mustGet(t, a.h.Store, "base").ID, 1)
	draft, _ := a.h.Store.Draft(imp.Factory.ID)
	if !reflect.DeepEqual(orig.Files, draft.Files) {
		t.Fatal("imported files differ from the exported ones")
	}
	for p := range orig.Files {
		if !bytes.Equal(orig.Files[p], draft.Files[p]) {
			t.Errorf("%s differs", p)
		}
	}
	// Re-export of the import is byte-equal to the original export.
	if re := a.do("GET", "/api/factories/my-copy/versions/draft/export", "", nil).Body.Bytes(); !bytes.Equal(re, exported) {
		t.Error("round trip export differs")
	}
}

func mustGet(t *testing.T, s *Store, name string) *Record {
	t.Helper()
	r, err := s.Get(name)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestAPIImportRejectsTraversalAndJunk(t *testing.T) {
	a := newAPI(t)
	mk := func(entries map[string]string) []byte {
		var buf bytes.Buffer
		zw := zip.NewWriter(&buf)
		for n, c := range entries {
			f, _ := zw.Create(n)
			f.Write([]byte(c))
		}
		zw.Close()
		return buf.Bytes()
	}
	for name, data := range map[string][]byte{
		"traversal":  mk(map[string]string{"factory.yaml": "x", "../evil.sh": "rm -rf /"}),
		"absolute":   mk(map[string]string{"factory.yaml": "x", "/etc/passwd": "x"}),
		"no factory": mk(map[string]string{"README.md": "x"}),
		"not a zip":  []byte("hello"),
	} {
		body, ct := multipartZip(t, "x.zip", data, name)
		w := a.do("POST", "/api/factories/import", body, map[string]string{"Content-Type": ct})
		if w.Code != http.StatusBadRequest {
			t.Errorf("%s: %d %s", name, w.Code, w.Body)
		}
	}
	// Oversized archives are refused before they are read.
	big := bytes.Repeat([]byte("a"), maxImportBytes+10)
	body, ct := multipartZip(t, "big.zip", big, "big")
	if w := a.do("POST", "/api/factories/import", body, map[string]string{"Content-Type": ct}); w.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("oversized = %d", w.Code)
	}
	// A file over the per-file limit inside a small archive is refused too.
	huge := mk(map[string]string{"factory.yaml": strings.Repeat("a", MaxFileBytes+1)})
	body, ct = multipartZip(t, "huge.zip", huge, "huge")
	if w := a.do("POST", "/api/factories/import", body, map[string]string{"Content-Type": ct}); w.Code != http.StatusBadRequest {
		t.Errorf("huge entry = %d %s", w.Code, w.Body)
	}
	if list, _ := a.h.Store.List(); len(list) != 1 {
		t.Errorf("failed imports left factories: %d", len(list))
	}
}
