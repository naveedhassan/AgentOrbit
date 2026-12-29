package internal

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"

	"github.com/google/uuid"
	"golang.org/x/crypto/bcrypt"
)

const (
	maxPasswordBytes = 72 // bcrypt ignores input beyond 72 bytes
	minPasswordLen   = 8
)

type ctxKey string

const userCtxKey ctxKey = "user"

// userFrom returns the authenticated user that requireAuth stored on r.
func userFrom(r *http.Request) *User {
	u, _ := r.Context().Value(userCtxKey).(*User)
	return u
}

func HashPassword(pw string) (string, error) {
	if len(pw) < minPasswordLen {
		return "", fmt.Errorf("password must be at least %d characters", minPasswordLen)
	}
	if len(pw) > maxPasswordBytes {
		return "", fmt.Errorf("password must be at most %d bytes", maxPasswordBytes)
	}
	h, err := bcrypt.GenerateFromPassword([]byte(pw), bcrypt.DefaultCost)
	return string(h), err
}

// dummyHash lets a login for an unknown username cost the same as a wrong
// password, so response time does not reveal which usernames exist.
var dummyHash, _ = bcrypt.GenerateFromPassword([]byte("agentorbit-dummy"), bcrypt.DefaultCost)

// Authenticate checks a username and password and returns the account, or nil.
func (s *Store) Authenticate(username, password string) (*User, error) {
	u, hash, err := s.GetUserByUsername(username)
	if err != nil {
		return nil, err
	}
	if u == nil || hash == "" {
		bcrypt.CompareHashAndPassword(dummyHash, []byte(password))
		return nil, nil
	}
	if bcrypt.CompareHashAndPassword([]byte(hash), []byte(password)) != nil {
		return nil, nil
	}
	return u, nil
}

// CreateLocalAccount validates and creates an account with a hashed password.
func (s *Store) CreateLocalAccount(username, password string, isAdmin bool) (*User, error) {
	username = strings.TrimSpace(username)
	if username == "" || len(username) > 64 {
		return nil, fmt.Errorf("username must be 1-64 characters")
	}
	hash, err := HashPassword(password)
	if err != nil {
		return nil, err
	}
	id := uuid.New().String()
	if err := s.CreateAccount(id, username, hash, isAdmin); err != nil {
		return nil, err
	}
	return &User{ID: id, Username: username, IsAdmin: isAdmin, CreatedAt: now()}, nil
}

// EnsureBootstrapAdmin creates the first account from ADMIN_USERNAME /
// ADMIN_PASSWORD when that username does not exist yet. An existing account is
// never modified, so changing the env var later does not reset a password.
func EnsureBootstrapAdmin(store *Store, cfg *Config) error {
	u, _, err := store.GetUserByUsername(cfg.AdminUsername)
	if err != nil {
		return err
	}
	if u != nil {
		return nil
	}
	if _, err := store.CreateLocalAccount(cfg.AdminUsername, cfg.AdminPassword, true); err != nil {
		return fmt.Errorf("bootstrap admin: %w", err)
	}
	log.Printf("created bootstrap admin account %q", cfg.AdminUsername)
	return nil
}

func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case "GET":
		s.renderTemplate(w, "login", nil)
	case "POST":
		if err := r.ParseForm(); err != nil {
			http.Error(w, "Bad request", http.StatusBadRequest)
			return
		}
		user, err := s.store.Authenticate(strings.TrimSpace(r.FormValue("username")), r.FormValue("password"))
		if err != nil {
			log.Printf("login: %v", err)
			http.Error(w, "Internal error", http.StatusInternalServerError)
			return
		}
		if user == nil {
			http.Error(w, "Invalid username or password", http.StatusUnauthorized)
			return
		}

		token := uuid.New().String()
		if err := s.store.CreateSession(token, user.ID); err != nil {
			log.Printf("create session: %v", err)
			http.Error(w, "Internal error", http.StatusInternalServerError)
			return
		}
		http.SetCookie(w, &http.Cookie{
			Name:     "session_token",
			Value:    token,
			Path:     "/",
			HttpOnly: true,
			Secure:   s.cfg.Scheme == "https",
			SameSite: http.SameSiteLaxMode,
			MaxAge:   int(sessionLifetime.Seconds()),
		})
		http.Redirect(w, r, "/dashboard", http.StatusFound)
	default:
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
	}
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	if r.Method != "POST" {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if c, err := r.Cookie("session_token"); err == nil {
		s.store.DeleteSession(c.Value)
	}
	http.SetCookie(w, &http.Cookie{Name: "session_token", Value: "", Path: "/", MaxAge: -1, HttpOnly: true})
	http.Redirect(w, r, "/login", http.StatusFound)
}

