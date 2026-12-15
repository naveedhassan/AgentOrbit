package internal

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/fstest"
)

func spaGet(h http.Handler, path string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
	return w
}

func TestSPAFallbackServesIndexForClientRoutes(t *testing.T) {
	h := spaHandler(fstest.MapFS{
		"index.html":  {Data: []byte("<html>app</html>")},
		"assets/a.js": {Data: []byte("console.log(1)")},
	})
	for _, p := range []string{"/app/", "/app/workstreams/ws-1", "/app/login"} {
		w := spaGet(h, p)
		if w.Code != 200 || !strings.Contains(w.Body.String(), "<html>app</html>") {
			t.Fatalf("%s: %d %q", p, w.Code, w.Body.String())
		}
	}
	if w := spaGet(h, "/app/assets/a.js"); w.Code != 200 || !strings.Contains(w.Body.String(), "console.log") {
		t.Fatalf("asset: %d %q", w.Code, w.Body.String())
	}
	if w := spaGet(h, "/app/assets/missing.js"); w.Code != 404 {
		t.Fatalf("missing asset must 404, got %d", w.Code)
	}
}

func TestSPAWithoutBundleDoesNotPanic(t *testing.T) {
	h := spaHandler(fstest.MapFS{".gitkeep": {}})
	if w := spaGet(h, "/app/"); w.Code != http.StatusServiceUnavailable {
		t.Fatalf("got %d", w.Code)
	}
}

func TestSPARouteIsPublicAndRedirectsBare(t *testing.T) {
	s, _, _ := newAuthServer(t)
	if w := do(s, "GET", "/app/workstreams/x", "", ""); w.Code == http.StatusFound || w.Code == http.StatusUnauthorized {
		t.Fatalf("/app/* must not require the cookie redirect: %d", w.Code)
	}
	if w := do(s, "GET", "/app", "", ""); w.Code != http.StatusFound || w.Header().Get("Location") != "/app/" {
		t.Fatalf("bare /app: %d %s", w.Code, w.Header().Get("Location"))
	}
}
