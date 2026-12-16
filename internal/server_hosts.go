package internal

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
)

// HostService is the admin side of hosts: validation, credentials, and the
// registry cache. Credentials are stored through the credential store and are
// never part of any value this service returns.
type HostService struct {
	store *Store
	creds CredentialStore // nil: remote hosts cannot be added
	reg   *HostRegistry
	sched *HostScheduler
}

func NewHostService(store *Store, creds CredentialStore, reg *HostRegistry, sched *HostScheduler) *HostService {
	return &HostService{store: store, creds: creds, reg: reg, sched: sched}
}

// HostView is the API shape of a host. It has no credential field: only
// whether one is stored.
type HostView struct {
	Host
	HasCredential bool `json:"has_credential"`
	Used          int  `json:"used"`
	Free          *int `json:"free"` // nil = unlimited
}

func (hs *HostService) view(h *Host, load map[string]int) HostView {
	v := HostView{Host: *h, Used: load[h.ID]}
	if h.Capacity > 0 {
		f := h.Capacity - v.Used
		if f < 0 {
			f = 0
		}
		v.Free = &f
	}
	if h.Kind != HostKindLocal && hs.creds != nil {
		if c, err := hs.creds.GetCredential(HostCredentialService(h.ID)); err == nil && c != nil {
			v.HasCredential = true
		}
	}
	return v
}

// hostWrite is the body of POST and PATCH /api/hosts.
type hostWrite struct {
	Name       *string           `json:"name"`
	Kind       *string           `json:"kind"`
	Endpoint   *string           `json:"endpoint"`
	Labels     map[string]string `json:"labels"`
	Capacity   *int              `json:"capacity"`
	Status     *string           `json:"status"`
	Options    *HostOptions      `json:"options"`
	Credential *HostCredentials  `json:"credential"`
}

func (hs *HostService) List() ([]HostView, error) {
	hosts, err := hs.store.ListHosts()
	if err != nil {
		return nil, err
	}
	load, err := hs.store.HostLoad()
	if err != nil {
		return nil, err
	}
	out := make([]HostView, 0, len(hosts))
	for _, h := range hosts {
		out = append(out, hs.view(h, load))
	}
	return out, nil
}

func (hs *HostService) Get(id string) (*HostView, error) {
	h, err := hs.store.GetHost(id)
	if err != nil || h == nil {
		return nil, err
	}
	load, _ := hs.store.HostLoad()
	v := hs.view(h, load)
	return &v, nil
}

func (hs *HostService) Create(w hostWrite) (*HostView, error) {
	h := &Host{ID: uuid.New().String()[:8], Status: HostActive, Labels: map[string]string{}, CreatedAt: now()}
	if w.Name != nil {
		h.Name = *w.Name
	}
	if w.Kind != nil {
		h.Kind = *w.Kind
	}
	if h.Kind == HostKindLocal {
		return nil, errors.New("invalid host: the local host already exists")
	}
	if w.Endpoint != nil {
		h.Endpoint = strings.TrimSpace(*w.Endpoint)
	}
	if w.Labels != nil {
		h.Labels = w.Labels
	}
	if w.Capacity != nil {
		h.Capacity = *w.Capacity
	}
	if w.Status != nil {
		h.Status = *w.Status
	}
	if w.Options != nil {
		h.Options = *w.Options
	}
	if h.Status == HostOffline {
		return nil, errors.New("invalid host: status offline is set by the health check")
	}
	if err := ValidateHost(h); err != nil {
		return nil, err
	}
	if w.Credential == nil {
		return nil, errors.New("invalid host: credential is required")
	}
	if hs.creds == nil {
		return nil, errCredStoreUnavailable
	}
	if err := w.Credential.Validate(h.Kind); err != nil {
		return nil, err
	}
	if err := hs.store.CreateHost(h); err != nil {
		return nil, err
	}
	if err := SaveHostCredentials(hs.creds, h.ID, w.Credential); err != nil {
		hs.store.DeleteHost(h.ID)
		return nil, errors.New("storing the host credential failed")
	}
	return hs.Get(h.ID)
}

