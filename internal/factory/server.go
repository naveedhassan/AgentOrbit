package factory

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"path"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Handler serves the factory editor API under /api/factories. The caller
// wraps it with authentication; User returns the signed-in user's id for
// created_by. Responses use the app's {ok, data} / {ok, error} envelope.
//
//	GET    /api/factories?all=1                    list every factory (the wizard's published-only list is served by the caller)
//	POST   /api/factories                          {name, from?}: new (starter files) or duplicate
//	GET    /api/factories/{id}                     record + published and draft version numbers
//	GET    /api/factories/{id}/versions/{v}        v = n | draft | published: {files, etags, problems, graph, status}
//	PUT    /api/factories/{id}/draft/files/{path}  body = content; If-Match: etag or If-None-Match: * (409 on conflict)
//	DELETE /api/factories/{id}/draft/files/{path}  If-Match optional
//	POST   /api/factories/{id}/draft/validate      {problems, graph}
//	POST   /api/factories/{id}/draft/publish       422 with problems when invalid
//	POST   /api/factories/import                   multipart "file" (zip), optional "name": new factory (draft)
//	GET    /api/factories/{id}/versions/{v}/export zip
//
// Write routes on built-in factories answer 403 "duplicate to edit".
type Handler struct {
	Store *Store
	User  func(*http.Request) string
	// UnknownConnectors returns the names that are not in the connectors
	// catalog, which this package can't see (nil: none are reported).
	UnknownConnectors func(ctx context.Context, names []string) []string
}

const maxImportBytes = MaxTreeBytes + 1<<20

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	rest := strings.Trim(strings.TrimPrefix(r.URL.Path, "/api/factories"), "/")
	var parts []string
	if rest != "" {
		parts = strings.SplitN(rest, "/", 5)
	}
	// Writes to a built-in are refused before any other check.
	if len(parts) >= 2 && parts[1] == "draft" && r.Method != http.MethodGet {
		if rec, err := h.Store.Get(parts[0]); err == nil && rec.BuiltIn {
			storeError(w, ErrBuiltIn)
			return
		}
	}
	switch {
	case len(parts) == 0 && r.Method == http.MethodGet:
		h.list(w)
	case len(parts) == 0 && r.Method == http.MethodPost:
		h.create(w, r)
	case len(parts) == 1 && parts[0] == "import" && r.Method == http.MethodPost:
		h.importZip(w, r)
	case len(parts) == 1 && r.Method == http.MethodGet:
		h.get(w, parts[0])
	case len(parts) == 3 && parts[1] == "versions" && r.Method == http.MethodGet:
		h.version(w, r, parts[0], parts[2])
	case len(parts) == 4 && parts[1] == "versions" && parts[3] == "export" && r.Method == http.MethodGet:
		h.export(w, parts[0], parts[2])
	case len(parts) == 3 && parts[1] == "draft" && parts[2] == "validate" && r.Method == http.MethodPost:
		h.validate(w, r, parts[0])
	case len(parts) == 3 && parts[1] == "draft" && parts[2] == "publish" && r.Method == http.MethodPost:
		h.publish(w, r, parts[0])
	case len(parts) == 5 && parts[1] == "draft" && parts[2] == "files":
		h.file(w, r, parts[0], parts[3]+"/"+parts[4])
	case len(parts) == 4 && parts[1] == "draft" && parts[2] == "files":
		h.file(w, r, parts[0], parts[3])
	default:
		writeError(w, "Not found", http.StatusNotFound)
	}
}

func writeData(w http.ResponseWriter, status int, data any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(map[string]any{"ok": true, "data": data})
}

func writeError(w http.ResponseWriter, msg string, status int) {
	writeErrorWith(w, msg, status, nil)
}

func writeErrorWith(w http.ResponseWriter, msg string, status int, extra map[string]any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	body := map[string]any{"ok": false, "error": msg}
	for k, v := range extra {
		body[k] = v
	}
	json.NewEncoder(w).Encode(body)
}