// handleUsers: GET lists accounts, POST creates one. Admin only.
func (s *Server) handleUsers(w http.ResponseWriter, r *http.Request) {
	if u := userFrom(r); u == nil || !u.IsAdmin {
		writeJSONError(w, "Forbidden", http.StatusForbidden)
		return
	}
	switch r.Method {
	case "GET":
		users, err := s.store.ListUsers()
		if err != nil {
			log.Printf("list users: %v", err)
			writeJSONError(w, "Internal error", http.StatusInternalServerError)
			return
		}
		if users == nil {
			users = []*User{}
		}
		writeJSON(w, http.StatusOK, map[string]interface{}{"users": users})
	case "POST":
		var req struct {
			Username string `json:"username"`
			Password string `json:"password"`
			IsAdmin  bool   `json:"is_admin"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSONError(w, "Invalid request body", http.StatusBadRequest)
			return
		}
		u, err := s.store.CreateLocalAccount(req.Username, req.Password, req.IsAdmin)
		if errors.Is(err, ErrUsernameTaken) {
			writeJSONError(w, err.Error(), http.StatusConflict)
			return
		}
		if err != nil {
			writeJSONError(w, err.Error(), http.StatusBadRequest)
			return
		}
		writeJSON(w, http.StatusCreated, u)
	default:
		writeJSONError(w, "Method not allowed", http.StatusMethodNotAllowed)
	}
}

// requireAuth resolves the session cookie to a user and stores it on the request.
func (s *Server) requireAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		deny := func() {
			if strings.HasPrefix(r.URL.Path, "/api/") {
				writeJSONError(w, "Unauthorized", http.StatusUnauthorized)
				return
			}
			http.Redirect(w, r, "/login", http.StatusFound)
		}
		cookie, err := r.Cookie("session_token")
		if err != nil {
			deny()
			return
		}
		user, err := s.store.GetUserBySession(cookie.Value)
		if err != nil || user == nil {
			deny()
			return
		}
		next(w, r.WithContext(context.WithValue(r.Context(), userCtxKey, user)))
	}
}

// requireAdmin is requireAuth plus an admin check, for resources that belong to
// the whole orchestrator rather than to one user (credentials, triggers,
// metrics).
func (s *Server) requireAdmin(next http.HandlerFunc) http.HandlerFunc {
	return s.requireAuth(func(w http.ResponseWriter, r *http.Request) {
		if u := userFrom(r); u == nil || !u.IsAdmin {
			writeJSONError(w, "Forbidden", http.StatusForbidden)
			return
		}
		next(w, r)
	})
}

// loadExecution fetches an execution the caller may access. Another user's
// execution is reported as not found so IDs cannot be probed.
func (s *Server) loadExecution(w http.ResponseWriter, r *http.Request, id string) (*Execution, bool) {
	ex, err := s.store.GetExecution(id)
	if err != nil {
		log.Printf("get execution %s: %v", id, err)
		writeJSONError(w, "Internal error", http.StatusInternalServerError)
		return nil, false
	}
	if ex == nil || !userFrom(r).CanAccess(ex.UserID) {
		writeJSONError(w, "Execution not found", http.StatusNotFound)
		return nil, false
	}
	return ex, true
}

// loadSandbox fetches a sandbox the caller may access (404 otherwise).
func (s *Server) loadSandbox(w http.ResponseWriter, r *http.Request, id string) (*Sandbox, bool) {
	sb, err := s.store.GetSandbox(id)
	if err != nil {
		log.Printf("get sandbox %s: %v", id, err)
		writeJSONError(w, "Internal error", http.StatusInternalServerError)
		return nil, false
	}
	if sb == nil || !s.store.UserCanAccessSandbox(userFrom(r), sb) {
		writeJSONError(w, "Sandbox not found", http.StatusNotFound)
		return nil, false
	}
	return sb, true
}
