package internal

import (
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"
)

func (s *Server) registerWorkstreamRoutes() {
	s.registerSPARoutes()
	s.mux.HandleFunc("/api/workstreams", s.requireAuth(s.handleWorkstreams))
	s.mux.HandleFunc("/api/workstreams/", s.requireAuth(s.handleWorkstreams))
}

// SetWorkstreams replaces the workstream manager (main wires the one it also
// gives to the sandbox manager).
func (s *Server) SetWorkstreams(w *WorkstreamManager) { s.workstreams = w }

type createWorkstreamRequest struct {
	Title   string `json:"title"`
	RepoURL string `json:"repo_url"`
	Goal    string `json:"goal"`
}

func (s *Server) handleWorkstreams(w http.ResponseWriter, r *http.Request) {
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/") // api workstreams [id [sub]]
	switch {
	case len(parts) == 2:
		switch r.Method {
		case http.MethodPost:
			s.handleCreateWorkstream(w, r)
		case http.MethodGet:
			list, err := s.workstreams.List(userFrom(r))
			if err != nil {
				log.Printf("list workstreams: %v", err)
				writeJSONError(w, "Internal error", http.StatusInternalServerError)
				return
			}
			writeJSON(w, http.StatusOK, list)
		default:
			writeJSONError(w, "Method not allowed", http.StatusMethodNotAllowed)
		}
	case len(parts) == 3 && r.Method == http.MethodGet:
		if ws, ok := s.loadWorkstream(w, r, parts[2]); ok {
			writeJSON(w, http.StatusOK, ws)
		}
	case len(parts) == 4 && r.Method == http.MethodGet && parts[3] == "tasks":
		ws, ok := s.loadWorkstream(w, r, parts[2])
		if !ok {
			return
		}
		tasks, err := s.workstreams.ListTasks(ws.ID)
		if err != nil {
			log.Printf("list tasks %s: %v", ws.ID, err)
			writeJSONError(w, "Internal error", http.StatusInternalServerError)
			return
		}
		writeJSON(w, http.StatusOK, tasks)
	case len(parts) == 4 && r.Method == http.MethodGet && parts[3] == "waiting":
		ws, ok := s.loadWorkstream(w, r, parts[2])
		if !ok {
			return
		}
		waiting, err := s.workstreams.Waiting(ws.ID)
		if err != nil {
			log.Printf("waiting %s: %v", ws.ID, err)
			writeJSONError(w, "Internal error", http.StatusInternalServerError)
			return
		}
		writeJSON(w, http.StatusOK, waiting)
	case len(parts) == 4 && r.Method == http.MethodGet && parts[3] == "events":
		if ws, ok := s.loadWorkstream(w, r, parts[2]); ok {
			s.handleWorkstreamEvents(w, r, ws)
		}
	case len(parts) >= 2 && len(parts) <= 4:
		writeJSONError(w, "Method not allowed", http.StatusMethodNotAllowed)
	default:
		http.NotFound(w, r)
	}
}

func (s *Server) handleCreateWorkstream(w http.ResponseWriter, r *http.Request) {
	var req createWorkstreamRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		writeJSONError(w, "Invalid request body", http.StatusBadRequest)
		return
	}
	ws, err := s.workstreams.CreateWorkstream(userFrom(r).ID, req.Title, req.RepoURL, req.Goal)
	if errors.Is(err, ErrInvalidWorkstream) {
		writeJSONError(w, "title is required", http.StatusBadRequest)
		return
	}
	if err != nil {
		log.Printf("create workstream: %v", err)
		writeJSONError(w, "Internal error", http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusCreated, ws)
}

// loadWorkstream fetches a workstream the caller may access (404 otherwise).
func (s *Server) loadWorkstream(w http.ResponseWriter, r *http.Request, id string) (*Workstream, bool) {
	ws, err := s.workstreams.Get(userFrom(r), id)
	if errors.Is(err, ErrWorkstreamNotFound) {
		writeJSONError(w, "Workstream not found", http.StatusNotFound)
		return nil, false
	}
	if err != nil {
		log.Printf("get workstream %s: %v", id, err)
		writeJSONError(w, "Internal error", http.StatusInternalServerError)
		return nil, false
	}
	return ws, true
}

// handleWorkstreamEvents streams {kind, id} change notifications; clients
// refetch the matching resource.
func (s *Server) handleWorkstreamEvents(w http.ResponseWriter, r *http.Request, ws *Workstream) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "Streaming not supported", http.StatusInternalServerError)
		return
	}
	ch := s.workstreams.Subscribe(ws.ID)
	defer s.workstreams.Unsubscribe(ws.ID, ch)

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	fmt.Fprint(w, "event: ready\ndata: {}\n\n")
	flusher.Flush()

	for {
		select {
		case <-r.Context().Done():
			return
		case c := <-ch:
			data, _ := json.Marshal(c)
			fmt.Fprintf(w, "event: change\ndata: %s\n\n", data)
			flusher.Flush()
		}
	}
}