// storeError maps store errors to HTTP statuses.
func storeError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, ErrBuiltIn):
		writeError(w, "Built-in factories are read-only: duplicate to edit", http.StatusForbidden)
	case errors.Is(err, ErrNotFound):
		writeError(w, "Factory not found", http.StatusNotFound)
	case errors.Is(err, ErrNoDraft):
		writeError(w, "This factory has no draft", http.StatusNotFound)
	case errors.Is(err, ErrNameTaken):
		writeError(w, err.Error(), http.StatusConflict)
	case errors.Is(err, ErrConflict):
		writeError(w, err.Error(), http.StatusConflict)
	case errors.Is(err, ErrInvalidName), errors.Is(err, ErrBadPath):
		writeError(w, err.Error(), http.StatusBadRequest)
	default:
		log.Printf("factories: %v", err)
		writeError(w, "Internal error", http.StatusInternalServerError)
	}
}

// ListItem is one row of the editor's factory list.
type ListItem struct {
	Record
	Title          string `json:"title"`
	PublishedN     int    `json:"published_n"`      // 0 when never published
	DraftN         int    `json:"draft_n"`          // 0 when there is no draft
	DraftProblems  int    `json:"draft_problems"`   //
	DraftVersionID string `json:"draft_version_id"` //
}

func (h *Handler) list(w http.ResponseWriter) {
	recs, err := h.Store.List()
	if err != nil {
		storeError(w, err)
		return
	}
	out := make([]ListItem, 0, len(recs))
	for _, rec := range recs {
		it := ListItem{Record: *rec, Title: rec.Name}
		if rec.PublishedVersionID != "" {
			if v, err := h.Store.GetVersion(rec.PublishedVersionID); err == nil {
				it.PublishedN = v.N
				if f, _ := Parse(v.Files); f != nil && f.Name != "" {
					it.Title = f.Name
				}
			}
		}
		if d, err := h.Store.Draft(rec.ID); err == nil {
			it.DraftN, it.DraftProblems, it.DraftVersionID = d.N, len(d.Problems), d.ID
		}
		out = append(out, it)
	}
	writeData(w, http.StatusOK, out)
}

// NewFactoryFiles is the starting tree of a factory created from scratch.
func NewFactoryFiles(name string) map[string][]byte {
	return map[string][]byte{
		"factory.yaml": []byte(fmt.Sprintf(`schemaVersion: "0.2.0"
name: %q
description: ""
repositories: []
workerDefaults:
  model: openrouter/deepseek/deepseek-v4-flash
x-agentorbit:
  autonomy: medium
  workerCap: 2
`, name)),
		"workers/lead/worker.md":   []byte("---\nworkerRole: foreman\ndescription: Plans the work and starts workers.\n---\nYou lead this factory's work. Split the goal into tasks and start a worker for each.\n"),
		"workers/worker/worker.md": []byte("---\ndescription: Does one task.\n---\nYou do one task from the lead's brief.\n"),
	}
}