func (hs *HostService) Update(id string, w hostWrite) (*HostView, error) {
	h, err := hs.store.GetHost(id)
	if err != nil {
		return nil, err
	}
	if h == nil {
		return nil, ErrHostNotFound
	}
	if w.Kind != nil && *w.Kind != h.Kind {
		return nil, errors.New("invalid host: kind cannot change")
	}
	if w.Name != nil {
		h.Name = *w.Name
	}
	if w.Endpoint != nil {
		if h.Kind == HostKindLocal {
			return nil, errors.New("invalid host: the local host has no endpoint")
		}
		h.Endpoint = strings.TrimSpace(*w.Endpoint)
	}
	if w.Labels != nil {
		h.Labels = w.Labels
	}
	if w.Capacity != nil {
		h.Capacity = *w.Capacity
	}
	if w.Status != nil {
		if *w.Status == HostOffline {
			return nil, errors.New("invalid host: status offline is set by the health check")
		}
		h.Status = *w.Status
	}
	if w.Options != nil {
		h.Options = *w.Options
	}
	if h.Kind == HostKindLocal && w.Status != nil && *w.Status != HostActive {
		return nil, errors.New("invalid host: the local host stays active")
	}
	if err := ValidateHost(h); err != nil {
		return nil, err
	}
	if w.Credential != nil {
		if hs.creds == nil {
			return nil, errCredStoreUnavailable
		}
		if err := w.Credential.Validate(h.Kind); err != nil {
			return nil, err
		}
		if err := SaveHostCredentials(hs.creds, h.ID, w.Credential); err != nil {
			return nil, errors.New("storing the host credential failed")
		}
	}
	if err := hs.store.UpdateHost(h); err != nil {
		return nil, err
	}
	hs.reg.Invalidate(h.ID)
	return hs.Get(h.ID)
}

// ErrHostInUse is returned when deleting a host that still runs executions.
var ErrHostInUse = errors.New("host still has running or queued executions; set it to draining and wait")

var errCredStoreUnavailable = errors.New("credential store unavailable: set CREDENTIAL_MASTER_KEY to manage remote hosts")

func (hs *HostService) Delete(id string) error {
	h, err := hs.store.GetHost(id)
	if err != nil {
		return err
	}
	if h == nil {
		return ErrHostNotFound
	}
	if h.Kind == HostKindLocal {
		return errors.New("the local host cannot be deleted")
	}
	if load, _ := hs.store.HostLoad(); load[id] > 0 {
		return ErrHostInUse
	}
	if hs.creds != nil {
		hs.creds.DeleteCredential(HostCredentialService(id))
	}
	hs.reg.Invalidate(id)
	// Finished executions keep their host_id as history; the row they point to
	// is gone, so recovery of those falls back to local (nothing to recover).
	return hs.store.DeleteHost(id)
}

// QueueItem is one execution waiting for a host.
type QueueItem struct {
	ExecutionID     string            `json:"execution_id"`
	TemplateID      string            `json:"template_id"`
	WorkstreamID    string            `json:"workstream_id,omitempty"`
	WorkstreamTitle string            `json:"workstream_title,omitempty"`
	Labels          map[string]string `json:"labels,omitempty"`
	CreatedAt       time.Time         `json:"created_at"`
	Reason          string            `json:"reason"`
}

// QueueView is the global queue: executions waiting without a host, and the limits.
type QueueView struct {
	Items       []QueueItem `json:"items"`
	GlobalLimit int         `json:"global_limit"`
	InUse       int         `json:"in_use"`
}

func (hs *HostService) Queue() (*QueueView, error) {
	execs, err := hs.store.GetByState(StateQueued, "COALESCE(host_id,'') = ''")
	if err != nil {
		return nil, err
	}
	load, err := hs.store.HostLoad()
	if err != nil {
		return nil, err
	}
	q := &QueueView{Items: []QueueItem{}, GlobalLimit: hs.sched.GlobalLimit()}
	for _, n := range load {
		q.InUse += n
	}
	for _, ex := range execs {
		it := QueueItem{ExecutionID: ex.ID, TemplateID: ex.TemplateID, CreatedAt: ex.CreatedAt, Labels: hs.store.ExecutionHostLabels(ex.ID)}
		it.WorkstreamID = hs.store.ExecutionWorkstreamID(ex.ID)
		if it.WorkstreamID != "" {
			if ws, _ := hs.store.GetWorkstream(it.WorkstreamID); ws != nil {
				it.WorkstreamTitle = ws.Title
			}
		}
		if _, active, cap, isWorker := hs.store.WorkerSlots(ex.ID, nil); isWorker && active >= cap {
			it.Reason = "workstream worker cap reached (" + strconv.Itoa(active) + "/" + strconv.Itoa(cap) + ")"
		} else {
			it.Reason = hs.sched.WaitReasonFor(it.Labels, false, it.WorkstreamID != "")
		}
		q.Items = append(q.Items, it)
	}
	return q, nil
}

// ---- routes ----

// SetHosts enables /api/hosts. Call before the first request.
func (s *Server) SetHosts(hs *HostService) { s.hosts = hs }

func (s *Server) registerHostRoutes() {
	s.mux.HandleFunc("/api/hosts", s.requireAdmin(s.handleHosts))
	s.mux.HandleFunc("/api/hosts/", s.requireAdmin(s.handleHosts))
}

