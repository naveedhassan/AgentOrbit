package internal

import (
	"io/fs"
	"net/http"
	"path"
	"strings"

	"agentorbit/web"
)

const spaPrefix = "/app/"

// spaHandler serves the React bundle under /app/. Existing files are served
// as is; any other path falls back to index.html so client-side routes work.
// Paths that look like assets (have an extension) and are missing return 404.
func spaHandler(dist fs.FS) http.Handler {
	files := http.FileServer(http.FS(dist))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rel := strings.TrimPrefix(r.URL.Path, spaPrefix)
		clean := path.Clean("/" + rel)[1:]
		if clean != "" {
			if f, err := dist.Open(clean); err == nil {
				st, serr := f.Stat()
				f.Close()
				if serr == nil && !st.IsDir() {
					r2 := r.Clone(r.Context())
					r2.URL.Path = "/" + clean
					files.ServeHTTP(w, r2)
					return
				}
			}
			if path.Ext(clean) != "" {
				http.NotFound(w, r)
				return
			}
		}
		index, err := fs.ReadFile(dist, "index.html")
		if err != nil {
			http.Error(w, "The web app is not built. Run `cd web && npm ci && npm run build`.", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache")
		w.Write(index)
	})
}

func (s *Server) registerSPARoutes() {
	h := spaHandler(web.Dist())
	s.mux.Handle(spaPrefix, h)
	s.mux.HandleFunc("/app", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, spaPrefix, http.StatusFound)
	})
}