func (h *Handler) create(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name string `json:"name"`
		From string `json:"from"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&req); err != nil {
		writeError(w, "Invalid request body", http.StatusBadRequest)
		return
	}
	var rec *Record
	var v *Version
	var err error
	if req.From != "" {
		rec, v, err = h.Store.Duplicate(req.From, req.Name, h.User(r))
	} else {
		rec, err = h.Store.Create(req.Name, h.User(r), false)
		if err == nil {
			v, err = h.Store.SaveDraft(rec.ID, NewFactoryFiles(req.Name))
		}
	}
	if err != nil {
		storeError(w, err)
		return
	}
	writeData(w, http.StatusCreated, map[string]any{"factory": rec, "version": h.versionView(r.Context(), v)})
}

func (h *Handler) get(w http.ResponseWriter, id string) {
	rec, err := h.Store.Get(id)
	if err != nil {
		storeError(w, err)
		return
	}
	out := map[string]any{"factory": rec, "published_n": 0, "draft_n": 0}
	if rec.PublishedVersionID != "" {
		if v, err := h.Store.GetVersion(rec.PublishedVersionID); err == nil {
			out["published_n"] = v.N
		}
	}
	if d, err := h.Store.Draft(rec.ID); err == nil {
		out["draft_n"] = d.N
	}
	writeData(w, http.StatusOK, out)
}

// VersionView is a version as the editor sees it.
type VersionView struct {
	ID       string            `json:"id"`
	N        int               `json:"n"`
	Status   string            `json:"status"`
	Files    map[string]string `json:"files"`
	ETags    map[string]string `json:"etags"`
	Problems []Problem         `json:"problems"`
	Graph    *Graph            `json:"graph"`
	// BuiltIn says the factory is read-only (duplicate to edit), so an
	// editor showing this version needs nothing else to know it.
	BuiltIn bool `json:"built_in"`
	// Connectors are the catalog MCP servers the factory uses
	// (x-agentorbit.connectors plus remote mcpServers names), sorted by name;
	// UnknownConnectors those of them not in the catalog; LegacyMCPWarnings
	// explain the remote mcpServers entries whose url and headers are unused.
	// All empty when factory.yaml can't be read.
	Connectors        []Need   `json:"connectors"`
	UnknownConnectors []string `json:"unknown_connectors"`
	LegacyMCPWarnings []string `json:"legacy_mcp_warnings"`
}

func (h *Handler) versionView(ctx context.Context, v *Version) VersionView {
	vv := VersionView{ID: v.ID, N: v.N, Status: v.Status, Files: map[string]string{}, ETags: map[string]string{},
		Connectors: []Need{}, UnknownConnectors: []string{}, LegacyMCPWarnings: []string{}}
	for p, b := range v.Files {
		vv.Files[p] = string(b)
		vv.ETags[p] = ETag(b)
	}
	f, problems := Parse(v.Files)
	if problems == nil {
		problems = []Problem{}
	}
	vv.Problems, vv.Graph = problems, BlueprintGraph(f)
	if f != nil {
		vv.Connectors, vv.LegacyMCPWarnings = f.ConnectorNeeds(), f.LegacyMCPWarnings()
		if h.UnknownConnectors != nil {
			names := make([]string, len(vv.Connectors))
			for i, n := range vv.Connectors {
				names[i] = n.Name
			}
			if u := h.UnknownConnectors(ctx, names); u != nil {
				vv.UnknownConnectors = u
			}
		}
	}
	return vv
}

// resolveVersion maps "draft", "published" or a version number to a version.
func (h *Handler) resolveVersion(id, which string) (*Version, error) {
	rec, err := h.Store.Get(id)
	if err != nil {
		return nil, err
	}
	switch which {
	case "draft":
		return h.Store.Draft(rec.ID)
	case "published":
		if rec.PublishedVersionID == "" {
			return nil, ErrNotFound
		}
		return h.Store.GetVersion(rec.PublishedVersionID)
	case "current":
		return h.Store.DraftOrPublished(rec.ID)
	}
	n, err := strconv.Atoi(which)
	if err != nil {
		return nil, ErrNotFound
	}
	return h.Store.VersionN(rec.ID, n)
}

func (h *Handler) version(w http.ResponseWriter, r *http.Request, id, which string) {
	v, err := h.resolveVersion(id, which)
	if err != nil {
		storeError(w, err)
		return
	}
	vv := h.versionView(r.Context(), v)
	if rec, err := h.Store.Get(v.FactoryID); err == nil && rec != nil {
		vv.BuiltIn = rec.BuiltIn
	}
	writeData(w, http.StatusOK, vv)
}

func (h *Handler) file(w http.ResponseWriter, r *http.Request, id, filePath string) {
	pc := Precondition{IfMatch: strings.Trim(r.Header.Get("If-Match"), `"`), Create: r.Header.Get("If-None-Match") == "*"}
	var v *Version
	var err error
	switch r.Method {
	case http.MethodPut:
		if pc.IfMatch == "" && !pc.Create {
			writeError(w, "If-Match (to replace) or If-None-Match: * (to create) is required", http.StatusPreconditionRequired)
			return
		}
		body, rerr := io.ReadAll(http.MaxBytesReader(w, r.Body, MaxFileBytes+1))
		if rerr != nil || len(body) > MaxFileBytes {
			writeError(w, fmt.Sprintf("File too large (limit %d bytes)", MaxFileBytes), http.StatusRequestEntityTooLarge)
			return
		}
		v, err = h.Store.SaveFileIf(id, filePath, body, pc)
		if err == nil {
			w.Header().Set("ETag", ETag(body))
		}
	case http.MethodDelete:
		v, err = h.Store.DeleteFileIf(id, filePath, pc)
	default:
		writeError(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if err != nil {
		storeError(w, err)
		return
	}
	vv := h.versionView(r.Context(), v)
	writeData(w, http.StatusOK, map[string]any{"path": filePath, "etag": vv.ETags[filePath], "version": vv})
}

func (h *Handler) validate(w http.ResponseWriter, r *http.Request, id string) {
	v, err := h.resolveVersion(id, "current")
	if err != nil {
		storeError(w, err)
		return
	}
	vv := h.versionView(r.Context(), v)
	writeData(w, http.StatusOK, map[string]any{"problems": vv.Problems, "graph": vv.Graph})
}

func (h *Handler) publish(w http.ResponseWriter, r *http.Request, id string) {
	v, err := h.Store.Publish(id)
	if errors.Is(err, ErrInvalid) {
		writeErrorWith(w, fmt.Sprintf("The draft has %d problems; fix them before publishing", len(v.Problems)),
			http.StatusUnprocessableEntity, map[string]any{"problems": v.Problems})
		return
	}
	if err != nil {
		storeError(w, err)
		return
	}
	writeData(w, http.StatusOK, h.versionView(r.Context(), v))
}

var reNameUnsafe = regexp.MustCompile(`[^A-Za-z0-9_-]+`)

// slug turns a file or factory name into a factory name.
func slug(s string) string {
	s = strings.Trim(reNameUnsafe.ReplaceAllString(strings.TrimSpace(s), "-"), "-")
	if len(s) > 64 {
		s = s[:64]
	}
	return strings.ToLower(s)
}

func (h *Handler) importZip(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxImportBytes)
	if err := r.ParseMultipartForm(maxImportBytes); err != nil {
		writeError(w, fmt.Sprintf("Upload a zip of at most %d bytes as the file field", MaxTreeBytes), http.StatusRequestEntityTooLarge)
		return
	}
	defer r.MultipartForm.RemoveAll()
	f, hdr, err := r.FormFile("file")
	if err != nil {
		writeError(w, "file is required", http.StatusBadRequest)
		return
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxImportBytes+1))
	if err != nil || len(data) > maxImportBytes {
		writeError(w, "Archive too large", http.StatusRequestEntityTooLarge)
		return
	}
	files, err := ReadZip(data)
	if err != nil {
		writeError(w, "Invalid factory zip: "+err.Error(), http.StatusBadRequest)
		return
	}
	if _, ok := files["factory.yaml"]; !ok {
		writeError(w, "Invalid factory zip: factory.yaml not found at the root", http.StatusBadRequest)
		return
	}
	name := slug(r.FormValue("name"))
	if name == "" {
		name = slug(strings.TrimSuffix(path.Base(hdr.Filename), path.Ext(hdr.Filename)))
	}
	rec, err := h.Store.Create(name, h.User(r), false)
	if err != nil {
		storeError(w, err)
		return
	}
	v, err := h.Store.SaveDraft(rec.ID, files)
	if err != nil {
		storeError(w, err)
		return
	}
	writeData(w, http.StatusCreated, map[string]any{"factory": rec, "version": h.versionView(r.Context(), v)})
}

// zipEpoch is the fixed modification time of exported entries, so the same
// version always exports to the same bytes.
var zipEpoch = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

// WriteZip writes files as a zip with sorted, fixed-time entries.
func WriteZip(out io.Writer, files map[string][]byte) error {
	zw := zip.NewWriter(out)
	names := make([]string, 0, len(files))
	for n := range files {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		fw, err := zw.CreateHeader(&zip.FileHeader{Name: n, Method: zip.Deflate, Modified: zipEpoch})
		if err != nil {
			return err
		}
		if _, err := fw.Write(files[n]); err != nil {
			return err
		}
	}
	return zw.Close()
}

func (h *Handler) export(w http.ResponseWriter, id, which string) {
	rec, err := h.Store.Get(id)
	if err != nil {
		storeError(w, err)
		return
	}
	v, err := h.resolveVersion(rec.ID, which)
	if err != nil {
		storeError(w, err)
		return
	}
	var buf bytes.Buffer
	if err := WriteZip(&buf, v.Files); err != nil {
		storeError(w, err)
		return
	}
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="%s-v%d.zip"`, rec.Name, v.N))
	w.Write(buf.Bytes())
}