func (s *Server) handleHosts(w http.ResponseWriter, r *http.Request) {
	// Second guard, as for the PR page: never from a sandbox, even a stolen cookie.
	if !s.humanOnly(w, r) {
		return
	}
	if s.hosts == nil {
		writeJSONError(w, "hosts are not enabled", http.StatusServiceUnavailable)
		return
	}
	rest := strings.Trim(strings.TrimPrefix(r.URL.Path, "/api/hosts"), "/")
	parts := strings.Split(rest, "/")
	switch {
	case rest == "":
		s.hostsCollection(w, r)
	case rest == "queue" && r.Method == http.MethodGet:
		q, err := s.hosts.Queue()
		if err != nil {
			log.Printf("hosts: queue: %v", err)
			writeJSONError(w, "Internal error", http.StatusInternalServerError)
			return
		}
		writeJSON(w, http.StatusOK, q)
	case rest == "limits":
		s.hostLimits(w, r)
	case len(parts) == 1:
		s.hostItem(w, r, parts[0])
	case len(parts) == 2 && parts[1] == "test" && r.Method == http.MethodPost:
		s.hostTest(w, r, parts[0])
	default:
		writeJSONError(w, "not found", http.StatusNotFound)
	}
}

func readHostBody(w http.ResponseWriter, r *http.Request) (hostWrite, bool) {
	var body hostWrite
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 256<<10))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&body); err != nil {
		writeJSONError(w, "invalid body", http.StatusBadRequest)
		return body, false
	}
	return body, true
}

func hostError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, ErrHostNotFound):
		writeJSONError(w, "host not found", http.StatusNotFound)
	case errors.Is(err, ErrHostInUse):
		writeJSONError(w, err.Error(), http.StatusConflict)
	case errors.Is(err, errCredStoreUnavailable):
		writeJSONError(w, err.Error(), http.StatusServiceUnavailable)
	case errors.Is(err, ErrInvalidHost) || strings.HasPrefix(err.Error(), "invalid host") || strings.Contains(err.Error(), "cannot be deleted"):
		writeJSONError(w, err.Error(), http.StatusBadRequest)
	default:
		log.Printf("hosts: %v", err)
		writeJSONError(w, "Internal error", http.StatusInternalServerError)
	}
}

func (s *Server) hostsCollection(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		list, err := s.hosts.List()
		if err != nil {
			hostError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, list)
	case http.MethodPost:
		body, ok := readHostBody(w, r)
		if !ok {
			return
		}
		v, err := s.hosts.Create(body)
		if err != nil {
			hostError(w, err)
			return
		}
		writeJSON(w, http.StatusCreated, v)
	default:
		writeJSONError(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (s *Server) hostItem(w http.ResponseWriter, r *http.Request, id string) {
	switch r.Method {
	case http.MethodGet:
		v, err := s.hosts.Get(id)
		if err != nil {
			hostError(w, err)
			return
		}
		if v == nil {
			hostError(w, ErrHostNotFound)
			return
		}
		writeJSON(w, http.StatusOK, v)
	case http.MethodPatch:
		body, ok := readHostBody(w, r)
		if !ok {
			return
		}
		v, err := s.hosts.Update(id, body)
		if err != nil {
			hostError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, v)
	case http.MethodDelete:
		if err := s.hosts.Delete(id); err != nil {
			hostError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
	default:
		writeJSONError(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (s *Server) hostLimits(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		writeJSON(w, http.StatusOK, map[string]int{"global_limit": s.hosts.sched.GlobalLimit()})
	case http.MethodPut:
		var body struct {
			GlobalLimit int `json:"global_limit"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&body); err != nil || body.GlobalLimit < 0 {
			writeJSONError(w, "global_limit must be a non-negative number (0 = unlimited)", http.StatusBadRequest)
			return
		}
		if err := s.store.SetHostSetting(settingGlobalLimit, strconv.Itoa(body.GlobalLimit)); err != nil {
			hostError(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]int{"global_limit": body.GlobalLimit})
	default:
		writeJSONError(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

// hostTest checks the daemon answers. The error text is generic on purpose:
// connection errors can name credentials' paths or key fingerprints.
func (s *Server) hostTest(w http.ResponseWriter, r *http.Request, id string) {
	h, err := s.store.GetHost(id)
	if err != nil || h == nil {
		hostError(w, ErrHostNotFound)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 15*time.Second)
	defer cancel()
	if err := s.hosts.reg.Ping(ctx, id); err != nil {
		log.Printf("hosts: test %s: %v", h.Name, err)
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "error": "the host did not answer; see the orchestrator log"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}
